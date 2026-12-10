package provider

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"github.com/hashicorp/terraform-plugin-testing/tfversion"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const archivesAddr = "kloudfuse_archives.test"

func archivesConfig(url string, blocks ...string) string {
	return providerConfig(url) + `
resource "kloudfuse_archives" "test" {
` + strings.Join(blocks, "\n") + `
}
`
}

// archiveBlock is an archive block with the name and extra body.
func archiveBlock(name, body string) string {
	return "  archive {\n    name = \"" + name + "\"\n" + body + "  }\n"
}

func checkArchives(ums *fakeUMS, fn func(s *fakeArchives) error) resource.TestCheckFunc {
	return func(*terraform.State) (err error) {
		ums.withArchives(func(s *fakeArchives) { err = fn(s) })
		return err
	}
}

func expectArchives(ums *fakeUMS, want string) resource.TestCheckFunc {
	return checkArchives(ums, func(s *fakeArchives) error {
		if got := s.summary(); got != want {
			return fmt.Errorf("archives = %q, want %q", got, want)
		}
		return nil
	})
}

// expectArchiveOps checks the changes made since the last call (and resets them).
func expectArchiveOps(ums *fakeUMS, want ...string) resource.TestCheckFunc {
	return checkArchives(ums, func(s *fakeArchives) error {
		got := s.ops
		s.ops = nil
		if !slices.Equal(got, want) {
			return fmt.Errorf("ops = %q, want %q", got, want)
		}
		return nil
	})
}

func archiveFullPath(i int) tfjsonpath.Path {
	return tfjsonpath.New("archive").AtSliceIndex(i).AtMapKey("full_path")
}

func clearArchiveOps(ums *fakeUMS) { ums.withArchives(func(s *fakeArchives) { s.ops = nil }) }

const (
	archiveA = `    prefix = "team/a"
    filter {
      field = "source"
      op    = "=="
      value = "a"
    }
`
	archiveB = `    enabled            = false
    index_logs         = false
    compression_format = "gzip"
    filter {
      field = "kube_namespace"
      op    = "=~"
      value = "^prod-.*"
    }
    filter {
      field = "level"
      op    = "In"
      value = "error,warn"
    }
`
)

