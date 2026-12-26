package provider

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const ingestKeyAddr = "kloudfuse_ingest_key.test"

func ingestKeyConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_ingest_key" "test" {
` + body + `
}
`
}

func ingestKeyAttr(s *terraform.State, attr string) (string, error) {
	rs, ok := s.RootModule().Resources[ingestKeyAddr]
	if !ok {
		return "", fmt.Errorf("%s not in state", ingestKeyAddr)
	}
	return rs.Primary.Attributes[attr], nil
}

// checkIngestKey checks the stored key (and the fake's state).
func checkIngestKey(ums *fakeUMS, fn func(k *fakeIngestKey, s *fakeIngestKeys, st map[string]string) error) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[ingestKeyAddr]
		if !ok {
			return fmt.Errorf("%s not in state", ingestKeyAddr)
		}
		var err error
		ums.withIngestKeys(func(f *fakeIngestKeys) {
			k := f.keys[rs.Primary.ID]
			if k == nil {
				err = fmt.Errorf("ingest key %s not stored", rs.Primary.ID)
				return
			}
			err = fn(k, f, rs.Primary.Attributes)
		})
		return err
	}
}

const (
	rawUpdateIngestKey = `mutation($id: ID!, $input: UpdateAuthKeyLabelInput!) { updateAuthKeyLabel(id: $id, input: $input) { id } }`
	rawAddIngestToken  = `mutation($authKeyId: ID!, $input: AddAuthKeyTokenInput!) { addAuthKeyToken(authKeyId: $authKeyId, input: $input) { id } }`
	rawDelIngestToken  = `mutation($authKeyId: ID!, $tokenId: ID!) { deleteAuthKeyToken(authKeyId: $authKeyId, tokenId: $tokenId) }`
	rawDelIngestKey    = `mutation($id: ID!) { deleteAuthKeyLabel(id: $id) }`
)

func TestIngestKey_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	expires := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	var firstID, firstToken string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withIngestKeys(func(f *fakeIngestKeys) { n = len(f.keys) })
			if n != 0 {
				return fmt.Errorf("%d ingest keys left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeIngestKey+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: ingestKeyConfig(ums.URL(), `
  display_name     = "otel-collector"
  labels           = { team = "obs", env = "prod" }
  token_expires_at = "`+expires+`"
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "managed", "true"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "token_name", "terraform"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "token_expires_at", expires),
					resource.TestCheckResourceAttrSet(ingestKeyAddr, "token_id"),
					checkIngestKey(ums, func(k *fakeIngestKey, f *fakeIngestKeys, st map[string]string) error {
						firstID, firstToken = k.key.ID, st["token"]
						if len(f.generated) != 1 || firstToken != f.generated[0] {
							return fmt.Errorf("token in state isn't the generated one (generated %d)", len(f.generated))
						}
						if !regexp.MustCompile(`^kf_[0-9a-f]{64}$`).MatchString(firstToken) {
							return fmt.Errorf("token isn't in generateAuthKeyToken's format")
						}
						if len(k.tokens) != 1 || k.tokens[0].hash != ingestHash(firstToken) || k.tokens[0].Name != "terraform" ||
							k.tokens[0].ID != st["token_id"] || k.tokens[0].ExpiresAt == nil || *k.tokens[0].ExpiresAt != expires {
							return fmt.Errorf("stored token doesn't match state")
						}
						labels, _ := json.Marshal(f.lastCreate["labels"])
						if string(labels) != `[{"name":"env","value":"prod"},{"name":"team","value":"obs"}]` {
							return fmt.Errorf("create labels = %s", labels)
						}
						return nil
					}),
					func(*terraform.State) error {
						ums.mu.Lock()
						defer ums.mu.Unlock()
						if !ums.markers[client.ManagedTypeIngestKey+"/"+firstID] {
							return fmt.Errorf("ingest key %s not locked", firstID)
						}
						return nil
					},
				),
			},
			{Config: ingestKeyConfig(ums.URL(), `
  display_name     = "otel-collector"
  labels           = { team = "obs", env = "prod" }
  token_expires_at = "`+expires+`"
`), PlanOnly: true},
			{
				// In place: display name, labels, enabled. The token isn't sent.
				Config: ingestKeyConfig(ums.URL(), `
  display_name     = "otel-collector-prod"
  labels           = { env = "prod" }
  enabled          = false
  token_expires_at = "`+expires+`"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(ingestKeyAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "display_name", "otel-collector-prod"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "enabled", "false"),
					resource.TestCheckNoResourceAttr(ingestKeyAddr, "labels.team"),
					checkIngestKey(ums, func(k *fakeIngestKey, f *fakeIngestKeys, st map[string]string) error {
						if k.key.ID != firstID || st["token"] != firstToken || f.creates != 1 || f.tokenWrites != 0 || len(f.generated) != 1 {
							return fmt.Errorf("update changed the key or token (creates %d, token writes %d)", f.creates, f.tokenWrites)
						}
						if _, sent := f.lastUpdate["token"]; sent || len(f.lastUpdate) != 3 {
							return fmt.Errorf("update input = %v", f.lastUpdate)
						}
						if k.key.Enabled || k.key.DisplayName != "otel-collector-prod" || len(k.key.Labels) != 1 {
							return fmt.Errorf("stored key = %+v", k.key)
						}
						return nil
					}),
				),
			},
			{
				// A refresh leaves the token alone.
				RefreshState: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrWith(ingestKeyAddr, "token", func(v string) error {
						if v != firstToken {
							return fmt.Errorf("token changed on refresh")
						}
						return nil
					}),
					resource.TestCheckResourceAttr(ingestKeyAddr, "managed", "true"),
				),
			},
			{
				// Changed in the UI (after a detach): the plan shows it.
				PreConfig: func() {
					ums.withIngestKeys(func(f *fakeIngestKeys) { f.keys[firstID].key.Labels = nil })
				},
				Config: ingestKeyConfig(ums.URL(), `
  display_name     = "otel-collector-prod"
  labels           = { env = "prod" }
  enabled          = false
  token_expires_at = "`+expires+`"
`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// A new token name rotates the token in place: a new token is
				// added, then the old one deleted; the key stays.
				Config: ingestKeyConfig(ums.URL(), `
  display_name = "otel-collector-prod"
  labels       = { env = "prod" }
  token_name   = "otel-v2"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(ingestKeyAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectUnknownValue(ingestKeyAddr, tfjsonpath.New("token")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "token_name", "otel-v2"),
					resource.TestCheckNoResourceAttr(ingestKeyAddr, "token_expires_at"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "enabled", "true"),
					checkIngestKey(ums, func(k *fakeIngestKey, f *fakeIngestKeys, st map[string]string) error {
						if k.key.ID != firstID || st["token"] == firstToken || f.creates != 1 {
							return fmt.Errorf("not rotated in place (creates %d)", f.creates)
						}
						if len(k.tokens) != 1 || k.tokens[0].Name != "otel-v2" || k.tokens[0].ID != st["token_id"] ||
							k.tokens[0].hash != ingestHash(st["token"]) || k.tokens[0].ExpiresAt != nil {
							return fmt.Errorf("tokens = %+v, want only the new one, matching state", k.tokens)
						}
						return nil
					}),
					func(*terraform.State) error {
						if !ums.isMarked(client.ManagedTypeIngestKey, firstID) {
							return fmt.Errorf("ingest key %s not locked", firstID)
						}
						return nil
					},
				),
			},
			{Config: ingestKeyConfig(ums.URL(), `
  display_name = "otel-collector-prod"
  labels       = { env = "prod" }
  token_name   = "otel-v2"
`), PlanOnly: true},
		},
	})
}

