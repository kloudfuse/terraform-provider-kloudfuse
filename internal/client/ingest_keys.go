package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
)

// Ingest keys are config-mgmt-service's auth key labels: a display name and
// labels stamped onto every data point ingested with one of the key's
// tokens. A token's secret is chosen by the client, sent once (the server
// keeps only its SHA-256) and never returned.

// IngestKeySourceYAML is the source of a read-only key mounted from the
// operator's ConfigMap; its id starts with IngestKeyYAMLIDPrefix.
const (
	IngestKeySourceYAML   = "yaml"
	IngestKeyYAMLIDPrefix = "yaml:"
)

// IngestKey is an AuthKeyLabel.
type IngestKey struct {
	ID          string           `json:"id"`
	DisplayName string           `json:"displayName"`
	Labels      []IngestKeyLabel `json:"labels"`
	Enabled     bool             `json:"enabled"`
	Source      string           `json:"source"`
	ShadowsYaml bool             `json:"shadowsYaml"`
	Tokens      []IngestKeyToken `json:"tokens"`
	// OAuthClients is nil when the install predates them.
	OAuthClients []IngestKeyOAuthClient `json:"oauthClients"`
}

// IngestKeyOAuthClient is an AuthKeyOAuthClient: data sent with the client's
// OAuth token gets the key's labels.
type IngestKeyOAuthClient struct {
	ID       string `json:"id,omitempty"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"clientId"`
}

// IngestKeyLabel is an AuthKeyLabelEntry.
type IngestKeyLabel struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// IngestKeyToken is an AuthKeyToken (never its secret).
type IngestKeyToken struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	ExpiresAt *string `json:"expiresAt"`
}

// CreateIngestKeyInput is CreateAuthKeyLabelInput. It has a token, OAuth
// clients or both; the omitted fields keep it valid on an install without them.
type CreateIngestKeyInput struct {
	DisplayName string           `json:"displayName"`
	TokenName   string           `json:"tokenName,omitempty"`
	Token       string           `json:"token,omitempty"`
	ExpiresAt   *string          `json:"expiresAt,omitempty"`
	Labels      []IngestKeyLabel `json:"labels"`

	OAuthClients []IngestKeyOAuthClient `json:"oauthClients,omitempty"`
}

// UpdateIngestKeyInput is UpdateAuthKeyLabelInput: every field is required
// (labels are replaced whole).
type UpdateIngestKeyInput struct {
	DisplayName string           `json:"displayName"`
	Labels      []IngestKeyLabel `json:"labels"`
	Enabled     bool             `json:"enabled"`
}

const ingestKeyFields = `id displayName labels { name value } enabled source shadowsYaml tokens { id name expiresAt }`

// GenerateIngestKeyToken returns a fresh token secret from the server's
// generator (generateAuthKeyToken: "kf_" and 64 hex digits). It stores
// nothing. A server without the generator gets one made the same way here.
func (c *Client) GenerateIngestKeyToken(ctx context.Context) (string, error) {
	var tok string
	err := c.ConfigGraphQL(ctx, `query { generateAuthKeyToken }`, nil, "generateAuthKeyToken", &tok)
	var gqlErr *ConfigGraphQLError
	if errors.As(err, &gqlErr) && strings.Contains(gqlErr.Message, "generateAuthKeyToken") {
		return localIngestKeyToken()
	}
	if err != nil {
		return "", err
	}
	if tok == "" {
		return localIngestKeyToken()
	}
	return tok, nil
}

// localIngestKeyToken is generateAuthKeyToken's format: "kf_" and 32
// random bytes in hex.
func localIngestKeyToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "kf_" + hex.EncodeToString(b), nil
}

// GetIngestKey returns the key with its OAuth clients, or nil if there is none
// with that id.
func (c *Client) GetIngestKey(ctx context.Context, id string) (*IngestKey, error) {
	get := func(fields string) (*IngestKey, error) {
		var k *IngestKey
		err := c.ConfigGraphQL(ctx, `query($id: ID!) { getAuthKeyLabel(id: $id) { `+fields+` } }`,
			map[string]any{"id": id}, "getAuthKeyLabel", &k)
		return k, err
	}
	k, err := get(ingestKeyFields + ` oauthClients { id issuer clientId }`)
	var gqlErr *ConfigGraphQLError
	if errors.As(err, &gqlErr) && strings.Contains(gqlErr.Message, "Cannot query field") && strings.Contains(gqlErr.Message, "oauthClients") {
		return get(ingestKeyFields) // an install without OAuth clients
	}
	return k, err
}

