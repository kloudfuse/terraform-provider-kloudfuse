package provider

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &MuteTimingResource{}
	_ resource.ResourceWithConfigure   = &MuteTimingResource{}
	_ resource.ResourceWithImportState = &MuteTimingResource{}
	_ resource.ResourceWithModifyPlan  = &MuteTimingResource{}
)

// NewMuteTimingResource returns the kloudfuse_mute_timing resource.
func NewMuteTimingResource() resource.Resource { return &MuteTimingResource{} }

// MuteTimingResource manages a mute timing ("suppress schedule" in the UI).
type MuteTimingResource struct {
	client *client.Client
}

// MuteTimingResourceModel is the resource's state.
type MuteTimingResourceModel struct {
	ID        types.String        `tfsdk:"id"`
	Name      types.String        `tfsdk:"name"`
	Intervals []TimeIntervalModel `tfsdk:"interval"`
	Managed   types.Bool          `tfsdk:"managed"`
}

// TimeIntervalModel is one interval block.
type TimeIntervalModel struct {
	Times       []TimeRangeModel `tfsdk:"times"`
	Weekdays    []types.String   `tfsdk:"weekdays"`
	DaysOfMonth []types.String   `tfsdk:"days_of_month"`
	Months      []types.String   `tfsdk:"months"`
	Years       []types.String   `tfsdk:"years"`
	Location    types.String     `tfsdk:"location"`
}

// TimeRangeModel is a time-of-day range.
type TimeRangeModel struct {
	Start types.String `tfsdk:"start"`
	End   types.String `tfsdk:"end"`
}

// weekdayIndex orders weekdays as Alertmanager does: Sunday first.
var weekdayIndex = map[string]int{
	"sunday": 0, "monday": 1, "tuesday": 2, "wednesday": 3, "thursday": 4, "friday": 5, "saturday": 6,
}

// weekdayRanges checks weekday names and that a range doesn't run
// backwards: Grafana rejects "saturday:sunday" with only "bad request
// data".
type weekdayRanges struct{}

func (weekdayRanges) Description(context.Context) string {
	return "weekday names or start:end ranges, Sunday first"
}

func (v weekdayRanges) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (weekdayRanges) ValidateList(ctx context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for i, el := range req.ConfigValue.Elements() {
		s, ok := el.(types.String)
		if !ok || s.IsNull() || s.IsUnknown() {
			continue
		}
		at := req.Path.AtListIndex(i)
		parts := strings.Split(strings.ToLower(strings.TrimSpace(s.ValueString())), ":")
		if len(parts) > 2 {
			resp.Diagnostics.AddAttributeError(at, "Invalid weekday", fmt.Sprintf("%q: use a day or start:end.", s.ValueString()))
			continue
		}
		var idx []int
		for _, p := range parts {
			n, known := weekdayIndex[p]
			if !known {
				resp.Diagnostics.AddAttributeError(at, "Invalid weekday", fmt.Sprintf("%q: %q isn't a day of the week.", s.ValueString(), p))
				break
			}
			idx = append(idx, n)
		}
		if len(idx) == 2 && idx[0] > idx[1] {
			resp.Diagnostics.AddAttributeError(at, "Weekday range runs backwards",
				fmt.Sprintf("%q: weeks start on Sunday, so this range is empty. List the days instead, e.g. "+
					"[\"saturday\", \"sunday\"].", s.ValueString()))
		}
	}
}

