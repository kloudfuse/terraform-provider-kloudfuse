package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// Users, reached at /rbac/users. UMS has no endpoint to create a user:
// users come into existence when they first sign in (SSO or Grafana login).
// User emails are normalized to lowercase by UMS.

const usersPath = "/rbac/users"

// User is a Kloudfuse user.
type User struct {
	Email          string `json:"email"`
	Name           string `json:"name"`
	Role           string `json:"role"`
	Login          string `json:"login"`
	AuthType       string `json:"auth_type"`
	LocalGrafanaID int64  `json:"local_grafana_id"`
}

// UserUpdate changes a user's name and/or role; empty fields are left alone.
type UserUpdate struct {
	Name string `json:"name,omitempty"`
	Role string `json:"role,omitempty"`
}

func userPath(email string) string { return usersPath + "/" + url.PathEscape(email) }

// GetUser returns the user, or an APIError with IsNotFound if they haven't
// signed in yet (or were deleted).
func (c *Client) GetUser(ctx context.Context, email string) (*User, error) {
	var u User
	if err := c.Get(ctx, userPath(email), nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// ListUsers lists the users in the organization.
func (c *Client) ListUsers(ctx context.Context) ([]User, error) {
	var out struct {
		Users []User `json:"users"`
	}
	if err := c.Get(ctx, usersPath, nil, &out); err != nil {
		return nil, err
	}
	return out.Users, nil
}

// UserGone reports whether the user doesn't exist. UMS answers
// GET /users/{email} with 404 for any lookup failure, Grafana being
// unreachable included (user_handler.go GetUser), so a 404 is confirmed
// against GET /users, which reports failures as 500.
func (c *Client) UserGone(ctx context.Context, email string) (bool, error) {
	_, err := c.GetUser(ctx, email)
	if err == nil {
		return false, nil
	}
	if !IsNotFound(err) {
		return false, err
	}
	users, lerr := c.ListUsers(ctx)
	if lerr != nil {
		return false, fmt.Errorf("user %q answered 404, and confirming that with the user list failed: %v", email, lerr)
	}
	for _, u := range users {
		if u.Email == email {
			return false, fmt.Errorf("user %q answered 404 but is in the user list; the server may be having trouble, try again", email)
		}
	}
	return true, nil
}

// UpdateUser changes an existing user. UMS answers 500 rather than 404 for
// an unknown user, so check GetUser first.
func (c *Client) UpdateUser(ctx context.Context, email string, u UserUpdate) error {
	return c.Put(ctx, userPath(email), u, nil)
}

// DeleteUser removes the user from the organization. The built-in admin
// can't be deleted (403). An SSO user comes back on their next sign-in.
// Sent once: UMS answers 500 for an unknown user, so a retry after a lost
// response would fail; callers re-check with GetUser instead.
func (c *Client) DeleteUser(ctx context.Context, email string) error {
	return c.DoOnce(ctx, http.MethodDelete, userPath(email), nil, nil, nil)
}
