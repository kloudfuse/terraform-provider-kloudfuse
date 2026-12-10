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

const scheduledSearchAddr = "kloudfuse_scheduled_search.test"

func scheduledSearchConfig(url, body string) string {
	return providerConfig(url) + `
resource "kloudfuse_scheduled_search" "test" {
` + body + `
}
`
}

// checkScheduledSearch checks the stored scheduled search, and the input of
// the last create or edit.
func checkScheduledSearch(ums *fakeUMS, name string, fn func(s *client.ScheduledSearch, last map[string]any) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var s client.ScheduledSearch
		var found bool
		var last map[string]any
		ums.withScheduledSearches(func(st *fakeScheduledSearches) {
			if p := st.searches[name]; p != nil {
				s, found = *p, true
			}
			last = st.lastInput
		})
		if !found {
			return fmt.Errorf("scheduled search %s not stored", name)
		}
		return fn(&s, last)
	}
}

const scheduledSearchBody = `
  name              = "errors_hourly"
  query             = "level=\"error\" | count by (service)"
  schedule          = "0 0 * * * *"
  time_range_offset = "1h"
  folder            = "f1"
  contact_point = {
    email = { recipients = ["oncall@example.com", "team@example.com"] }
  }
`

func TestScheduledSearch_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	const name = "errors_hourly"
	updated := `
  name              = "errors_hourly"
  query             = "level=\"error\" | count by (service, host)"
  schedule          = "0 30 */6 * * *"
  time_range_offset = "6h"
  folder            = "f2"
  threshold         = { operator = "GT", value = 10 }
  contact_point = {
    lookup_table = { table_name = "error_counts", mode = "REPLACE" }
  }
`
	noThreshold := strings.Replace(updated, `threshold         = { operator = "GT", value = 10 }`, "", 1)
	paused := noThreshold + "  enabled = false\n"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var n int
			ums.withScheduledSearches(func(s *fakeScheduledSearches) { n = len(s.searches) })
			if n != 0 {
				return fmt.Errorf("%d scheduled searches left", n)
			}
			ums.mu.Lock()
			defer ums.mu.Unlock()
			for k, v := range ums.markers {
				if v && strings.HasPrefix(k, client.ManagedTypeScheduledSearch+"/") {
					return fmt.Errorf("marker %s left", k)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: scheduledSearchConfig(ums.URL(), scheduledSearchBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "id", name),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "enabled", "true"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "managed", "true"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "created_by", "admin@example.com"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "created_at", "2026-12-01T10:00:00Z"),
					resource.TestCheckNoResourceAttr(scheduledSearchAddr, "threshold"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "contact_point.email.recipients.#", "2"),
					expectMarked(ums, client.ManagedTypeScheduledSearch, name),
					checkScheduledSearch(ums, name, func(s *client.ScheduledSearch, last map[string]any) error {
						cp, _ := json.Marshal(last["contactPoint"])
						if last["folderUid"] != "f1" || last["schedule"] != "0 0 * * * *" || last["timeRangeOffset"] != "1h" ||
							string(cp) != `{"email":{"recipients":["oncall@example.com","team@example.com"]}}` ||
							last["threshold"] != nil || s.Status != client.ScheduledSearchActive {
							return fmt.Errorf("input = %v, stored = %+v", last, s)
						}
						if _, sent := last["clearThreshold"]; sent {
							return fmt.Errorf("create sent clearThreshold")
						}
						return nil
					}),
				),
			},
			{Config: scheduledSearchConfig(ums.URL(), scheduledSearchBody), PlanOnly: true},
			{ResourceName: scheduledSearchAddr, ImportState: true, ImportStateVerify: true},
			{
				// In place: query, schedule, offset, threshold, contact point, folder.
				Config:           scheduledSearchConfig(ums.URL(), updated),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledSearchAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "folder", "f2"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "threshold.operator", "GT"),
					resource.TestCheckNoResourceAttr(scheduledSearchAddr, "contact_point.email"),
					checkScheduledSearch(ums, name, func(s *client.ScheduledSearch, last map[string]any) error {
						if last["name"] != name || s.FolderUID != "f2" || s.Schedule != "0 30 */6 * * *" || s.TimeRangeOffset != "6h" ||
							s.Query != `level="error" | count by (service, host)` || s.Threshold == nil || *s.Threshold != (client.ScheduledThreshold{Operator: "GT", Value: 10}) ||
							s.ContactPoint.Email != nil || s.ContactPoint.LookupTable == nil || *s.ContactPoint.LookupTable != (client.ScheduledLookupTable{TableName: "error_counts", Mode: "REPLACE"}) {
							return fmt.Errorf("input = %v, stored = %+v", last, s)
						}
						return nil
					}),
				),
			},
			{
				// Removing the threshold clears it.
				Config: scheduledSearchConfig(ums.URL(), noThreshold),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(scheduledSearchAddr, "threshold"),
					checkScheduledSearch(ums, name, func(s *client.ScheduledSearch, last map[string]any) error {
						if s.Threshold != nil || last["clearThreshold"] != true {
							return fmt.Errorf("input = %v, stored threshold = %+v", last, s.Threshold)
						}
						return nil
					}),
				),
			},
			{
				// Paused, without an edit.
				PreConfig: func() { ums.withScheduledSearches(func(s *fakeScheduledSearches) { s.lastInput = nil }) },
				Config:    scheduledSearchConfig(ums.URL(), paused),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "enabled", "false"),
					checkScheduledSearch(ums, name, func(s *client.ScheduledSearch, last map[string]any) error {
						if s.Status != client.ScheduledSearchPaused || last != nil {
							return fmt.Errorf("status %s, edit input %v", s.Status, last)
						}
						return nil
					}),
				),
			},
			{Config: scheduledSearchConfig(ums.URL(), paused), PlanOnly: true},
			{
				// Resumed and re-filed in the UI (after a detach): the plan shows it.
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeScheduledSearch, name)
					ums.withScheduledSearches(func(s *fakeScheduledSearches) {
						s.searches[name].Status = client.ScheduledSearchActive
						s.searches[name].FolderUID = ""
					})
				},
				Config:             scheduledSearchConfig(ums.URL(), paused),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: scheduledSearchConfig(ums.URL(), paused),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeScheduledSearch, name),
					checkScheduledSearch(ums, name, func(s *client.ScheduledSearch, _ map[string]any) error {
						if s.Status != client.ScheduledSearchPaused || s.FolderUID != "f2" {
							return fmt.Errorf("stored = %+v", s)
						}
						return nil
					}),
				),
			},
			{
				// Resumed.
				Config: scheduledSearchConfig(ums.URL(), noThreshold),
				Check: checkScheduledSearch(ums, name, func(s *client.ScheduledSearch, _ map[string]any) error {
					if s.Status != client.ScheduledSearchActive {
						return fmt.Errorf("still paused")
					}
					return nil
				}),
			},
			{
				// A new name replaces it; the root folder is "".
				Config:           scheduledSearchConfig(ums.URL(), strings.Replace(strings.Replace(scheduledSearchBody, name, "errors_6h", 1), `"f1"`, `""`, 1)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledSearchAddr, plancheck.ResourceActionDestroyBeforeCreate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "id", "errors_6h"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "folder", ""),
					func(*terraform.State) error {
						var old bool
						ums.withScheduledSearches(func(s *fakeScheduledSearches) { old = s.searches[name] != nil })
						if old || ums.isMarked(client.ManagedTypeScheduledSearch, name) {
							return fmt.Errorf("the replaced search or its marker is left")
						}
						return nil
					},
					checkScheduledSearch(ums, "errors_6h", func(s *client.ScheduledSearch, last map[string]any) error {
						if f, sent := last["folderUid"]; !sent || f != "" || s.FolderUID != "" {
							return fmt.Errorf("input = %v, stored = %+v", last, s)
						}
						return nil
					}),
				),
			},
		},
	})
}