var hhmmRE = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$|^24:00$`)

func (r *MuteTimingResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_mute_timing"
}

func (r *MuteTimingResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	listOf := func(desc string) schema.ListAttribute {
		return schema.ListAttribute{MarkdownDescription: desc, ElementType: types.StringType, Optional: true}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A mute timing, called a suppress schedule in the Kloudfuse UI: when it applies, " +
			"notifications through the routes that use it are held back. Attach it to contact points with " +
			"`kloudfuse_contact_point.mute_timings`. Destroying it first removes it from every route that uses it, " +
			"as the UI does. Renaming replaces it.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `name`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Mute timing name, unique. Changing it replaces the mute timing.",
				Required:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1), noSlash(), notDotSegment()},
			},
		},
		Blocks: map[string]schema.Block{
			"interval": schema.ListNestedBlock{
				MarkdownDescription: "A time interval; the mute timing applies when any interval matches. Within an " +
					"interval, every field that is set must match, and an interval with no fields set matches at all " +
					"times. With no intervals the mute timing never applies.",
				NestedObject: schema.NestedBlockObject{
					Attributes: map[string]schema.Attribute{
						"weekdays": schema.ListAttribute{
							MarkdownDescription: "Days of the week or ranges, e.g. `monday`, `monday:friday`. Weeks " +
								"start on Sunday, so a weekend is `[\"saturday\", \"sunday\"]`, not `saturday:sunday`.",
							ElementType: types.StringType,
							Optional:    true,
							Validators:  []validator.List{weekdayRanges{}},
						},
						"days_of_month": listOf("Days of the month or ranges, e.g. `1`, `1:5`, `-1` for the last " +
							"day."),
						"months": listOf("Months or ranges, by name or number, e.g. `january`, `1:3`. Grafana " +
							"stores months as numbers and lowercases weekday names; either spelling here compares equal."),
						"years": listOf("Years or ranges, e.g. `2026`, `2026:2027`."),
						"location": schema.StringAttribute{
							MarkdownDescription: "IANA time zone for the times, e.g. `America/Los_Angeles`. UTC if not set.",
							Optional:            true,
						},
					},
					Blocks: map[string]schema.Block{
						"times": schema.ListNestedBlock{
							MarkdownDescription: "Time-of-day ranges, `HH:MM` (end exclusive, `24:00` allowed).",
							NestedObject: schema.NestedBlockObject{
								Attributes: map[string]schema.Attribute{
									"start": schema.StringAttribute{
										Required:   true,
										Validators: []validator.String{stringvalidator.RegexMatches(hhmmRE, "must be HH:MM")},
									},
									"end": schema.StringAttribute{
										Required:   true,
										Validators: []validator.String{stringvalidator.RegexMatches(hhmmRE, "must be HH:MM")},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func (r *MuteTimingResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requireAvailable(ctx, r.client, "kloudfuse_mute_timing", kindResource, &resp.Diagnostics)
}

func (r *MuteTimingResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data",
			fmt.Sprintf("Expected *client.Client, got %T. Please report this issue.", req.ProviderData))
		return
	}
	r.client = c
}

func (r *MuteTimingResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan MuteTimingResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()
	if _, err := r.client.GetMuteTiming(ctx, name); err == nil {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Mute timing already exists",
			fmt.Sprintf("A mute timing named %q already exists. To manage it with Terraform, import it: "+
				"terraform import <address> %s", name, name))
		return
	} else if !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Failed to create mute timing", err.Error())
		return
	}
	if err := r.client.CreateMuteTiming(ctx, plan.toAPI()); err != nil {
		// Adopt only when the response may have been lost and the timing now
		// exists as planned.
		got, gerr := r.client.GetMuteTiming(ctx, name)
		if !ambiguousFailure(err) || gerr != nil || !sameIntervals(got.TimeIntervals, plan.toAPI().TimeIntervals) {
			resp.Diagnostics.AddError("Failed to create mute timing", err.Error())
			return
		}
	}
	plan.ID = types.StringValue(name)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeMuteTiming, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *MuteTimingResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state MuteTimingResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()
	if name == "" {
		name = state.ID.ValueString()
	}
	mt, err := r.client.GetMuteTiming(ctx, name)
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to read mute timing", err.Error())
		return
	}
	state.ID, state.Name = types.StringValue(mt.Name), types.StringValue(mt.Name)
	if !sameIntervals(state.toAPI().TimeIntervals, mt.TimeIntervals) {
		state.Intervals = intervalsFromAPI(mt.TimeIntervals)
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeMuteTiming, mt.Name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *MuteTimingResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan MuteTimingResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	mt := plan.toAPI()
	// The current provenance picks the write's headers (see the client).
	cur, err := r.client.GetMuteTiming(ctx, mt.Name)
	if err != nil {
		resp.Diagnostics.AddError("Failed to update mute timing", err.Error())
		return
	}
	mt.Provenance = cur.Provenance
	if err := r.client.UpdateMuteTiming(ctx, mt); err != nil {
		resp.Diagnostics.AddError("Failed to update mute timing", err.Error())
		return
	}
	plan.ID = plan.Name
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeMuteTiming, plan.Name.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *MuteTimingResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state MuteTimingResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()
	cur, err := r.client.GetMuteTiming(ctx, name)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to delete mute timing", err.Error())
		return
	}
	// Grafana refuses to delete a mute timing a route still names, so take it
	// off every route first, as the UI does, remembering which routes had it.
	var detached []string
	if err := r.client.UpdatePolicyTree(ctx,
		func(t client.PolicyTree) bool {
			detached = client.RoutesUsingMuteTiming(t, name)
			return client.DetachMuteTiming(t, name)
		},
		func(t client.PolicyTree) bool { return !client.MuteTimingUsed(t, name) },
	); err != nil {
		resp.Diagnostics.AddError("Failed to remove the mute timing from notification routes", err.Error())
		return
	}
	if err := r.client.DeleteMuteTiming(ctx, name, cur.Provenance); err != nil && !client.IsNotFound(err) {
		detail := fmt.Sprintf("%s. If alert rules use it (Grafana's simplified routing), remove it from them first.", err)
		// Put it back on the routes it was taken off, so suppression keeps
		// working while the mute timing still exists. Routes with an identical
		// sibling can't be identified again and are reported, not guessed at.
		var known []string
		for _, id := range detached {
			if id != "" {
				known = append(known, id)
			}
		}
		if len(known) > 0 {
			if rerr := r.client.UpdatePolicyTree(ctx,
				func(t client.PolicyTree) bool { return client.ReattachMuteTiming(t, name, known) },
				func(t client.PolicyTree) bool {
					return client.HasAllRoutes(client.RoutesUsingMuteTiming(t, name), known)
				},
			); rerr != nil {
				detail += fmt.Sprintf(" It was removed from %d notification route(s) and couldn't be put back (%s); "+
					"re-add it to those contact points.", len(known), rerr)
			}
		}
		if n := len(detached) - len(known); n > 0 {
			detail += fmt.Sprintf(" It was also removed from %d route(s) that have an identical sibling route, which "+
				"can't be told apart safely; re-add it to those routes by hand.", n)
		}
		resp.Diagnostics.AddError("Failed to delete mute timing", detail)
	}
}