func TestArchives_Lifecycle(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withArchives(func(s *fakeArchives) {
		s.add("a", "team/a", client.ArchiveCondition{Field: "source", Op: "==", Value: "a"})
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) (err error) {
			ums.withArchives(func(s *fakeArchives) {
				if len(s.list) != 0 {
					err = fmt.Errorf("after destroy: %s", s.summary())
				}
			})
			if ums.isMarked(client.ManagedTypeArchiveConfig, "default") {
				err = fmt.Errorf("marker left")
			}
			return err
		},
		Steps: []resource.TestStep{
			{
				// a exists as configured: adopted unchanged.
				Config: archivesConfig(ums.URL(), archiveBlock("a", archiveA), archiveBlock("b", archiveB)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(archivesAddr, "id", "default"),
					resource.TestCheckResourceAttr(archivesAddr, "managed", "true"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.#", "2"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.0.name", "a"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.0.enabled", "true"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.0.index_logs", "true"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.0.compression_format", "zstd"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.0.full_path", "s3://kf-archive/team/a/v2/data/a/"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.1.full_path", "s3://kf-archive/v2/data/b/"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.1.prefix", ""),
					resource.TestCheckResourceAttr(archivesAddr, "archive.1.filter.1.op", "In"),
					expectArchives(ums, "a,b:stopped"),
					expectArchiveOps(ums, "create b@1", "stop b"),
					expectMarked(ums, client.ManagedTypeArchiveConfig, "default"),
					checkArchives(ums, func(s *fakeArchives) error {
						b := s.list[1]
						if b.IndexLogs || b.CompressionFormat != "gzip" || len(b.Filters) != 2 || b.Filters[1].Op != "In" {
							return fmt.Errorf("b = %+v", *b)
						}
						return nil
					}),
				),
			},
			{Config: archivesConfig(ums.URL(), archiveBlock("a", archiveA), archiveBlock("b", archiveB)), PlanOnly: true},
			{ResourceName: archivesAddr, ImportState: true, ImportStateId: "default", ImportStateVerify: true},
			{
				// Reorder: one move.
				Config: archivesConfig(ums.URL(), archiveBlock("b", archiveB), archiveBlock("a", archiveA)),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectArchives(ums, "b:stopped,a"),
					expectArchiveOps(ums, "move b@0"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.1.full_path", "s3://kf-archive/team/a/v2/data/a/"),
				),
			},
			{
				// Insert c between; enable b; change a's filter.
				Config: archivesConfig(ums.URL(), archiveBlock("b", strings.Replace(archiveB, "enabled            = false", "", 1)),
					archiveBlock("c", ""), archiveBlock("a", `    prefix = "team/a"
`)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(archivesAddr, plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue(archivesAddr, archiveFullPath(0), knownvalue.StringExact("s3://kf-archive/v2/data/b/")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectArchives(ums, "b,c,a"),
					expectArchiveOps(ums, "patch a", "start b", "create c@1"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.2.filter.#", "0"),
				),
			},
			{
				// Delete c; the others stay put.
				Config: archivesConfig(ums.URL(), archiveBlock("b", ""), archiveBlock("a", `    prefix = "team/a"
`)),
				Check: resource.ComposeAggregateTestCheckFunc(
					expectArchives(ums, "b,a"),
					expectArchiveOps(ums, "delete c", "patch b"),
				),
			},
		},
	})
}

// A prefix change recreates that archive (at its place), and nothing else.
func TestArchives_PrefixChangeRecreatesOne(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := func(prefix string) string {
		return archivesConfig(ums.URL(), archiveBlock("x", ""), archiveBlock("y", `    prefix = "`+prefix+`"
`), archiveBlock("z", ""))
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("old"), Check: expectArchives(ums, "x,y,z")},
			{
				PreConfig: func() { clearArchiveOps(ums) },
				Config:    cfg("new/path"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectUnknownValue(archivesAddr, archiveFullPath(1)),
					plancheck.ExpectKnownValue(archivesAddr, archiveFullPath(2), knownvalue.StringExact("s3://kf-archive/v2/data/z/")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectArchives(ums, "x,y,z"),
					expectArchiveOps(ums, "delete y", "create y@1"),
					resource.TestCheckResourceAttr(archivesAddr, "archive.1.full_path", "s3://kf-archive/new/path/v2/data/y/"),
				),
			},
		},
	})
}

// Drift: once detached, an archive created in the UI shows up (and the
// apply deletes it), and one deleted in the UI is recreated in its place.
func TestArchives_DriftAndLock(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := archivesConfig(ums.URL(), archiveBlock("a", ""), archiveBlock("b", ""), archiveBlock("c", ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			// Unlocked again: the UI can create.
			if code, body := rawArchiveRequest(t, ums, "POST", "", map[string]any{"archive_name": "ui", "priority": 0}); code != 200 {
				return fmt.Errorf("a create after destroy: %d %s", code, body)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(*terraform.State) error {
					for _, req := range []struct {
						method, path string
						body         any
					}{
						{"POST", "", map[string]any{"archive_name": "ui", "priority": 0}},
						{"PATCH", "/a", map[string]any{"priority": 2}},
						{"DELETE", "/a", nil},
						{"POST", "/a/stop", nil},
					} {
						code, body := rawArchiveRequest(t, ums, req.method, req.path, req.body)
						if code != 409 || !strings.Contains(body, `"error":"managed_by_terraform"`) || !strings.Contains(body, `"entity_type":"archive_config"`) {
							return fmt.Errorf("%s %s without the header: %d %s, want the lock's refusal", req.method, req.path, code, body)
						}
					}
					var err error
					ums.withArchives(func(s *fakeArchives) {
						if s.summary() != "a,b,c" {
							err = fmt.Errorf("refused writes changed the archives: %s", s.summary())
						}
					})
					return err
				},
			},
			{
				PreConfig: func() {
					ums.detachMarker(client.ManagedTypeArchiveConfig, "default")
					if code, body := rawArchiveRequest(t, ums, "POST", "", map[string]any{"archive_name": "ui", "priority": 1}); code != 200 {
						t.Fatalf("a UI create after the detach: %d %s", code, body)
					}
					if code, body := rawArchiveRequest(t, ums, "DELETE", "/c", nil); code != 200 {
						t.Fatalf("a UI delete after the detach: %d %s", code, body)
					}
					clearArchiveOps(ums)
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					expectArchives(ums, "a,b,c"),
					expectArchiveOps(ums, "delete ui", "create c@2"),
					resource.TestCheckResourceAttr(archivesAddr, "managed", "true"),
					expectMarked(ums, client.ManagedTypeArchiveConfig, "default"),
				),
			},
		},
	})
}

