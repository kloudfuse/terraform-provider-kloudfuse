package provider

import (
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

const scheduledViewAddr = "kloudfuse_scheduled_view.test"

func scheduledViewConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_scheduled_view" "test" {
` + body + `
}
`
}

// checkScheduledView checks the stored scheduled view.
func checkScheduledView(ums *fakeUMS, name string, fn func(v *fakeScheduledView) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var v fakeScheduledView
		var found bool
		ums.withScheduledViews(func(s *fakeScheduledViews) {
			if p := s.views[name]; p != nil {
				v, found = *p, true
			}
		})
		if !found {
			return fmt.Errorf("scheduled view %s not stored", name)
		}
		return fn(&v)
	}
}

const scheduledViewBody = `
  view_name = "errors_by_service"
  query     = "level=\"error\" | timeslice 1m | count by (_timeslice, service)"
  folder    = "f1"
`

func TestScheduledView_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	const name = "errors_by_service"
	moved := strings.Replace(scheduledViewBody, `"f1"`, `"f2"`, 1)
	paused := moved + "  enabled = false\n"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withScheduledViews(func(s *fakeScheduledViews) { n = len(s.views) })
			if n != 0 {
				return fmt.Errorf("%d scheduled views left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeScheduledView+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: scheduledViewConfig(ums.URL(), scheduledViewBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "id", name),
					resource.TestCheckResourceAttr(scheduledViewAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(scheduledViewAddr, "managed", "true"),
					// Defaulted to the creation time.
					resource.TestCheckResourceAttr(scheduledViewAddr, "start_time", "2026-12-02T08:30:00.654321Z"),
					resource.TestCheckResourceAttr(scheduledViewAddr, "created_at", "2026-12-02T08:30:00Z"),
					expectMarked(ums, client.ManagedTypeScheduledView, name),
					checkScheduledView(ums, name, func(v *fakeScheduledView) error {
						var last map[string]any
						ums.withScheduledViews(func(s *fakeScheduledViews) { last = s.lastCreate })
						if v.folder != "f1" || !v.active || v.state != "running" {
							return fmt.Errorf("stored = %+v", v)
						}
						if _, sent := last["startTime"]; sent {
							return fmt.Errorf("create sent a start time: %v", last)
						}
						return nil
					}),
				),
			},
			{Config: scheduledViewConfig(ums.URL(), scheduledViewBody), PlanOnly: true},
			{ResourceName: scheduledViewAddr, ImportState: true, ImportStateVerify: true},
			{
				// Moved in place.
				Config:           scheduledViewConfig(ums.URL(), moved),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledViewAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "folder", "f2"),
					checkScheduledView(ums, name, func(v *fakeScheduledView) error {
						if v.folder != "f2" {
							return fmt.Errorf("stored = %+v", v)
						}
						return nil
					}),
				),
			},
			{
				// Paused.
				Config:           scheduledViewConfig(ums.URL(), paused),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledViewAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "enabled", "false"),
					checkScheduledView(ums, name, func(v *fakeScheduledView) error {
						if v.active || v.state != "paused" {
							return fmt.Errorf("stored = %+v", v)
						}
						return nil
					}),
				),
			},
			{Config: scheduledViewConfig(ums.URL(), paused), PlanOnly: true},
			{
				// Resumed and moved to the root in the UI (after a detach): the plan shows it.
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeScheduledView, name)
					ums.withScheduledViews(func(s *fakeScheduledViews) {
						v := s.views[name]
						v.active, v.state, v.folder = true, "running", ""
					})
				},
				Config:             scheduledViewConfig(ums.URL(), paused),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: scheduledViewConfig(ums.URL(), paused),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(scheduledViewAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeScheduledView, name),
					checkScheduledView(ums, name, func(v *fakeScheduledView) error {
						if v.active || v.folder != "f2" {
							return fmt.Errorf("stored = %+v", v)
						}
						return nil
					}),
				),
			},
			{
				// Stopped in the UI reads as disabled; enabling resumes it.
				PreConfig: func() {
					ums.withScheduledViews(func(s *fakeScheduledViews) { s.views[name].state = "stopped" })
				},
				Config: scheduledViewConfig(ums.URL(), moved),
				Check: checkScheduledView(ums, name, func(v *fakeScheduledView) error {
					if !v.active || v.state != "running" {
						return fmt.Errorf("stored = %+v", v)
					}
					return nil
				}),
			},
			{
				// A new query replaces the view.
				Config:           scheduledViewConfig(ums.URL(), strings.Replace(moved, "service)", "host)", 1)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledViewAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: checkScheduledView(ums, name, func(v *fakeScheduledView) error {
					if !strings.Contains(v.query, "count by (_timeslice, host)") {
						return fmt.Errorf("stored = %+v", v)
					}
					return nil
				}),
			},
			{
				// So does a new name; the root folder is "".
				Config:           scheduledViewConfig(ums.URL(), strings.Replace(strings.Replace(scheduledViewBody, name, "errors_v2", 1), `"f1"`, `""`, 1)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledViewAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "id", "errors_v2"),
					resource.TestCheckResourceAttr(scheduledViewAddr, "folder", ""),
					func(*terraform.State) error {
						var old bool
						ums.withScheduledViews(func(s *fakeScheduledViews) { old = s.views[name] != nil })
						if old || ums.isMarked(client.ManagedTypeScheduledView, name) {
							return fmt.Errorf("the replaced view or its marker is left")
						}
						return nil
					},
					checkScheduledView(ums, "errors_v2", func(v *fakeScheduledView) error {
						var last map[string]any
						ums.withScheduledViews(func(s *fakeScheduledViews) { last = s.lastCreate })
						if f, sent := last["folderUid"]; !sent || f != "" || v.folder != "" {
							return fmt.Errorf("create = %v, stored = %+v", last, v)
						}
						return nil
					}),
				),
			},
		},
	})
}

// A configured start_time is sent, survives the server writing it in UTC,
// and replaces the view when changed; dropping it from the configuration
// keeps the view.
func TestScheduledView_StartTime(t *testing.T) {
	ums := newFakeUMS(t)
	const name = "errors_by_service"
	withStart := func(s string) string { return scheduledViewBody + "  start_time = \"" + s + "\"\n" }
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: scheduledViewConfig(ums.URL(), withStart("2026-11-01T01:00:00+01:00")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "start_time", "2026-11-01T01:00:00+01:00"),
					checkScheduledView(ums, name, func(v *fakeScheduledView) error {
						var last map[string]any
						ums.withScheduledViews(func(s *fakeScheduledViews) { last = s.lastCreate })
						// Sent in UTC: the column has no time zone.
						if last["startTime"] != "2026-11-01T00:00:00Z" {
							return fmt.Errorf("sent startTime %v, want it in UTC", last["startTime"])
						}
						if !v.start.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
							return fmt.Errorf("stored start %s", v.start)
						}
						return nil
					}),
				),
			},
			{Config: scheduledViewConfig(ums.URL(), withStart("2026-11-01T01:00:00+01:00")), PlanOnly: true},
			{Config: scheduledViewConfig(ums.URL(), withStart("2026-11-01T00:00:00Z")), PlanOnly: true},
			{Config: scheduledViewConfig(ums.URL(), scheduledViewBody), PlanOnly: true},
			{
				Config:           scheduledViewConfig(ums.URL(), withStart("2026-11-15T00:00:00Z")),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledViewAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: checkScheduledView(ums, name, func(v *fakeScheduledView) error {
					if !v.start.Equal(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)) {
						return fmt.Errorf("stored start %s", v.start)
					}
					return nil
				}),
			},
		},
	})
}

// Created paused: the create is followed by a pause.
func TestScheduledView_CreatePaused(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: scheduledViewConfig(ums.URL(), scheduledViewBody+"  enabled = false\n"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "enabled", "false"),
					checkScheduledView(ums, "errors_by_service", func(v *fakeScheduledView) error {
						if v.active || v.state != "paused" {
							return fmt.Errorf("stored = %+v", v)
						}
						return nil
					}),
				),
			},
			{Config: scheduledViewConfig(ums.URL(), scheduledViewBody+"  enabled = false\n"), PlanOnly: true},
		},
	})
}

func TestScheduledView_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ body, want string }{
		{`view_name = "1view"` + "\n query = \"* | count\"\n folder = \"\"", `must start with a letter`},
		{`view_name = "my-view"` + "\n query = \"* | count\"\n folder = \"\"", `must start with a letter`},
		{`view_name = "v"` + "\n query = \" \"\n folder = \"\"", `Missing query`},
		{`view_name = "v"` + "\n query = \"* | count\"\n folder = \"\"\n start_time = \"2026-11-01\"", `isn't an RFC 3339 time`},
		{`view_name = "v"` + "\n query = \"* | count\"", `The argument "folder" is required`},
		{`view_name = "v"` + "\n query = \"* | count\"\n folder = \"f1 \"", `Invalid folder`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: scheduledViewConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	// What only the server checks reaches the user.
	for _, tc := range []struct{ query, want string }{
		{`level=\"error\"`, `must be a multi-stage pipeline query`},
		{`level=\"error\" | timeslice 1m`, `needs to have an aggregation`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:      scheduledViewConfig(ums.URL(), `view_name = "v"`+"\n query = \""+tc.query+"\"\n folder = \"\""),
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
	}
	ums.withScheduledViews(func(s *fakeScheduledViews) {
		if s.writes != 0 {
			t.Errorf("%d writes from refused configurations", s.writes)
		}
	})
}

// A view that already exists isn't taken over by a create.
func TestScheduledView_Duplicate(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withScheduledViews(func(s *fakeScheduledViews) {
		s.views["errors_by_service"] = &fakeScheduledView{name: "errors_by_service", query: "* | count", active: true, state: "running"}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      scheduledViewConfig(ums.URL(), scheduledViewBody),
			ExpectError: regexp.MustCompile(`scheduled view with name "errors_by_service" already\s+exists`),
		}},
	})
}

