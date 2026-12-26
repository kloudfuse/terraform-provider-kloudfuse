package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's ingest keys: config-mgmt-service's auth key labels and their
// tokens (create/update/deleteAuthKeyLabel, add/deleteAuthKeyToken,
// getAuthKeyLabel, listAuthKeyLabels, generateAuthKeyToken), with its
// validation, its lock (ingest_key markers, which cover the key's tokens)
// and read-only yaml keys.

type fakeIngestKeys struct {
	keys map[string]*fakeIngestKey
	// yaml are the keys mounted from the operator's ConfigMap, by id.
	yaml   map[string]*client.IngestKey
	nextID int
	// generated are the secrets generateAuthKeyToken returned.
	generated []string
	// lastCreate and lastUpdate are the input variables of the last
	// createAuthKeyLabel and updateAuthKeyLabel.
	lastCreate, lastUpdate map[string]any
	creates, updates       int
	tokenWrites            int
	// clientAdds are the client ids addAuthKeyOAuthClient added, in order.
	clientAdds []string
	// noOAuthClients answers as a release without OAuth clients.
	noOAuthClients bool
	failClientDel  bool
}

type fakeIngestKey struct {
	key    client.IngestKey
	tokens []fakeIngestToken
}

type fakeIngestToken struct {
	client.IngestKeyToken
	// hash is the hex SHA-256 of the secret, all the server keeps.
	hash string
}

func (f *fakeUMS) ingestKeys() *fakeIngestKeys {
	return configState(f, "ingest_key", func() *fakeIngestKeys {
		return &fakeIngestKeys{keys: map[string]*fakeIngestKey{}, yaml: map[string]*client.IngestKey{}}
	})
}

func (f *fakeUMS) withIngestKeys(fn func(s *fakeIngestKeys)) {
	f.withConfig(func() { fn(f.ingestKeys()) })
}

func (s *fakeIngestKeys) newID() string {
	s.nextID++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", s.nextID)
}

// view is the key as the API returns it, with its tokens (never a hash).
func (k *fakeIngestKey) view() *client.IngestKey {
	v := k.key
	v.Labels = append([]client.IngestKeyLabel{}, k.key.Labels...)
	v.Tokens = []client.IngestKeyToken{}
	for _, t := range k.tokens {
		v.Tokens = append(v.Tokens, t.IngestKeyToken)
	}
	v.OAuthClients = append([]client.IngestKeyOAuthClient{}, k.key.OAuthClients...)
	return &v
}

