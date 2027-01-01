package provider

import (
	"fmt"
	"sort"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's Tiered Storage: config-mgmt-service's objectStoreTiering /
// setObjectStoreTiering (defaults for a stream without a stored tiering,
// validation, the disabled-stream rule, expectNew / expectedUpdatedAt, a
// no-change save writing nothing, the lock) and objectStoreCache /
// setObjectStoreCachePercent (the controller's bounds, null resetting to
// the default, the lock).

type fakeTieredStorage struct {
	// stored is the saved tierings by stream; a stream without one reads as
	// the defaults.
	stored map[string]*client.ObjectStoreTiering
	// disabled streams have object store off (enabled false).
	disabled map[string]bool
	// tieringWrites counts saves that wrote; lastInput is the last input.
	tieringWrites int
	lastInput     *client.ObjectStoreTieringInput
	clock         int

	percent     *float64
	cacheWrites int
	// lockedAtLastRead is whether the cache carried the lock at the last
	// objectStoreCache read; lockedAtReadBeforeWrite is that value at the
	// last write.
	lockedAtLastRead        bool
	lockedAtReadBeforeWrite bool
}

func (f *fakeUMS) tieredStorage() *fakeTieredStorage {
	return configState(f, "tieredStorage", func() *fakeTieredStorage {
		return &fakeTieredStorage{stored: map[string]*client.ObjectStoreTiering{}, disabled: map[string]bool{}}
	})
}

// tiering is a stream's tiering as objectStoreTiering returns it.
func (s *fakeTieredStorage) tiering(stream string) client.ObjectStoreTiering {
	t := client.ObjectStoreTiering{Stream: stream, MaxTasks: 4, Rules: []client.ObjectStoreTierRule{}}
	if st := s.stored[stream]; st != nil {
		t = *st
		t.Rules = append([]client.ObjectStoreTierRule{}, st.Rules...)
	}
	t.Enabled = !s.disabled[stream]
	return t
}

// save stores a tiering as a UI save would, bumping updatedAt.
func (s *fakeTieredStorage) save(t client.ObjectStoreTiering, by string) {
	s.clock++
	at := fmt.Sprintf("2026-12-16T10:00:%02d.000001Z", s.clock)
	t.UpdatedAt, t.UpdatedBy = &at, &by
	if t.Rules == nil {
		t.Rules = []client.ObjectStoreTierRule{}
	}
	sortTierRules(t.Rules)
	s.stored[t.Stream] = &t
}

func sortTierRules(rules []client.ObjectStoreTierRule) {
	sort.Slice(rules, func(i, j int) bool {
		if rules[i].Class != rules[j].Class {
			return rules[i].Class < rules[j].Class
		}
		return rules[i].Resolution < rules[j].Resolution
	})
}

// fakeAgeUnits maps the spellings config-mgmt-service accepts to the stored
// unit.
var fakeAgeUnits = map[string]string{
	"seconds": "SECONDS", "second": "SECONDS", "minutes": "MINUTES", "minute": "MINUTES",
	"hours": "HOURS", "hour": "HOURS", "days": "DAYS", "day": "DAYS", "weeks": "WEEKS", "week": "WEEKS",
	"months": "MONTHS", "month": "MONTHS", "years": "YEARS", "year": "YEARS",
}

func age(v int64, unit string) *client.ObjectStoreAge {
	return &client.ObjectStoreAge{Value: v, Unit: unit}
}

// normalizeTierRules checks rules as config-mgmt-service's
// NormalizeObjectStoreTierRules does, and returns them stored and sorted.
func normalizeTierRules(stream string, in []client.ObjectStoreTierRule) ([]client.ObjectStoreTierRule, *configErr) {
	out := make([]client.ObjectStoreTierRule, 0, len(in))
	seen := map[[2]string]bool{}
	for _, r := range in {
		if r.Class != client.ObjectStoreDefaultClass {
			return nil, &configErr{msg: fmt.Sprintf("unknown class %q: the classes are %s", r.Class, client.ObjectStoreDefaultClass)}
		}
		if r.Resolution != "" {
			if stream != client.ObjectStoreStreamMetrics {
				return nil, &configErr{msg: fmt.Sprintf("class %s: only metrics rules take a resolution, got %q", r.Class, r.Resolution)}
			}
			if !tierResolutionPattern.MatchString(r.Resolution) {
				return nil, &configErr{msg: fmt.Sprintf("resolution %q is neither rollup nor a resolution in seconds", r.Resolution)}
			}
		}
		k := [2]string{r.Class, r.Resolution}
		if seen[k] {
			return nil, &configErr{msg: fmt.Sprintf("class %s resolution %q has two rules", r.Class, r.Resolution)}
		}
		seen[k] = true
		if r.ObjectStoreAfter != nil {
			unit, ok := fakeAgeUnits[strings.ToLower(r.ObjectStoreAfter.Unit)]
			if !ok || r.ObjectStoreAfter.Value < 0 {
				return nil, &configErr{msg: fmt.Sprintf("bad objectStoreAfter %+v", *r.ObjectStoreAfter)}
			}
			r.ObjectStoreAfter = age(r.ObjectStoreAfter.Value, unit)
		}
		out = append(out, r)
	}
	sortTierRules(out)
	return out, nil
}

func init() {
	registerConfigOp("objectStoreTiering", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		s := f.tieredStorage()
		var out []client.ObjectStoreTiering
		for _, st := range client.ObjectStoreStreams {
			out = append(out, s.tiering(st))
		}
		return out, nil
	})
	registerConfigOp("setObjectStoreTiering", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.tieredStorage()
		var in client.ObjectStoreTieringInput
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		s.lastInput = &in
		valid := false
		for _, st := range client.ObjectStoreStreams {
			valid = valid || st == in.Stream
		}
		if !valid {
			return nil, &configErr{msg: fmt.Sprintf("unknown object store stream %q", in.Stream)}
		}
		if gerr := f.configLocked(client.ManagedTypeObjectStorePolicy, strings.ToLower(in.Stream), terraform); gerr != nil {
			return nil, gerr
		}
		if in.MaxTasks < 1 {
			return nil, &configErr{msg: "maxTasks must be at least 1"}
		}
		rules, gerr := normalizeTierRules(in.Stream, in.Rules)
		if gerr != nil {
			return nil, gerr
		}
		in.Rules = rules
		if in.ExpectedUpdatedAt != nil && in.ExpectNew != nil && *in.ExpectNew {
			return nil, &configErr{msg: "give expectedUpdatedAt or expectNew, not both"}
		}
		stored := s.stored[in.Stream]
		if in.ExpectNew != nil && *in.ExpectNew && stored != nil {
			return nil, &configErr{msg: "the tiering was saved by someone else", code: "CONFLICT"}
		}
		if in.ExpectedUpdatedAt != nil && (stored == nil || stored.UpdatedAt == nil || *stored.UpdatedAt != *in.ExpectedUpdatedAt) {
			return nil, &configErr{msg: "the tiering was saved by someone else since it was loaded", code: "CONFLICT"}
		}
		cur := s.tiering(in.Stream)
		unchanged := stored != nil && sameTiering(&cur, in)
		if s.disabled[in.Stream] && tieringCanMove(in) && !unchanged {
			return nil, &configErr{msg: fmt.Sprintf("object store is not enabled for stream %s", in.Stream)}
		}
		if unchanged {
			return cur, nil
		}
		s.tieringWrites++
		s.save(client.ObjectStoreTiering{Stream: in.Stream, MaxTasks: in.MaxTasks, Paused: in.Paused, Rules: in.Rules},
			"terraform@example.com")
		return s.tiering(in.Stream), nil
	})
	registerConfigOp("objectStoreCache", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		s := f.tieredStorage()
		s.lockedAtLastRead = f.markers[client.ManagedTypeObjectStoreCache+"/"+client.ObjectStoreCacheMarkerName]
		return s.cache(), nil
	})
	registerConfigOp("setObjectStoreCachePercent", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.tieredStorage()
		if gerr := f.configLocked(client.ManagedTypeObjectStoreCache, client.ObjectStoreCacheMarkerName, terraform); gerr != nil {
			return nil, gerr
		}
		var p *float64
		if err := decodeVar(vars, "percent", &p); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		if p != nil && (*p < 1 || *p > 50) {
			return nil, &configErr{msg: fmt.Sprintf("percent must be between 1 and 50, got %g", *p)}
		}
		s.cacheWrites++
		s.lockedAtReadBeforeWrite = s.lockedAtLastRead
		s.percent = p
		return s.cache(), nil
	})
}

func (s *fakeTieredStorage) cache() client.ObjectStoreCache {
	return client.ObjectStoreCache{
		Percent: s.percent, DefaultPercent: 10, MinPercent: 1, MaxPercent: 50,
		Servers: []client.ObjectStoreServerCache{
			{InstanceID: "Server_pinot-server-0", Enabled: true, RequestedPercent: 10, CacheBytes: 1 << 30, MaxCacheBytes: 2 << 30},
		},
		Unreachable: []string{},
	}
}
