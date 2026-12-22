package ggscale

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"time"
)

// Authenticator establishes a session with ggscale. Implementations
// either call /v1/auth/* (EmailPasswordAuth, CustomTokenAuth) or
// return a synthetic local session (OfflineAuth).
type Authenticator interface {
	Authenticate(ctx context.Context) (*Session, error)
}

// Session is the result of a successful Authenticate call. The
// AccessToken is sent on protected requests as X-Session-Token; the
// RefreshToken is used to mint a new AccessToken when the old one
// expires (empty for OfflineAuth, which does not refresh).
type Session struct {
	AccessToken  string
	RefreshToken string
	PlayerID     int64
	ExpiresAt    time.Time
}

// AuthService exposes the /v1/auth/* operations that are not
// authentication strategies — signup, email verification, refresh,
// and logout. Reach it via Client.Auth.
type AuthService struct {
	c         *Client
	transport Transport
	apiKey    string
}

// VerifyResult is returned by AuthService.Verify after a successful
// email-verification round trip.
type VerifyResult struct {
	PlayerID int64 `json:"player_id"`
	Verified bool  `json:"verified"`
}

type signupRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type customTokenRequest struct {
	Token string `json:"token"`
}

type steamAuthRequest struct {
	Ticket string `json:"ticket"`
}

type linkSteamRequest struct {
	Ticket   string `json:"ticket"`
	Password string `json:"password,omitempty"`
}

type linkEmailRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

type resetPasswordConfirmRequest struct {
	Email       string `json:"email"`
	Code        string `json:"code"`
	NewPassword string `json:"new_password"`
}

type passwordRequest struct {
	Password string `json:"password,omitempty"`
}

type deleteCancelRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type verifyRequest struct {
	Email       string `json:"email"`
	Code        string `json:"code"`
	Password    string `json:"password"`
	SteamTicket string `json:"steam_ticket,omitempty"`
	CustomToken string `json:"custom_token,omitempty"`
}

// VerifyOption adds a proof of the signed-in player's identity to Verify.
type VerifyOption func(*verifyRequest)

// WithSteamTicket sends a fresh Steam session ticket (hex). The server needs
// it when the signed-in player signs in with Steam and has no password.
func WithSteamTicket(ticket string) VerifyOption {
	return func(r *verifyRequest) { r.SteamTicket = ticket }
}

