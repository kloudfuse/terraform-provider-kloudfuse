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
	// Nor is one with a single, different matcher: it's untouched on upsert
	// and survives removal.
	pt2 := tree(t, `{"receiver":"default","routes":[
		{"receiver":"pager","object_matchers":[["severity","=","critical"]],"group_wait":"5s"}
	]}`)
	if !UpsertContactPointRoute(pt2, "pager", nil) || len(rootRoutes(pt2)) != 2 {
		t.Fatalf("routes = %v", rootRoutes(pt2))
	}
	op, _ := routeAt(rootRoutes(pt2), 0)
	if op["group_wait"] != "5s" || len(matchers(op)) != 1 || matchers(op)[0][0] != "severity" {
		t.Fatalf("operator route changed: %v", op)
	}
	if !RemoveContactPointRoute(pt2, "pager") || len(rootRoutes(pt2)) != 1 {
		t.Fatalf("routes = %v", rootRoutes(pt2))
	}
	// A matcher-free route for the receiver (firebird's oldest shape) is ours.
	pt3 := tree(t, `{"receiver":"default","routes":[{"receiver":"legacy"}]}`)
	if !UpsertContactPointRoute(pt3, "legacy", nil) || len(rootRoutes(pt3)) != 1 {
		t.Fatalf("routes = %v", rootRoutes(pt3))
	}
}

// Identical child routes under different parents are different routes: a
// restore puts the timing back only on the one that had it.
func TestReattachMuteTimingIdenticalChildren(t *testing.T) {
	pt := tree(t, `{"receiver":"default","routes":[
		{"receiver":"p1","object_matchers":[["team","=","a"]],"routes":[{"receiver":"x","mute_time_intervals":["weekends"]}]},
		{"receiver":"p2","object_matchers":[["team","=","b"]],"routes":[{"receiver":"x"}]},
		{"receiver":"y"},{"receiver":"y","mute_time_intervals":["weekends"]}
	]}`)
	ids := RoutesUsingMuteTiming(pt, "weekends")
	if len(ids) != 2 || !DetachMuteTiming(pt, "weekends") {
		t.Fatalf("ids = %v", ids)
	}
	ReattachMuteTiming(pt, "weekends", ids)
	routes := rootRoutes(pt)
	child := func(i int) map[string]any {
		p, _ := routeAt(routes, i)
		sub, _ := p["routes"].([]any)
		c, _ := routeAt(sub, 0)
		return c
	}
	if len(RouteMuteTimings(child(0))) != 1 || len(RouteMuteTimings(child(1))) != 0 {
		t.Fatalf("children = %v / %v", child(0), child(1))
	}
	// Identical siblings can't be told apart once the tree may have changed:
	// neither is restored, and the restore is reported incomplete.
	y0, _ := routeAt(routes, 2)
	y1, _ := routeAt(routes, 3)
	if len(RouteMuteTimings(y0)) != 0 || len(RouteMuteTimings(y1)) != 0 {
		t.Fatalf("repeated siblings = %v / %v", y0, y1)
	}
	if HasAllRoutes(RoutesUsingMuteTiming(pt, "weekends"), ids) {
		t.Fatal("restore reported complete despite an ambiguous route")
	}
}

func TestReattachMuteTiming(t *testing.T) {
	pt := tree(t, `{"receiver":"default","routes":[
		{"receiver":"a","object_matchers":[["a","=","true"]],"mute_time_intervals":["weekends"]},
		{"receiver":"b","object_matchers":[["b","=","true"]],"mute_time_intervals":["nights"],"routes":[
			{"receiver":"c","mute_time_intervals":["weekends","nights"]}]}
	]}`)
	ids := RoutesUsingMuteTiming(pt, "weekends")
	if len(ids) != 2 || !DetachMuteTiming(pt, "weekends") || MuteTimingUsed(pt, "weekends") {
		t.Fatalf("ids = %v, tree = %v", ids, pt)
	}
	if !ReattachMuteTiming(pt, "weekends", ids) || len(RoutesUsingMuteTiming(pt, "weekends")) != 2 {
		t.Fatalf("tree = %v", pt)
	}
	if ReattachMuteTiming(pt, "weekends", ids) {
		t.Fatal("reattaching twice changed the tree")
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
