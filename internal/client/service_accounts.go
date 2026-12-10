package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Service accounts and their tokens, reached at /rbac/service-accounts.
// See user-mgmt-service api/service-accounts.yaml and
// pkg/handlers/service_account_handler.go.
//
// Writes through by-name endpoints are never retried automatically: if a
// DELETE of "ci" succeeds but its response is lost, a retry could resolve to
// another account. The remaining window between CheckResolves and a write
// can only be closed by UMS addressing accounts by id.
//
// UMS resolves every by-name endpoint (GET/PUT/DELETE /service-accounts/{name}
// and /tokens) through Grafana's substring search, taking the first hit
// without checking it's an exact match (kloudfuse/bugzilla#1831). A request
// for "ci" can therefore act on "aci" or "ci-deploy". Callers should look
// accounts up with FindServiceAccount (exact match over the list) and call
// CheckResolves before any by-name request.

const serviceAccountsPath = "/rbac/service-accounts"

// Service account roles.
const (
	RoleViewer = "Viewer"
	RoleEditor = "Editor"
	RoleAdmin  = "Admin"
)

// ServiceAccount is a service account.
type ServiceAccount struct {
	Name           string `json:"name"`
	Login          string `json:"login"`
	Role           string `json:"role"`
	IsDisabled     bool   `json:"isDisabled"`
	LocalGrafanaID int64  `json:"local_grafana_id"`
}

// ServiceAccountRequest creates or updates a service account. IsDisabled is
// always sent: UMS treats a missing value as false.
type ServiceAccountRequest struct {
	Name       string `json:"name"`
	Role       string `json:"role,omitempty"`
	IsDisabled bool   `json:"isDisabled"`
}

// ServiceAccountToken is a token as listed (the key is never returned again
// after creation).
type ServiceAccountToken struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Created    time.Time  `json:"created"`
	Expiration *time.Time `json:"expiration,omitempty"`
	HasExpired bool       `json:"hasExpired,omitempty"`
}

// CreatedServiceAccountToken is the response to creating a token; Key is the
// secret, returned only here.
type CreatedServiceAccountToken struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Key  string `json:"key"`
}

// ErrNameResolvesElsewhere means UMS would resolve a service-account name to
// a different account than the one with exactly that name.
var ErrNameResolvesElsewhere = errors.New("name resolves to a different service account")

func serviceAccountPath(name string) string {
	return serviceAccountsPath + "/" + url.PathEscape(name)
}

// ListServiceAccounts returns all service accounts.
func (c *Client) ListServiceAccounts(ctx context.Context) ([]ServiceAccount, error) {
	var out struct {
		ServiceAccounts []ServiceAccount `json:"service-accounts"`
	}
	if err := c.Get(ctx, serviceAccountsPath, nil, &out); err != nil {
		return nil, err
	}
	return out.ServiceAccounts, nil
}

// FindServiceAccountFold returns the account whose name matches name ignoring
// case (UMS rejects names case-insensitively), or nil.
func (c *Client) FindServiceAccountFold(ctx context.Context, name string) (*ServiceAccount, error) {
	all, err := c.ListServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if strings.EqualFold(all[i].Name, name) {
			return &all[i], nil
		}
	}
	return nil, nil
}

// FindServiceAccount returns the account named exactly name, or nil if there
// is none. It errors if several accounts share the name (possible through
// renames, see bugzilla#1831).
func (c *Client) FindServiceAccount(ctx context.Context, name string) (*ServiceAccount, error) {
	all, err := c.ListServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	var found *ServiceAccount
	for i := range all {
		if all[i].Name != name {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("more than one service account is named %q (ids %d and %d); rename or delete the extra one first",
				name, found.LocalGrafanaID, all[i].LocalGrafanaID)
		}
		found = &all[i]
	}
	return found, nil
}

// GetServiceAccountByName returns the account UMS's by-name endpoint resolves
// name to. UMS matches names loosely (bugzilla#1831), so compare the result's
// LocalGrafanaID with the account FindServiceAccount found.
func (c *Client) GetServiceAccountByName(ctx context.Context, name string) (*ServiceAccount, error) {
	var got ServiceAccount
	if err := c.Get(ctx, serviceAccountPath(name), nil, &got); err != nil {
		return nil, err
	}
	return &got, nil
}