// ListYAMLIngestKeyNames returns the display names of the yaml-mounted keys.
func (c *Client) ListYAMLIngestKeyNames(ctx context.Context) ([]string, error) {
	var resp struct {
		Items []struct {
			DisplayName string `json:"displayName"`
		} `json:"items"`
	}
	err := c.ConfigGraphQL(ctx, `query { listAuthKeyLabels(limit: 1000, source: "yaml") { items { displayName } } }`,
		nil, "listAuthKeyLabels", &resp)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(resp.Items))
	for _, it := range resp.Items {
		names = append(names, it.DisplayName)
	}
	return names, nil
}

// CreateIngestKey creates a key with its initial token, OAuth clients or both.
func (c *Client) CreateIngestKey(ctx context.Context, in CreateIngestKeyInput) (*IngestKey, error) {
	if in.Labels == nil {
		in.Labels = []IngestKeyLabel{}
	}
	var k *IngestKey
	err := c.ConfigGraphQL(ctx, `mutation($input: CreateAuthKeyLabelInput!) { createAuthKeyLabel(input: $input) { `+ingestKeyFields+` } }`,
		map[string]any{"input": in}, "createAuthKeyLabel", &k)
	if err == nil && k == nil {
		err = errors.New("createAuthKeyLabel returned no key")
	}
	return k, err
}

// UpdateIngestKey replaces the key's display name, labels and enabled flag.
// It returns nil if there is no key with that id.
func (c *Client) UpdateIngestKey(ctx context.Context, id string, in UpdateIngestKeyInput) (*IngestKey, error) {
	if in.Labels == nil {
		in.Labels = []IngestKeyLabel{}
	}
	var k *IngestKey
	err := c.ConfigGraphQL(ctx, `mutation($id: ID!, $input: UpdateAuthKeyLabelInput!) { updateAuthKeyLabel(id: $id, input: $input) { `+ingestKeyFields+` } }`,
		map[string]any{"id": id, "input": in}, "updateAuthKeyLabel", &k)
	return k, err
}

// DeleteIngestKey deletes the key and all its tokens. A missing key isn't an
// error.
func (c *Client) DeleteIngestKey(ctx context.Context, id string) error {
	return c.ConfigGraphQL(ctx, `mutation($id: ID!) { deleteAuthKeyLabel(id: $id) }`,
		map[string]any{"id": id}, "deleteAuthKeyLabel", nil)
}

// AddIngestKeyToken adds a token to the key (addAuthKeyToken). The secret is
// chosen by the caller and never returned; the result carries the new
// token's id.
func (c *Client) AddIngestKeyToken(ctx context.Context, keyID, name, secret string, expiresAt *string) (*IngestKeyToken, error) {
	in := map[string]any{"name": name, "token": secret}
	if expiresAt != nil {
		in["expiresAt"] = *expiresAt
	}
	var t *IngestKeyToken
	err := c.ConfigGraphQL(ctx, `mutation($authKeyId: ID!, $input: AddAuthKeyTokenInput!) { addAuthKeyToken(authKeyId: $authKeyId, input: $input) { id name expiresAt } }`,
		map[string]any{"authKeyId": keyID, "input": in}, "addAuthKeyToken", &t)
	if err == nil && (t == nil || t.ID == "") {
		err = errors.New("addAuthKeyToken returned no token")
	}
	return t, err
}

// DeleteIngestKeyToken deletes one of the key's tokens (deleteAuthKeyToken).
// A token that's already gone isn't an error.
func (c *Client) DeleteIngestKeyToken(ctx context.Context, keyID, tokenID string) error {
	return c.ConfigGraphQL(ctx, `mutation($authKeyId: ID!, $tokenId: ID!) { deleteAuthKeyToken(authKeyId: $authKeyId, tokenId: $tokenId) }`,
		map[string]any{"authKeyId": keyID, "tokenId": tokenID}, "deleteAuthKeyToken", nil)
}

// AddIngestKeyOAuthClient adds an OAuth client to the key
// (addAuthKeyOAuthClient). One that is on any key is refused.
func (c *Client) AddIngestKeyOAuthClient(ctx context.Context, keyID string, o IngestKeyOAuthClient) error {
	return c.ConfigGraphQL(ctx, `mutation($authKeyId: ID!, $input: AuthKeyOAuthClientInput!) { addAuthKeyOAuthClient(authKeyId: $authKeyId, input: $input) { id } }`,
		map[string]any{"authKeyId": keyID, "input": map[string]any{"issuer": o.Issuer, "clientId": o.ClientID}}, "addAuthKeyOAuthClient", nil)
}

// DeleteIngestKeyOAuthClient removes one of the key's OAuth clients, by its id
// (not its client ID). One that's already gone isn't an error.
func (c *Client) DeleteIngestKeyOAuthClient(ctx context.Context, keyID, id string) error {
	return c.ConfigGraphQL(ctx, `mutation($authKeyId: ID!, $id: ID!) { deleteAuthKeyOAuthClient(authKeyId: $authKeyId, id: $id) }`,
		map[string]any{"authKeyId": keyID, "id": id}, "deleteAuthKeyOAuthClient", nil)
}
