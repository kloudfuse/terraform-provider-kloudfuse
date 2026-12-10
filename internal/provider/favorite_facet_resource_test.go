package provider

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const favoriteFacetAddr = "kloudfuse_favorite_facet.test"

func favoriteFacetConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_favorite_facet" "test" {
` + body + `
}
`
}

// checkFavoriteFacet checks the stored favorite facet.
func checkFavoriteFacet(ums *fakeUMS, key string, fn func(ff *client.FavoriteFacet) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var ff client.FavoriteFacet
		var found bool
		ums.withFavoriteFacets(func(s *fakeFavoriteFacets) {
			if p := s.facets[key]; p != nil {
				ff, found = *p, true
			}
		})
		if !found {
			return fmt.Errorf("favorite facet %s not stored", key)
		}
		return fn(&ff)
	}
}

func favoriteFacetFolder(ff *client.FavoriteFacet) string {
	if ff.FolderUID == nil {
		return "<nil>"
	}
	return *ff.FolderUID
}

const favoriteFacetBody = `
  display_name = "Pod"
  group        = "Kubernetes"
  facet        = "@kube.pod_name"
  datatype     = "string"
`

const favoriteFacetKey = "Pod::Kubernetes"

func TestFavoriteFacet_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	inFolder := favoriteFacetBody + "  folder = \"f1\"\n  source = \"kube\"\n"
	moved := favoriteFacetBody + "  folder = \"f2\"\n  source = \"\"\n"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { n = len(s.facets) })
			if n != 0 {
				return fmt.Errorf("%d favorite facets left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeFavoriteFacet+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: favoriteFacetConfig(ums.URL(), favoriteFacetBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(favoriteFacetAddr, "id", favoriteFacetKey),
					resource.TestCheckResourceAttr(favoriteFacetAddr, "source", ""),
					resource.TestCheckResourceAttr(favoriteFacetAddr, "folder", ""),
					resource.TestCheckResourceAttr(favoriteFacetAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeFavoriteFacet, favoriteFacetKey),
					checkFavoriteFacet(ums, favoriteFacetKey, func(ff *client.FavoriteFacet) error {
						if ff.Name != "@kube.pod_name" || ff.DataType != "string" || favoriteFacetFolder(ff) != "" {
							return fmt.Errorf("stored = %+v", ff)
						}
						return nil
					}),
				),
			},
			{Config: favoriteFacetConfig(ums.URL(), favoriteFacetBody), PlanOnly: true},
			{ResourceName: favoriteFacetAddr, ImportState: true, ImportStateVerify: true},
			{
				// In place: into a folder, with a source.
				Config:           favoriteFacetConfig(ums.URL(), inFolder),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionUpdate)}},
				Check: checkFavoriteFacet(ums, favoriteFacetKey, func(ff *client.FavoriteFacet) error {
					if ff.Source != "kube" || favoriteFacetFolder(ff) != "f1" {
						return fmt.Errorf("stored = %+v", ff)
					}
					return nil
				}),
			},
			{Config: favoriteFacetConfig(ums.URL(), inFolder), PlanOnly: true},
			{
				// In place: another folder; the source cleared.
				Config:           favoriteFacetConfig(ums.URL(), moved),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionUpdate)}},
				Check: checkFavoriteFacet(ums, favoriteFacetKey, func(ff *client.FavoriteFacet) error {
					if ff.Source != "" || favoriteFacetFolder(ff) != "f2" {
						return fmt.Errorf("stored = %+v", ff)
					}
					return nil
				}),
			},
			{
				// To the root folder: replaced, since an edit can't move it there.
				Config:           favoriteFacetConfig(ums.URL(), favoriteFacetBody),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(favoriteFacetAddr, "folder", ""),
					expectMarked(ums, client.ManagedTypeFavoriteFacet, favoriteFacetKey),
					checkFavoriteFacet(ums, favoriteFacetKey, func(ff *client.FavoriteFacet) error {
						if favoriteFacetFolder(ff) != "" {
							return fmt.Errorf("stored = %+v", ff)
						}
						return nil
					}),
				),
			},
			{
				// A new display name, group, facet or data type replaces it.
				Config: favoriteFacetConfig(ums.URL(), `
  display_name = "Pod name"
  group        = "K8s"
  facet        = "@kube.pod_name"
  datatype     = "string"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(favoriteFacetAddr, "id", "Pod name::K8s"),
					checkFavoriteFacet(ums, "Pod name::K8s", func(ff *client.FavoriteFacet) error {
						if ff.DisplayName != "Pod name" || ff.Group != "K8s" {
							return fmt.Errorf("stored = %+v", ff)
						}
						return nil
					}),
					expectMarked(ums, client.ManagedTypeFavoriteFacet, "Pod name::K8s"),
					func(*terraform.State) error {
						var old bool
						ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { old = s.facets[favoriteFacetKey] != nil })
						if old || ums.isMarked(client.ManagedTypeFavoriteFacet, favoriteFacetKey) {
							return fmt.Errorf("the replaced facet or its marker is left")
						}
						return nil
					},
				),
			},
			{
				Config: favoriteFacetConfig(ums.URL(), `
  display_name = "Pod name"
  group        = "K8s"
  facet        = "@kube.pod"
  datatype     = "string"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
			},
		},
	})
}

// The server ignores an add over an existing facet: the provider refuses it.
func TestFavoriteFacet_CreateOverExisting(t *testing.T) {
	ums := newFakeUMS(t)
	f1 := "f1"
	ums.withFavoriteFacets(func(s *fakeFavoriteFacets) {
		s.facets[favoriteFacetKey] = &client.FavoriteFacet{Name: "@other", DataType: "string", Group: "Kubernetes", DisplayName: "Pod", FolderUID: &f1}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      favoriteFacetConfig(ums.URL(), favoriteFacetBody),
			ExpectError: regexp.MustCompile(`(?s)already has a favorite facet.*terraform import`),
		}},
	})
	ums.withFavoriteFacets(func(s *fakeFavoriteFacets) {
		if s.writes != 0 || s.facets[favoriteFacetKey].Name != "@other" {
			t.Errorf("the existing facet was written: %+v", s.facets[favoriteFacetKey])
		}
	})
	if ums.isMarked(client.ManagedTypeFavoriteFacet, favoriteFacetKey) {
		t.Error("the existing facet was locked")
	}
}

func TestFavoriteFacet_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`display_name = "x"` + "\n group = \"Recents\"\n facet = \"a\"\n datatype = \"string\"", `value must be none of`},
		{`display_name = "x"` + "\n group = \"a::b\"\n facet = \"a\"\n datatype = \"string\"", `must not contain "::"`},
		{`display_name = ""` + "\n group = \"g\"\n facet = \"a\"\n datatype = \"string\"", `length must be at least 1`},
		{`display_name = "x"` + "\n group = \"\"\n facet = \"a\"\n datatype = \"string\"", `length must be at least 1`},
		{`display_name = "x"` + "\n group = \"g\"\n facet = \"a\"", `The argument "datatype" is required`},
		{`display_name = "Pods/Prod"` + "\n group = \"g\"\n facet = \"a\"\n datatype = \"string\"", `must not contain "/"`},
		{`display_name = "x"` + "\n group = \"Kube/Prod\"\n facet = \"a\"\n datatype = \"string\"", `must not contain "/"`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: favoriteFacetConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
}

// A display name containing "::" imports: the ID splits at the last "::".
func TestFavoriteFacet_Import(t *testing.T) {
	ums := newFakeUMS(t)
	f1 := "f1"
	ums.withFavoriteFacets(func(s *fakeFavoriteFacets) {
		s.facets["k8s::pod::Kubernetes"] = &client.FavoriteFacet{Name: "@kube.pod_name", DataType: "string", Group: "Kubernetes", DisplayName: "k8s::pod", Source: "kube", FolderUID: &f1}
	})
	cfg := favoriteFacetConfig(ums.URL(), `
  display_name = "k8s::pod"
  group        = "Kubernetes"
  facet        = "@kube.pod_name"
  datatype     = "string"
  source       = "kube"
  folder       = "f1"
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:        cfg,
				ResourceName:  favoriteFacetAddr,
				ImportState:   true,
				ImportStateId: "k8s::pod::Kubernetes",
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": "k8s::pod::Kubernetes", "display_name": "k8s::pod", "group": "Kubernetes",
						"facet": "@kube.pod_name", "datatype": "string", "source": "kube", "folder": "f1", "managed": "false"}
					for k, v := range want {
						if got, ok := a[k]; !ok || got != v {
							return fmt.Errorf("%s = %q, want %q", k, got, v)
						}
					}
					return nil
				},
				ImportStatePersist: true,
			},
			{
				// Only the lock is planned, and applying it writes nothing to the facet.
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(favoriteFacetAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeFavoriteFacet, "k8s::pod::Kubernetes"),
					func(*terraform.State) error {
						var writes int
						ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { writes = s.writes })
						if writes != 0 {
							return fmt.Errorf("%d writes", writes)
						}
						return nil
					},
				),
			},
		},
	})
}

