package provider

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's scheduled views: logs-query-service's getScheduledView,
// createScheduledView, editScheduledView, deleteScheduledView,
// pauseScheduledView, resumeScheduledView and stopScheduledView, with its
// validation and messages, and the lock on every write. As in
// logs-query-service, delete, pause and stop of a missing view answer true;
// edit and resume refuse.

type fakeScheduledView struct {
	name, query, folder string
	start, created      time.Time
	active              bool
	state               string
}

type fakeScheduledViews struct {
	views map[string]*fakeScheduledView
	// lastCreate is the variables of the last create.
	lastCreate map[string]any
	// noFolderMapping makes editScheduledView answer true without moving
	// the view (as before logs-query-service#1041 with folder mapping off),
	// to exercise the provider's check that a move took.
	noFolderMapping bool
	// writes counts the mutations that changed something.
	writes int
}

func scheduledViewState(f *fakeUMS) *fakeScheduledViews {
	return configState(f, "scheduled_view", func() *fakeScheduledViews {
		return &fakeScheduledViews{views: map[string]*fakeScheduledView{}}
	})
}

// withScheduledViews runs fn on the fake's scheduled views, with f.mu held.
func (f *fakeUMS) withScheduledViews(fn func(s *fakeScheduledViews)) {
	f.withConfig(func() { fn(scheduledViewState(f)) })
}

// fakeViewAggregationRE stands in for the parser's AggregatePipelineOperator check.
var fakeViewAggregationRE = regexp.MustCompile(`\|\s*(count|count_unique|sum|avg|min|max|percentile|stddev)\b`)

func fakeScheduledViewOut(v *fakeScheduledView) map[string]any {
	return map[string]any{
		"Name": v.name, "FuseQlQuery": v.query, "StartTime": v.start.Format(time.RFC3339Nano),
		"Created": v.created.Format(time.RFC3339Nano), "Active": v.active, "FolderUid": v.folder,
		"IntervalSeconds": 60, "RetentionTime": 30, "RetentionUnit": "days",
		"Status": map[string]any{"State": v.state},
	}
}

func init() {
	nameVar := func(vars map[string]any) string {
		var n string
		_ = decodeVar(vars, "viewName", &n)
		return n
	}
	registerLogsOp("getScheduledView", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		v := scheduledViewState(f).views[nameVar(vars)]
		if v == nil {
			return nil, nil
		}
		return fakeScheduledViewOut(v), nil
	})
	registerLogsOp("getScheduledViews", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		st := scheduledViewState(f)
		out := []any{}
		for _, n := range sortedKeys(st.views) {
			out = append(out, fakeScheduledViewOut(st.views[n]))
		}
		return out, nil
	})
	registerLogsOp("createScheduledView", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st := scheduledViewState(f)
		var in struct {
			ViewName    string  `json:"viewName"`
			FuseQlQuery string  `json:"fuseQlQuery"`
			FolderUID   *string `json:"folderUid"`
			StartTime   *string `json:"startTime"`
		}
		_ = decodeVar(map[string]any{"v": vars}, "v", &in)
		st.lastCreate = vars
		if !fakeScheduledNameRE.MatchString(in.ViewName) {
			return nil, &configErr{msg: "view names can only have (A-Z, a-z, 0-9), $, and _ after the first letter"}
		}
		if !strings.Contains(in.FuseQlQuery, "|") {
			return nil, &configErr{msg: "view expression must be a multi-stage pipeline query"}
		}
		if !fakeViewAggregationRE.MatchString(in.FuseQlQuery) {
			return nil, &configErr{msg: "view expression needs to have an aggregation"}
		}
		// The lock is checked after ValidateViewDefinition.
		if e := f.logsLocked(client.ManagedTypeScheduledView, in.ViewName, terraform); e != nil {
			return nil, e
		}
		if st.views[in.ViewName] != nil {
			return nil, &configErr{msg: fmt.Sprintf("scheduled view with name %q already exists", in.ViewName)}
		}
		now := time.Date(2026, 12, 2, 8, 30, 0, 654321000, time.UTC)
		v := &fakeScheduledView{name: in.ViewName, query: in.FuseQlQuery, start: now, created: now, active: true, state: "running"}
		if in.FolderUID != nil {
			v.folder = *in.FolderUID
		}
		if in.StartTime != nil {
			t, err := time.Parse(time.RFC3339Nano, *in.StartTime)
			if err != nil {
				return nil, &configErr{msg: "startTime: " + err.Error()}
			}
			// Postgres keeps microseconds, and answers in UTC.
			v.start = t.UTC().Truncate(time.Microsecond)
		}
		st.views[v.name] = v
		st.writes++
		return true, nil
	})
	registerLogsOp("editScheduledView", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st := scheduledViewState(f)
		n := nameVar(vars)
		if e := f.logsLocked(client.ManagedTypeScheduledView, n, terraform); e != nil {
			return nil, e
		}
		var info struct {
			NewFolderUID *string `json:"newFolderUid"`
		}
		_ = decodeVar(vars, "editInfo", &info)
		v := st.views[n]
		if v == nil {
			return nil, &configErr{msg: fmt.Sprintf("Scheduled view %q does not exist", n)}
		}
		if info.NewFolderUID != nil && !st.noFolderMapping {
			v.folder = strings.TrimSpace(*info.NewFolderUID)
			st.writes++
		}
		return true, nil
	})
	registerLogsOp("deleteScheduledView", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st := scheduledViewState(f)
		n := nameVar(vars)
		if e := f.logsLocked(client.ManagedTypeScheduledView, n, terraform); e != nil {
			return nil, e
		}
		if st.views[n] != nil {
			delete(st.views, n)
			st.writes++
		}
		return true, nil
	})
	setState := func(active bool, state string) configOp {
		return func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
			st := scheduledViewState(f)
			n := nameVar(vars)
			if e := f.logsLocked(client.ManagedTypeScheduledView, n, terraform); e != nil {
				return nil, e
			}
			v := st.views[n]
			if v == nil {
				if active {
					return nil, &configErr{msg: fmt.Sprintf("Scheduled view %q does not exist", n)}
				}
				return true, nil
			}
			v.active, v.state = active, state
			st.writes++
			return true, nil
		}
	}
	registerLogsOp("pauseScheduledView", setState(false, "paused"))
	registerLogsOp("resumeScheduledView", setState(true, "running"))
	registerLogsOp("stopScheduledView", setState(false, "stopped"))
}
