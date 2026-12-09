package provider

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's scheduled searches: logs-query-service's getScheduledSearch,
// listScheduledSearches, createScheduledSearch, editScheduledSearch,
// deleteScheduledSearch, pauseScheduledSearch and resumeScheduledSearch,
// with its validation and messages, and the lock on every write
// (runScheduledSearchNow, which isn't locked, isn't served).

type fakeScheduledSearches struct {
	searches map[string]*client.ScheduledSearch
	// lastInput is the input variable of the last create or edit.
	lastInput map[string]any
	// writes counts the mutations that changed something.
	writes int
}

func scheduledSearchState(f *fakeUMS) *fakeScheduledSearches {
	return configState(f, "scheduled_search", func() *fakeScheduledSearches {
		return &fakeScheduledSearches{searches: map[string]*client.ScheduledSearch{}}
	})
}

// withScheduledSearches runs fn on the fake's scheduled searches, with f.mu held.
func (f *fakeUMS) withScheduledSearches(fn func(s *fakeScheduledSearches)) {
	f.withConfig(func() { fn(scheduledSearchState(f)) })
}

var (
	fakeScheduledNameRE  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9$_]*$`)
	fakeScheduledEmailRE = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
)

// fakeScheduledSearchOut renders a scheduled search as GraphQL does,
// contactPoint's union with its __typename.
func fakeScheduledSearchOut(s *client.ScheduledSearch) map[string]any {
	var threshold any
	if s.Threshold != nil {
		threshold = map[string]any{"operator": s.Threshold.Operator, "value": s.Threshold.Value}
	}
	var cp any
	switch {
	case s.ContactPoint.Email != nil:
		cp = map[string]any{"__typename": "EmailContactPoint", "recipients": s.ContactPoint.Email.Recipients}
	case s.ContactPoint.LookupTable != nil:
		cp = map[string]any{"__typename": "LookupTableContactPoint", "tableName": s.ContactPoint.LookupTable.TableName, "mode": s.ContactPoint.LookupTable.Mode}
	}
	return map[string]any{
		"name": s.Name, "query": s.Query, "timeRangeOffset": s.TimeRangeOffset, "schedule": s.Schedule,
		"threshold": threshold, "contactPoint": cp, "folderUid": s.FolderUID, "status": s.Status,
		"createdAt": s.CreatedAt.Format(time.RFC3339Nano), "createdBy": s.CreatedBy,
		"updatedAt": s.CreatedAt.Format(time.RFC3339Nano), "recentRuns": []any{},
	}
}

type fakeContactPointInput struct {
	Email *struct {
		Recipients []string `json:"recipients"`
	} `json:"email"`
	LookupTable *struct {
		TableName string `json:"tableName"`
		Mode      string `json:"mode"`
	} `json:"lookupTable"`
}

// contactPoint converts and checks a contact point input as
// contactPointFromInput and ValidateContactPoint do.
func (in *fakeContactPointInput) contactPoint() (client.ScheduledContactPoint, *configErr) {
	if in == nil {
		return client.ScheduledContactPoint{}, &configErr{msg: "contactPoint is required"}
	}
	if (in.Email != nil) == (in.LookupTable != nil) {
		return client.ScheduledContactPoint{}, &configErr{msg: "contactPoint requires exactly one of email or lookupTable"}
	}
	if in.Email != nil {
		return client.ScheduledContactPoint{Email: &client.ScheduledEmail{Recipients: in.Email.Recipients}}, nil
	}
	return client.ScheduledContactPoint{LookupTable: &client.ScheduledLookupTable{TableName: in.LookupTable.TableName, Mode: in.LookupTable.Mode}}, nil
}

func fakeValidateContactPoint(cp client.ScheduledContactPoint) *configErr {
	if e := cp.Email; e != nil {
		if len(e.Recipients) == 0 {
			return &configErr{msg: "at least one email recipient is required"}
		}
		for _, r := range e.Recipients {
			if !fakeScheduledEmailRE.MatchString(r) {
				return &configErr{msg: fmt.Sprintf("invalid email recipient %q", r)}
			}
		}
		return nil
	}
	l := cp.LookupTable
	if strings.TrimSpace(l.TableName) == "" {
		return &configErr{msg: "lookup table name must not be empty"}
	}
	if l.Mode != "MERGE" && l.Mode != "REPLACE" {
		return &configErr{msg: fmt.Sprintf("invalid lookup table mode %q", l.Mode)}
	}
	return nil
}

// fakeValidateSchedule checks the cron expression's shape (robfig/cron's
// field count) and the offset, as ValidateCronExpression and
// ValidateTimeRangeOffset do.
func fakeValidateSchedule(schedule, offset *string) *configErr {
	if schedule != nil {
		s := *schedule
		if strings.TrimSpace(s) == "" {
			return &configErr{msg: "schedule must not be empty"}
		}
		// robfig/cron takes a leading TZ=<zone> or CRON_TZ=<zone>.
		if strings.HasPrefix(s, "TZ=") || strings.HasPrefix(s, "CRON_TZ=") {
			zone, rest, ok := strings.Cut(s[strings.Index(s, "=")+1:], " ")
			if !ok {
				return &configErr{msg: "the real server panics on a time zone with no schedule"}
			}
			if _, err := time.LoadLocation(zone); err != nil {
				return &configErr{msg: fmt.Sprintf("invalid cron expression %q: provided bad location %s: %v", s, zone, err)}
			}
			s = strings.TrimSpace(rest)
		}
		if n := len(strings.Fields(s)); !strings.HasPrefix(s, "@") && n != 6 {
			return &configErr{msg: fmt.Sprintf("invalid cron expression %q: expected exactly 6 fields, found %d: %s", s, n, s)}
		}
	}
	if offset != nil {
		o := *offset
		if strings.TrimSpace(o) == "" {
			return &configErr{msg: "time range offset must not be empty"}
		}
		d, err := time.ParseDuration(o)
		if err != nil {
			return &configErr{msg: fmt.Sprintf("invalid time range offset %q: %s", o, err)}
		}
		if d <= 0 {
			return &configErr{msg: "time range offset must be positive, got " + o}
		}
	}
	return nil
}

func fakeValidateThreshold(t *client.ScheduledThreshold) *configErr {
	if t == nil {
		return nil
	}
	switch t.Operator {
	case "GT", "GTE", "LT", "LTE", "EQ":
		return nil
	}
	return &configErr{msg: fmt.Sprintf("invalid threshold operator %q", t.Operator)}
}

func fakeScheduledSearchNotFound(n string) *configErr {
	return &configErr{msg: fmt.Sprintf("Scheduled search %q does not exist", n)}
}

func init() {
	nameVar := func(vars map[string]any) string {
		var n string
		_ = decodeVar(vars, "name", &n)
		return n
	}
	registerLogsOp("getScheduledSearch", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := scheduledSearchState(f).searches[nameVar(vars)]
		if s == nil {
			return nil, nil
		}
		return fakeScheduledSearchOut(s), nil
	})
	registerLogsOp("listScheduledSearches", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		out := []any{}
		for _, s := range scheduledSearchState(f).searches {
			out = append(out, fakeScheduledSearchOut(s))
		}
		return out, nil
	})
	registerLogsOp("createScheduledSearch", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st := scheduledSearchState(f)
		var in struct {
			Name            string                     `json:"name"`
			Query           string                     `json:"query"`
			TimeRangeOffset string                     `json:"timeRangeOffset"`
			Schedule        string                     `json:"schedule"`
			Threshold       *client.ScheduledThreshold `json:"threshold"`
			ContactPoint    *fakeContactPointInput     `json:"contactPoint"`
			FolderUID       *string                    `json:"folderUid"`
		}
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		_ = decodeVar(vars, "input", &st.lastInput)
		if in.FolderUID == nil {
			return nil, &configErr{msg: "input.folderUid: must be defined"}
		}
		cp, e := in.ContactPoint.contactPoint()
		if e != nil {
			return nil, e
		}
		switch {
		case strings.TrimSpace(in.Name) == "":
			return nil, &configErr{msg: "name must not be empty"}
		case !fakeScheduledNameRE.MatchString(in.Name):
			return nil, &configErr{msg: "scheduled search names can only have (A-Z, a-z, 0-9), $, and _ after the first letter"}
		case strings.TrimSpace(in.Query) == "":
			return nil, &configErr{msg: "query must not be empty"}
		}
		if e := fakeValidateSchedule(&in.Schedule, &in.TimeRangeOffset); e != nil {
			return nil, e
		}
		if e := fakeValidateContactPoint(cp); e != nil {
			return nil, e
		}
		if e := fakeValidateThreshold(in.Threshold); e != nil {
			return nil, e
		}
		if e := f.logsLocked(client.ManagedTypeScheduledSearch, in.Name, terraform); e != nil {
			return nil, e
		}
		if st.searches[in.Name] != nil {
			return nil, &configErr{msg: fmt.Sprintf("scheduled search with name %q already exists", in.Name)}
		}
		s := &client.ScheduledSearch{
			Name: in.Name, Query: in.Query, TimeRangeOffset: in.TimeRangeOffset, Schedule: in.Schedule,
			Threshold: in.Threshold, ContactPoint: cp, FolderUID: strings.TrimSpace(*in.FolderUID),
			Status: client.ScheduledSearchActive, CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC),
			CreatedBy: "admin@example.com",
		}
		st.searches[s.Name] = s
		st.writes++
		return fakeScheduledSearchOut(s), nil
	})
	registerLogsOp("editScheduledSearch", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st := scheduledSearchState(f)
		var in struct {
			Name            string                     `json:"name"`
			Query           *string                    `json:"query"`
			TimeRangeOffset *string                    `json:"timeRangeOffset"`
			Schedule        *string                    `json:"schedule"`
			Threshold       *client.ScheduledThreshold `json:"threshold"`
			ClearThreshold  *bool                      `json:"clearThreshold"`
			ContactPoint    *fakeContactPointInput     `json:"contactPoint"`
			FolderUID       *string                    `json:"folderUid"`
		}
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		if e := f.logsLocked(client.ManagedTypeScheduledSearch, in.Name, terraform); e != nil {
			return nil, e
		}
		_ = decodeVar(vars, "input", &st.lastInput)
		cur := st.searches[in.Name]
		if cur == nil {
			return nil, fakeScheduledSearchNotFound(in.Name)
		}
		var cp *client.ScheduledContactPoint
		if in.ContactPoint != nil {
			c, e := in.ContactPoint.contactPoint()
			if e != nil {
				return nil, e
			}
			cp = &c
		}
		if e := fakeValidateThreshold(in.Threshold); e != nil {
			return nil, e
		}
		if cp != nil {
			if e := fakeValidateContactPoint(*cp); e != nil {
				return nil, e
			}
		}
		if e := fakeValidateSchedule(in.Schedule, in.TimeRangeOffset); e != nil {
			return nil, e
		}
		if in.Query != nil {
			cur.Query = *in.Query
		}
		if in.Schedule != nil {
			cur.Schedule = *in.Schedule
		}
		if in.TimeRangeOffset != nil {
			cur.TimeRangeOffset = *in.TimeRangeOffset
		}
		switch {
		case in.ClearThreshold != nil && *in.ClearThreshold:
			cur.Threshold = nil
		case in.Threshold != nil:
			cur.Threshold = in.Threshold
		}
		if cp != nil {
			cur.ContactPoint = *cp
		}
		if in.FolderUID != nil {
			cur.FolderUID = strings.TrimSpace(*in.FolderUID)
		}
		st.writes++
		return fakeScheduledSearchOut(cur), nil
	})
	registerLogsOp("deleteScheduledSearch", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		st := scheduledSearchState(f)
		n := nameVar(vars)
		if e := f.logsLocked(client.ManagedTypeScheduledSearch, n, terraform); e != nil {
			return nil, e
		}
		if st.searches[n] == nil {
			return false, nil
		}
		delete(st.searches, n)
		st.writes++
		return true, nil
	})
	setStatus := func(status string) configOp {
		return func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
			st := scheduledSearchState(f)
			n := nameVar(vars)
			if e := f.logsLocked(client.ManagedTypeScheduledSearch, n, terraform); e != nil {
				return nil, e
			}
			cur := st.searches[n]
			if cur == nil {
				return nil, fakeScheduledSearchNotFound(n)
			}
			cur.Status = status
			st.writes++
			return fakeScheduledSearchOut(cur), nil
		}
	}
	registerLogsOp("pauseScheduledSearch", setStatus(client.ScheduledSearchPaused))
	registerLogsOp("resumeScheduledSearch", setStatus(client.ScheduledSearchActive))
}