// A failure part-way saves what was applied; the next apply finishes.
func TestArchives_PartialFailure(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: archivesConfig(ums.URL(), archiveBlock("a", ""))},
			{
				PreConfig:   func() { ums.withArchives(func(s *fakeArchives) { s.fail = "POST c" }) },
				Config:      archivesConfig(ums.URL(), archiveBlock("b", ""), archiveBlock("a", ""), archiveBlock("c", "")),
				ExpectError: regexp.MustCompile(`creating archive "c"`),
			},
			{
				PreConfig:          func() { ums.withArchives(func(s *fakeArchives) { s.fail = "" }) },
				Config:             archivesConfig(ums.URL(), archiveBlock("b", ""), archiveBlock("a", ""), archiveBlock("c", "")),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: archivesConfig(ums.URL(), archiveBlock("b", ""), archiveBlock("a", ""), archiveBlock("c", "")),
				Check:  expectArchives(ums, "b,a,c"),
			},
		},
	})
}

// Import shows the install's archives; adopting them plans nothing.
func TestArchives_Import(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withArchives(func(s *fakeArchives) {
		s.add("first", "p", client.ArchiveCondition{Field: "source", Op: "startsWith", Value: "web"})
		s.add("second", "").State = client.ArchiveStateStopped
	})
	cfg := archivesConfig(ums.URL(), archiveBlock("first", `    prefix = "p"
    filter {
      field = "source"
      op    = "startsWith"
      value = "web"
    }
`), archiveBlock("second", "    enabled = false\n"))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:        cfg,
				ResourceName:  archivesAddr,
				ImportState:   true,
				ImportStateId: "nope",
				ExpectError:   regexp.MustCompile(`Import with the ID "default"`),
			},
			{
				Config:             cfg,
				ResourceName:       archivesAddr,
				ImportState:        true,
				ImportStateId:      "default",
				ImportStatePersist: true,
				ImportStateCheck: func(s []*terraform.InstanceState) error {
					a := s[0].Attributes
					if a["archive.#"] != "2" || a["archive.0.filter.0.op"] != "startsWith" || a["archive.1.enabled"] != "false" || a["managed"] != "false" {
						return fmt.Errorf("imported: %v", a)
					}
					return nil
				},
			},
			{
				// Only the lock changes.
				PreConfig: func() { clearArchiveOps(ums) },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(archivesAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					expectArchiveOps(ums),
					resource.TestCheckResourceAttr(archivesAddr, "managed", "true"),
				),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

// No archive blocks: no archives.
func TestArchives_Empty(t *testing.T) {
	ums := newFakeUMS(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: archivesConfig(ums.URL()), Check: resource.ComposeAggregateTestCheckFunc(
				expectArchives(ums, ""), resource.TestCheckResourceAttr(archivesAddr, "archive.#", "0"))},
			{Config: archivesConfig(ums.URL()), PlanOnly: true},
		},
	})
}

// Creating the resource never deletes an archive: one on the install that
// isn't in the configuration, or is with another prefix, fails the plan,
// pointing at import. Once imported, the plan shows the deletion.
func TestArchives_CreateRefusesUnlisted(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withArchives(func(s *fakeArchives) {
		s.add("ui", "")
		s.add("a", "old")
	})
	cfg := archivesConfig(ums.URL(), archiveBlock("a", archiveA))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { clearArchiveOps(ums) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`(?s)Archives exist that differ from the configuration.*"ui", "a".*terraform\s+import`),
				Check:       expectArchiveOps(ums),
			},
			{
				// Nothing was changed.
				PreConfig: func() {
					ums.withArchives(func(s *fakeArchives) {
						if got := s.summary(); got != "ui,a" || len(s.ops) != 0 {
							t.Fatalf("archives = %q, ops = %q after a refused create", got, s.ops)
						}
					})
				},
				Config:             cfg,
				ResourceName:       archivesAddr,
				ImportState:        true,
				ImportStateId:      archivesID,
				ImportStatePersist: true,
			},
			{
				Config: cfg,
				Check:  expectArchives(ums, "a"),
			},
		},
	})
}