func TestFavoriteFacet_ImportInvalidID(t *testing.T) {
	ums := newFakeUMS(t)
	for _, id := range []string{"Pod", "::Kubernetes", "Pod::", "Pods/Prod::Kubernetes", "Pod::Kube/Prod"} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:        favoriteFacetConfig(ums.URL(), favoriteFacetBody),
				ResourceName:  favoriteFacetAddr,
				ImportState:   true,
				ImportStateId: id,
				ExpectError:   regexp.MustCompile(`Invalid import ID`),
			}},
		})
	}
}

func TestFavoriteFacet_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := favoriteFacetConfig(ums.URL(), favoriteFacetBody)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { s.facets = map[string]*client.FavoriteFacet{} })
				},
				// The marker is still set: hidden from the token, or not
				// actually gone. Kept in the state, not recreated.
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)didn't return favorite facet "Pod::Kubernetes".*marker is still.*rbac/managed-objects/favorite_facet/Pod::Kubernetes`),
			},
			{
				PreConfig:          func() { ums.detachMarker(client.ManagedTypeFavoriteFacet, favoriteFacetKey) },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: cfg, Check: checkFavoriteFacet(ums, favoriteFacetKey, func(*client.FavoriteFacet) error { return nil })},
		},
	})
}

// getFavoriteFacets leaves out facets in folders the token can't see: one
// that is still marked stays in the state (the refresh fails) instead of
// being added again over the live facet.
func TestFavoriteFacet_HiddenFolderKeepsState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := favoriteFacetConfig(ums.URL(), favoriteFacetBody+"  folder = \"f1\"\n")
	hide := func(hidden bool) func() {
		return func() {
			ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { s.hiddenFolders = map[string]bool{"f1": hidden} })
		}
	}
	var writes int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: func(*terraform.State) error {
				ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { writes = s.writes })
				return nil
			}},
			{
				PreConfig:   hide(true),
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)didn't return favorite facet.*can't see\s+its folder`),
			},
			{
				PreConfig: hide(false),
				Config:    cfg,
				PlanOnly:  true,
				Check: func(*terraform.State) error {
					var now int
					ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { now = s.writes })
					if now != writes {
						return fmt.Errorf("writes = %d, want %d (nothing added over the hidden facet)", now, writes)
					}
					return nil
				},
			},
		},
	})
}

// Without folder mapping the server reports no folder: "" stays stable.
func TestFavoriteFacet_NoFolderMapping(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withFavoriteFacets(func(s *fakeFavoriteFacets) { s.folderMappingOff = true })
	cfg := favoriteFacetConfig(ums.URL(), favoriteFacetBody)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.TestCheckResourceAttr(favoriteFacetAddr, "folder", "")},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A locked favorite facet refuses writes without the managed-by header (as
// from the UI), and accepts them once detached; the edit shows as drift.
func TestFavoriteFacet_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	edit := `mutation($displayName: String!, $facetGroup: String!, $editInfo: EditFavoriteFacetInput!) { editFavoriteFacet(display_name: $displayName, facetGroup: $facetGroup, editInfo: $editInfo) }`
	editVars := map[string]any{"displayName": "Pod", "facetGroup": "Kubernetes", "editInfo": map[string]any{"newSource": "ui"}}
	remove := `mutation($displayName: String!, $facetGroup: String!) { removeFavoriteFacet(display_name: $displayName, facetGroup: $facetGroup) }`
	add := `mutation($displayName: String!, $facet: String!, $datatype: String!, $facetGroup: String!) { addFavoriteFacet(displayName: $displayName, facet: $facet, datatype: $datatype, facetGroup: $facetGroup) }`
	cfg := favoriteFacetConfig(ums.URL(), favoriteFacetBody)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					for _, q := range []string{edit, remove, add} {
						resp := rawLogsGraph(t, ums, q, map[string]any{"displayName": "Pod", "facetGroup": "Kubernetes",
							"facet": "@x", "datatype": "string", "editInfo": map[string]any{"newSource": "ui"}})
						if !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("%s without the header: %s, want the lock's refusal", q, resp)
						}
					}
					return nil
				},
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeFavoriteFacet, favoriteFacetKey)
					if resp := rawLogsGraph(t, ums, edit, editVars); strings.Contains(resp, "errors") {
						t.Fatalf("an edit after the detach: %s", resp)
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(favoriteFacetAddr, "managed", "true"),
					resource.TestCheckResourceAttr(favoriteFacetAddr, "source", ""),
					expectMarked(ums, client.ManagedTypeFavoriteFacet, favoriteFacetKey),
					checkFavoriteFacet(ums, favoriteFacetKey, func(ff *client.FavoriteFacet) error {
						if ff.Source != "" {
							return fmt.Errorf("source = %q", ff.Source)
						}
						return nil
					}),
				),
			},
		},
	})
}

func TestFavoriteFacet_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_favorite_facet": "logs-query-service disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      favoriteFacetConfig(ums.URL(), favoriteFacetBody),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`logs-query-service\s+disabled`),
		}},
	})
}

// testAccCapability skips an acceptance test when the install doesn't offer typ.
func testAccCapability(t *testing.T, typ string) {
	t.Helper()
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := c.GetCapabilities(t.Context())
	if err != nil {
		t.Fatalf("reading capabilities: %v", err)
	}
	if rc := caps.Lookup(typ, "resource"); rc == nil || !rc.Available {
		reason := "not listed (the install predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("%s is unavailable on this install: %s", typ, reason)
	}
}

// testAccLogsGraph sends a logs-query-service request as the UI would:
// without the managed-by header.
func testAccLogsGraph(t *testing.T, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	code, resp := rawRequest(t, "POST", client.LogsGraphQLPath, body)
	if code != 200 {
		t.Fatalf("%s: %d %s", query, code, resp)
	}
	return resp
}

// TestAccFavoriteFacet runs against a real install: a favorite facet in a
// folder, the lock against writes without the Terraform header, an admin
// detach and an edit from outside Terraform (drift), a move, a replacement
// to the root folder, and import. Needs TF_ACC=1, an Admin token, and an
// install with logs-query-service's lock.
func TestAccFavoriteFacet(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	testAccCapability(t, "kloudfuse_favorite_facet")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	dn, group := "tf-acc-facet-"+suffix, "tf-acc-"+suffix
	key := client.FavoriteFacetKey(dn, group)
	cfg := func(folder, source string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-facets-a-` + suffix + `"
}

resource "kloudfuse_folder" "b" {
  title = "tf-acc-facets-b-` + suffix + `"
}

resource "kloudfuse_favorite_facet" "test" {
  display_name = "` + dn + `"
  group        = "` + group + `"
  facet        = "@kube.pod_name"
  datatype     = "string"
  source       = "` + source + `"
  folder       = ` + folder + `
}
`
	}
	edit := `mutation($displayName: String!, $facetGroup: String!, $editInfo: EditFavoriteFacetInput!) { editFavoriteFacet(display_name: $displayName, facetGroup: $facetGroup, editInfo: $editInfo) }`
	editVars := map[string]any{"displayName": dn, "facetGroup": group, "editInfo": map[string]any{"newSource": "ui"}}
	remove := `mutation($displayName: String!, $facetGroup: String!) { removeFavoriteFacet(display_name: $displayName, facetGroup: $facetGroup) }`
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("kloudfuse_folder.a.uid", "kube"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(favoriteFacetAddr, "managed", "true"),
					resource.TestCheckResourceAttr(favoriteFacetAddr, "id", key),
					resource.TestCheckResourceAttrPair(favoriteFacetAddr, "folder", "kloudfuse_folder.a", "uid"),
					func(*terraform.State) error {
						for _, q := range []string{edit, remove} {
							if resp := testAccLogsGraph(t, q, editVars); !strings.Contains(resp, "Managed by Terraform") {
								return fmt.Errorf("%s without the managed-by header: %s, want the lock's refusal", q, resp)
							}
						}
						return nil
					},
				),
			},
			{Config: cfg("kloudfuse_folder.a.uid", "kube"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeFavoriteFacet+"/"+key, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := testAccLogsGraph(t, edit, editVars); strings.Contains(resp, "errors") {
						t.Fatalf("editing after the detach: %s", resp)
					}
				},
				Config:             cfg("kloudfuse_folder.a.uid", "kube"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("kloudfuse_folder.a.uid", "kube"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(favoriteFacetAddr, "managed", "true"),
					resource.TestCheckResourceAttr(favoriteFacetAddr, "source", "kube"),
				),
			},
			{
				Config:           cfg("kloudfuse_folder.b.uid", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionUpdate)}},
				Check:            resource.TestCheckResourceAttrPair(favoriteFacetAddr, "folder", "kloudfuse_folder.b", "uid"),
			},
			{ResourceName: favoriteFacetAddr, ImportState: true, ImportStateVerify: true},
			{
				Config:           cfg(`""`, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(favoriteFacetAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check:            resource.TestCheckResourceAttr(favoriteFacetAddr, "folder", ""),
			},
			{Config: cfg(`""`, ""), PlanOnly: true},
		},
	})
}