// A rotation whose old token can't be deleted is an error; the new token is
// in state, and the next apply deletes the old one.
func TestIngestKey_RotationRetriesDelete(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(name string) string {
		return ingestKeyConfig(ums.URL(), "display_name = \"otel\"\n token_name = \""+name+"\"")
	}
	tokens := func(want ...string) resource.TestCheckFunc {
		return checkIngestKey(ums, func(k *fakeIngestKey, _ *fakeIngestKeys, st map[string]string) error {
			var got []string
			for _, t := range k.tokens {
				got = append(got, t.Name)
			}
			if !slices.Equal(got, want) {
				return fmt.Errorf("tokens = %v, want %v", got, want)
			}
			if last := k.tokens[len(k.tokens)-1]; last.ID != st["token_id"] || last.hash != ingestHash(st["token"]) {
				return fmt.Errorf("state's token isn't the newest")
			}
			return nil
		})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("v1"), Check: tokens("v1")},
			{
				PreConfig:   func() { ums.withConfig(func() { ums.failConfigOps = map[string]int{"deleteAuthKeyToken": 1} }) },
				Config:      cfg("v2"),
				ExpectError: regexp.MustCompile(`(?s)Failed to delete the ingest key's previous token.*next apply deletes it`),
			},
			{
				// The plan updates the key to delete the old token.
				Config: cfg("v2"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(ingestKeyAddr, plancheck.ResourceActionUpdate),
				}},
				Check: tokens("v2"),
			},
			{Config: cfg("v2"), PlanOnly: true},
			{
				// A failed add keeps the old token, and the next plan retries.
				PreConfig:   func() { ums.withConfig(func() { ums.failConfigOps = map[string]int{"addAuthKeyToken": 1} }) },
				Config:      cfg("v3"),
				ExpectError: regexp.MustCompile(`(?s)Failed to add the ingest key's new token.*keeps its current token`),
			},
			{Config: cfg("v3"), PlanOnly: true, ExpectNonEmptyPlan: true},
			{Config: cfg("v3"), Check: tokens("v3")},
		},
	})
}