// reconcile deletes only archives in the prior state: one created since
// the plan fails the apply before any change, and Create (no prior state)
// deletes none, even when the plan's check was skipped.
func TestArchives_ReconcileDeletesOnlyKnown(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withArchives(func(s *fakeArchives) {
		s.add("a", "")
		s.add("late", "")
	})
	c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	r := &ArchivesResource{client: c}
	want := []archiveSpec{{ArchiveCreate: client.ArchiveCreate{Name: "b", Filters: client.ArchiveFilters{Conditions: []client.ArchiveCondition{}}, IndexLogs: true, CompressionFormat: "zstd"}, Enabled: true}}
	for _, tc := range []struct {
		known map[string]string
		want  string
	}{
		{nil, "Archives exist that differ from the configuration"},
		{map[string]string{"a": ""}, "Archives changed since the plan"},
		// In the state with another prefix: recreated since the plan.
		{map[string]string{"a": "", "late": "old"}, "Archives changed since the plan"},
	} {
		clearArchiveOps(ums)
		var diags diag.Diagnostics
		r.reconcile(context.Background(), want, tc.known, &diags)
		if !diags.HasError() || !strings.Contains(diags.Errors()[0].Summary(), tc.want) || !strings.Contains(diags.Errors()[0].Detail(), `"late"`) {
			t.Errorf("known %v: diags %v, want %q naming \"late\"", tc.known, diags, tc.want)
		}
		ums.withArchives(func(s *fakeArchives) {
			if s.summary() != "a,late" || len(s.ops) != 0 {
				t.Errorf("known %v: archives %q, ops %q: want no change", tc.known, s.summary(), s.ops)
			}
		})
	}
	var diags diag.Diagnostics
	r.reconcile(context.Background(), want, map[string]string{"a": "", "late": ""}, &diags)
	if diags.HasError() {
		t.Fatal(diags)
	}
	ums.withArchives(func(s *fakeArchives) {
		if s.summary() != "b" {
			t.Errorf("archives %q, want b", s.summary())
		}
	})
}

func TestArchives_Validation(t *testing.T) {
	ums := newFakeUMS(t)
	for _, tc := range []struct{ blocks, want string }{
		{archiveBlock("bad name", ""), `must contain only letters`},
		{archiveBlock("..", ""), `value must be none of`},
		{archiveBlock(strings.Repeat("n", 256), ""), `length must be between 1 and 255`},
		{archiveBlock("a", "    prefix = \"/a\"\n"), `empty segments`},
		{archiveBlock("a", "    prefix = \"a//b\"\n"), `empty segments`},
		{archiveBlock("a", "    prefix = \"a.b\"\n"), `only letters, digits`},
		{archiveBlock("a", "    prefix = \""+strings.Repeat("p", 129)+"\"\n"), `at most 128`},
		{archiveBlock("a", "    compression_format = \"lz4\"\n"), `value must be one of`},
		{archiveBlock("a", "    filter {\n      field = \"f\"\n      op = \"~~\"\n      value = \"v\"\n    }\n"), `value must be one of`},
		{archiveBlock("a", "    filter {\n      field = \"\"\n      op = \"==\"\n      value = \"v\"\n    }\n"), `at least 1`},
		{archiveBlock("a", "    filter {\n      field = \"f\"\n      op = \"!~\"\n      value = \"(\"\n    }\n"), `doesn't compile`},
		{archiveBlock("a", "") + archiveBlock("a", ""), `Duplicate archive name`},
	} {
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: testProtoV6ProviderFactories,
			Steps: []resource.TestStep{{
				Config:      archivesConfig(ums.URL(), tc.blocks),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(tc.want),
			}},
		})
	}
}

func TestArchives_Unavailable(t *testing.T) {
	ums := newFakeUMS(t)
	ums.capsUnavailable = map[string]string{"kloudfuse_archives": "archiving is disabled"}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      archivesConfig(ums.URL(), archiveBlock("a", "")),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`archiving is\s+disabled`),
		}},
	})
}