// Created paused: the create is followed by a pause.
func TestScheduledSearch_CreatePaused(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: scheduledSearchConfig(ums.URL(), scheduledSearchBody+"  enabled = false\n  threshold = { operator = \"EQ\", value = 0 }\n"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "enabled", "false"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "threshold.value", "0"),
					checkScheduledSearch(ums, "errors_hourly", func(s *client.ScheduledSearch, _ map[string]any) error {
						if s.Status != client.ScheduledSearchPaused || s.Threshold == nil || s.Threshold.Operator != "EQ" {
							return fmt.Errorf("stored = %+v", s)
						}
						return nil
					}),
				),
			},
		},
	})
}

func TestScheduledSearch_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	const cp = "\n contact_point = { email = { recipients = [\"a@example.com\"] } }"
	base := func(name, query, schedule, offset string) string {
		return fmt.Sprintf("name = %q\n query = %q\n schedule = %q\n time_range_offset = %q\n folder = \"\"", name, query, schedule, offset)
	}
	ok := base("s1", "* | count", "0 0 * * * *", "1h")
	for _, tc := range []struct{ body, want string }{
		{base("1abc", "* | count", "0 0 * * * *", "1h") + cp, `must start with a letter`},
		{base("my-search", "* | count", "0 0 * * * *", "1h") + cp, `must start with a letter`},
		{base("s1", "  ", "0 0 * * * *", "1h") + cp, `Missing query`},
		{base("s1", "* | count", "0 * * * *", "1h") + cp, `has 5 fields`},
		{base("s1", "* | count", "0 0 * * * *", "1 hour") + cp, `isn't a duration`},
		{base("s1", "* | count", "0 0 * * * *", "-1h") + cp, `must be positive`},
		{ok + "\n contact_point = {}", `exactly one of email and\s+lookup_table`},
		{ok + "\n contact_point = { email = { recipients = [\"a@example.com\"] }, lookup_table = { table_name = \"t\", mode = \"MERGE\" } }", `exactly one of email and\s+lookup_table`},
		{ok + "\n contact_point = { email = { recipients = [] } }", `at least 1`},
		{ok + "\n contact_point = { email = { recipients = [\"not-an-address\"] } }", `must be an e-mail address`},
		{ok + "\n contact_point = { lookup_table = { table_name = \"t\", mode = \"APPEND\" } }", `value must be one of`},
		{ok + "\n contact_point = { lookup_table = { table_name = \" \", mode = \"MERGE\" } }", `Missing contact_point.lookup_table.table_name`},
		{ok + cp + "\n threshold = { operator = \"NE\", value = 1 }", `value must be one of`},
		{`name = "s1"` + "\n query = \"*\"\n schedule = \"@daily\"\n time_range_offset = \"1h\"" + cp, `The argument "folder" is required`},
		{base("s1", "* | count", " @daily", "1h") + cp, `starts or ends with whitespace`},
		{base("s1", "* | count", "@daily ", "1h") + cp, `starts or ends with whitespace`},
		{base("s1", "* | count", " 0 0 * * * *", "1h") + cp, `starts or ends with whitespace`},
		{base("s1", "* | count", "CRON_TZ=UTC", "1h") + cp, `has a time zone but no schedule`},
		{base("s1", "* | count", "TZ=UTC ", "1h") + cp, `starts or ends with whitespace`},
		{base("s1", "* | count", "CRON_TZ=Mars/Olympus_Mons 0 0 * * * *", "1h") + cp, `unknown time zone`},
		{base("s1", "* | count", "TZ=Local 0 0 * * * *", "1h") + cp, `name an IANA time zone`},
		{base("s1", "* | count", "CRON_TZ=Europe/Paris 0 * * * *", "1h") + cp, `has 5 fields`},
		{`name = "s1"` + "\n query = \"*\"\n schedule = \"@daily\"\n time_range_offset = \"1h\"\n folder = \" f1 \"" + cp, `Invalid folder`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: scheduledSearchConfig(ums.URL(), tc.body), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}},
		})
	}
	// Descriptors and 6-field expressions are accepted.
	for _, sched := range []string{"@daily", "@every 6h", "0 */15 * * * *", "0 0 9 * * MON-FRI",
		"CRON_TZ=Europe/Paris 0 0 9 * * MON-FRI", "TZ=America/New_York @daily"} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:             scheduledSearchConfig(ums.URL(), base("s1", "*", sched, "1h")+cp),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			}},
		})
	}
	ums.withScheduledSearches(func(s *fakeScheduledSearches) {
		if s.writes != 0 {
			t.Errorf("%d writes from refused configurations", s.writes)
		}
	})
}