func TestIngestKey_CreateDisabled(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := ingestKeyConfig(ums.URL(), `
  display_name = "staging"
  enabled      = false
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "managed", "true"),
					resource.TestCheckNoResourceAttr(ingestKeyAddr, "labels"),
					checkIngestKey(ums, func(k *fakeIngestKey, f *fakeIngestKeys, _ map[string]string) error {
						if k.key.Enabled || f.creates != 1 || f.updates != 1 {
							return fmt.Errorf("enabled %v, creates %d, updates %d", k.key.Enabled, f.creates, f.updates)
						}
						return nil
					}),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestIngestKey_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	var many []string
	for i := 0; i < 65; i++ {
		many = append(many, fmt.Sprintf("l%d = \"v\"", i))
	}
	for _, tc := range []struct{ body, want string }{
		{`display_name = "Otel"`, `display_name isn't lowercase`},
		{`display_name = " otel"`, `Write\s+"otel"`},
		{`display_name = "  "`, `Missing display_name`},
		{`display_name = "` + strings.Repeat("a", 129) + `"`, `display_name too long`},
		{`display_name = "a\tb"`, `Control characters`},
		{"display_name = \"otel\"\n token_name = \"\"", `Missing token_name`},
		{"display_name = \"otel\"\n token_name = \"ci \"", `Invalid token_name`},
		{"display_name = \"otel\"\n token_name = \"" + strings.Repeat("t", 65) + "\"", `token_name too long`},
		{"display_name = \"otel\"\n labels = { \"1env\" = \"x\" }", `Invalid label name`},
		{"display_name = \"otel\"\n labels = { \"env-name\" = \"x\" }", `Invalid label name`},
		{"display_name = \"otel\"\n labels = { __env = \"x\" }", `Reserved label name`},
		{"display_name = \"otel\"\n labels = { env = \"" + strings.Repeat("v", 1025) + "\" }", `Label value too long`},
		{"display_name = \"otel\"\n labels = { " + strings.Join(many, ", ") + " }", `Too many labels`},
		{"display_name = \"otel\"\n token_expires_at = \"next week\"", `isn't an RFC 3339 time`},
		{"display_name = \"otel\"\n token_expires_at = \"2020-01-01T00:00:00Z\"", `token_expires_at is in the past`},
		{"display_name = \"otel\"\n create_token = false", `The key has no way to send data`},
		{"display_name = \"otel\"\n create_token = false\n oauth_clients = []", `The key has no way to send data`},
		{"display_name = \"otel\"\n oauth_clients = [{ issuer = \"idp.example.com\", client_id = \"a\" }]", `Invalid issuer`},
		{"display_name = \"otel\"\n oauth_clients = [{ issuer = \"https://idp.example.com\", client_id = \"a \" }]", `Invalid client_id`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: ingestKeyConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	ums.withIngestKeys(func(f *fakeIngestKeys) {
		if ums.configWrites != 0 || len(f.generated) != 0 {
			t.Errorf("%d writes from refused configurations", ums.configWrites)
		}
	})
}

// A key made in the UI imports without its token (which can't be read back);
// the first apply locks it and records token_name without replacing the key.
func TestIngestKey_ImportUIKey(t *testing.T) {
	ums := newFakeUMS(t)
	const id = "7d0c1d0e-2b8a-4f0e-9a51-0c6f3c1e2a77"
	ums.withIngestKeys(func(f *fakeIngestKeys) {
		f.keys[id] = &fakeIngestKey{
			key: client.IngestKey{ID: id, DisplayName: "fluent-bit", Enabled: true, Source: "user",
				Labels: []client.IngestKeyLabel{{Name: "team", Value: "logs"}}},
			tokens: []fakeIngestToken{
				{IngestKeyToken: client.IngestKeyToken{ID: "t-1", Name: "default"}, hash: ingestHash("kf_ui_secret_0001")},
				{IngestKeyToken: client.IngestKeyToken{ID: "t-2", Name: "rotation"}, hash: ingestHash("kf_ui_secret_0002")},
			},
		}
	})
	cfg := func(extra string) string {
		return ingestKeyConfig(ums.URL(), `
  display_name = "fluent-bit"
  labels       = { team = "logs" }
`+extra)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(""), ResourceName: ingestKeyAddr, ImportState: true, ImportStateId: id, ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"display_name": "fluent-bit", "labels.team": "logs", "enabled": "true", "managed": "false"}
					for k, v := range want {
						if a[k] != v {
							return fmt.Errorf("%s = %q, want %q", k, a[k], v)
						}
					}
					for _, k := range []string{"token", "token_id", "token_name"} {
						if a[k] != "" {
							return fmt.Errorf("%s = %q after import, want null", k, a[k])
						}
					}
					return nil
				},
			},
			{
				Config:           cfg(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(ingestKeyAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "managed", "true"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "token_name", "terraform"),
					resource.TestCheckNoResourceAttr(ingestKeyAddr, "token"),
					resource.TestCheckNoResourceAttr(ingestKeyAddr, "token_id"),
					checkIngestKey(ums, func(k *fakeIngestKey, f *fakeIngestKeys, _ map[string]string) error {
						if f.creates != 0 || f.tokenWrites != 0 || len(k.tokens) != 2 {
							return fmt.Errorf("creates %d, token writes %d, tokens %d", f.creates, f.tokenWrites, len(k.tokens))
						}
						return nil
					}),
				),
			},
			{
				// Terraform didn't create the key's tokens: a token change is only recorded.
				Config:           cfg(`  token_name = "ci"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(ingestKeyAddr, plancheck.ResourceActionUpdate)}},
				Check: checkIngestKey(ums, func(_ *fakeIngestKey, f *fakeIngestKeys, _ map[string]string) error {
					if f.creates != 0 {
						return fmt.Errorf("replaced")
					}
					return nil
				}),
			},
			{Config: cfg(`  token_name = "ci"`), PlanOnly: true},
		},
	})
}

func TestIngestKey_YAMLRefused(t *testing.T) {
	ums := newFakeUMS(t)
	// A yaml key, and (to reach Read's check) one served under a UUID.
	const uuidYAML = "0d4b8c1a-6f7e-4a2b-8c9d-1e2f3a4b5c6d"
	ums.withIngestKeys(func(f *fakeIngestKeys) {
		f.yaml["yaml:legacy"] = &client.IngestKey{ID: "yaml:legacy", DisplayName: "legacy", Enabled: true, Source: "yaml", Labels: []client.IngestKeyLabel{}}
		f.yaml[uuidYAML] = &client.IngestKey{ID: uuidYAML, DisplayName: "legacy2", Enabled: true, Source: "yaml", Labels: []client.IngestKeyLabel{}}
	})
	for _, id := range []string{"yaml:legacy", uuidYAML} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config: ingestKeyConfig(ums.URL(), `display_name = "legacy"`), ResourceName: ingestKeyAddr,
				ImportState: true, ImportStateId: id,
				ExpectError: regexp.MustCompile(`(?s)defined in the\s+operator's\s+YAML\s+configuration.*read-only`),
			}},
		})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: ingestKeyConfig(ums.URL(), `display_name = "legacy"`), ResourceName: ingestKeyAddr,
			ImportState: true, ImportStateId: "legacy",
			ExpectError: regexp.MustCompile(`Expected an ingest key id \(a UUID\)`),
		}},
	})
	// A key named like a yaml key is allowed (the plan warns): it takes precedence.
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: ingestKeyConfig(ums.URL(), `display_name = "legacy"`),
			Check:  resource.TestCheckResourceAttr(ingestKeyAddr, "display_name", "legacy"),
		}},
	})
}