// simulateArchiveChanges applies ch to have's names as archive-writer would.
func simulateArchiveChanges(have []string, ch archiveChanges) []string {
	work := slices.Clone(have)
	for _, d := range ch.deletes {
		work = slices.DeleteFunc(work, func(s string) bool { return s == d })
	}
	for _, s := range ch.steps {
		if i := indexOf(work, s.name); i >= 0 {
			work = slices.Delete(work, i, i+1)
		}
		work = slices.Insert(work, s.priority, s.name)
	}
	return work
}

// lisLen is the length of a longest subsequence of a already in b's order.
func lisLen(a, b []string) int {
	idx := map[string]int{}
	for i, s := range b {
		idx[s] = i
	}
	var seq []int
	for _, s := range a {
		if i, ok := idx[s]; ok {
			seq = append(seq, i)
		}
	}
	best := 0
	l := make([]int, len(seq))
	for i := range seq {
		l[i] = 1
		for j := range i {
			if seq[j] < seq[i] && l[j]+1 > l[i] {
				l[i] = l[j] + 1
			}
		}
		best = max(best, l[i])
	}
	return best
}

func TestPlanArchiveChanges_MinimalMoves(t *testing.T) {
	mk := func(names ...string) []client.Archive {
		out := make([]client.Archive, len(names))
		for i, n := range names {
			out[i] = client.Archive{Name: n, Priority: i, LifecycleState: client.ArchiveStateStarted, IndexLogs: true, CompressionFormat: "zstd"}
		}
		return out
	}
	want := func(names ...string) []archiveSpec {
		out := make([]archiveSpec, len(names))
		for i, n := range names {
			out[i] = archiveSpec{ArchiveCreate: client.ArchiveCreate{Name: n, Priority: i, IndexLogs: true, CompressionFormat: "zstd"}, Enabled: true}
		}
		return out
	}
	steps := func(ch archiveChanges) string {
		var out []string
		for _, s := range ch.steps {
			kind := "move"
			if s.create != nil {
				kind = "create"
			}
			out = append(out, fmt.Sprintf("%s %s@%d", kind, s.name, s.priority))
		}
		return strings.Join(out, ", ")
	}
	for _, tc := range []struct {
		have, want []string
		steps      string
	}{
		{[]string{"a", "b", "c", "d"}, []string{"b", "c", "d", "a"}, "move a@3"},
		{[]string{"a", "b", "c", "d"}, []string{"d", "a", "b", "c"}, "move d@0"},
		{[]string{"a", "b", "c"}, []string{"a", "b", "c"}, ""},
		{[]string{"a", "b", "c"}, []string{"c", "b", "a"}, "move c@0, move b@1"},
		{[]string{"a", "c"}, []string{"a", "b", "c"}, "create b@1"},
		{[]string{"a", "b", "c"}, []string{"new", "c", "a"}, "create new@0, move c@1"},
		{[]string{}, []string{"x", "y"}, "create x@0, create y@1"},
	} {
		ch := planArchiveChanges(mk(tc.have...), want(tc.want...))
		if got := steps(ch); got != tc.steps {
			t.Errorf("%v -> %v: steps %q, want %q", tc.have, tc.want, got, tc.steps)
		}
	}

	// Random permutations with inserts and deletes: the steps reach the
	// configured order, moving only the archives outside a longest run
	// already in order.
	rng := rand.New(rand.NewSource(1))
	for range 500 {
		var have, wantNames []string
		for i := range rng.Intn(9) {
			have = append(have, fmt.Sprintf("h%d", i))
		}
		for _, h := range have {
			if rng.Intn(4) > 0 {
				wantNames = append(wantNames, h)
			}
		}
		for i := range rng.Intn(3) {
			wantNames = append(wantNames, fmt.Sprintf("n%d", i))
		}
		rng.Shuffle(len(wantNames), func(i, j int) { wantNames[i], wantNames[j] = wantNames[j], wantNames[i] })
		ch := planArchiveChanges(mk(have...), want(wantNames...))
		if got := simulateArchiveChanges(have, ch); !slices.Equal(got, wantNames) {
			t.Fatalf("%v -> %v: reached %v (changes %+v)", have, wantNames, got, ch)
		}
		kept := 0
		moves := 0
		for _, h := range have {
			if indexOf(wantNames, h) >= 0 {
				kept++
			}
		}
		for _, s := range ch.steps {
			if s.create == nil {
				moves++
			}
		}
		if wantMoves := kept - lisLen(have, wantNames); moves > wantMoves {
			t.Fatalf("%v -> %v: %d moves, want at most %d", have, wantNames, moves, wantMoves)
		}
	}
}

