package ggscale

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelayService_GetCredentials(t *testing.T) {
	ft := &fakeTransport{
		respond: func(req *Request) (any, error) {
			assert.Equal(t, http.MethodPost, req.Method)
			assert.Equal(t, "/v1/relay/credentials", req.Path)
			return map[string]any{
				"username": "user-1",
				"password": "hmac-secret",
				"ttl":      int64(3600),
				"realm":    "ggscale",
				"urls":     []string{"turn:localhost:3478"},
			}, nil
		},
	}
	c, _ := NewClient(Options{APIKey: "k", Transport: ft})
	c.SetSession(&Session{AccessToken: "tok", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)})

	creds, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "user-1", creds.Username)
	assert.Equal(t, "hmac-secret", creds.Password)
	assert.Equal(t, int64(3600), creds.TTL)
	assert.Equal(t, []string{"turn:localhost:3478"}, creds.URLs)
}

func TestRelayService_GetCredentials_no_session(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return nil, nil }}
	c, _ := NewClient(Options{APIKey: "k", Transport: ft})

	_, err := c.Relay.GetCredentials(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no session")
}

func TestRelayService_GetCredentials_should_send_region_and_return_served_region(t *testing.T) {
	ft := &fakeTransport{
		respond: func(req *Request) (any, error) {
			return map[string]any{"username": "u", "password": "p", "ttl": int64(300), "region": "us-east"}, nil
		},
	}
	c, _ := NewClient(Options{APIKey: "k", Transport: ft})
	c.SetSession(&Session{AccessToken: "tok", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)})

	creds, err := c.Relay.GetCredentials(context.Background(), WithRegion("us-east"), WithMatch("m1"))

	require.NoError(t, err)
	assert.Equal(t, "us-east", ft.gotReq.Query.Get("region"))
	assert.Equal(t, "m1", ft.gotReq.Query.Get("match_id"))
	assert.Equal(t, "us-east", creds.Region)
}

func TestRelayService_GetCredentials_should_mark_the_request_replay_safe(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return map[string]any{"ttl": int64(300)}, nil }}
	c, _ := NewClient(Options{APIKey: "k", Transport: ft})
	c.SetSession(&Session{AccessToken: "tok", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)})

	_, err := c.Relay.GetCredentials(context.Background())

	require.NoError(t, err)
	assert.True(t, ft.gotReq.ReplaySafe)
}