// Where logs-query-service can't keep a folder (folder mapping off), its
// editScheduledView answers true without moving the view: the apply says so.
func TestScheduledView_MoveNotApplied(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: scheduledViewConfig(ums.URL(), scheduledViewBody)},
			{
				PreConfig:   func() { ums.withScheduledViews(func(s *fakeScheduledViews) { s.noFolderMapping = true }) },
				Config:      scheduledViewConfig(ums.URL(), strings.Replace(scheduledViewBody, `"f1"`, `"f2"`, 1)),
				ExpectError: regexp.MustCompile(`still in folder "f1"`),
			},
			{
				// Saved as it is: the next plan still shows the move.
				Config:             scheduledViewConfig(ums.URL(), strings.Replace(scheduledViewBody, `"f1"`, `"f2"`, 1)),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestScheduledView_ImportUIView(t *testing.T) {
	ums := newFakeUMS(t)
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	// As the UI saves one: in the root folder (null), stopped.
	ums.withScheduledViews(func(s *fakeScheduledViews) {
		s.views["status_counts"] = &fakeScheduledView{name: "status_counts", query: "* | timeslice 5m | count by (_timeslice, status)",
			start: start, created: start.Add(time.Hour), active: false, state: "stopped"}
	})
	cfg := scheduledViewConfig(ums.URL(), `
  view_name = "status_counts"
  query     = "* | timeslice 5m | count by (_timeslice, status)"
  folder    = ""
  enabled   = false
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:        cfg,
				ResourceName:  scheduledViewAddr,
				ImportState:   true,
				ImportStateId: "status_counts",
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": "status_counts", "view_name": "status_counts", "query": "* | timeslice 5m | count by (_timeslice, status)",
						"folder": "", "enabled": "false", "managed": "false", "start_time": "2026-10-01T00:00:00Z", "created_at": "2026-10-01T01:00:00Z"}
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
				// Only the lock is planned, and applying it writes nothing to the view.
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledViewAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeScheduledView, "status_counts"),
					func(*terraform.State) error {
						var writes int
						ums.withScheduledViews(func(s *fakeScheduledViews) { writes = s.writes })
						if writes != 0 {
							return fmt.Errorf("%d writes to the view", writes)
						}
						return nil
					},
				),
			},
		},
	})
}

func TestScheduledView_ImportInvalidID(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:        scheduledViewConfig(ums.URL(), scheduledViewBody),
			ResourceName:  scheduledViewAddr,
			ImportState:   true,
			ImportStateId: "views/errors",
			ExpectError:   regexp.MustCompile(`Invalid import ID`),
		}},
	})
}

func TestScheduledView_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := scheduledViewConfig(ums.URL(), scheduledViewBody)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withScheduledViews(func(s *fakeScheduledViews) { s.views = map[string]*fakeScheduledView{} })
				},
				// The marker is still set: hidden from the token, or not
				// actually gone. Kept in the state, not recreated.
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)didn't return scheduled view.*marker is still`),
			},
			{
				PreConfig:          func() { ums.detachMarker(client.ManagedTypeScheduledView, "errors_by_service") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			// Applying recreates it.
			{Config: cfg, Check: checkScheduledView(ums, "errors_by_service", func(*fakeScheduledView) error { return nil })},
		},
	})
}