// The server's refusal reaches the user.
func TestScheduledSearch_ServerError(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withScheduledSearches(func(s *fakeScheduledSearches) {
		s.searches["errors_hourly"] = &client.ScheduledSearch{Name: "errors_hourly", Status: client.ScheduledSearchActive}
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      scheduledSearchConfig(ums.URL(), scheduledSearchBody),
			ExpectError: regexp.MustCompile(`scheduled search with name "errors_hourly" already\s+exists`),
		}},
	})
}

func TestScheduledSearch_ImportUISearch(t *testing.T) {
	ums := newFakeUMS(t)
	// As the UI saves one: in the root folder, paused, with a threshold.
	ums.withScheduledSearches(func(s *fakeScheduledSearches) {
		s.searches["slow_requests"] = &client.ScheduledSearch{
			Name: "slow_requests", Query: "duration > 5s | count", TimeRangeOffset: "15m", Schedule: "0 */15 * * * *",
			Threshold:    &client.ScheduledThreshold{Operator: "GTE", Value: 100},
			ContactPoint: client.ScheduledContactPoint{LookupTable: &client.ScheduledLookupTable{TableName: "slow", Mode: "MERGE"}},
			FolderUID:    "", Status: client.ScheduledSearchPaused, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), CreatedBy: "ui@example.com",
		}
	})
	cfg := scheduledSearchConfig(ums.URL(), `
  name              = "slow_requests"
  query             = "duration > 5s | count"
  schedule          = "0 */15 * * * *"
  time_range_offset = "15m"
  folder            = ""
  enabled           = false
  threshold         = { operator = "GTE", value = 100 }
  contact_point     = { lookup_table = { table_name = "slow", mode = "MERGE" } }
`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:        cfg,
				ResourceName:  scheduledSearchAddr,
				ImportState:   true,
				ImportStateId: "slow_requests",
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					want := map[string]string{"id": "slow_requests", "name": "slow_requests", "query": "duration > 5s | count",
						"schedule": "0 */15 * * * *", "time_range_offset": "15m", "folder": "", "enabled": "false", "managed": "false",
						"threshold.operator": "GTE", "threshold.value": "100", "contact_point.lookup_table.table_name": "slow",
						"contact_point.lookup_table.mode": "MERGE", "created_by": "ui@example.com", "created_at": "2026-01-02T03:04:05Z"}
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
				// Only the lock is planned, and applying it writes nothing to the search.
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(scheduledSearchAddr, plancheck.ResourceActionUpdate)}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeScheduledSearch, "slow_requests"),
					func(*terraform.State) error {
						var writes int
						ums.withScheduledSearches(func(s *fakeScheduledSearches) { writes = s.writes })
						if writes != 0 {
							return fmt.Errorf("%d writes to the search", writes)
						}
						return nil
					},
				),
			},
		},
	})
}