// TestAccArchives runs against a real install.
//
// CAUTION: kloudfuse_archives owns EVERY archive on the install. So it runs
// only with KLOUDFUSE_ACC_ARCHIVES=1 as well as TF_ACC=1. It reads the
// install's archives first and keeps them, unchanged and in order, in every
// configuration, adding one archive whose filter matches nothing. It never
// destroys the resource (which would delete every archive): the last step
// removes it from state with a removed block (Terraform 1.7+), and a
// cleanup puts the original archives back (and deletes the test archive),
// with a context that isn't canceled. Needs an Admin token and an install
// with archive-writer's lock.
func TestAccArchives(t *testing.T) {
	if os.Getenv("TF_ACC") == "" || os.Getenv("KLOUDFUSE_ACC_ARCHIVES") != "1" {
		t.Skip("acceptance test that rewrites every archive: set TF_ACC=1 and KLOUDFUSE_ACC_ARCHIVES=1")
	}
	testAccPreCheck(t)
	testAccCapability(t, "kloudfuse_archives")
	c, err := client.New(client.Config{URL: strings.TrimSpace(testAccURL()), Token: os.Getenv(envToken)})
	if err != nil {
		t.Fatal(err)
	}
	original, err := c.ListArchives(t.Context())
	if err != nil {
		t.Fatalf("reading the archives: %v", err)
	}
	restore := func(ctx context.Context) error {
		want := make([]archiveSpec, len(original))
		for i, a := range original {
			want[i] = archiveSpec{ArchiveCreate: client.ArchiveCreate{Name: a.Name, Prefix: a.Prefix, Filters: a.Filters,
				Priority: i, IndexLogs: a.IndexLogs, CompressionFormat: a.CompressionFormat},
				Enabled: a.LifecycleState != client.ArchiveStateStopped}
		}
		have, err := c.ListArchives(ctx)
		if err != nil {
			return err
		}
		return applyArchiveChanges(ctx, c, planArchiveChanges(have, want))
	}
	// The archive list's lock state before the test, put back afterwards.
	wasManaged, err := c.IsManagedObject(t.Context(), client.ManagedTypeArchiveConfig, client.ArchiveConfigMarkerName)
	if err != nil {
		t.Fatalf("reading the archive list's Managed by Terraform marker: %v", err)
	}
	t.Cleanup(func() {
		// t.Context() is canceled before cleanups run.
		ctx := context.WithoutCancel(t.Context())
		if err := restore(ctx); err != nil {
			t.Errorf("RESTORING THE ORIGINAL ARCHIVES FAILED; restore them by hand: %v", err)
		}
		var markErr error
		if wasManaged {
			markErr = c.MarkManagedObject(ctx, client.ManagedTypeArchiveConfig, client.ArchiveConfigMarkerName)
		} else {
			markErr = c.DetachManagedObject(ctx, client.ManagedTypeArchiveConfig, client.ArchiveConfigMarkerName)
		}
		if markErr != nil {
			t.Errorf("RESTORING THE ARCHIVE LIST'S MARKER FAILED (managed before the test: %t); fix it by hand: %v", wasManaged, markErr)
		}
	})

	var existing strings.Builder
	for _, a := range original {
		fmt.Fprintf(&existing, "  archive {\n    name = %s\n    prefix = %s\n    index_logs = %t\n    compression_format = %s\n    enabled = %t\n",
			hclString(a.Name), hclString(a.Prefix), a.IndexLogs, hclString(a.CompressionFormat), a.LifecycleState != client.ArchiveStateStopped)
		for _, f := range a.Filters.Conditions {
			fmt.Fprintf(&existing, "    filter {\n      field = %s\n      op = %s\n      value = %s\n    }\n", hclString(f.Field), hclString(f.Op), hclString(f.Value))
		}
		existing.WriteString("  }\n")
	}
	name := fmt.Sprintf("tf-acc-archive-%d", time.Now().UnixNano())
	cfg := func(value string, enabled bool) string {
		return `
resource "kloudfuse_archives" "test" {
` + existing.String() + `  archive {
    name    = "` + name + `"
    prefix  = "tf-acc"
    enabled = ` + fmt.Sprint(enabled) + `
    filter {
      field = "tf_acc_no_such_field"
      op    = "=="
      value = "` + value + `"
    }
  }
}
`
	}
	n := fmt.Sprint(len(original))
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		TerraformVersionChecks:   []tfversion.TerraformVersionCheck{tfversion.SkipBelow(tfversion.Version1_7_0)},
		Steps: []resource.TestStep{
			{
				Config: cfg("one", true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(archivesAddr, "managed", "true"),
					resource.TestCheckResourceAttr(archivesAddr, "archive."+n+".name", name),
					func(*terraform.State) error {
						code, resp := rawRequest(t, "POST", client.ArchivesPath+"/"+name+"/stop", nil)
						if code != 409 || !strings.Contains(resp, "managed_by_terraform") {
							return fmt.Errorf("a stop without the managed-by header: %d %s, want the lock's refusal", code, resp)
						}
						return nil
					},
				),
			},
			{Config: cfg("one", true), PlanOnly: true},
			{Config: cfg("two", false), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(archivesAddr, "archive."+n+".filter.0.value", "two"),
				resource.TestCheckResourceAttr(archivesAddr, "archive."+n+".enabled", "false"),
			)},
			{ResourceName: archivesAddr, ImportState: true, ImportStateId: "default", ImportStateVerify: true},
			{Config: `
removed {
  from = kloudfuse_archives.test
  lifecycle {
    destroy = false
  }
}
`},
		},
	})
}

