package ggscale

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// proactiveRefreshWindow is how long before ExpiresAt the client will
// fire a refresh on its own. Picked so we never hand out a token
// that's about to expire mid-call, but not so wide that we refresh on
// every request.
const proactiveRefreshWindow = 30 * time.Second

// Client is the entry point for the ggscale Go SDK. Construct one
// with NewClient, optionally call Login to establish a player
// session, and use the service fields (Auth, Storage, Leaderboards,
// Profile) to call the API.
//
// A Client is safe for concurrent use.
type Client struct {
	// Auth exposes the /v1/auth/* operations that are not
	// authentication strategies (signup, verify, refresh, logout).
	Auth *AuthService

	// The remaining service fields are populated by their respective
	// service files (storage.go, friends.go, …). They share this
	// client's transport, API key, and auto-refresh logic.
	Storage      *StorageService
	Leaderboards *LeaderboardsService
	Profile      *ProfileService
	Matchmaker   *MatchmakerService
	Relay        *RelayService
	Fleets       *FleetsService
	Friends      *FriendsService
	GameSessions *GameSessionsService
	Signals      *GameSessionSignalsService
	Invites      *InvitesService
	Presence     *PresenceService
	Account      *AccountService
	Config       *ConfigService
	Players      *PlayersService
	Health       *HealthService
	Parties      *PartiesService
	Realtime     *RealtimeService

	// Server exposes server-tier endpoints (player session-token
	// verification, player remote addresses) for game-server
	// workloads. Authenticates with the secret API key only — no
	// player session required.
	Server *ServerService

	transport                 Transport
	apiKey                    string
	baseURL                   string
	logger                    LogFunc
	callTimeout               time.Duration
	webSocketHandshakeTimeout time.Duration
	realtimeReadLimit         int64
	reconnectPolicy           ReconnectPolicy
	onRealtimeReconnect       realtimeReconnectHook
	realtimeHookMu            sync.Mutex

	sessionMu       sync.RWMutex
	session         *Session
	onSessionUpdate func(*Session)
}

// Options configures NewClient.
type Options struct {
	// Transport overrides the default JSON-over-HTTP transport.
	// Leave nil and set BaseURL to use StdNetTransport.
	Transport Transport

	// BaseURL is the ggscale-server base URL (no trailing slash),
	// e.g. "http://localhost:8080". Required when Transport is nil;
	// also used by DialRealtime to derive the WebSocket URL.
	BaseURL string

	// APIKey is the tenant API key. Required.
	APIKey string

	// HTTPClient customizes proxy, TLS, and connection-pool behavior for the
	// default transport. It is ignored when Transport is set.
	HTTPClient *http.Client

	// UserAgent overrides the default ggscale-go/<version> value.
	UserAgent string

	// CallTimeout is the overall budget for all attempts and backoff in one
	// REST call. Zero preserves a caller deadline, or selects 30 seconds when
	// the caller supplied none.
	CallTimeout time.Duration

	// MaxResponseBodyBytes bounds successful and error response bodies. Zero
	// selects 64 MiB.
	MaxResponseBodyBytes int64

	// RetryPolicy configures safe automatic retries. Zero values select three
	// total attempts with capped full-jitter exponential backoff.
	RetryPolicy RetryPolicy

	// Logger receives redacted structured transport events. Nil is silent.
	Logger LogFunc

	// WebSocketHandshakeTimeout bounds the opening handshake. Zero selects
	// 15 seconds.
	WebSocketHandshakeTimeout time.Duration

	// RealtimeReadLimit bounds each received WebSocket message. Zero selects
	// 1 MiB, matching the server's inbound message limit.
	RealtimeReadLimit int64

	// ReconnectPolicy configures reconnect after an abnormal or network
	// closure. Reconnect is on by default; set Disabled to turn it off.
	ReconnectPolicy ReconnectPolicy

	// OnRealtimeReconnect runs after a connection is restored so callers can
	// re-read authoritative invite, matchmaking, friend, and presence state.
	// Hooks run asynchronously and serially; panics and slow hooks are isolated
	// from the read loop.
	OnRealtimeReconnect func(context.Context, *Client)

	// OnSessionUpdate, if non-nil, is called whenever the client
	// installs or rotates a session — once after Login (or
	// SetSession) and once after each automatic refresh. Useful for
	// persisting the session across process restarts; see
	// AnonymousAuth.SaveSession for a ready-made callback.
	OnSessionUpdate func(*Session)
}