func TestIngestKey_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := ingestKeyConfig(ums.URL(), `display_name = "gone"`)
	var id string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: func(s *terraform.State) (err error) { id, err = ingestKeyAttr(s, "id"); return err }},
			{
				// Its token deleted (after a detach): the token in state is cleared,
				// and nothing is planned (rotate by replacing).
				PreConfig:    func() { ums.withIngestKeys(func(f *fakeIngestKeys) { f.keys[id].tokens = nil }) },
				RefreshState: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(ingestKeyAddr, "token"),
					resource.TestCheckNoResourceAttr(ingestKeyAddr, "token_id"),
				),
			},
			{Config: cfg, PlanOnly: true},
			{PreConfig: func() { ums.withIngestKeys(func(f *fakeIngestKeys) { delete(f.keys, id) }) }, Config: cfg, PlanOnly: true, ExpectNonEmptyPlan: true},
		},
	})
}

// The lock: writes without the managed-by header (the UI's) are refused,
// adding and deleting tokens included; a detach lets them through, shows as
// drift, and the next apply locks the key again.
func TestIngestKey_Lock(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := ingestKeyConfig(ums.URL(), `
  display_name = "vector"
  labels       = { team = "obs" }
`)
	var id, tokenID string
	update := func() map[string]any {
		return map[string]any{"id": id, "input": map[string]any{"displayName": "vector", "labels": []any{}, "enabled": false}}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(s *terraform.State) error {
					var err error
					if id, err = ingestKeyAttr(s, "id"); err != nil {
						return err
					}
					tokenID, _ = ingestKeyAttr(s, "token_id")
					for name, resp := range map[string]string{
						"update":       rawConfigGraph(t, ums, rawUpdateIngestKey, update()),
						"add token":    rawConfigGraph(t, ums, rawAddIngestToken, map[string]any{"authKeyId": id, "input": map[string]any{"name": "ui", "token": "kf_0123456789abcdef"}}),
						"delete token": rawConfigGraph(t, ums, rawDelIngestToken, map[string]any{"authKeyId": id, "tokenId": tokenID}),
						"delete":       rawConfigGraph(t, ums, rawDelIngestKey, map[string]any{"id": id}),
					} {
						if !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("%s without the managed-by header: %s, want the lock's refusal", name, resp)
						}
					}
					var err2 error
					ums.withIngestKeys(func(f *fakeIngestKeys) {
						k := f.keys[id]
						if k == nil || !k.key.Enabled || len(k.tokens) != 1 || f.tokenWrites != 0 {
							err2 = fmt.Errorf("a refused write changed the key")
						}
					})
					return err2
				},
			},
			{
				PreConfig: func() {
					ums.mu.Lock()
					delete(ums.markers, client.ManagedTypeIngestKey+"/"+id)
					ums.mu.Unlock()
					if resp := rawConfigGraph(t, ums, rawUpdateIngestKey, update()); strings.Contains(resp, "errors") {
						t.Fatalf("update after the detach: %s", resp)
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "managed", "true"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "labels.team", "obs"),
				),
			},
		},
	})
}

