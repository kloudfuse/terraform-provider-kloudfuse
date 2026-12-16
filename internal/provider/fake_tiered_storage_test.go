package provider

import (
	"fmt"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's Tiered Storage: config-mgmt-service's objectStorePolicies /
// setObjectStorePolicy (defaults for a stream without a stored policy,
// validation, the disabled-stream rule, expectNew / expectedUpdatedAt, a
// no-change save writing nothing, the lock) and objectStoreCache /
// setObjectStoreCachePercent (the controller's bounds, null resetting to
// the default, the lock).

type fakeTieredStorage struct {
	// stored is the saved policies by stream; a stream without one reads as
	// the defaults.
	stored map[string]*client.ObjectStorePolicy
	// disabled streams have object store off (enabled false).
	disabled map[string]bool
	// policyWrites counts saves that wrote.
	policyWrites int
	clock        int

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
		return &fakeTieredStorage{stored: map[string]*client.ObjectStorePolicy{}, disabled: map[string]bool{}}
	})
}

// policy is a stream's policy as objectStorePolicies returns it.
func (s *fakeTieredStorage) policy(stream string) client.ObjectStorePolicy {
	p := client.ObjectStorePolicy{Stream: stream, MinAge: "7d", MaxTasks: 4, QueryUseObjectStore: true}
	if st := s.stored[stream]; st != nil {
		p = *st
	}
	p.Enabled = !s.disabled[stream]
	return p
}

// save stores a policy as a UI save would, bumping updatedAt.
func (s *fakeTieredStorage) save(p client.ObjectStorePolicy, by string) {
	s.clock++
	at := fmt.Sprintf("2026-12-16T10:00:%02d.000001Z", s.clock)
	p.UpdatedAt, p.UpdatedBy = &at, &by
	s.stored[p.Stream] = &p
}

func strPtr(s string) *string { return &s }

func init() {
	registerConfigOp("objectStorePolicies", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		s := f.tieredStorage()
		var out []client.ObjectStorePolicy
		for _, st := range client.ObjectStoreStreams {
			out = append(out, s.policy(st))
		}
		return out, nil
	})
	registerConfigOp("setObjectStorePolicy", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := f.tieredStorage()
		var in client.ObjectStorePolicyInput
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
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
		lo, ok := parsePeriod(in.MinAge)
		if !ok || lo <= 0 {
			return nil, &configErr{msg: fmt.Sprintf("minAge %q is not a period greater than zero", in.MinAge)}
		}
		if in.MaxAge != nil {
			if hi, ok := parsePeriod(*in.MaxAge); !ok || hi <= lo {
				return nil, &configErr{msg: fmt.Sprintf("maxAge %q must be greater than minAge %q", *in.MaxAge, in.MinAge)}
			}
		}
		if in.MaxTasks < 1 {
			return nil, &configErr{msg: "maxTasks must be at least 1"}
		}
		if in.ExpectedUpdatedAt != nil && in.ExpectNew != nil && *in.ExpectNew {
			return nil, &configErr{msg: "give expectedUpdatedAt or expectNew, not both"}
		}
		stored := s.stored[in.Stream]
		if in.ExpectNew != nil && *in.ExpectNew && stored != nil {
			return nil, &configErr{msg: "the policy was saved by someone else", code: "CONFLICT"}
		}
		if in.ExpectedUpdatedAt != nil && (stored == nil || stored.UpdatedAt == nil || *stored.UpdatedAt != *in.ExpectedUpdatedAt) {
			return nil, &configErr{msg: "the policy was saved by someone else since it was loaded", code: "CONFLICT"}
		}
		cur := s.policy(in.Stream)
		unchanged := stored != nil && samePolicy(&cur, in)
		if s.disabled[in.Stream] && in.TargetMode != nil && !in.Paused && !unchanged {
			return nil, &configErr{msg: fmt.Sprintf("object store is not enabled for stream %s", in.Stream)}
		}
		if unchanged {
			return cur, nil
		}
		s.policyWrites++
		s.save(client.ObjectStorePolicy{Stream: in.Stream, TargetMode: in.TargetMode, MinAge: in.MinAge, MaxAge: in.MaxAge,
			MaxTasks: in.MaxTasks, Paused: in.Paused, QueryUseObjectStore: in.QueryUseObjectStore}, "terraform@example.com")
		return s.policy(in.Stream), nil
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
