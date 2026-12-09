package provider

import (
	"testing"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// A changed row is written in place unless it must lose a field, so a
// failed second PUT can't leave it deleted (an "interactive/* = blocked"
// row disappearing would unblock the user).
func TestSlotUpdates_DeletesOnlyToClearAField(t *testing.T) {
	both := slotValue{priority: "blocked", hasPrio: true, timeout: 1000, hasTimeout: true}
	prioOnly := slotValue{priority: "blocked", hasPrio: true}
	have := map[slotKey]slotValue{
		{"interactive", "*"}:    prioOnly,
		{"interactive", "logs"}: both,
		{"machine", "*"}:        prioOnly,
		{"machine", "logs"}:     prioOnly,
	}
	want := map[slotKey]slotValue{
		{"interactive", "*"}:    {priority: "high", hasPrio: true},                                  // changed field: in place
		{"interactive", "logs"}: {timeout: 2000, hasTimeout: true},                                  // loses priority: delete + write
		{"machine", "*"}:        {priority: "blocked", hasPrio: true, timeout: 5, hasTimeout: true}, // gains a field: in place
		// machine/logs gone: delete
	}
	deletes, writes := slotUpdates(want, have, nil)

	gotDeletes := map[slotKey]bool{}
	for class, streams := range deletes {
		for stream, s := range streams {
			if s != nil {
				t.Errorf("delete update for %s/%s isn't null", class, stream)
			}
			gotDeletes[slotKey{class, stream}] = true
		}
	}
	wantDeletes := map[slotKey]bool{{"interactive", "logs"}: true, {"machine", "logs"}: true}
	if len(gotDeletes) != len(wantDeletes) {
		t.Errorf("deletes = %v, want %v", gotDeletes, wantDeletes)
	}
	for k := range wantDeletes {
		if !gotDeletes[k] {
			t.Errorf("deletes = %v, want %v", gotDeletes, wantDeletes)
		}
	}

	if n := len(writes[client.QueryClassInteractive]) + len(writes[client.QueryClassMachine]); n != 3 {
		t.Errorf("writes = %v, want 3 rows", writes)
	}
	if s := writes["interactive"]["*"]; s == nil || s.Priority == nil || *s.Priority != "high" || s.TimeoutMs != nil {
		t.Errorf("interactive/* write = %+v, want priority high only", s)
	}
}