func TestIngestKey_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_ingest_key": "auth keys are disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      ingestKeyConfig(ums.URL(), `display_name = "x"`),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`auth keys are\s+disabled`),
		}},
	})
}

// TestAccIngestKey runs against a real install: a disabled key (so its token
// authenticates nothing), the lock against writes without the Terraform
// header (adding a token included), an admin detach and an edit from outside
// Terraform (drift), an update, and import (without the token). Needs
// TF_ACC=1, an Admin token, and an install with config-mgmt-service's lock
// and the ingest_key marker type.
func TestAccIngestKey(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := c.GetCapabilities(t.Context())
	if err != nil {
		t.Fatalf("reading capabilities: %v", err)
	}
	if rc := caps.Lookup("kloudfuse_ingest_key", "resource"); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("kloudfuse_ingest_key is unavailable on this install: %s", reason)
	}
	name := fmt.Sprintf("tf-acc-ingest-key-%d", time.Now().UnixNano())
	cfg := func(team string) string {
		return `
resource "kloudfuse_ingest_key" "test" {
  display_name = "` + name + `"
  enabled      = false
  labels       = { team = "` + team + `" }
  token_name   = "tf-acc"
}
`
	}
	var id string
	// rawGraphQL sends a mutation as the UI would: without the managed-by header.
	rawGraphQL := func(query string, vars map[string]any) string {
		body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
		code, resp := rawRequest(t, "POST", "/config/graph/api", body)
		if code != 200 {
			t.Fatalf("%s: %d %s", query, code, resp)
		}
		return resp
	}
	rawEdit := func(team string) string {
		return rawGraphQL(rawUpdateIngestKey, map[string]any{"id": id, "input": map[string]any{
			"displayName": name, "enabled": false, "labels": []any{map[string]any{"name": "team", "value": team}}}})
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("tf-acc"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "managed", "true"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "enabled", "false"),
					resource.TestCheckResourceAttrSet(ingestKeyAddr, "token"),
					resource.TestCheckResourceAttrSet(ingestKeyAddr, "token_id"),
					func(s *terraform.State) (err error) {
						if id, err = ingestKeyAttr(s, "id"); err != nil {
							return err
						}
						if resp := rawEdit("ui"); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("an edit without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := rawGraphQL(rawAddIngestToken, map[string]any{"authKeyId": id, "input": map[string]any{
							"name": "ui", "token": "kf_tf_acc_" + fmt.Sprint(time.Now().UnixNano())}}); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("adding a token without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := rawGraphQL(rawDelIngestKey, map[string]any{"id": id}); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a delete without the managed-by header: %s, want the lock's refusal", resp)
						}
						return nil
					},
				),
			},
			{Config: cfg("tf-acc"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/ingest_key/"+id, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := rawEdit("ui"); strings.Contains(resp, "errors") {
						t.Fatalf("editing after the detach: %s", resp)
					}
				},
				Config:             cfg("tf-acc"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("tf-acc"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ingestKeyAddr, "managed", "true"),
					resource.TestCheckResourceAttr(ingestKeyAddr, "labels.team", "tf-acc"),
				),
			},
			{Config: cfg("tf-acc-2"), Check: resource.TestCheckResourceAttr(ingestKeyAddr, "labels.team", "tf-acc-2")},
			{
				ResourceName: ingestKeyAddr, ImportState: true, ImportStateVerify: true,
				// The token can't be read back; token_name and token_expires_at describe it.
				ImportStateVerifyIgnore: []string{"token", "token_id", "token_name", "token_expires_at"},
			},
		},
	})
}

