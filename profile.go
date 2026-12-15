package ggscale

import (
	"context"
	"net/http"
	"time"
)

// ProfileService exposes the /v1/profile endpoints. Reach it via
// Client.Profile.
type ProfileService struct {
	c *Client
}

// Profile is the calling player's profile. EmailVerifiedAt is nil
// until the player confirms their email; the SDK distinguishes
// "unverified" from a zero time so callers can branch on a real
// nil check.
type Profile struct {
	ID              int64      `json:"id"`
	ProjectID       int64      `json:"project_id"`
	ExternalID      string     `json:"external_id"`
	Email           string     `json:"email,omitempty"`
	XUID            string     `json:"xuid,omitempty"`
	DisplayName     string     `json:"display_name,omitempty"`
	FriendCode      string     `json:"friend_code,omitempty"`
	EmailVerifiedAt *time.Time `json:"email_verified_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// ProfilePatch is the body of a PATCH /v1/profile call. Fields are
// pointers so the SDK can distinguish "leave alone" from "set to
// empty"; the server rejects empty patches with 400.
type ProfilePatch struct {
	Email       *string `json:"email,omitempty"`
	XUID        *string `json:"xuid,omitempty"`
	DisplayName *string `json:"display_name,omitempty"`
}

// Get returns the calling end-user's profile.
func (p *ProfileService) Get(ctx context.Context) (*Profile, error) {
	var prof Profile
	err := p.c.callProtected(ctx, &Request{
		OperationID: "getProfile",
		Method:      http.MethodGet,
		Path:        "/v1/profile",
	}, &prof)
	if err != nil {
		return nil, err
	}
	return &prof, nil
}

// Update applies a patch to the profile. Setting Email mails a
// verification code to the new address; the profile keeps the old email
// until Auth.Verify succeeds with that code and the player's current
// password. The server answers 409 for a player that has no password.
// This method returns nil on success.
func (p *ProfileService) Update(ctx context.Context, patch ProfilePatch) error {
	return p.c.callProtected(ctx, &Request{
		OperationID: "patchProfile",
		Method:      http.MethodPatch,
		Path:        "/v1/profile",
		Body:        patch,
	}, nil)
}

// RegenerateFriendCode invalidates the previous friend code and returns a new
// one for the current player.
func (p *ProfileService) RegenerateFriendCode(ctx context.Context) (string, error) {
	var result struct {
		FriendCode string `json:"friend_code"`
	}
	err := p.c.callProtected(ctx, &Request{
		OperationID: "regenerateFriendCode",
		Method:      http.MethodPost,
		Path:        "/v1/profile/friend-code",
	}, &result)
	if err != nil {
		return "", err
	}
	return result.FriendCode, nil
}