// A locked scheduled view refuses writes without the managed-by header (as
// from the UI), and accepts them once detached.
func TestScheduledView_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	const name = "errors_by_service"
	vars := map[string]any{"viewName": name}
	edit := `mutation($viewName: String!, $editInfo: EditScheduledViewInput!) { editScheduledView(viewName: $viewName, editInfo: $editInfo) }`
	editVars := map[string]any{"viewName": name, "editInfo": map[string]any{"newFolderUid": "f9"}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: scheduledViewConfig(ums.URL(), scheduledViewBody),
				Check: func(*terraform.State) error {
					for _, q := range []struct {
						query string
						vars  map[string]any
					}{
						{edit, editVars},
						{`mutation($viewName: String!) { pauseScheduledView(viewName: $viewName) }`, vars},
						{`mutation($viewName: String!) { resumeScheduledView(viewName: $viewName) }`, vars},
						{`mutation($viewName: String!) { stopScheduledView(viewName: $viewName) }`, vars},
						{`mutation($viewName: String!) { deleteScheduledView(viewName: $viewName) }`, vars},
						// Create too (it's checked after the definition is validated).
						{`mutation($viewName: String!, $fuseQlQuery: String!) { createScheduledView(viewName: $viewName, fuseQlQuery: $fuseQlQuery) }`,
							map[string]any{"viewName": name, "fuseQlQuery": "* | timeslice 1m | count by (_timeslice)"}},
					} {
						resp := rawLogsGraph(t, ums, q.query, q.vars)
						if !strings.Contains(resp, "Managed by Terraform") || !strings.Contains(resp, client.ConfigGraphQLCodeManagedByTerraform) {
							return fmt.Errorf("%s without the header: %s, want the lock's refusal", q.query, resp)
						}
					}
					return nil
				},
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeScheduledView, name)
					if resp := rawLogsGraph(t, ums, edit, editVars); strings.Contains(resp, `"errors":`) {
						t.Fatalf("an edit after the detach: %s", resp)
					}
				},
				Config:             scheduledViewConfig(ums.URL(), scheduledViewBody),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: scheduledViewConfig(ums.URL(), scheduledViewBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "managed", "true"),
					resource.TestCheckResourceAttr(scheduledViewAddr, "folder", "f1"),
					expectMarked(ums, client.ManagedTypeScheduledView, name),
				),
			},
		},
	})
}