// GetServiceAccountLogin returns the Grafana login of the account with
// Grafana id id, from Grafana's GET /api/serviceaccounts/{id} (proxied by UMS
// at /grafana/api/...). UMS's own list and create responses leave the login
// out, and its by-name GET may resolve to another account (bugzilla#1831),
// so this by-id lookup is the only exact source.
func (c *Client) GetServiceAccountLogin(ctx context.Context, id int64) (string, error) {
	var got struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := c.Get(ctx, fmt.Sprintf("/grafana/api/serviceaccounts/%d", id), nil, &got); err != nil {
		return "", err
	}
	if got.ID != id {
		return "", fmt.Errorf("grafana returned service account id %d for id %d", got.ID, id)
	}
	return got.Login, nil
}

// CheckResolves verifies that UMS's by-name endpoints resolve name to the
// account sa (found by FindServiceAccount). It returns an error wrapping
// ErrNameResolvesElsewhere when they wouldn't.
func (c *Client) CheckResolves(ctx context.Context, sa *ServiceAccount) error {
	got, err := c.GetServiceAccountByName(ctx, sa.Name)
	if err != nil {
		return err
	}
	if got.LocalGrafanaID != sa.LocalGrafanaID || got.Name != sa.Name {
		return fmt.Errorf("%w: user-mgmt-service resolves %q to the account %q (id %d) instead of id %d, "+
			"so changing it through the API could affect the wrong account (kloudfuse/bugzilla#1831). "+
			"Rename one of the accounts so neither name contains the other",
			ErrNameResolvesElsewhere, sa.Name, got.Name, got.LocalGrafanaID, sa.LocalGrafanaID)
	}
	return nil
}

// CreateServiceAccount creates a service account.
func (c *Client) CreateServiceAccount(ctx context.Context, req ServiceAccountRequest) (*ServiceAccount, error) {
	var out ServiceAccount
	if err := c.Post(ctx, serviceAccountsPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateServiceAccount updates the account currently named name. Call
// CheckResolves first.
func (c *Client) UpdateServiceAccount(ctx context.Context, name string, req ServiceAccountRequest) (*ServiceAccount, error) {
	var out ServiceAccount
	if err := c.DoOnce(ctx, http.MethodPut, serviceAccountPath(name), nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteServiceAccount deletes the named account. Call CheckResolves first.
func (c *Client) DeleteServiceAccount(ctx context.Context, name string) error {
	return c.DoOnce(ctx, http.MethodDelete, serviceAccountPath(name), nil, nil, nil)
}

// ListServiceAccountTokens lists the account's tokens. Call CheckResolves
// first.
func (c *Client) ListServiceAccountTokens(ctx context.Context, saName string) ([]ServiceAccountToken, error) {
	var out struct {
		Tokens []ServiceAccountToken `json:"tokens"`
	}
	if err := c.Get(ctx, serviceAccountPath(saName)+"/tokens", nil, &out); err != nil {
		return nil, err
	}
	return out.Tokens, nil
}

// CreateServiceAccountToken creates a token. secondsToLive 0 means no
// expiry. Call CheckResolves first.
func (c *Client) CreateServiceAccountToken(ctx context.Context, saName, tokenName string, secondsToLive int64) (*CreatedServiceAccountToken, error) {
	body := struct {
		Name          string `json:"name"`
		SecondsToLive int64  `json:"secondsToLive,omitempty"`
	}{tokenName, secondsToLive}
	var out CreatedServiceAccountToken
	if err := c.DoOnce(ctx, http.MethodPost, serviceAccountPath(saName)+"/tokens", nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteServiceAccountToken deletes a token. Call CheckResolves first.
func (c *Client) DeleteServiceAccountToken(ctx context.Context, saName, tokenName string) error {
	return c.DoOnce(ctx, http.MethodDelete, serviceAccountPath(saName)+"/tokens/"+url.PathEscape(tokenName), nil, nil, nil)
}
