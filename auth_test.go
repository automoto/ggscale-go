package ggscale

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeTransport captures the last Request it received and returns the
// canned out body. Tests use it to assert AuthService and Authenticator
// build the right Request.
type fakeTransport struct {
	gotReq    *Request
	respond   func(*Request) (any, error)
	callCount int
}

func (f *fakeTransport) Call(ctx context.Context, req *Request, out any) error {
	f.callCount++
	f.gotReq = req
	resp, err := f.respond(req)
	if err != nil {
		return err
	}
	if out == nil || resp == nil {
		return nil
	}
	buf, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return json.Unmarshal(buf, out)
}

func cannedSession() map[string]any {
	return map[string]any{
		"access_token":  "jwt.access.token",
		"refresh_token": "opaque-refresh-hex",
		"player_id":     int64(42),
		"expires_at":    time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func TestEmailPasswordAuth_Authenticate_calls_login_with_credentials(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) { return cannedSession(), nil },
	}
	a := NewEmailPasswordAuth(ft, "ggs_key", "demo@example.com", "hunter2hunter2")

	sess, err := a.Authenticate(context.Background())
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, ft.gotReq.Method)
	assert.Equal(t, "/v1/auth/login", ft.gotReq.Path)
	assert.Equal(t, "ggs_key", ft.gotReq.APIKey)
	assert.Empty(t, ft.gotReq.SessionToken)

	body, ok := ft.gotReq.Body.(loginRequest)
	require.True(t, ok)
	assert.Equal(t, "demo@example.com", body.Email)
	assert.Equal(t, "hunter2hunter2", body.Password)

	assert.Equal(t, "jwt.access.token", sess.AccessToken)
	assert.Equal(t, "opaque-refresh-hex", sess.RefreshToken)
	assert.Equal(t, int64(42), sess.PlayerID)
}

func TestEmailPasswordAuth_Authenticate_propagates_unauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid credentials"))
	}))
	defer srv.Close()

	a := NewEmailPasswordAuth(&StdNetTransport{BaseURL: srv.URL}, "k", "x", "y")
	_, err := a.Authenticate(context.Background())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUnauthorized))
}

func TestCustomTokenAuth_Authenticate_calls_custom_token(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) { return cannedSession(), nil },
	}
	a := NewCustomTokenAuth(ft, "ggs_key", "tenant-signed-jwt")

	sess, err := a.Authenticate(context.Background())
	require.NoError(t, err)

	assert.Equal(t, "/v1/auth/custom-token", ft.gotReq.Path)
	body, ok := ft.gotReq.Body.(customTokenRequest)
	require.True(t, ok)
	assert.Equal(t, "tenant-signed-jwt", body.Token)
	assert.Equal(t, int64(42), sess.PlayerID)
}

func TestOfflineAuth_returns_synthetic_session_with_no_transport(t *testing.T) {
	a := NewOfflineAuth()

	sess1, err := a.Authenticate(context.Background())
	require.NoError(t, err)
	assert.NotEmpty(t, sess1.AccessToken)
	assert.Empty(t, sess1.RefreshToken)
	assert.NotZero(t, sess1.PlayerID)
	assert.True(t, sess1.ExpiresAt.After(time.Now().Add(50*365*24*time.Hour)))

	// Stable identity across calls on the same OfflineAuth instance.
	sess2, err := a.Authenticate(context.Background())
	require.NoError(t, err)
	assert.Equal(t, sess1.PlayerID, sess2.PlayerID)
	assert.Equal(t, sess1.AccessToken, sess2.AccessToken)
}

func TestOfflineAuth_two_instances_get_distinct_ids(t *testing.T) {
	a := NewOfflineAuth()
	b := NewOfflineAuth()
	sa, _ := a.Authenticate(context.Background())
	sb, _ := b.Authenticate(context.Background())
	assert.NotEqual(t, sa.PlayerID, sb.PlayerID)
}

func TestAuthService_Signup_posts_to_signup_endpoint(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) { return nil, nil },
	}
	svc := &AuthService{transport: ft, apiKey: "k"}

	err := svc.Signup(context.Background(), "demo@example.com", "hunter2hunter2")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, ft.gotReq.Method)
	assert.Equal(t, "/v1/auth/signup", ft.gotReq.Path)
	assert.Equal(t, "k", ft.gotReq.APIKey)
}