// onSecondList changes the archives when the second list of the step is
// read: in an apply step the first is the plan's refresh and the second
// the apply's own read (Update's or Delete's), so fn runs between the
// plan and its apply.
func onSecondList(ums *fakeUMS, fn func(s *fakeArchives)) func() {
	return func() {
		ums.withArchives(func(s *fakeArchives) {
			s.lists, s.ops = 0, nil
			s.onList = func(n int, s *fakeArchives) {
				if n == 2 {
					fn(s)
					s.onList = nil
				}
			}
		})
	}
}

// An apply deletes only archives its plan showed: one created since the
// plan, or deleted and recreated with another prefix since, fails the apply
// before any change.
func TestArchives_UpdateRefusesChangesSincePlan(t *testing.T) {
	ums := newFakeUMS(t)
	both := archivesConfig(ums.URL(), archiveBlock("a", ""), archiveBlock("b", ""))
	onlyA := archivesConfig(ums.URL(), archiveBlock("a", ""))
	noChange := checkArchives(ums, func(s *fakeArchives) error {
		if len(s.ops) != 0 {
			return fmt.Errorf("ops = %q, want none", s.ops)
		}
		return nil
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: both, Check: expectArchives(ums, "a,b")},
			{
				// b is recreated under another prefix after the plan that
				// deletes b (with its old prefix).
				PreConfig: onSecondList(ums, func(s *fakeArchives) {
					s.list[s.index("b")].Prefix = "elsewhere"
				}),
				Config:      onlyA,
				ExpectError: regexp.MustCompile(`(?s)Archives changed since the plan.*"b"`),
			},
			{
				PreConfig: func() { ums.withArchives(func(s *fakeArchives) { s.onList = nil }) },
				Config:    both, PlanOnly: true, ExpectNonEmptyPlan: true, Check: noChange,
			},
			{Config: both, Check: checkArchives(ums, func(s *fakeArchives) error {
				if p := s.list[s.index("b")].Prefix; p != "" {
					return fmt.Errorf("b prefix = %q, want \"\" (recreated by the apply)", p)
				}
				return nil
			})},
			{
				// late is created after the plan.
				PreConfig:   onSecondList(ums, func(s *fakeArchives) { s.add("late", "") }),
				Config:      onlyA,
				ExpectError: regexp.MustCompile(`(?s)Archives changed since the plan.*"late"`),
			},
			{
				PreConfig: func() {
					ums.withArchives(func(s *fakeArchives) {
						if got := s.summary(); got != "a,b,late" || len(s.ops) != 0 {
							t.Fatalf("archives = %q, ops = %q after a refused apply", got, s.ops)
						}
					})
				},
				Config: onlyA, Check: expectArchives(ums, "a"),
			},
		},
	})
}