func TestScheduledSearch_ImportInvalidID(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:        scheduledSearchConfig(ums.URL(), scheduledSearchBody),
			ResourceName:  scheduledSearchAddr,
			ImportState:   true,
			ImportStateId: "not a name",
			ExpectError:   regexp.MustCompile(`Invalid import ID`),
		}},
	})
}

func TestScheduledSearch_DeletedOutsideTerraform(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := scheduledSearchConfig(ums.URL(), scheduledSearchBody)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					ums.withScheduledSearches(func(s *fakeScheduledSearches) { s.searches = map[string]*client.ScheduledSearch{} })
				},
				// The marker is still set: hidden from the token, or not
				// actually gone. Kept in the state, not recreated.
				Config:      cfg,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)didn't return scheduled search.*marker is still`),
			},
			{
				// Once the marker is gone too, it's gone.
				PreConfig:          func() { ums.detachMarker(client.ManagedTypeScheduledSearch, "errors_hourly") },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			// Applying recreates it.
			{Config: cfg, Check: checkScheduledSearch(ums, "errors_hourly", func(*client.ScheduledSearch, map[string]any) error { return nil })},
		},
	})
}

// A schedule with a time zone prefix is sent and read back as written.
func TestScheduledSearch_TimeZone(t *testing.T) {
	ums := newFakeUMS(t)
	const sched = "CRON_TZ=Europe/Paris 0 0 9 * * MON-FRI"
	cfg := scheduledSearchConfig(ums.URL(), strings.Replace(scheduledSearchBody, `"0 0 * * * *"`, `"`+sched+`"`, 1))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("kloudfuse_scheduled_search.test", "schedule", sched),
					checkScheduledSearch(ums, "errors_hourly", func(s *client.ScheduledSearch, _ map[string]any) error {
						if s.Schedule != sched {
							return fmt.Errorf("stored schedule %q", s.Schedule)
						}
						return nil
					}),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// A locked scheduled search refuses writes without the managed-by header (as
// from the UI), and accepts them once detached.
func TestScheduledSearch_LockRefusesRawWrites(t *testing.T) {
	ums := newFakeUMS(t)
	const name = "errors_hourly"
	vars := map[string]any{"name": name}
	edit := `mutation($input: EditScheduledSearchInput!) { editScheduledSearch(input: $input) { name } }`
	editVars := map[string]any{"input": map[string]any{"name": name, "query": "* | count"}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: scheduledSearchConfig(ums.URL(), scheduledSearchBody),
				Check: func(*terraform.State) error {
					for _, q := range []struct {
						query string
						vars  map[string]any
					}{
						{edit, editVars},
						{`mutation($name: String!) { pauseScheduledSearch(name: $name) { status } }`, vars},
						{`mutation($name: String!) { resumeScheduledSearch(name: $name) { status } }`, vars},
						{`mutation($name: String!) { deleteScheduledSearch(name: $name) }`, vars},
						{`mutation($input: CreateScheduledSearchInput!) { createScheduledSearch(input: $input) { name } }`,
							map[string]any{"input": map[string]any{"name": name, "query": "* | count", "timeRangeOffset": "1h", "schedule": "0 0 * * * *",
								"folderUid": "", "contactPoint": map[string]any{"email": map[string]any{"recipients": []string{"a@example.com"}}}}}},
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
					ums.detachMarker(client.ManagedTypeScheduledSearch, name)
					if resp := rawLogsGraph(t, ums, edit, editVars); strings.Contains(resp, `"errors":`) {
						t.Fatalf("an edit after the detach: %s", resp)
					}
				},
				Config:             scheduledSearchConfig(ums.URL(), scheduledSearchBody),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: scheduledSearchConfig(ums.URL(), scheduledSearchBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "managed", "true"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "query", `level="error" | count by (service)`),
					expectMarked(ums, client.ManagedTypeScheduledSearch, name),
				),
			},
		},
	})
}