func TestAuthService_Verify_returns_result(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) {
			return map[string]any{"player_id": int64(7), "verified": true}, nil
		},
	}
	svc := &AuthService{transport: ft, apiKey: "k"}

	res, err := svc.Verify(context.Background(), "demo@example.com", "123456", "correct-horse-battery")
	require.NoError(t, err)
	assert.Equal(t, int64(7), res.PlayerID)
	assert.True(t, res.Verified)

	body, ok := ft.gotReq.Body.(verifyRequest)
	require.True(t, ok)
	assert.Equal(t, "demo@example.com", body.Email)
	assert.Equal(t, "123456", body.Code)
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"email":"demo@example.com","code":"123456","password":"correct-horse-battery"}`, string(raw))
}

func TestAuthService_Verify_sends_the_session_token_only_when_signed_in(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Session-Token"))
		_, _ = w.Write([]byte(`{"player_id":7,"verified":true}`))
	}))
	defer srv.Close()
	c, err := NewClient(Options{APIKey: "k", BaseURL: srv.URL})
	require.NoError(t, err)

	_, err = c.Auth.Verify(context.Background(), "demo@example.com", "123456", "correct-horse-battery")
	require.NoError(t, err)
	c.SetSession(liveSession())
	_, err = c.Auth.Verify(context.Background(), "demo@example.com", "123456", "correct-horse-battery")
	require.NoError(t, err)

	assert.Equal(t, []string{"", "test-jwt"}, got)
}

func TestAuthService_Verify_sends_the_identity_proof(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) {
			return map[string]any{"player_id": int64(7), "verified": true}, nil
		},
	}
	svc := &AuthService{transport: ft, apiKey: "k"}

	_, err := svc.Verify(context.Background(), "demo@example.com", "123456", "pw-12345", WithSteamTicket("14000000abcd"))
	require.NoError(t, err)
	steam, err := json.Marshal(ft.gotReq.Body)
	require.NoError(t, err)
	_, err = svc.Verify(context.Background(), "demo@example.com", "123456", "pw-12345", WithCustomToken("a.b.c"))
	require.NoError(t, err)
	custom, err := json.Marshal(ft.gotReq.Body)
	require.NoError(t, err)

	assert.JSONEq(t, `{"email":"demo@example.com","code":"123456","password":"pw-12345","steam_ticket":"14000000abcd"}`, string(steam))
	assert.JSONEq(t, `{"email":"demo@example.com","code":"123456","password":"pw-12345","custom_token":"a.b.c"}`, string(custom))
}

func TestAuthService_Refresh_rotates_token(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) {
			return map[string]any{
				"access_token":  "new.jwt",
				"refresh_token": "rotated-refresh",
				"player_id":     int64(42),
				"expires_at":    time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
			}, nil
		},
	}
	svc := &AuthService{transport: ft, apiKey: "k"}

	sess, err := svc.Refresh(context.Background(), "old-refresh")
	require.NoError(t, err)
	assert.Equal(t, "new.jwt", sess.AccessToken)
	assert.Equal(t, "rotated-refresh", sess.RefreshToken)

	body, ok := ft.gotReq.Body.(refreshRequest)
	require.True(t, ok)
	assert.Equal(t, "old-refresh", body.RefreshToken)
}

func TestAuthService_Logout_204(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) { return nil, nil },
	}
	svc := &AuthService{transport: ft, apiKey: "k"}

	err := svc.Logout(context.Background(), "refresh")
	require.NoError(t, err)
	assert.Equal(t, "/v1/auth/logout", ft.gotReq.Path)
	body, ok := ft.gotReq.Body.(refreshRequest)
	require.True(t, ok)
	assert.Equal(t, "refresh", body.RefreshToken)
}

func TestAuthService_Logout_clears_matching_installed_session(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return nil, nil }}
	var callbackSession *Session
	callbackCalls := 0
	c, err := NewClient(Options{
		APIKey: "k", Transport: ft,
		OnSessionUpdate: func(session *Session) {
			callbackSession = session
			callbackCalls++
		},
	})
	require.NoError(t, err)
	c.SetSession(&Session{AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour)})

	require.NoError(t, c.Auth.Logout(context.Background(), "refresh"))
	assert.Nil(t, c.Session())
	assert.Nil(t, callbackSession)
	assert.Equal(t, 2, callbackCalls, "SetSession and Logout each notify persistence")
}

func TestAuthService_Logout_different_token_keeps_installed_session(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return nil, nil }}
	c, err := NewClient(Options{APIKey: "k", Transport: ft})
	require.NoError(t, err)
	c.SetSession(&Session{AccessToken: "access", RefreshToken: "current", ExpiresAt: time.Now().Add(time.Hour)})

	require.NoError(t, c.Auth.Logout(context.Background(), "another-device"))
	require.NotNil(t, c.Session())
	assert.Equal(t, "current", c.Session().RefreshToken)
}

func TestAuthService_ChangePassword_clears_revoked_session(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return nil, nil }}
	c := newClientWithFake(t, ft)

	require.NoError(t, c.Auth.ChangePassword(context.Background(), "old-password", "new-password"))
	assert.Nil(t, c.Session(), "the server ended every session, also this one")
}

func TestAuthService_ChangePassword_keeps_session_on_error(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) {
			return nil, &Error{Status: http.StatusForbidden}
		},
	}
	c := newClientWithFake(t, ft)

	require.Error(t, c.Auth.ChangePassword(context.Background(), "wrong-password", "new-password"))
	assert.NotNil(t, c.Session())
}

func TestAuthService_RequestDelete_returns_purge_schedule(t *testing.T) {
	requested := time.Date(2026, 8, 23, 10, 0, 0, 0, time.UTC)
	purge := requested.AddDate(0, 0, 30)
	ft := &fakeTransport{
		respond: func(*Request) (any, error) {
			return map[string]any{
				"delete_requested_at": requested,
				"scheduled_purge_at":  purge,
			}, nil
		},
	}
	c := newClientWithFake(t, ft)

	result, err := c.Auth.RequestDelete(context.Background(), "correct-horse")
	require.NoError(t, err)
	assert.Equal(t, purge, result.ScheduledPurgeAt)
}

func TestAuthService_RequestDelete_posts_password_with_session(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return nil, nil }}
	c := newClientWithFake(t, ft)

	_, err := c.Auth.RequestDelete(context.Background(), "correct-horse")
	require.NoError(t, err)
	assert.Equal(t, "/v1/auth/delete", ft.gotReq.Path)
	assert.Equal(t, "test-jwt", ft.gotReq.SessionToken)
	body, ok := ft.gotReq.Body.(passwordRequest)
	require.True(t, ok)
	assert.Equal(t, "correct-horse", body.Password)
}

func TestAuthService_RequestDelete_clears_revoked_session(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return nil, nil }}
	c := newClientWithFake(t, ft)

	_, err := c.Auth.RequestDelete(context.Background(), "")
	require.NoError(t, err)
	assert.Nil(t, c.Session(), "the server revoked every session")
}

func TestAuthService_RequestDelete_keeps_session_on_error(t *testing.T) {
	ft := &fakeTransport{
		respond: func(*Request) (any, error) {
			return nil, &Error{Status: http.StatusUnauthorized}
		},
	}
	c := newClientWithFake(t, ft)

	_, err := c.Auth.RequestDelete(context.Background(), "wrong-password")
	require.Error(t, err)
	assert.NotNil(t, c.Session())
}

func TestAuthService_CancelDelete_posts_credentials_without_session(t *testing.T) {
	ft := &fakeTransport{respond: func(*Request) (any, error) { return nil, nil }}
	svc := &AuthService{transport: ft, apiKey: "k"}

	err := svc.CancelDelete(context.Background(), "player@example.com", "correct-horse")
	require.NoError(t, err)
	assert.Equal(t, "/v1/auth/delete/cancel", ft.gotReq.Path)
	assert.Equal(t, "k", ft.gotReq.APIKey)
	assert.Empty(t, ft.gotReq.SessionToken, "the delete request revoked every session")
	body, ok := ft.gotReq.Body.(deleteCancelRequest)
	require.True(t, ok)
	assert.Equal(t, "player@example.com", body.Email)
	assert.Equal(t, "correct-horse", body.Password)
}