func ingestHash(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

var errYAMLKey = &configErr{msg: "auth key is managed via YAML and is read-only"}

func fakeIngestValidateLabels(labels []client.IngestKeyLabel) *configErr {
	if len(labels) > ingestKeyLabelsMax {
		return &configErr{msg: "labels must have at most 64 entries"}
	}
	seen := map[string]bool{}
	for i, l := range labels {
		if !ingestKeyLabelNameRE.MatchString(l.Name) || strings.HasPrefix(l.Name, "__") || seen[l.Name] {
			return &configErr{msg: fmt.Sprintf("labels[%d].name is invalid", i)}
		}
		seen[l.Name] = true
		if len(l.Value) > ingestKeyLabelValueMax {
			return &configErr{msg: fmt.Sprintf("labels[%d].value must be at most 1024 characters", i)}
		}
	}
	return nil
}

func fakeIngestValidateToken(name, secret string, expiresAt *string) *configErr {
	if strings.TrimSpace(name) == "" || len(name) > ingestKeyTokenNameMax {
		return &configErr{msg: "tokenName is invalid"}
	}
	if len(secret) < 16 || len(secret) > 512 {
		return &configErr{msg: "token must be at least 16 characters"}
	}
	if expiresAt != nil {
		t, err := time.Parse(time.RFC3339, *expiresAt)
		if err != nil {
			return &configErr{msg: "Time: " + err.Error()}
		}
		if !t.After(time.Now()) {
			return &configErr{msg: "expiresAt must be in the future"}
		}
	}
	return nil
}

// addClient puts an OAuth client on k; one on any key is refused.
func (s *fakeIngestKeys) addClient(k *fakeIngestKey, o client.IngestKeyOAuthClient) *configErr {
	for _, other := range s.keys {
		for _, have := range other.key.OAuthClients {
			if have.Issuer == o.Issuer && have.ClientID == o.ClientID {
				return &configErr{msg: "OAuth client is already on an auth key"}
			}
		}
	}
	o.ID = s.newID()
	k.key.OAuthClients = append(k.key.OAuthClients, o)
	return nil
}

func (s *fakeIngestKeys) nameTaken(name, except string) bool {
	for id, k := range s.keys {
		if id != except && strings.EqualFold(k.key.DisplayName, name) {
			return true
		}
	}
	return false
}

func init() {
	registerConfigOp("generateAuthKeyToken", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		s := f.ingestKeys()
		tok := fmt.Sprintf("kf_%064x", len(s.generated)+1)
		s.generated = append(s.generated, tok)
		return tok, nil
	})
	registerConfigOp("getAuthKeyLabel", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := f.ingestKeys()
		id, _ := vars["id"].(string)
		if y, ok := s.yaml[id]; ok {
			return y, nil
		}
		if k, ok := s.keys[id]; ok {
			return k.view(), nil
		}
		return nil, nil
	})
	registerConfigOp("listAuthKeyLabels", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := f.ingestKeys()
		source, _ := vars["source"].(string)
		items := []*client.IngestKey{}
		if source != "user" {
			for _, y := range s.yaml {
				items = append(items, y)
			}
		}
		if source != client.IngestKeySourceYAML {
			for _, k := range s.keys {
				items = append(items, k.view())
			}
		}
		sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
		return map[string]any{"items": items, "total": len(items)}, nil
	})
	registerConfigOp("createAuthKeyLabel", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := f.ingestKeys()
		var in client.CreateIngestKeyInput
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		s.lastCreate, _ = vars["input"].(map[string]any)
		in.DisplayName = strings.ToLower(strings.TrimSpace(in.DisplayName))
		in.TokenName = strings.TrimSpace(in.TokenName)
		if in.DisplayName == "" || len(in.DisplayName) > ingestKeyDisplayNameMax {
			return nil, &configErr{msg: "displayName is required"}
		}
		if in.Token != "" || in.TokenName != "" || len(in.OAuthClients) == 0 {
			if e := fakeIngestValidateToken(in.TokenName, in.Token, in.ExpiresAt); e != nil {
				return nil, e
			}
		}
		if e := fakeIngestValidateLabels(in.Labels); e != nil {
			return nil, e
		}
		if s.nameTaken(in.DisplayName, "") {
			return nil, &configErr{msg: "display name already exists"}
		}
		s.creates++
		id := s.newID()
		k := &fakeIngestKey{
			key: client.IngestKey{ID: id, DisplayName: in.DisplayName, Labels: in.Labels, Enabled: true, Source: "user"},
		}
		if in.Token != "" {
			k.tokens = []fakeIngestToken{{
				IngestKeyToken: client.IngestKeyToken{ID: s.newID(), Name: in.TokenName, ExpiresAt: in.ExpiresAt},
				hash:           ingestHash(in.Token),
			}}
		}
		for _, o := range in.OAuthClients {
			if e := s.addClient(k, o); e != nil {
				return nil, e
			}
		}
		if k.key.Labels == nil {
			k.key.Labels = []client.IngestKeyLabel{}
		}
		s.keys[id] = k
		return k.view(), nil
	})
	registerConfigOp("updateAuthKeyLabel", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.ingestKeys()
		id, _ := vars["id"].(string)
		if e := f.configLocked(client.ManagedTypeIngestKey, id, terraform); e != nil {
			return nil, e
		}
		if strings.HasPrefix(id, client.IngestKeyYAMLIDPrefix) {
			return nil, errYAMLKey
		}
		var in client.UpdateIngestKeyInput
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		s.lastUpdate, _ = vars["input"].(map[string]any)
		in.DisplayName = strings.ToLower(strings.TrimSpace(in.DisplayName))
		if in.DisplayName == "" {
			return nil, &configErr{msg: "displayName is required"}
		}
		if e := fakeIngestValidateLabels(in.Labels); e != nil {
			return nil, e
		}
		k, ok := s.keys[id]
		if !ok {
			return nil, nil
		}
		if s.nameTaken(in.DisplayName, id) {
			return nil, &configErr{msg: "display name already exists"}
		}
		s.updates++
		k.key.DisplayName, k.key.Labels, k.key.Enabled = in.DisplayName, in.Labels, in.Enabled
		if k.key.Labels == nil {
			k.key.Labels = []client.IngestKeyLabel{}
		}
		return k.view(), nil
	})
	registerConfigOp("deleteAuthKeyLabel", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.ingestKeys()
		id, _ := vars["id"].(string)
		if e := f.configLocked(client.ManagedTypeIngestKey, id, terraform); e != nil {
			return nil, e
		}
		if strings.HasPrefix(id, client.IngestKeyYAMLIDPrefix) {
			return nil, errYAMLKey
		}
		_, ok := s.keys[id]
		delete(s.keys, id)
		return ok, nil
	})
	registerConfigOp("addAuthKeyToken", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.ingestKeys()
		id, _ := vars["authKeyId"].(string)
		if e := f.configLocked(client.ManagedTypeIngestKey, id, terraform); e != nil {
			return nil, e
		}
		if strings.HasPrefix(id, client.IngestKeyYAMLIDPrefix) {
			return nil, errYAMLKey
		}
		var in struct {
			Name      string  `json:"name"`
			Token     string  `json:"token"`
			ExpiresAt *string `json:"expiresAt"`
		}
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		if e := fakeIngestValidateToken(in.Name, in.Token, in.ExpiresAt); e != nil {
			return nil, e
		}
		k, ok := s.keys[id]
		if !ok {
			return nil, &configErr{msg: "auth key not found"}
		}
		s.tokenWrites++
		t := fakeIngestToken{IngestKeyToken: client.IngestKeyToken{ID: s.newID(), Name: strings.TrimSpace(in.Name), ExpiresAt: in.ExpiresAt}, hash: ingestHash(in.Token)}
		k.tokens = append(k.tokens, t)
		return t.IngestKeyToken, nil
	})
	registerConfigOp("addAuthKeyOAuthClient", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.ingestKeys()
		id, _ := vars["authKeyId"].(string)
		if e := f.configLocked(client.ManagedTypeIngestKey, id, terraform); e != nil {
			return nil, e
		}
		var in client.IngestKeyOAuthClient
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		k, ok := s.keys[id]
		if !ok {
			return nil, &configErr{msg: "auth key not found"}
		}
		if e := s.addClient(k, in); e != nil {
			return nil, e
		}
		s.clientAdds = append(s.clientAdds, in.ClientID)
		return k.key.OAuthClients[len(k.key.OAuthClients)-1], nil
	})
	registerConfigOp("deleteAuthKeyOAuthClient", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.ingestKeys()
		id, _ := vars["authKeyId"].(string)
		clientID, _ := vars["id"].(string)
		if e := f.configLocked(client.ManagedTypeIngestKey, id, terraform); e != nil {
			return nil, e
		}
		if s.failClientDel {
			return nil, &configErr{msg: "internal error"}
		}
		if k, ok := s.keys[id]; ok {
			for i, o := range k.key.OAuthClients {
				if o.ID == clientID {
					k.key.OAuthClients = append(k.key.OAuthClients[:i:i], k.key.OAuthClients[i+1:]...)
					return true, nil
				}
			}
		}
		return false, nil
	})
	registerConfigOp("deleteAuthKeyToken", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.ingestKeys()
		id, _ := vars["authKeyId"].(string)
		tokenID, _ := vars["tokenId"].(string)
		if e := f.configLocked(client.ManagedTypeIngestKey, id, terraform); e != nil {
			return nil, e
		}
		if strings.HasPrefix(id, client.IngestKeyYAMLIDPrefix) {
			return nil, errYAMLKey
		}
		k, ok := s.keys[id]
		if !ok {
			return false, nil
		}
		for i, t := range k.tokens {
			if t.ID == tokenID {
				s.tokenWrites++
				k.tokens = append(k.tokens[:i], k.tokens[i+1:]...)
				return true, nil
			}
		}
		return false, nil
	})
}
