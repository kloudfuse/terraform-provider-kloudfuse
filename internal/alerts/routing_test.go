package alerts

import (
	"strings"
	"testing"
)

var testDS = Datasource{UID: "ds", Type: "prometheus", MinStepSecs: 15}

func thresholdSpec() Spec {
	f := 90.0
	return Spec{UID: "u", Title: "t", FolderUID: "f", Stream: Metrics{Query: "m"}, Condition: Condition{Threshold: &f}}
}

// A direct receiver and missingSeriesEvalsToResolve are written, read back
// and compared; Grafana's default reads back as unset.
func TestNotificationSettings_RoundTrip(t *testing.T) {
	s := thresholdSpec()
	s.ContactPoints = []string{"oncall"}
	s.NotificationSettings = &NotificationSettings{Receiver: "pager", GroupBy: []string{"alertname"}, RepeatInterval: "4h"}
	s.MissingSeriesEvalsToResolve = ptr(int64(5))
	main, _, err := BuildRules(s, testDS)
	if err != nil {
		t.Fatal(err)
	}
	if main.NotificationSettings == nil || main.NotificationSettings.Receiver != "pager" || *main.MissingSeriesEvalsToResolve != 5 {
		t.Fatalf("not written: %+v %v", main.NotificationSettings, main.MissingSeriesEvalsToResolve)
	}
	got, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	if got.NotificationSettings == nil || got.NotificationSettings.RepeatInterval != "4h" || got.MissingSeriesEvalsToResolve == nil || *got.MissingSeriesEvalsToResolve != 5 {
		t.Errorf("read back %+v %v", got.NotificationSettings, got.MissingSeriesEvalsToResolve)
	}
	// Grafana changed either: drift.
	edited := main
	edited.NotificationSettings = &NotificationSettings{Receiver: "other"}
	edited.MissingSeriesEvalsToResolve = nil
	d := strings.Join(Diff(main, edited), "\n")
	if !strings.Contains(d, "notification_settings") || !strings.Contains(d, "missingSeriesEvalsToResolve: want 5, have 2") {
		t.Errorf("diff = %s", d)
	}
	// Unset is written as nothing, and Grafana's 2 reads back as unset.
	plain, _, _ := BuildRules(thresholdSpec(), testDS)
	if plain.MissingSeriesEvalsToResolve != nil || plain.NotificationSettings != nil {
		t.Errorf("unset written: %+v", plain)
	}
	plain.MissingSeriesEvalsToResolve = ptr(int64(DefaultMissingSeriesEvalsToResolve))
	if d := Diff(buildMain(t, thresholdSpec()), plain); len(d) > 0 {
		t.Errorf("default drifts: %v", d)
	}
	if got, _ := FromRules(plain, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15}); got.MissingSeriesEvalsToResolve != nil {
		t.Errorf("default imported as %d", *got.MissingSeriesEvalsToResolve)
	}
}

func buildMain(t *testing.T, s Spec) Rule {
	t.Helper()
	main, _, err := BuildRules(s, testDS)
	if err != nil {
		t.Fatal(err)
	}
	return main
}

// The warning keeps the parent's direct receiver only while it routes
// there too (firebird's buildWarningPayload).
func TestNotificationSettings_Warning(t *testing.T) {
	s := thresholdSpec()
	s.NotificationSettings = &NotificationSettings{Receiver: "pager"}
	s.Warning = &Warning{Threshold: 50}
	_, w, _ := BuildRules(s, testDS)
	if w.NotificationSettings == nil || w.NotificationSettings.Receiver != "pager" {
		t.Errorf("inherited: %+v", w.NotificationSettings)
	}
	s.Warning.ContactPoints = []string{"pager"}
	_, w, _ = BuildRules(s, testDS)
	if w.NotificationSettings == nil || w.Labels["pager"] != "" {
		t.Errorf("same receiver: %+v %v", w.NotificationSettings, w.Labels)
	}
	s.Warning.ContactPoints = []string{"slack"}
	_, w, _ = BuildRules(s, testDS)
	if w.NotificationSettings != nil || w.Labels["slack"] != "true" {
		t.Errorf("own contact point: %+v %v", w.NotificationSettings, w.Labels)
	}
}

// Import drops what firebird drops on save: the retired policy labels and a
// direct receiver's label.
func TestImport_DropsRetiredRoutingLabels(t *testing.T) {
	main := buildMain(t, thresholdSpec())
	main.Annotations["kfuseAlertVersion"] = "2.0.2"
	main.Labels = map[string]string{"kfuse_policy": "true", "kfuse_policy_group": "grp-1", "team": "sre", "pager": "true"}
	main.NotificationSettings = &NotificationSettings{Receiver: "pager"}
	s, err := FromRules(main, nil, ReadOptions{IntervalSecs: 60, MinStepSecs: 15})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.ContactPoints) != 0 || len(s.Labels) != 1 || s.Labels["team"] != "sre" {
		t.Errorf("contact points %v, labels %v", s.ContactPoints, s.Labels)
	}
	if errs := s.Validate(); len(errs) != 0 {
		t.Errorf("imported spec invalid: %v", errs)
	}
}

func TestValidate_Routing(t *testing.T) {
	s := thresholdSpec()
	s.ContactPoints = []string{"pager"}
	s.NotificationSettings = &NotificationSettings{Receiver: "pager"}
	s.MissingSeriesEvalsToResolve = ptr(int64(0))
	var all []string
	for _, e := range s.Validate() {
		all = append(all, e.Error())
	}
	j := strings.Join(all, "\n")
	if !strings.Contains(j, `notification_settings.receiver: "pager" is also in contact_points`) || !strings.Contains(j, "missing_series_evals_to_resolve: must be at least 1") {
		t.Errorf("errors %q", all)
	}
}
