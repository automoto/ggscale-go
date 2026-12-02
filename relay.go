package ggscale

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"
)

// RelayService exposes the /v1/relay/credentials endpoint. Reach it via
// Client.Relay.
type RelayService struct {
	c *Client

	// after replaces time.After in tests.
	after func(time.Duration) <-chan time.Time

	// last is the newest credentials and lastOpts the options that asked for
	// them. Move reads both.
	mu       sync.Mutex
	last     *Credentials
	lastOpts relayOptions

	// jitter and now replace the random wait and time.Now in tests.
	jitter func(max time.Duration) time.Duration
	now    func() time.Time
}

// Credentials are TURN-REST credentials minted by the server. Pass them
// to your TURN client (e.g. pion/turn) to authenticate against the relay.
type Credentials struct {
	Username string   `json:"username"`
	Password string   `json:"password"`
	TTL      int64    `json:"ttl"`
	Realm    string   `json:"realm"`
	URLs     []string `json:"urls,omitempty"`
	STUNURLs []string `json:"stun_urls,omitempty"`
	// Region is the region the URLs were chosen from, or "" when they span
	// regions (no region requested, or none eligible in it).
	Region string `json:"region"`
}

// RelayOption configures a relay credential request.
type RelayOption func(*relayOptions)

type relayOptions struct {
	matchID  string
	region   string
	moveFrom string
}

// WithMatch scopes the credential request to a match: the server verifies the
// caller is in that match's roster before issuing (403 otherwise). Use it
// after matchmaking so relay credential requests are authorized against a real
// match. Unqualified requests remain valid for non-matchmade peer-to-peer.
func WithMatch(matchID string) RelayOption {
	return func(o *relayOptions) { o.matchID = matchID }
}

// WithRegion asks for relays in region (for example "us-east"), matched
// case-insensitively. When the region has no eligible relay, the server
// returns relays from every region and sets Credentials.Region to "".
func WithRegion(region string) RelayOption {
	return func(o *relayOptions) { o.region = region }
}

// WithMoveFrom tells the server the caller is leaving the relay that serves
// turnURL, so the new credentials list other relays. Move sets it for you.
func WithMoveFrom(turnURL string) RelayOption {
	return func(o *relayOptions) { o.moveFrom = turnURL }
}

// GetCredentials returns a fresh TURN credential pair scoped to the current
// player. Requires a player session. Pass WithMatch to additionally prove
// membership of a match, and WithRegion to prefer nearby relays.
//
// When no relay is eligible the server answers 503 with Retry-After; the
// request is retried within the client's RetryPolicy and the context deadline.
// Minting credentials changes no server state, so the retry is safe.
func (r *RelayService) GetCredentials(ctx context.Context, opts ...RelayOption) (*Credentials, error) {
	var o relayOptions
	for _, fn := range opts {
		fn(&o)
	}
	req := &Request{
		OperationID: "issueRelayCredentials",
		Method:      http.MethodPost,
		Path:        "/v1/relay/credentials",
		ReplaySafe:  true,
	}
	query := url.Values{}
	if o.matchID != "" {
		query.Set("match_id", o.matchID)
	}
	if o.region != "" {
		query.Set("region", o.region)
	}
	if o.moveFrom != "" {
		query.Set("move_from", o.moveFrom)
	}
	if len(query) > 0 {
		req.Query = query
	}
	var creds Credentials
	if err := r.c.callProtected(ctx, req, &creds); err != nil {
		return nil, err
	}
	o.moveFrom = "" // a later request must not repeat it
	r.mu.Lock()
	r.last, r.lastOpts = &creds, o
	r.mu.Unlock()
	return &creds, nil
}

const relayMoveJitter = time.Minute

// Move handles a RelayDrainingEvent from the realtime socket. When the event
// lists a relay in the last credentials, it waits a random time of up to a
// minute (less when MoveBy is sooner) so players do not all move together, then
// requests credentials that avoid that relay. It returns (creds, true, nil);
// restart ICE with them. The request keeps the match and region of the last
// request. When the event is for another relay, or there are no credentials
// yet, it returns (nil, false, nil). A cancelled ctx returns ctx.Err().
//
// The server never picks a draining relay for any request, so later
// GetCredentials and KeepFresh calls do not return the old relay.
//
// A matchmade session older than 24 hours has no match record, so the server
// answers 403 to a request with a match id. Move then retries once without it.
func (r *RelayService) Move(ctx context.Context, ev RelayDrainingEvent) (*Credentials, bool, error) {
	r.mu.Lock()
	last, o := r.last, r.lastOpts
	r.mu.Unlock()
	if last == nil {
		return nil, false, nil
	}
	i := slices.IndexFunc(ev.TurnURLs, func(u string) bool { return slices.Contains(last.URLs, u) })
	if i < 0 {
		return nil, false, nil
	}
	o.moveFrom = ev.TurnURLs[i]

	limit := max(min(relayMoveJitter, ev.MoveBy.Sub(r.clock())), 0)
	jitter := rand.N(limit + 1) //nolint:gosec // spreads load, not a secret
	if r.jitter != nil {
		jitter = r.jitter(limit)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if jitter > 0 {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-r.wait(jitter):
		}
	}

	creds, err := r.GetCredentials(ctx, o.apply)
	var apiErr *Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden && o.matchID != "" {
		o.matchID = ""
		creds, err = r.GetCredentials(ctx, o.apply)
	}
	if err != nil {
		return nil, false, err
	}
	return creds, true, nil
}

func (o relayOptions) apply(dst *relayOptions) { *dst = o }

func (r *RelayService) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

const (
	relayRetryMin = time.Second
	relayRetryMax = 30 * time.Second
)

// KeepFresh fetches credentials now and again at 80% of each TTL, passing every
// new set to onCredentials until ctx is done. Update the ICE servers of your
// peer connections there: the relay refuses an allocation Refresh signed with
// an expired credential, so a session that keeps its first credentials loses
// its relay allocation within minutes. Renewed credentials keep controlling the
// same allocation.
//
// Errors that can pass (no eligible relay, rate limits, network failures) are
// retried with backoff, honoring Retry-After. Any other error is returned. On
// cancellation KeepFresh returns ctx.Err().
func (r *RelayService) KeepFresh(ctx context.Context, onCredentials func(*Credentials), opts ...RelayOption) error {
	backoff := relayRetryMin
	for {
		creds, err := r.GetCredentials(ctx, opts...)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		var wait time.Duration
		switch {
		case err == nil:
			onCredentials(creds)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			backoff = relayRetryMin
			wait = max(time.Duration(creds.TTL)*time.Second*8/10, relayRetryMin)
		case relayRetryable(err):
			wait = backoff
			var apiErr *Error
			if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
				wait = apiErr.RetryAfter
			}
			backoff = min(backoff*2, relayRetryMax)
		default:
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.wait(wait):
		}
	}
}

func (r *RelayService) wait(d time.Duration) <-chan time.Time {
	if r.after != nil {
		return r.after(d)
	}
	return time.After(d)
}

// relayRetryable reports whether a failed credential request can succeed later:
// a transport failure, or a 408, 429 or 5xx response.
func relayRetryable(err error) bool {
	var reqErr *RequestError
	if errors.As(err, &reqErr) {
		return reqErr.Kind != FailureEncode && reqErr.Kind != FailureDecode
	}
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusRequestTimeout || apiErr.Status == http.StatusTooManyRequests ||
			apiErr.Status >= http.StatusInternalServerError
	}
	return false
}
