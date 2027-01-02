package provider

import (
	"fmt"
	"sort"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's retention: config-mgmt-service's retentionPolicies /
// setRetentionPolicies / retentionPreview. Rows come from the chart (every
// stream's default class, 30 days; metrics' rollup too, 90 days); a save
// sets values only (a missing or retired row is refused), checks each row's
// expectedUpdatedAt, the lock, and, without confirm, whether a changed row
// needs a confirmation (below the 1-day floor, or every change while
// largeCut is set), as the preview gate does.

type fakeRetention struct {
	rows  map[string]*client.RetentionPolicy // by stream/class/resolution
	order []string
	clock int
	// largeCut makes every changed row need a confirmation (a large cut);
	// previewDown makes the save without confirm fail PREVIEW_UNAVAILABLE and
	// the preview fail.
	largeCut    bool
	previewDown bool
	// writes counts saves that wrote a row; lastRules and lastConfirm are the
	// last save's input; previews counts retentionPreview calls.
	writes      int
	calls       int
	lastRules   []client.RetentionPolicyUpdate
	lastConfirm bool
	previews    int
}

func retentionFakeKey(stream, class, resolution string) string {
	return stream + "/" + class + "/" + resolution
}

func (f *fakeUMS) retention() *fakeRetention {
	return configState(f, "retention", func() *fakeRetention {
		s := &fakeRetention{rows: map[string]*client.RetentionPolicy{}}
		for _, st := range client.ObjectStoreStreams {
			s.add(st, client.ObjectStoreDefaultClass, "", 30)
			if st == client.ObjectStoreStreamMetrics {
				s.add(st, client.ObjectStoreDefaultClass, client.ObjectStoreResolutionRollup, 90)
			}
		}
		return s
	})
}

// add inserts a row of days as the chart bootstrap would.
func (s *fakeRetention) add(stream, class, resolution string, days int64) *client.RetentionPolicy {
	s.clock++
	k := retentionFakeKey(stream, class, resolution)
	p := &client.RetentionPolicy{Stream: stream, Class: class, Name: class, IsDefault: class == client.ObjectStoreDefaultClass,
		Resolution: resolution, Value: days, Unit: "DAYS", UpdatedBy: "chart",
		UpdatedAt: fmt.Sprintf("2026-12-20T10:00:%02d.000001Z", s.clock)}
	if _, ok := s.rows[k]; !ok {
		s.order = append(s.order, k)
	}
	s.rows[k] = p
	return p
}

// row returns a stored row, or nil.
func (s *fakeRetention) row(stream, class, resolution string) *client.RetentionPolicy {
	return s.rows[retentionFakeKey(stream, class, resolution)]
}

// saveAs sets a row's value as a save on the page would.
func (s *fakeRetention) saveAs(stream, class, resolution string, value int64, unit, by string) {
	p := s.row(stream, class, resolution)
	s.clock++
	p.Value, p.Unit, p.Confirmed, p.UpdatedBy = value, unit, false, by
	p.UpdatedAt = fmt.Sprintf("2026-12-20T10:00:%02d.000001Z", s.clock)
}

// stored is a stream's rows as "class/resolution=value unit[*]" (* when
// confirmed), by class then resolution.
func (s *fakeRetention) stored(stream string) string {
	var out []string
	for _, p := range s.list(stream) {
		v := fmt.Sprintf("%s/%s=%d %s", p.Class, p.Resolution, p.Value, p.Unit)
		if p.Confirmed {
			v += "*"
		}
		out = append(out, v)
	}
	return strings.Join(out, ", ")
}

func (s *fakeRetention) list(stream string) []client.RetentionPolicy {
	var out []client.RetentionPolicy
	for _, k := range s.order {
		p := s.rows[k]
		if stream == "" || p.Stream == stream {
			out = append(out, *p)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Stream != out[j].Stream {
			return streamIndex(out[i].Stream) < streamIndex(out[j].Stream)
		}
		if out[i].Class != out[j].Class {
			return out[i].Class < out[j].Class
		}
		return out[i].Resolution < out[j].Resolution
	})
	return out
}

func streamIndex(stream string) int {
	for i, s := range client.ObjectStoreStreams {
		if s == stream {
			return i
		}
	}
	return -1
}

var fakeRetentionUnitSeconds = map[string]int64{
	"SECONDS": 1, "MINUTES": 60, "HOURS": 3600, "DAYS": 86400, "WEEKS": 7 * 86400, "MONTHS": 30 * 86400, "YEARS": 365 * 86400,
}

// needsConfirmation is the fake guard: below the 1-day floor, or a large cut.
func (s *fakeRetention) needsConfirmation(value int64, unit string) (belowFloor, largeCut bool) {
	return value*fakeRetentionUnitSeconds[unit] < 86400, s.largeCut
}

func init() {
	registerConfigOp("retentionPolicies", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		var stream string
		_ = decodeVar(vars, "stream", &stream)
		out := f.retention().list(stream)
		if out == nil {
			out = []client.RetentionPolicy{}
		}
		return out, nil
	})
	registerConfigOp("setRetentionPolicies", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.retention()
		s.calls++
		var in []client.RetentionPolicyUpdate
		var confirm bool
		if err := decodeVar(vars, "rules", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		_ = decodeVar(vars, "confirm", &confirm)
		s.lastRules, s.lastConfirm = in, confirm
		if len(in) == 0 {
			return nil, &configErr{msg: "give at least one rule"}
		}
		for _, u := range in {
			if gerr := f.configLocked(client.ManagedTypeRetentionPolicy, strings.ToLower(u.Stream), terraform); gerr != nil {
				return nil, gerr
			}
		}
		var needing []string
		for _, u := range in {
			p := s.row(u.Stream, u.Class, u.Resolution)
			name := strings.ToLower(u.Stream) + "/" + u.Class + "/" + u.Resolution
			switch {
			case p == nil:
				return nil, &configErr{msg: fmt.Sprintf("no retention policy %s", name)}
			case p.Retired:
				return nil, &configErr{msg: fmt.Sprintf("retention policy %s is retired", name)}
			case u.Value <= 0 || fakeRetentionUnitSeconds[u.Unit] == 0:
				return nil, &configErr{msg: fmt.Sprintf("%s: bad retention %d %s", name, u.Value, u.Unit)}
			case u.ExpectedUpdatedAt != nil && *u.ExpectedUpdatedAt != p.UpdatedAt:
				return nil, &configErr{msg: fmt.Sprintf("retention policy %s was changed by %s at %s", name, p.UpdatedBy, p.UpdatedAt), code: "CONFLICT"}
			}
			if p.Value == u.Value && p.Unit == u.Unit {
				continue
			}
			if below, large := s.needsConfirmation(u.Value, u.Unit); below || large {
				reason := " is below the retention floor"
				if !below {
					reason = " deletes a large part of kf_logs_REALTIME"
				}
				needing = append(needing, name+reason)
			}
		}
		if !confirm && s.previewDown {
			return nil, &configErr{msg: "cannot tell whether the change needs a confirmation: controller down; show retentionPreview and save with confirm: true",
				code: client.RetentionCodePreviewUnavailable}
		}
		if !confirm && len(needing) > 0 {
			return nil, &configErr{msg: "the change needs a confirmation (" + strings.Join(needing, "; ") +
				"): show retentionPreview and save with confirm: true", code: client.RetentionCodeConfirmationNeeded}
		}
		out := make([]client.RetentionPolicy, 0, len(in))
		for _, u := range in {
			p := s.row(u.Stream, u.Class, u.Resolution)
			if p.Value != u.Value || p.Unit != u.Unit || (confirm && !p.Confirmed) {
				s.writes++
				s.saveAs(u.Stream, u.Class, u.Resolution, u.Value, u.Unit, "terraform@example.com")
				p.Confirmed = confirm
			}
			out = append(out, *p)
		}
		return out, nil
	})
	registerConfigOp("retentionPreview", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := f.retention()
		s.previews++
		if s.previewDown {
			return nil, &configErr{msg: "the Pinot controller cannot compute the retention preview now"}
		}
		var in []client.RetentionRule
		if err := decodeVar(vars, "rules", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		p := client.RetentionPreview{Added: client.RetentionPreviewDelta{Segments: 42, Bytes: 3 << 30}, Runs: 3, DeferredSegments: 12,
			Rules: []client.RetentionPreviewRule{}}
		for _, r := range in {
			below, large := s.needsConfirmation(r.Value, r.Unit)
			rule := client.RetentionPreviewRule{Stream: r.Stream, Class: r.Class, Resolution: r.Resolution, BelowFloor: below,
				LargeCutTables: []string{}, ConfirmationNeeded: below || large}
			if large {
				rule.LargeCutTables = []string{"kf_logs_REALTIME"}
			}
			p.ConfirmationNeeded = p.ConfirmationNeeded || rule.ConfirmationNeeded
			p.Rules = append(p.Rules, rule)
		}
		return p, nil
	})
}
