package provider

import (
	"context"
	"fmt"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// Shared handling of query-priority slots (class x stream rows) for
// kloudfuse_query_priority and kloudfuse_query_class_defaults.

var querySlotAttrTypes = map[string]attr.Type{
	"class":      types.StringType,
	"stream":     types.StringType,
	"priority":   types.StringType,
	"timeout_ms": types.Int64Type,
}

var querySlotObjectType = types.ObjectType{AttrTypes: querySlotAttrTypes}

// QuerySlotModel is one slot in config/state.
type QuerySlotModel struct {
	Class     types.String `tfsdk:"class"`
	Stream    types.String `tfsdk:"stream"`
	Priority  types.String `tfsdk:"priority"`
	TimeoutMs types.Int64  `tfsdk:"timeout_ms"`
}

type slotKey struct{ class, stream string }

// slotValue is a slot's fields, comparable for equality.
type slotValue struct {
	priority   string
	hasPrio    bool
	timeout    int64
	hasTimeout bool
}

func slotsFromSet(ctx context.Context, s types.Set, diags *diag.Diagnostics) map[slotKey]slotValue {
	out := map[slotKey]slotValue{}
	if s.IsNull() || s.IsUnknown() {
		return out
	}
	var models []QuerySlotModel
	diags.Append(s.ElementsAs(ctx, &models, false)...)
	for _, m := range models {
		v := slotValue{}
		if !m.Priority.IsNull() && !m.Priority.IsUnknown() {
			v.priority, v.hasPrio = m.Priority.ValueString(), true
		}
		if !m.TimeoutMs.IsNull() && !m.TimeoutMs.IsUnknown() {
			v.timeout, v.hasTimeout = m.TimeoutMs.ValueInt64(), true
		}
		out[slotKey{m.Class.ValueString(), m.Stream.ValueString()}] = v
	}
	return out
}

func slotsFromAPI(api client.QuerySlots) map[slotKey]slotValue {
	out := map[slotKey]slotValue{}
	for class, streams := range api {
		for stream, s := range streams {
			v := slotValue{}
			if s.Priority != nil {
				v.priority, v.hasPrio = *s.Priority, true
			}
			if s.TimeoutMs != nil {
				v.timeout, v.hasTimeout = *s.TimeoutMs, true
			}
			out[slotKey{class, stream}] = v
		}
	}
	return out
}

func slotsToSet(slots map[slotKey]slotValue, diags *diag.Diagnostics) types.Set {
	keys := make([]slotKey, 0, len(slots))
	for k := range slots {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].class != keys[j].class {
			return keys[i].class < keys[j].class
		}
		return keys[i].stream < keys[j].stream
	})
	elems := make([]attr.Value, 0, len(keys))
	for _, k := range keys {
		v := slots[k]
		prio, timeout := types.StringNull(), types.Int64Null()
		if v.hasPrio {
			prio = types.StringValue(v.priority)
		}
		if v.hasTimeout {
			timeout = types.Int64Value(v.timeout)
		}
		obj, d := types.ObjectValue(querySlotAttrTypes, map[string]attr.Value{
			"class": types.StringValue(k.class), "stream": types.StringValue(k.stream),
			"priority": prio, "timeout_ms": timeout,
		})
		diags.Append(d...)
		elems = append(elems, obj)
	}
	set, d := types.SetValue(querySlotObjectType, elems)
	diags.Append(d...)
	return set
}

// slotUpdates computes the two merge PUTs that turn have into want exactly:
// first delete rows that are gone, or that must lose a field (a merge PUT
// can't clear one, so such a row is deleted and rewritten), then write rows
// that are new or changed. Other changed rows are written in place, so a
// failed second PUT never leaves a row (a "blocked" one, say) deleted. Rows
// that already match aren't touched. protected rows can't be deleted
// (class-default wildcards): changed ones are rewritten in place instead,
// which works because class defaults always carry both fields.
func slotUpdates(want, have map[slotKey]slotValue, protected func(slotKey) bool) (deletes, writes client.QuerySlotsUpdate) {
	deletes, writes = client.QuerySlotsUpdate{}, client.QuerySlotsUpdate{}
	put := func(u client.QuerySlotsUpdate, k slotKey, s *client.QuerySlot) {
		if u[k.class] == nil {
			u[k.class] = map[string]*client.QuerySlot{}
		}
		u[k.class][k.stream] = s
	}
	for k, h := range have {
		w, ok := want[k]
		if ok && (w == h || !clearsField(h, w)) {
			continue
		}
		if protected != nil && protected(k) {
			continue
		}
		put(deletes, k, nil)
	}
	for k, w := range want {
		if h, ok := have[k]; ok && h == w {
			continue
		}
		s := &client.QuerySlot{}
		if w.hasPrio {
			p := w.priority
			s.Priority = &p
		}
		if w.hasTimeout {
			t := w.timeout
			s.TimeoutMs = &t
		}
		put(writes, k, s)
	}
	return deletes, writes
}

// clearsField reports whether going from h to w drops a field h has.
func clearsField(h, w slotValue) bool {
	return (h.hasPrio && !w.hasPrio) || (h.hasTimeout && !w.hasTimeout)
}

// duplicateSlot reports the first (class, stream) that appears twice.
func duplicateSlot(ctx context.Context, s types.Set, diags *diag.Diagnostics) (slotKey, bool) {
	if s.IsNull() || s.IsUnknown() {
		return slotKey{}, false
	}
	var models []QuerySlotModel
	diags.Append(s.ElementsAs(ctx, &models, false)...)
	seen := map[slotKey]bool{}
	for _, m := range models {
		if m.Class.IsUnknown() || m.Stream.IsUnknown() {
			continue
		}
		k := slotKey{m.Class.ValueString(), m.Stream.ValueString()}
		if seen[k] {
			return k, true
		}
		seen[k] = true
	}
	return slotKey{}, false
}

func (k slotKey) String() string { return fmt.Sprintf("(%s, %s)", k.class, k.stream) }