// A rotation creates a new token: one that would already be expired is
// refused at plan.
func TestIngestKey_ReplacementWithPastExpiry(t *testing.T) {
	ums := newFakeUMS(t)
	expires := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: ingestKeyConfig(ums.URL(), "display_name = \"otel\"\n token_expires_at = \""+expires+"\"")},
			{
				Config:      ingestKeyConfig(ums.URL(), "display_name = \"otel\"\n token_expires_at = \"2020-01-01T00:00:00Z\""),
				ExpectError: regexp.MustCompile(`token_expires_at is in the past`),
			},
			{
				// Nothing changed: the original configuration plans no change.
				Config:   ingestKeyConfig(ums.URL(), "display_name = \"otel\"\n token_expires_at = \""+expires+"\""),
				PlanOnly: true,
			},
			{
				Config: ingestKeyConfig(ums.URL(), "display_name = \"otel\"\n token_expires_at = \""+expires+"\""),
				Check: func(*terraform.State) error {
					var n int
					ums.withIngestKeys(func(f *fakeIngestKeys) { n = len(f.keys) })
					if n != 1 {
						return fmt.Errorf("%d keys, want the original one", n)
					}
					return nil
				},
			},
		},
	})
}

// oauthClients is an oauth_clients argument with these client IDs.
func oauthClients(ids ...string) string {
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, "{ issuer = %q, client_id = %q },", testIssuer, id)
	}
	return "  oauth_clients = [" + b.String() + "]\n"
}