// Destroy deletes only the archives in its state: one created since the
// plan, or recreated with another prefix, is left in place.
func TestArchives_DestroyLeavesArchivesNotInState(t *testing.T) {
	ums := newFakeUMS(t)
	cfg := archivesConfig(ums.URL(), archiveBlock("a", ""), archiveBlock("b", ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			var err error
			ums.withArchives(func(s *fakeArchives) {
				if got := s.summary(); got != "b,late" || !slices.Equal(s.ops, []string{"delete a"}) {
					err = fmt.Errorf("archives = %q, ops = %q; want b,late left and only a deleted", got, s.ops)
				}
				if ums.markers[client.ManagedTypeArchiveConfig+"/"+client.ArchiveConfigMarkerName] {
					err = fmt.Errorf("marker still set after destroy")
				}
			})
			return err
		},
		Steps: []resource.TestStep{
			{Config: cfg, Check: expectArchives(ums, "a,b")},
			{
				PreConfig: onSecondList(ums, func(s *fakeArchives) {
					s.list[s.index("b")].Prefix = "elsewhere"
					s.add("late", "")
				}),
				Config:  cfg,
				Destroy: true,
			},
		},
	})
}

// Creating the resource changes no existing archive: one configured with
// other filters, settings or order fails the plan (and Create, should the
// plan's check be skipped); one configured exactly as it is is adopted.
func TestArchives_CreateRefusesChangingExisting(t *testing.T) {
	ums := newFakeUMS(t)
	ums.withArchives(func(s *fakeArchives) {
		s.add("a", "team/a")
		s.add("b", "")
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// a's filter differs.
				PreConfig:   func() { clearArchiveOps(ums) },
				Config:      archivesConfig(ums.URL(), archiveBlock("a", archiveA), archiveBlock("b", "")),
				ExpectError: regexp.MustCompile(`(?s)Archives exist that differ from the configuration.*configured\s+differently.*"a"`),
				Check:       expectArchiveOps(ums),
			},
			{
				// The order differs.
				Config:      archivesConfig(ums.URL(), archiveBlock("b", ""), archiveBlock("a", "    prefix = \"team/a\"\n")),
				ExpectError: regexp.MustCompile(`(?s)configured\s+differently.*would be changed`),
			},
			{
				// As they are, plus a new one: adopted, only c created.
				PreConfig: func() {
					ums.withArchives(func(s *fakeArchives) {
						if len(s.ops) != 0 {
							t.Fatalf("ops = %q after refused creates", s.ops)
						}
					})
				},
				Config: archivesConfig(ums.URL(), archiveBlock("a", "    prefix = \"team/a\"\n"), archiveBlock("b", ""), archiveBlock("c", "")),
				Check:  expectArchiveOps(ums, "create c@2"),
			},
		},
	})

	// Create checks again, in case the plan's check was skipped.
	c, err := client.New(client.Config{URL: ums.URL(), Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	r := &ArchivesResource{client: c}
	ums.withArchives(func(s *fakeArchives) {
		s.list = nil
		s.add("a", "team/a")
		s.add("b", "")
	})
	spec := func(name, prefix, compression string) archiveSpec {
		return archiveSpec{ArchiveCreate: client.ArchiveCreate{Name: name, Prefix: prefix, Filters: client.ArchiveFilters{Conditions: []client.ArchiveCondition{}}, IndexLogs: true, CompressionFormat: compression}, Enabled: true}
	}
	clearArchiveOps(ums)
	var diags diag.Diagnostics
	r.reconcile(context.Background(), []archiveSpec{spec("a", "team/a", "gzip"), spec("b", "", "zstd"), spec("c", "", "zstd")}, nil, &diags)
	if !diags.HasError() || !strings.Contains(diags.Errors()[0].Detail(), `would be changed: "a"`) {
		t.Errorf("diags %v, want a refusal naming \"a\" as changed", diags)
	}
	ums.withArchives(func(s *fakeArchives) {
		if len(s.ops) != 0 {
			t.Errorf("ops %q, want none", s.ops)
		}
	})
}