// NewClient builds a Client. The returned Client has no session yet;
// call Login or SetSession before invoking Storage/Leaderboards/
// Profile methods.
func NewClient(opts Options) (*Client, error) {
	if opts.APIKey == "" {
		return nil, errors.New("ggscale: APIKey is required")
	}
	if opts.BaseURL != "" {
		parsed, err := url.Parse(opts.BaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, errors.New("ggscale: BaseURL must be an absolute http or https URL")
		}
		if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, errors.New("ggscale: BaseURL must not contain credentials, query, or fragment")
		}
		opts.BaseURL = strings.TrimRight(opts.BaseURL, "/")
	}
	t := opts.Transport
	if t == nil {
		if opts.BaseURL == "" {
			return nil, errors.New("ggscale: either Transport or BaseURL is required")
		}
		t = &StdNetTransport{
			BaseURL:              opts.BaseURL,
			Client:               opts.HTTPClient,
			UserAgent:            opts.UserAgent,
			CallTimeout:          opts.CallTimeout,
			MaxResponseBodyBytes: opts.MaxResponseBodyBytes,
			RetryPolicy:          opts.RetryPolicy,
			Logger:               opts.Logger,
		}
	}

	c := &Client{
		transport:                 t,
		apiKey:                    opts.APIKey,
		baseURL:                   opts.BaseURL,
		onSessionUpdate:           opts.OnSessionUpdate,
		logger:                    opts.Logger,
		callTimeout:               opts.CallTimeout,
		webSocketHandshakeTimeout: opts.WebSocketHandshakeTimeout,
		realtimeReadLimit:         opts.RealtimeReadLimit,
		reconnectPolicy:           opts.ReconnectPolicy,
		onRealtimeReconnect:       opts.OnRealtimeReconnect,
	}
	if c.webSocketHandshakeTimeout <= 0 {
		c.webSocketHandshakeTimeout = 15 * time.Second
	}
	if c.realtimeReadLimit <= 0 {
		c.realtimeReadLimit = 1 << 20
	}
	if c.reconnectPolicy.MaxAttempts <= 0 {
		c.reconnectPolicy.MaxAttempts = 5
	}
	if c.reconnectPolicy.FirstDelayMax <= 0 {
		c.reconnectPolicy.FirstDelayMax = 5 * time.Second
	}
	if c.reconnectPolicy.BaseDelay <= 0 {
		c.reconnectPolicy.BaseDelay = time.Second
	}
	if c.reconnectPolicy.MaxDelay <= 0 {
		c.reconnectPolicy.MaxDelay = 30 * time.Second
	}
	c.Auth = &AuthService{c: c, transport: t, apiKey: opts.APIKey}
	c.Storage = &StorageService{c: c}
	c.Leaderboards = &LeaderboardsService{c: c}
	c.Profile = &ProfileService{c: c}
	c.Matchmaker = &MatchmakerService{c: c}
	c.Relay = &RelayService{c: c}
	c.Fleets = &FleetsService{c: c}
	c.Friends = &FriendsService{c: c}
	c.GameSessions = &GameSessionsService{c: c}
	c.Signals = &GameSessionSignalsService{c: c}
	c.Invites = &InvitesService{c: c}
	c.Presence = &PresenceService{c: c}
	c.Account = &AccountService{c: c}
	c.Config = &ConfigService{transport: t, apiKey: opts.APIKey}
	c.Players = &PlayersService{c: c}
	c.Health = &HealthService{transport: t}
	c.Parties = &PartiesService{c: c}
	c.Realtime = &RealtimeService{c: c}
	c.Server = &ServerService{transport: t, apiKey: opts.APIKey}
	return c, nil
}

// Login establishes a session by running the supplied Authenticator.
// Subsequent service calls (Storage, Leaderboards, Profile) use the
// resulting session automatically.
func (c *Client) Login(ctx context.Context, a Authenticator) error {
	sess, err := a.Authenticate(ctx)
	if err != nil {
		return err
	}
	c.SetSession(sess)
	return nil
}

// Session returns a copy of the current session, or nil if none is
// set. Returning a copy prevents callers from mutating the client's
// internal state.
func (c *Client) Session() *Session {
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	if c.session == nil {
		return nil
	}
	cp := *c.session
	return &cp
}

// SetSession installs a session previously captured via Session.
// Useful for restoring a session across process restarts. Pass nil
// to clear. Fires OnSessionUpdate when set.
func (c *Client) SetSession(s *Session) {
	c.sessionMu.Lock()
	if s == nil {
		c.session = nil
		c.sessionMu.Unlock()
		c.notifySessionUpdate(nil)
		return
	}
	cp := *s
	c.session = &cp
	c.sessionMu.Unlock()
	c.notifySessionUpdate(&cp)
}