const testIssuer = "https://idp.example.com/oauth2/default"

// checkIngestClients checks the key's stored OAuth clients and number of tokens.
func checkIngestClients(ums *fakeUMS, tokens int, ids ...string) resource.TestCheckFunc {
	return checkIngestKey(ums, func(k *fakeIngestKey, _ *fakeIngestKeys, _ map[string]string) error {
		var got []string
		for _, c := range k.key.OAuthClients {
			if c.Issuer != testIssuer {
				return fmt.Errorf("issuer %q", c.Issuer)
			}
			got = append(got, c.ClientID)
		}
		slices.Sort(got)
		if !slices.Equal(got, ids) || len(k.tokens) != tokens {
			return fmt.Errorf("clients %v, %d tokens; want %v, %d", got, len(k.tokens), ids, tokens)
		}
		return nil
	})
}

func TestIngestKey_OAuthClients(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(extra string) string {
		return ingestKeyConfig(ums.URL(), "  display_name = \"acme\"\n"+extra)
	}
	inPlace := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(ingestKeyAddr, plancheck.ResourceActionUpdate)}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(oauthClients("a", "b")), Check: checkIngestClients(ums, 1, "a", "b")},
			{Config: cfg(oauthClients("b", "a")), PlanOnly: true},
			{ResourceName: ingestKeyAddr, ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"token", "token_id", "token_name", "managed"}},
			{Config: cfg(oauthClients("b", "c")), ConfigPlanChecks: inPlace, Check: checkIngestClients(ums, 1, "b", "c")},
			{
				// One added outside Terraform is removed by the next apply.
				PreConfig: func() {
					ums.withIngestKeys(func(f *fakeIngestKeys) {
						for _, k := range f.keys {
							_ = f.addClient(k, client.IngestKeyOAuthClient{Issuer: testIssuer, ClientID: "ui"})
						}
					})
				},
				Config: cfg(oauthClients("b", "c")), ConfigPlanChecks: inPlace, Check: checkIngestClients(ums, 1, "b", "c"),
			},
			{
				// c can't be removed: state keeps it, so the next apply tries again.
				PreConfig:   func() { ums.withIngestKeys(func(f *fakeIngestKeys) { f.failClientDel = true }) },
				Config:      cfg(oauthClients("b")),
				ExpectError: regexp.MustCompile(`can still send data`),
			},
			{
				PreConfig: func() { ums.withIngestKeys(func(f *fakeIngestKeys) { f.failClientDel = false }) },
				Config:    cfg(oauthClients("b")), ConfigPlanChecks: inPlace, Check: checkIngestClients(ums, 1, "b"),
			},
			{Config: cfg(oauthClients()), ConfigPlanChecks: inPlace, Check: checkIngestClients(ums, 1)},
			{Config: cfg(oauthClients()), PlanOnly: true},
			{Config: cfg(""), Check: checkIngestClients(ums, 1)},
			{Config: cfg(""), PlanOnly: true},
		},
	})
}