func TestScheduledView_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_scheduled_view": "scheduled views disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      scheduledViewConfig(ums.URL(), scheduledViewBody),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`scheduled\s+views\s+disabled`),
		}},
	})
}

// TestAccScheduledView runs against a real install: a paused scheduled view
// (a per-minute count, starting now) in a folder; the lock against writes
// without the Terraform header; an admin detach and a resume from outside
// Terraform (drift); a folder move; and import. Needs TF_ACC=1, an Admin
// token, and an install with logs-query-service's lock, getScheduledView and
// the scheduled_view marker type.
func TestAccScheduledView(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	scheduledAccRequire(t, "kloudfuse_scheduled_view")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	name := "tf_acc_view_" + suffix
	cfg := func(folder string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-scheduled-views-a-` + suffix + `"
}

resource "kloudfuse_folder" "b" {
  title = "tf-acc-scheduled-views-b-` + suffix + `"
}

resource "kloudfuse_scheduled_view" "test" {
  view_name = "` + name + `"
  query     = "* | timeslice 1m | count by (_timeslice)"
  folder    = kloudfuse_folder.` + folder + `.uid
  enabled   = false
}
`
	}
	vars := map[string]any{"viewName": name}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("a"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "managed", "true"),
					resource.TestCheckResourceAttr(scheduledViewAddr, "id", name),
					resource.TestCheckResourceAttr(scheduledViewAddr, "enabled", "false"),
					resource.TestCheckResourceAttrSet(scheduledViewAddr, "start_time"),
					resource.TestCheckResourceAttrPair(scheduledViewAddr, "folder", "kloudfuse_folder.a", "uid"),
					func(*terraform.State) error {
						for _, q := range []string{
							`mutation($viewName: String!) { resumeScheduledView(viewName: $viewName) }`,
							`mutation($viewName: String!) { stopScheduledView(viewName: $viewName) }`,
							`mutation($viewName: String!) { deleteScheduledView(viewName: $viewName) }`,
						} {
							if resp := scheduledAccRawLogsGraph(t, q, vars); !strings.Contains(resp, "Managed by Terraform") {
								return fmt.Errorf("%s without the managed-by header: %s, want the lock's refusal", q, resp)
							}
						}
						return nil
					},
				),
			},
			{Config: cfg("a"), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeScheduledView+"/"+name, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := scheduledAccRawLogsGraph(t, `mutation($viewName: String!) { resumeScheduledView(viewName: $viewName) }`, vars); strings.Contains(resp, `"errors":`) {
						t.Fatalf("resuming after the detach: %s", resp)
					}
				},
				Config:             cfg("a"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("a"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledViewAddr, "managed", "true"),
					resource.TestCheckResourceAttr(scheduledViewAddr, "enabled", "false"),
				),
			},
			{
				Config: cfg("b"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(scheduledViewAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.TestCheckResourceAttrPair(scheduledViewAddr, "folder", "kloudfuse_folder.b", "uid"),
			},
			{Config: cfg("b"), PlanOnly: true},
			{ResourceName: scheduledViewAddr, ImportState: true, ImportStateVerify: true},
		},
	})
}

// As logs-query-service#1041: editing a missing view is refused.
func TestScheduledView_FakeEditMissing(t *testing.T) {
	ums := newFakeUMS(t)
	resp := rawLogsGraph(t, ums, `mutation($viewName: String!, $editInfo: EditScheduledViewInput!) { editScheduledView(viewName: $viewName, editInfo: $editInfo) }`,
		map[string]any{"viewName": "nope", "editInfo": map[string]any{"newFolderUid": "f1"}})
	if !strings.Contains(resp, `Scheduled view \"nope\" does not exist`) {
		t.Fatalf("edit of a missing view: %s", resp)
	}
}
