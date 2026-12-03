package client

import (
	"encoding/json"
	"testing"
)

func tree(t *testing.T, s string) PolicyTree {
	t.Helper()
	var pt PolicyTree
	if err := json.Unmarshal([]byte(s), &pt); err != nil {
		t.Fatal(err)
	}
	return pt
}

func TestUpsertContactPointRoute(t *testing.T) {
	pt := tree(t, `{"receiver":"default","routes":[
		{"receiver":"ops","object_matchers":[["team","=","ops"],["sev","=","1"]]},
		{"receiver":"oncall","object_matchers":[["oncall","=","true"]],"continue":true,"group_wait":"10s","mute_time_intervals":[]}
	]}`)
	if UpsertContactPointRoute(pt, "oncall", nil) {
		t.Fatal("unchanged route reported as changed")
	}
	if !UpsertContactPointRoute(pt, "oncall", []string{"weekends"}) {
		t.Fatal("mute timing change not applied")
	}
	route, ok := ContactPointRoute(pt, "oncall")
	if !ok || !RouteMatches(route, "oncall", []string{"weekends"}) || route["group_wait"] != "10s" {
		t.Fatalf("route = %v", route)
	}
	// An operator's multi-matcher route for the same receiver isn't ours.
	if !UpsertContactPointRoute(pt, "ops", nil) || len(rootRoutes(pt)) != 3 {
		t.Fatalf("routes = %v", rootRoutes(pt))
	}
}

func TestRenameRoutes(t *testing.T) {
	// After Grafana's rename the old label route already points at "new".
	pt := tree(t, `{"receiver":"default","routes":[
		{"receiver":"new","object_matchers":[["old","=","true"]],"continue":true,"repeat_interval":"4h"},
		{"receiver":"x","object_matchers":[["x","=","true"]],"continue":true}
	]}`)
	if !AddRenamedContactPointRoute(pt, "old", "new", nil) {
		t.Fatal("no change")
	}
	routes := rootRoutes(pt)
	if len(routes) != 3 {
		t.Fatalf("routes = %v", routes)
	}
	added, _ := routeAt(routes, 1)
	if !isLabelRoute(added, "new") || added["repeat_interval"] != "4h" {
		t.Fatalf("new route = %v (want it right after the old one, settings kept)", added)
	}
	if !RemoveLabelRoute(pt, "old") || len(rootRoutes(pt)) != 2 {
		t.Fatalf("routes = %v", rootRoutes(pt))
	}
}

func TestDetachMuteTimingNested(t *testing.T) {
	pt := tree(t, `{"receiver":"default","routes":[
		{"receiver":"a","mute_time_intervals":["weekends","nights"],"routes":[
			{"receiver":"b","mute_time_intervals":["weekends"]}]}
	]}`)
	if !MuteTimingUsed(pt, "weekends") {
		t.Fatal("usage not found")
	}
	if !DetachMuteTiming(pt, "weekends") || MuteTimingUsed(pt, "weekends") || !MuteTimingUsed(pt, "nights") {
		t.Fatalf("tree = %v", pt)
	}
}

func TestRelabelRule(t *testing.T) {
	r := AlertRule{"uid": "r", "labels": map[string]any{"old": "true"},
		"annotations": map[string]any{"warningContacts": `["old"]`}}
	if RelabelConflict(r, "old", "new") {
		t.Fatal("no conflict expected")
	}
	if !RelabelRule(r, "old", "new") || r.Labels()["new"] != "true" || r.Labels()["old"] != nil ||
		r.Annotations()["warningContacts"] != `["new"]` {
		t.Fatalf("rule = %v", r)
	}
	r2 := AlertRule{"labels": map[string]any{"old": "true", "new": "sev1"}}
	if !RelabelConflict(r2, "old", "new") {
		t.Fatal("conflict not detected")
	}
}