func (c *Client) notifySessionUpdate(s *Session) {
	if c.onSessionUpdate == nil {
		return
	}
	if s == nil {
		c.onSessionUpdate(nil)
		return
	}
	copy := *s
	c.onSessionUpdate(&copy)
}

// Transport returns the underlying transport. Useful when constructing
// an Authenticator outside the SDK or wiring fakes in tests.
func (c *Client) Transport() Transport {
	return c.transport
}

// callProtected sends a request that requires a player session.
// Attaches the API key and session token, fires a proactive refresh
// when the session is within the refresh window, and retries once on
// a 401 after refreshing.
func (c *Client) callProtected(ctx context.Context, req *Request, out any) error {
	ctx, cancel := withCallTimeout(ctx, c.callTimeout)
	defer cancel()
	if req.RequestID == "" {
		req.RequestID = newRequestID()
	}
	if err := c.refreshIfNeeded(ctx); err != nil {
		return err
	}

	player, err := c.attachSession(req)
	if err != nil {
		return err
	}
	err = c.transport.Call(ctx, req, out)
	if err == nil {
		return nil
	}

	var sdkErr *Error
	if !errors.As(err, &sdkErr) || sdkErr.Status != http.StatusUnauthorized {
		return err
	}

	// 401 — refresh once and retry once.
	if rerr := c.refreshAfterUnauthorized(ctx, req.SessionToken); rerr != nil {
		return err // surface the original 401
	}
	// The retry must run as the same player. If another player signed in on
	// this client meanwhile, the first 401 goes back to the caller.
	retryPlayer, aerr := c.attachSession(req)
	if aerr != nil {
		return aerr
	}
	if player != 0 && retryPlayer != player {
		return err
	}
	return c.transport.Call(ctx, req, out)
}

// attachSession puts the session token on req and returns the player of that
// session (0 when the caller set a session with no player ID).
func (c *Client) attachSession(req *Request) (int64, error) {
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	if c.session == nil {
		return 0, errors.New("ggscale: no session — call Login or SetSession first")
	}
	req.APIKey = c.apiKey
	req.SessionToken = c.session.AccessToken
	return c.session.PlayerID, nil
}

// refreshIfNeeded fires a refresh when the session is inside the
// proactive window. Concurrent callers wait on the same write lock,
// and the slow path re-checks the window so refresh fires once per
// expiry boundary, not once per goroutine.
func (c *Client) refreshIfNeeded(ctx context.Context) error {
	c.sessionMu.RLock()
	stale := c.session != nil &&
		c.session.RefreshToken != "" &&
		time.Until(c.session.ExpiresAt) < proactiveRefreshWindow
	c.sessionMu.RUnlock()
	if !stale {
		return nil
	}

	updated, err := c.refreshUnderLock(ctx, false, "")
	if err != nil {
		return err
	}
	if updated != nil {
		c.notifySessionUpdate(updated)
	}
	return nil
}

// refreshAfterUnauthorized avoids rotating a newly installed refresh token
// when another concurrent request already refreshed the access token that
// failed this call.
func (c *Client) refreshAfterUnauthorized(ctx context.Context, failedAccessToken string) error {
	updated, err := c.refreshUnderLock(ctx, true, failedAccessToken)
	if err != nil {
		return err
	}
	if updated != nil {
		c.notifySessionUpdate(updated)
	}
	return nil
}

// refreshUnderLock performs the refresh and returns a snapshot of the
// new session for the caller to deliver to OnSessionUpdate. force=false
// re-checks the proactive window inside the write lock so refresh fires
// once per expiry boundary; force=true bypasses the check (post-401).
func (c *Client) refreshUnderLock(ctx context.Context, force bool, failedAccessToken string) (*Session, error) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()

	if c.session != nil && failedAccessToken != "" && c.session.AccessToken != failedAccessToken {
		return nil, nil
	}
	if c.session == nil || c.session.RefreshToken == "" {
		if force {
			return nil, errors.New("ggscale: cannot refresh — no refresh token")
		}
		return nil, nil
	}
	if !force && time.Until(c.session.ExpiresAt) >= proactiveRefreshWindow {
		return nil, nil
	}

	sess, err := c.Auth.Refresh(ctx, c.session.RefreshToken)
	if err != nil {
		return nil, err
	}
	c.session = sess
	cp := *sess
	return &cp, nil
}