func TestScheduledSearch_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_scheduled_search": "scheduled search disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      scheduledSearchConfig(ums.URL(), scheduledSearchBody),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`scheduled\s+search\s+disabled`),
		}},
	})
}

// scheduledAccRequire skips an acceptance test when the install doesn't offer typ.
func scheduledAccRequire(t *testing.T, typ string) {
	t.Helper()
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := c.GetCapabilities(t.Context())
	if err != nil {
		t.Fatalf("reading capabilities: %v", err)
	}
	if rc := caps.Lookup(typ, kindResource); rc == nil || !rc.Available {
		reason := "not listed (config-mgmt-service predates it)"
		if rc != nil && rc.Reason != nil {
			reason = *rc.Reason
		}
		t.Skipf("%s is unavailable on this install: %s", typ, reason)
	}
}

// scheduledAccRawLogsGraph sends a logs-query-service request as the UI would:
// without the managed-by header.
func scheduledAccRawLogsGraph(t *testing.T, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	code, resp := rawRequest(t, "POST", client.LogsGraphQLPath, body)
	if code != 200 {
		t.Fatalf("%s: %d %s", query, code, resp)
	}
	return resp
}

// TestAccScheduledSearch runs against a real install: a paused, hourly
// scheduled search e-mailing an example.com address, in a folder; the lock
// against writes without the Terraform header; an admin detach and an edit
// from outside Terraform (drift); an in-place update; and import. Needs
// TF_ACC=1, an Admin token, and an install with logs-query-service's lock
// and the scheduled_search marker type.
func TestAccScheduledSearch(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	testAccPreCheck(t)
	scheduledAccRequire(t, "kloudfuse_scheduled_search")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	name := "tf_acc_search_" + suffix
	cfg := func(offset, threshold string) string {
		return `
resource "kloudfuse_folder" "a" {
  title = "tf-acc-scheduled-searches-` + suffix + `"
}

resource "kloudfuse_scheduled_search" "test" {
  name              = "` + name + `"
  query             = "level=\"error\" | count"
  schedule          = "0 0 */6 * * *"
  time_range_offset = "` + offset + `"
  folder            = kloudfuse_folder.a.uid
  enabled           = false
  ` + threshold + `
  contact_point = {
    email = { recipients = ["tf-acc@example.com"] }
  }
}
`
	}
	nameVars := map[string]any{"name": name}
	rawEdit := func(offset string) string {
		return scheduledAccRawLogsGraph(t, `mutation($input: EditScheduledSearchInput!) { editScheduledSearch(input: $input) { name } }`,
			map[string]any{"input": map[string]any{"name": name, "timeRangeOffset": offset}})
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("1h", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "managed", "true"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "id", name),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "enabled", "false"),
					resource.TestCheckResourceAttrPair(scheduledSearchAddr, "folder", "kloudfuse_folder.a", "uid"),
					func(*terraform.State) error {
						if resp := rawEdit("2h"); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("an edit without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := scheduledAccRawLogsGraph(t, `mutation($name: String!) { resumeScheduledSearch(name: $name) { status } }`, nameVars); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a resume without the managed-by header: %s, want the lock's refusal", resp)
						}
						if resp := scheduledAccRawLogsGraph(t, `mutation($name: String!) { deleteScheduledSearch(name: $name) }`, nameVars); !strings.Contains(resp, "Managed by Terraform") {
							return fmt.Errorf("a delete without the managed-by header: %s, want the lock's refusal", resp)
						}
						return nil
					},
				),
			},
			{Config: cfg("1h", ""), PlanOnly: true},
			{
				PreConfig: func() {
					if code, body := rawRequest(t, "DELETE", "/rbac/managed-objects/"+client.ManagedTypeScheduledSearch+"/"+name, nil); code != 204 {
						t.Fatalf("detaching: %d %s", code, body)
					}
					if resp := rawEdit("2h"); strings.Contains(resp, `"errors":`) {
						t.Fatalf("editing after the detach: %s", resp)
					}
				},
				Config:             cfg("1h", ""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg("1h", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "managed", "true"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "time_range_offset", "1h"),
				),
			},
			{
				Config: cfg("3h", `threshold = { operator = "GT", value = 1000000 }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(scheduledSearchAddr, "time_range_offset", "3h"),
					resource.TestCheckResourceAttr(scheduledSearchAddr, "threshold.operator", "GT"),
				),
			},
			{ResourceName: scheduledSearchAddr, ImportState: true, ImportStateVerify: true},
		},
	})
}