func TestIngestKey_OAuthClientOnAnotherKey(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withIngestKeys(func(f *fakeIngestKeys) {
		f.keys["other"] = &fakeIngestKey{key: client.IngestKey{ID: "other", DisplayName: "other", Enabled: true, Source: "user",
			OAuthClients: []client.IngestKeyOAuthClient{{ID: "c-1", Issuer: testIssuer, ClientID: "taken"}}}}
	})
	cfg := func(extra string) string {
		return ingestKeyConfig(ums.URL(), "  display_name = \"acme\"\n  create_token = false\n"+extra)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(oauthClients("a"))},
			{Config: cfg(oauthClients("a", "taken")), ExpectError: regexp.MustCompile(`already on an\s+auth key`)},
			// a stays: without it nothing could send with the key.
			{Config: cfg(oauthClients("taken")), ExpectError: regexp.MustCompile(`already on an\s+auth key`)},
			{Config: cfg(oauthClients("a")), PlanOnly: true},
			{Config: cfg(oauthClients("a")), Check: checkIngestClients(ums, 0, "a")},
		},
	})
}

// A key only OAuth clients send with. Switching to a token replaces it.
func TestIngestKey_NoToken(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(extra string) string {
		return ingestKeyConfig(ums.URL(), "  display_name = \"acme\"\n"+oauthClients("a")+extra)
	}
	replace := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(ingestKeyAddr, plancheck.ResourceActionReplace)}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("  create_token = false\n"), Check: resource.ComposeAggregateTestCheckFunc(
				checkIngestClients(ums, 0, "a"),
				resource.TestCheckNoResourceAttr(ingestKeyAddr, "token"),
				resource.TestCheckNoResourceAttr(ingestKeyAddr, "token_id"),
				checkIngestKey(ums, func(_ *fakeIngestKey, f *fakeIngestKeys, _ map[string]string) error {
					if _, sent := f.lastCreate["token"]; sent || len(f.generated) != 0 {
						return fmt.Errorf("a token was generated or sent")
					}
					return nil
				}),
			)},
			{Config: cfg("  create_token = false\n"), PlanOnly: true},
			// An unused expiry isn't checked, on an update or a create.
			{Config: cfg("  create_token = false\n  token_expires_at = \"2020-01-01T00:00:00Z\"\n"), Check: checkIngestClients(ums, 0, "a")},
			{Config: cfg("  create_token = false\n  token_expires_at = \"2020-01-01T00:00:00Z\"\n"), Taint: []string{ingestKeyAddr}, Check: checkIngestClients(ums, 0, "a")},
			{Config: cfg("  create_token = false\n  token_name = \"x\"\n"), Check: checkIngestClients(ums, 0, "a")},
			{Config: cfg(""), ConfigPlanChecks: replace, Check: resource.ComposeAggregateTestCheckFunc(
				checkIngestClients(ums, 1, "a"), resource.TestCheckResourceAttrSet(ingestKeyAddr, "token"))},
			{Config: cfg("  create_token = true\n"), Check: checkIngestClients(ums, 1, "a")},
			{Config: cfg("  create_token = false\n"), ConfigPlanChecks: replace, Check: checkIngestClients(ums, 0, "a")},
		},
	})
}

// A release without OAuth clients: a key that has none works as before.
func TestIngestKey_InstallWithoutOAuthClients(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withIngestKeys(func(f *fakeIngestKeys) { f.noOAuthClients = true })
	cfg := func(extra string) string {
		return ingestKeyConfig(ums.URL(), "  display_name = \"acme\"\n"+extra)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(""), Check: checkIngestKey(ums, func(_ *fakeIngestKey, f *fakeIngestKeys, _ map[string]string) error {
				if _, sent := f.lastCreate["oauthClients"]; sent {
					return fmt.Errorf("create sent oauthClients")
				}
				return nil
			})},
			{Config: cfg(""), PlanOnly: true},
			{Config: cfg("  enabled = false\n"), Check: resource.TestCheckResourceAttr(ingestKeyAddr, "enabled", "false")},
		},
	})
}