func TestRelayService_GetCredentials_should_retry_when_no_relay_is_eligible(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"username":"u","password":"p","ttl":300,"region":""}`))
	}))
	defer srv.Close()
	c, err := NewClient(Options{
		APIKey:      "k",
		BaseURL:     srv.URL,
		RetryPolicy: RetryPolicy{BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, Jitter: func(d time.Duration) time.Duration { return d }},
	})
	require.NoError(t, err)
	c.SetSession(&Session{AccessToken: "tok", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)})

	creds, err := c.Relay.GetCredentials(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, "u", creds.Username)
}

// relayClientWithFakeClock returns a client whose relay refresh loop waits on
// the returned channel instead of the real clock, recording each wait.
func relayClientWithFakeClock(t *testing.T, respond func(*Request) (any, error)) (*Client, *[]time.Duration) {
	t.Helper()
	c, _ := NewClient(Options{APIKey: "k", Transport: &fakeTransport{respond: respond}})
	c.SetSession(&Session{AccessToken: "tok", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)})
	waits := &[]time.Duration{}
	c.Relay.after = func(d time.Duration) <-chan time.Time {
		*waits = append(*waits, d)
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}
	return c, waits
}

func TestRelayService_KeepFresh_should_refetch_at_80_percent_of_the_ttl(t *testing.T) {
	c, waits := relayClientWithFakeClock(t, func(*Request) (any, error) {
		return map[string]any{"username": "u", "password": "p", "ttl": int64(300)}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	var got []*Credentials

	err := c.Relay.KeepFresh(ctx, func(creds *Credentials) {
		got = append(got, creds)
		if len(got) == 3 {
			cancel()
		}
	})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Len(t, got, 3)
	assert.Equal(t, []time.Duration{240 * time.Second, 240 * time.Second}, *waits)
}

func TestRelayService_KeepFresh_should_back_off_and_retry_after_an_error(t *testing.T) {
	calls := 0
	c, waits := relayClientWithFakeClock(t, func(*Request) (any, error) {
		calls++
		if calls == 1 {
			return nil, &Error{Status: http.StatusServiceUnavailable, RetryAfter: 10 * time.Second}
		}
		return map[string]any{"username": "u", "password": "p", "ttl": int64(300)}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())

	err := c.Relay.KeepFresh(ctx, func(*Credentials) { cancel() })

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []time.Duration{10 * time.Second}, *waits)
}

func TestRelayService_KeepFresh_should_stop_on_a_permanent_error(t *testing.T) {
	c, _ := relayClientWithFakeClock(t, func(*Request) (any, error) {
		return nil, &Error{Status: http.StatusForbidden, Code: "forbidden"}
	})

	err := c.Relay.KeepFresh(context.Background(), func(*Credentials) {})

	assert.ErrorIs(t, err, ErrForbidden)
}

func moveClient(t *testing.T, respond func(*Request) (any, error)) (*Client, *fakeTransport) {
	t.Helper()
	ft := &fakeTransport{respond: respond}
	c, _ := NewClient(Options{APIKey: "k", Transport: ft})
	c.SetSession(&Session{AccessToken: "tok", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)})
	c.Relay.jitter = func(max time.Duration) time.Duration { return max }
	return c, ft
}

func credsFor(urls ...string) map[string]any {
	return map[string]any{"username": "u", "password": "p", "ttl": int64(300), "urls": urls}
}

func TestRelayService_Move_should_get_new_credentials_for_my_relay(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a", "turn:b"), nil })
	now := time.Now()
	c.Relay.now = func() time.Time { return now }
	c.Relay.jitter = func(time.Duration) time.Duration { return 0 }
	_, err := c.Relay.GetCredentials(context.Background(), WithMatch("m1"), WithRegion("us-east"))
	require.NoError(t, err)
	ft.respond = func(*Request) (any, error) { return credsFor("turn:c"), nil }

	creds, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{
		TurnURLs: []string{"turn:x", "turn:b", "turn:a"}, MoveBy: now.Add(10 * time.Minute),
	})

	require.NoError(t, err)
	assert.True(t, moved)
	assert.Equal(t, []string{"turn:c"}, creds.URLs)
	assert.Equal(t, 2, ft.callCount)
	q := ft.gotReq.Query
	assert.Equal(t, "m1", q.Get("match_id"))
	assert.Equal(t, "us-east", q.Get("region"))
	assert.Equal(t, "turn:b", q.Get("move_from"))
}

func TestRelayService_Move_should_ignore_another_relay(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)

	creds, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:z"}, MoveBy: time.Now().Add(time.Minute)})

	require.NoError(t, err)
	assert.False(t, moved)
	assert.Nil(t, creds)
	assert.Equal(t, 1, ft.callCount)
}

func TestRelayService_Move_should_ignore_before_any_credentials(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })

	creds, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Minute)})

	require.NoError(t, err)
	assert.False(t, moved)
	assert.Nil(t, creds)
	assert.Zero(t, ft.callCount)
}

func TestRelayService_Move_should_cut_the_jitter_to_move_by(t *testing.T) {
	c, _ := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	now := time.Now()
	c.Relay.now = func() time.Time { return now }
	var maxSeen, waited time.Duration
	c.Relay.jitter = func(max time.Duration) time.Duration { maxSeen = max; return max }
	c.Relay.after = func(d time.Duration) <-chan time.Time {
		waited = d
		ch := make(chan time.Time, 1)
		ch <- now
		return ch
	}
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)

	_, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: now.Add(20 * time.Second)})

	require.NoError(t, err)
	assert.True(t, moved)
	assert.Equal(t, 20*time.Second, maxSeen)
	assert.Equal(t, 20*time.Second, waited)

	_, err = c.Relay.GetCredentials(context.Background()) // the move removed turn:a
	require.NoError(t, err)
	_, _, err = c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: now.Add(10 * time.Minute)})
	require.NoError(t, err)
	assert.Equal(t, time.Minute, maxSeen)
}

func TestRelayService_Move_should_move_at_once_past_move_by(t *testing.T) {
	c, _ := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	now := time.Now()
	c.Relay.now = func() time.Time { return now }
	var maxSeen time.Duration
	c.Relay.jitter = func(max time.Duration) time.Duration { maxSeen = max; return max }
	c.Relay.after = func(time.Duration) <-chan time.Time { t.Fatal("must not wait"); return nil }
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)

	_, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: now.Add(-time.Minute)})

	require.NoError(t, err)
	assert.True(t, moved)
	assert.Zero(t, maxSeen)
}

func TestRelayService_Move_should_stop_on_a_cancelled_context(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	creds, moved, err := c.Relay.Move(ctx, RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Hour)})

	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, moved)
	assert.Nil(t, creds)
	assert.Equal(t, 1, ft.callCount)
}

func TestRelayService_Move_should_return_the_credential_error(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	c.Relay.jitter = func(time.Duration) time.Duration { return 0 }
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)
	ft.respond = func(*Request) (any, error) { return nil, &Error{Status: http.StatusServiceUnavailable} }

	creds, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Minute)})

	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusServiceUnavailable, apiErr.Status)
	assert.False(t, moved)
	assert.Nil(t, creds)
}

func TestRelayService_Move_should_retry_without_match_id_on_403(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	c.Relay.jitter = func(time.Duration) time.Duration { return 0 }
	_, err := c.Relay.GetCredentials(context.Background(), WithMatch("m1"), WithRegion("us-east"))
	require.NoError(t, err)
	var queries []url.Values
	ft.respond = func(req *Request) (any, error) {
		queries = append(queries, req.Query)
		if req.Query.Get("match_id") != "" {
			return nil, &Error{Status: http.StatusForbidden}
		}
		return credsFor("turn:c"), nil
	}

	creds, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Minute)})

	require.NoError(t, err)
	assert.True(t, moved)
	assert.Equal(t, []string{"turn:c"}, creds.URLs)
	require.Len(t, queries, 2)
	assert.Equal(t, "us-east", queries[1].Get("region"))
	assert.Equal(t, "turn:a", queries[1].Get("move_from"))
	assert.Empty(t, queries[1].Get("match_id"))
}

func TestRelayDrainingEvent_should_decode_from_a_message(t *testing.T) {
	msg := Message{Type: EventRelayDraining, Payload: json.RawMessage(`{"turn_urls":["turn:a","turn:b"],"move_by":"2026-12-01T10:10:00Z"}`)}

	var ev RelayDrainingEvent
	require.NoError(t, msg.DecodePayload(&ev))

	assert.Equal(t, []string{"turn:a", "turn:b"}, ev.TurnURLs)
	assert.True(t, ev.MoveBy.Equal(time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)))
}

func TestRelayService_Move_should_stop_when_cancelled_during_the_wait(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	c.Relay.after = func(time.Duration) <-chan time.Time { return make(chan time.Time) }
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)

	_, moved, err := c.Relay.Move(ctx, RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Hour)})

	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, moved)
	assert.Equal(t, 1, ft.callCount)
}

func TestRelayService_should_not_repeat_move_from_on_a_later_request(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	c.Relay.jitter = func(time.Duration) time.Duration { return 0 }
	_, err := c.Relay.GetCredentials(context.Background(), WithMatch("m1"))
	require.NoError(t, err)
	_, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Minute)})
	require.NoError(t, err)
	require.True(t, moved)
	assert.Equal(t, "turn:a", ft.gotReq.Query.Get("move_from"))

	_, err = c.Relay.GetCredentials(context.Background(), WithMatch("m1"))
	require.NoError(t, err)
	assert.Empty(t, ft.gotReq.Query.Get("move_from"))

	_, moved, err = c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Minute)})
	require.NoError(t, err)
	require.True(t, moved)
	assert.Equal(t, "m1", ft.gotReq.Query.Get("match_id"))
}

func TestRelayService_Move_should_fire_when_KeepFresh_already_fetched_another_relay(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	c.Relay.jitter = func(time.Duration) time.Duration { return 0 }
	_, err := c.Relay.GetCredentials(context.Background(), WithMatch("m1"))
	require.NoError(t, err)
	ft.respond = func(*Request) (any, error) { return credsFor("turn:c"), nil }
	_, err = c.Relay.GetCredentials(context.Background(), WithMatch("m1")) // a KeepFresh tick
	require.NoError(t, err)
	ev := RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Minute)}

	_, moved, err := c.Relay.Move(context.Background(), ev)

	require.NoError(t, err)
	assert.True(t, moved)
	assert.Equal(t, "turn:a", ft.gotReq.Query.Get("move_from"))

	_, moved, err = c.Relay.Move(context.Background(), ev)
	require.NoError(t, err)
	assert.False(t, moved, "the same notice after a move")
}

func TestRelayService_Move_should_use_the_newest_request_after_the_wait(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	_, err := c.Relay.GetCredentials(context.Background(), WithMatch("m1"))
	require.NoError(t, err)
	c.Relay.after = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		go func() {
			_, _ = c.Relay.GetCredentials(context.Background(), WithMatch("m2"))
			ch <- time.Now()
		}()
		return ch
	}

	_, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Hour)})

	require.NoError(t, err)
	assert.True(t, moved)
	assert.Equal(t, "m2", ft.gotReq.Query.Get("match_id"))
}

// The server sends the notice again each minute until MoveBy.
func TestRelayService_Move_should_ignore_a_repeated_notice_during_a_move(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)
	ev := RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Hour)}
	waits, repeatMoved := 0, true
	c.Relay.after = func(time.Duration) <-chan time.Time {
		waits++
		if waits == 1 {
			_, repeatMoved, _ = c.Relay.Move(context.Background(), ev)
		}
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}

	_, moved, err := c.Relay.Move(context.Background(), ev)

	require.NoError(t, err)
	assert.True(t, moved)
	assert.False(t, repeatMoved)
	assert.Equal(t, 2, ft.callCount, "the first credentials and one move")
}

func TestRelayService_Move_should_try_again_after_a_failed_move(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	c.Relay.jitter = func(time.Duration) time.Duration { return 0 }
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)
	ev := RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Hour)}
	ft.respond = func(*Request) (any, error) { return nil, &Error{Status: http.StatusBadRequest} }
	_, _, err = c.Relay.Move(context.Background(), ev)
	require.Error(t, err)
	ft.respond = func(*Request) (any, error) { return credsFor("turn:b"), nil }

	_, moved, err := c.Relay.Move(context.Background(), ev)

	require.NoError(t, err)
	assert.True(t, moved)
}

func TestRelayService_Move_should_forget_the_oldest_url_after_64(t *testing.T) {
	c, ft := moveClient(t, func(*Request) (any, error) { return credsFor("turn:a"), nil })
	_, err := c.Relay.GetCredentials(context.Background())
	require.NoError(t, err)
	for i := range 64 {
		ft.respond = func(*Request) (any, error) { return credsFor(fmt.Sprintf("turn:n%d", i)), nil }
		_, err = c.Relay.GetCredentials(context.Background())
		require.NoError(t, err)
	}

	_, moved, err := c.Relay.Move(context.Background(), RelayDrainingEvent{TurnURLs: []string{"turn:a"}, MoveBy: time.Now().Add(time.Minute)})

	require.NoError(t, err)
	assert.False(t, moved)
}
