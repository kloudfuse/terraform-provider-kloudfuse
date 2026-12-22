package provider

import (
	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's derived metrics: config-mgmt-service's getDerivedMetric,
// createDerivedMetric, updateDerivedMetric, deleteDerivedMetric,
// pauseDerivedMetric and resumeDerivedMetric, with the lock on every write
// but create.

type fakeDerivedMetrics struct {
	metrics map[string]*client.DerivedMetric
	// lastInput is the input variable of the last create or update.
	lastInput map[string]any
	// writes counts the mutations that changed something.
	writes int
}

func derivedMetricState(f *fakeUMS) *fakeDerivedMetrics {
	return configState(f, "derived_metric", func() *fakeDerivedMetrics {
		return &fakeDerivedMetrics{metrics: map[string]*client.DerivedMetric{}}
	})
}

// withDerivedMetrics runs fn on the fake's derived metrics, with f.mu held.
func (f *fakeUMS) withDerivedMetrics(fn func(s *fakeDerivedMetrics)) {
	f.withConfig(func() { fn(derivedMetricState(f)) })
}

func init() {
	name := func(vars map[string]any) string {
		var n string
		_ = decodeVar(vars, "outputMetricName", &n)
		return n
	}
	notFound := func(n string) *configErr {
		return &configErr{msg: "derived metric '" + n + "' not found"}
	}
	registerConfigOp("getDerivedMetric", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		dm := derivedMetricState(f).metrics[name(vars)]
		if dm == nil {
			return nil, nil
		}
		return dm, nil
	})
	registerConfigOp("listDerivedMetrics", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		s := derivedMetricState(f)
		items := []any{}
		for _, n := range sortedKeys(s.metrics) {
			items = append(items, s.metrics[n])
		}
		return map[string]any{"items": items, "total": len(items)}, nil
	})
	registerConfigOp("createDerivedMetric", func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		s := derivedMetricState(f)
		var in struct {
			OutputMetricName string  `json:"outputMetricName"`
			Expression       string  `json:"expression"`
			Interval         *string `json:"interval"`
			FolderID         *string `json:"folderId"`
		}
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		_ = decodeVar(vars, "input", &s.lastInput)
		if in.FolderID == nil {
			return nil, &configErr{msg: "input.folderId: must be defined"}
		}
		if s.metrics[in.OutputMetricName] != nil {
			return nil, &configErr{msg: "derived metric with outputMetricName '" + in.OutputMetricName + "' already exists"}
		}
		interval := "1m"
		if in.Interval != nil {
			interval = *in.Interval
		}
		dm := &client.DerivedMetric{OutputMetricName: in.OutputMetricName, Expression: in.Expression, Interval: interval, Enabled: true, FolderID: *in.FolderID}
		s.metrics[dm.OutputMetricName] = dm
		s.writes++
		return dm, nil
	})
	registerConfigOp("updateDerivedMetric", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := derivedMetricState(f)
		n := name(vars)
		if e := f.configLocked(client.ManagedTypeDerivedMetric, n, terraform); e != nil {
			return nil, e
		}
		var in client.UpdateDerivedMetricInput
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, &configErr{msg: err.Error()}
		}
		_ = decodeVar(vars, "input", &s.lastInput)
		cur := s.metrics[n]
		if cur == nil {
			return nil, notFound(n)
		}
		cur.Expression, cur.Interval, cur.FolderID = in.Expression, in.Interval, in.FolderID
		s.writes++
		return cur, nil
	})
	registerConfigOp("deleteDerivedMetric", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := derivedMetricState(f)
		n := name(vars)
		if e := f.configLocked(client.ManagedTypeDerivedMetric, n, terraform); e != nil {
			return nil, e
		}
		if s.metrics[n] == nil {
			return false, nil
		}
		delete(s.metrics, n)
		s.writes++
		return true, nil
	})
	setEnabled := func(enabled bool) configOp {
		return func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
			s := derivedMetricState(f)
			n := name(vars)
			if e := f.configLocked(client.ManagedTypeDerivedMetric, n, terraform); e != nil {
				return nil, e
			}
			cur := s.metrics[n]
			if cur == nil {
				return nil, notFound(n)
			}
			cur.Enabled = enabled
			s.writes++
			return cur, nil
		}
	}
	registerConfigOp("pauseDerivedMetric", setEnabled(false))
	registerConfigOp("resumeDerivedMetric", setEnabled(true))
}