func (r *MuteTimingResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validNameID(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", invalidNameIDDetail(req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

func strs(vs []types.String) []string {
	if len(vs) == 0 {
		return nil
	}
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.ValueString()
	}
	return out
}

func tfStrs(ss []string) []types.String {
	if len(ss) == 0 {
		return nil
	}
	out := make([]types.String, len(ss))
	for i, s := range ss {
		out[i] = types.StringValue(s)
	}
	return out
}

func (m *MuteTimingResourceModel) toAPI() client.MuteTiming {
	mt := client.MuteTiming{Name: m.Name.ValueString(), TimeIntervals: []client.TimeInterval{}}
	for _, iv := range m.Intervals {
		ti := client.TimeInterval{
			Weekdays:    strs(iv.Weekdays),
			DaysOfMonth: strs(iv.DaysOfMonth),
			Months:      strs(iv.Months),
			Years:       strs(iv.Years),
			Location:    iv.Location.ValueString(),
		}
		for _, t := range iv.Times {
			ti.Times = append(ti.Times, client.TimeRange{StartTime: t.Start.ValueString(), EndTime: t.End.ValueString()})
		}
		mt.TimeIntervals = append(mt.TimeIntervals, ti)
	}
	return mt
}

func intervalsFromAPI(in []client.TimeInterval) []TimeIntervalModel {
	var out []TimeIntervalModel
	for _, ti := range in {
		m := TimeIntervalModel{
			Weekdays:    tfStrs(ti.Weekdays),
			DaysOfMonth: tfStrs(ti.DaysOfMonth),
			Months:      tfStrs(ti.Months),
			Years:       tfStrs(ti.Years),
			Location:    types.StringNull(),
		}
		if ti.Location != "" {
			m.Location = types.StringValue(ti.Location)
		}
		for _, t := range ti.Times {
			m.Times = append(m.Times, TimeRangeModel{Start: types.StringValue(t.StartTime), End: types.StringValue(t.EndTime)})
		}
		out = append(out, m)
	}
	return out
}

// sameIntervals compares intervals as Grafana stores them. Grafana parses
// each range with Alertmanager's timeinterval package and returns it in that
// package's text form, not as sent: names are lowercased, months come back
// as numbers ("january:march" -> "1:3"), a one-element range collapses
// ("monday:monday" -> "monday", "1:1" -> "1") and numbers lose leading
// zeros. Both sides are put in that form first, and an absent location and
// "UTC" are the same.
func sameIntervals(a, b []client.TimeInterval) bool {
	norm := func(in []client.TimeInterval) []client.TimeInterval {
		out := make([]client.TimeInterval, len(in))
		for i, ti := range in {
			if ti.Location == "UTC" {
				ti.Location = ""
			}
			ti.Weekdays = canonicalRanges(ti.Weekdays, weekdayMember)
			ti.DaysOfMonth = canonicalRanges(ti.DaysOfMonth, numberMember)
			ti.Months = canonicalRanges(ti.Months, monthMember)
			ti.Years = canonicalRanges(ti.Years, numberMember)
			out[i] = ti
		}
		return out
	}
	return fmt.Sprintf("%#v", normalizeJSON(norm(a))) == fmt.Sprintf("%#v", normalizeJSON(norm(b)))
}

var monthIndex = map[string]int{
	"january": 1, "february": 2, "march": 3, "april": 4, "may": 5, "june": 6,
	"july": 7, "august": 8, "september": 9, "october": 10, "november": 11, "december": 12,
}

// A member parser returns a range end's canonical text, or false if it
// can't parse it (the value is then compared as written).
type rangeMember func(string) (string, bool)

func weekdayMember(s string) (string, bool) {
	_, ok := weekdayIndex[s]
	return s, ok
}

func numberMember(s string) (string, bool) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return "", false
	}
	return strconv.Itoa(n), true
}

func monthMember(s string) (string, bool) {
	if n, ok := monthIndex[s]; ok {
		return strconv.Itoa(n), true
	}
	return numberMember(s)
}

// canonicalRanges puts each "a" or "a:b" range in Alertmanager's text form.
func canonicalRanges(in []string, member rangeMember) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, raw := range in {
		out[i] = canonicalRange(raw, member)
	}
	return out
}

func canonicalRange(raw string, member rangeMember) string {
	s := strings.ToLower(raw)
	parts := strings.Split(s, ":")
	if len(parts) > 2 {
		return s
	}
	for i, p := range parts {
		c, ok := member(p)
		if !ok {
			return s
		}
		parts[i] = c
	}
	if len(parts) == 2 && parts[0] == parts[1] {
		return parts[0]
	}
	return strings.Join(parts, ":")
}