// WithCustomToken sends a fresh custom token for the signed-in player. The
// server needs it when that player signs in with a custom token and has no
// password.
func WithCustomToken(token string) VerifyOption {
	return func(r *verifyRequest) { r.CustomToken = token }
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type sessionResponse struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	PlayerID     int64     `json:"player_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func (r *sessionResponse) toSession() *Session {
	return &Session{
		AccessToken:  r.AccessToken,
		RefreshToken: r.RefreshToken,
		PlayerID:     r.PlayerID,
		ExpiresAt:    r.ExpiresAt,
	}
}

// Signup registers a new player. The server sends a verification
// email and returns 202; call Verify with the code from the email and
// the password before the player can log in.
func (a *AuthService) Signup(ctx context.Context, email, password string) error {
	return a.transport.Call(ctx, &Request{
		OperationID: "authSignup",
		Method:      http.MethodPost,
		Path:        "/v1/auth/signup",
		APIKey:      a.apiKey,
		Body:        signupRequest{Email: email, Password: password},
	}, nil)
}

// Verify completes email verification with the code mailed to the player.
//
// With no session on the client it finishes a Signup: the server creates the
// player, and password becomes its password, whatever Signup sent.
//
// With a session it puts the email on the signed-in player (after LinkEmail
// or a profile email change) and sends the session token. A player that has
// a password must pass its current password; a player with no password gets
// this one. To create a separate player while signed in, clear the session
// first.
//
// A signed-in player that signs in with Steam or a custom token and has no
// password must prove that identity again: pass WithSteamTicket or
// WithCustomToken (400 when absent, 403 when it is for a different player).
//
// A wrong password gets the same 400 as a wrong code and spends an attempt.
//
// When no player account has the address, the server makes one and links the
// player to it. When a player account has it already, the player gets no
// link: an invite from the studio links it. When that player account is
// banned in the tenant, Verify fails with 403 and changes nothing.
func (a *AuthService) Verify(ctx context.Context, email, code, password string, opts ...VerifyOption) (*VerifyResult, error) {
	var res VerifyResult
	body := verifyRequest{Email: email, Code: code, Password: password}
	for _, opt := range opts {
		opt(&body)
	}
	req := &Request{
		OperationID: "authVerify",
		Method:      http.MethodPost,
		Path:        "/v1/auth/verify",
		APIKey:      a.apiKey,
		Body:        body,
	}
	var err error
	if a.c != nil && a.c.Session() != nil {
		err = a.c.callProtected(ctx, req, &res)
	} else {
		err = a.transport.Call(ctx, req, &res)
	}
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Refresh exchanges a refresh token for a new session. The previous
// refresh token is revoked server-side.
func (a *AuthService) Refresh(ctx context.Context, refreshToken string) (*Session, error) {
	var resp sessionResponse
	err := a.transport.Call(ctx, &Request{
		OperationID: "authRefresh",
		Method:      http.MethodPost,
		Path:        "/v1/auth/refresh",
		APIKey:      a.apiKey,
		Body:        refreshRequest{RefreshToken: refreshToken},
	}, &resp)
	if err != nil {
		return nil, err
	}
	return resp.toSession(), nil
}

// Logout ends the session of the given refresh token. When the token is the
// client's own, Logout also clears the local session. Send the newest refresh
// token only: the server treats a token that a refresh already replaced as
// stolen and ends every session of the player in the game, this client's too.
func (a *AuthService) Logout(ctx context.Context, refreshToken string) error {
	err := a.transport.Call(ctx, &Request{
		OperationID: "authLogout",
		Method:      http.MethodPost,
		Path:        "/v1/auth/logout",
		APIKey:      a.apiKey,
		Body:        refreshRequest{RefreshToken: refreshToken},
	}, nil)
	if err != nil {
		return err
	}
	// Logging out another device's token must not disturb the current player.
	// When the revoked token is the installed session, clear it and notify the
	// persistence callback so no revoked credential survives a restart.
	if a.c != nil {
		current := a.c.Session()
		if current != nil && current.RefreshToken == refreshToken {
			a.c.SetSession(nil)
		}
	}
	return nil
}

// ResendVerification sends a fresh verification code for an email signup or
// linked email identity.
func (a *AuthService) ResendVerification(ctx context.Context, email string) error {
	return a.transport.Call(ctx, &Request{
		OperationID: "resendVerification",
		Method:      http.MethodPost,
		Path:        "/v1/auth/verify/resend",
		APIKey:      a.apiKey,
		Body: struct {
			Email string `json:"email"`
		}{Email: email},
	}, nil)
}

// RequestPasswordReset emails a reset code. The answer does not show whether
// the address exists. A player with no password gets a code only when an
// invite made it, so the reset gives that player its first password. A player
// that signs in with Steam or a custom token gets no code.
func (a *AuthService) RequestPasswordReset(ctx context.Context, email string) error {
	return a.transport.Call(ctx, &Request{
		OperationID: "requestPasswordReset",
		Method:      http.MethodPost,
		Path:        "/v1/auth/password-reset",
		APIKey:      a.apiKey,
		Body: struct {
			Email string `json:"email"`
		}{Email: email},
	}, nil)
}

// ConfirmPasswordReset uses the reset code to set a new password, and the
// server ends every session of the player. A reset works only for a verified
// email; a person whose signup is not verified yet signs up again.
func (a *AuthService) ConfirmPasswordReset(ctx context.Context, email, code, newPassword string) error {
	return a.transport.Call(ctx, &Request{
		OperationID: "confirmPasswordReset",
		Method:      http.MethodPost,
		Path:        "/v1/auth/password-reset/confirm",
		APIKey:      a.apiKey,
		Body: resetPasswordConfirmRequest{
			Email: email, Code: code, NewPassword: newPassword,
		},
	}, nil)
}

// LinkEmail upgrades the current player to email/password sign-in without
// changing its player ID or data. Finish with Verify, the code and this
// password. The server answers 409 for a player that already has an email, a
// password or a linked account.
func (a *AuthService) LinkEmail(ctx context.Context, email, password string) error {
	return a.c.callProtected(ctx, &Request{
		OperationID: "linkEmail",
		Method:      http.MethodPost,
		Path:        "/v1/auth/link",
		Body:        linkEmailRequest{Email: email, Password: password},
	}, nil)
}

// LinkSteam attaches a verified Steam session-ticket identity to the current
// player without changing its player ID or data. A player that has a
// password must pass it as password (400 when empty, 403 when wrong); pass ""
// for a player with no password. The server answers 409 for a player that
// has an email or a linked account and no password.
func (a *AuthService) LinkSteam(ctx context.Context, ticket, password string) error {
	return a.c.callProtected(ctx, &Request{
		OperationID: "linkSteam",
		Method:      http.MethodPost,
		Path:        "/v1/auth/link/steam",
		Body:        linkSteamRequest{Ticket: ticket, Password: password},
	}, nil)
}

// ChangePassword changes the current player's password. The server then ends
// every session of the player, this one too, so ChangePassword clears the
// local session. Sign in again with the new password.
func (a *AuthService) ChangePassword(ctx context.Context, currentPassword, newPassword string) error {
	err := a.c.callProtected(ctx, &Request{
		OperationID: "changePassword",
		Method:      http.MethodPost,
		Path:        "/v1/auth/password",
		Body: changePasswordRequest{
			CurrentPassword: currentPassword, NewPassword: newPassword,
		},
	}, nil)
	if err != nil {
		return err
	}
	a.c.SetSession(nil)
	return nil
}

// Disable deactivates the current player and clears the local session after
// the server revokes it. Password may be empty for anonymous players. A
// project admin can re-enable the player with all data intact; permanent
// deletion is requested with RequestDelete.
func (a *AuthService) Disable(ctx context.Context, password string) error {
	err := a.c.callProtected(ctx, &Request{
		OperationID: "disablePlayer",
		Method:      http.MethodPost,
		Path:        "/v1/auth/disable",
		Body:        passwordRequest{Password: password},
	}, nil)
	if err != nil {
		return err
	}
	a.c.SetSession(nil)
	return nil
}

// PendingDelete describes a scheduled deletion returned by RequestDelete.
// The player's data in this project is purged permanently once the server's
// grace period passes.
type PendingDelete struct {
	DeleteRequestedAt time.Time `json:"delete_requested_at"`
	ScheduledPurgeAt  time.Time `json:"scheduled_purge_at"`
}

// RequestDelete schedules permanent deletion of the current player's data in
// this project and clears the local session after the server revokes it. Data
// in other projects and the player account are untouched. Password may be
// empty for anonymous players. Players with credentials can call CancelDelete
// until the purge runs; anonymous players cancel through a linked account or
// the project's support.
func (a *AuthService) RequestDelete(ctx context.Context, password string) (*PendingDelete, error) {
	var res PendingDelete
	err := a.c.callProtected(ctx, &Request{
		OperationID: "requestPlayerDelete",
		Method:      http.MethodPost,
		Path:        "/v1/auth/delete",
		Body:        passwordRequest{Password: password},
	}, &res)
	if err != nil {
		return nil, err
	}
	a.c.SetSession(nil)
	return &res, nil
}

// CancelDelete clears a pending deletion and re-enables sign-in. It takes
// credentials rather than a session because RequestDelete revoked every
// session. The server answers 404 for an unknown email, a wrong password and
// no pending deletion alike, so a failure reveals nothing about the account.
// When the game's team requested the deletion, the error matches
// ErrDeleteRequestedByTeam: only the team can cancel it.
func (a *AuthService) CancelDelete(ctx context.Context, email, password string) error {
	return a.transport.Call(ctx, &Request{
		OperationID: "authDeleteCancel",
		Method:      http.MethodPost,
		Path:        "/v1/auth/delete/cancel",
		APIKey:      a.apiKey,
		Body:        deleteCancelRequest{Email: email, Password: password},
	}, nil)
}

// EmailPasswordAuth authenticates via POST /v1/auth/login.
type EmailPasswordAuth struct {
	transport Transport
	apiKey    string
	email     string
	password  string
}

// NewEmailPasswordAuth builds an Authenticator that exchanges
// (email, password) for a session via POST /v1/auth/login.
func NewEmailPasswordAuth(t Transport, apiKey, email, password string) *EmailPasswordAuth {
	return &EmailPasswordAuth{transport: t, apiKey: apiKey, email: email, password: password}
}

// Authenticate implements Authenticator.
func (a *EmailPasswordAuth) Authenticate(ctx context.Context) (*Session, error) {
	var resp sessionResponse
	err := a.transport.Call(ctx, &Request{
		OperationID: "authLogin",
		Method:      http.MethodPost,
		Path:        "/v1/auth/login",
		APIKey:      a.apiKey,
		Body:        loginRequest{Email: a.email, Password: a.password},
	}, &resp)
	if err != nil {
		return nil, err
	}
	return resp.toSession(), nil
}

// CustomTokenAuth authenticates via POST /v1/auth/custom-token. The
// supplied token is an HS256-signed JWT minted by the tenant carrying
// an external_id claim; ggscale verifies it and issues its own session.
type CustomTokenAuth struct {
	transport Transport
	apiKey    string
	token     string
}

// NewCustomTokenAuth builds an Authenticator that exchanges a tenant-
// signed JWT for a ggscale session.
func NewCustomTokenAuth(t Transport, apiKey, signedToken string) *CustomTokenAuth {
	return &CustomTokenAuth{transport: t, apiKey: apiKey, token: signedToken}
}

// Authenticate implements Authenticator.
func (a *CustomTokenAuth) Authenticate(ctx context.Context) (*Session, error) {
	var resp sessionResponse
	err := a.transport.Call(ctx, &Request{
		OperationID: "authCustomToken",
		Method:      http.MethodPost,
		Path:        "/v1/auth/custom-token",
		APIKey:      a.apiKey,
		Body:        customTokenRequest{Token: a.token},
	}, &resp)
	if err != nil {
		return nil, err
	}
	return resp.toSession(), nil
}

// SteamAuth authenticates with a Steamworks session ticket.
type SteamAuth struct {
	transport Transport
	apiKey    string
	ticket    string
}

// NewSteamAuth builds an authenticator for a Steamworks session ticket.
func NewSteamAuth(t Transport, apiKey, ticket string) *SteamAuth {
	return &SteamAuth{transport: t, apiKey: apiKey, ticket: ticket}
}

// Authenticate exchanges the Steamworks ticket for a ggscale player session.
func (a *SteamAuth) Authenticate(ctx context.Context) (*Session, error) {
	var resp sessionResponse
	err := a.transport.Call(ctx, &Request{
		OperationID: "authSteam",
		Method:      http.MethodPost,
		Path:        "/v1/auth/steam",
		APIKey:      a.apiKey,
		Body:        steamAuthRequest{Ticket: a.ticket},
	}, &resp)
	if err != nil {
		return nil, err
	}
	return resp.toSession(), nil
}

// OfflineAuth returns a synthetic local session and never calls the
// API. Intended for LAN parties and self-hosted installs without a
// central directory. The PlayerID is a per-process random int64;
// persistence is out of scope.
type OfflineAuth struct {
	session *Session
}

// NewOfflineAuth builds an Authenticator that issues a synthetic
// session derived from crypto/rand. The session has an empty refresh
// token (OfflineAuth never refreshes) and an effectively-infinite
// expiry.
func NewOfflineAuth() *OfflineAuth {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand.Read on a healthy OS does not fail; if it
		// does, there's nothing useful to do here.
		panic("ggscale: crypto/rand failed: " + err.Error())
	}
	// Mask the sign bit so PlayerID is always positive.
	id := int64(binary.BigEndian.Uint64(b[:]) & 0x7fffffffffffffff)

	var tokBytes [16]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		panic("ggscale: crypto/rand failed: " + err.Error())
	}
	return &OfflineAuth{
		session: &Session{
			AccessToken: "offline-" + hex.EncodeToString(tokBytes[:]),
			PlayerID:    id,
			ExpiresAt:   time.Now().Add(100 * 365 * 24 * time.Hour),
		},
	}
}

// Authenticate implements Authenticator. Returns the session generated
// at construction; repeated calls return the same identity.
func (a *OfflineAuth) Authenticate(_ context.Context) (*Session, error) {
	return a.session, nil
}

// Compile-time interface checks.
var (
	_ Authenticator = (*EmailPasswordAuth)(nil)
	_ Authenticator = (*CustomTokenAuth)(nil)
	_ Authenticator = (*SteamAuth)(nil)
	_ Authenticator = (*OfflineAuth)(nil)
	_ Authenticator = (*AnonymousAuth)(nil)
)
