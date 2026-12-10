package provider

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &ArchivesResource{}
	_ resource.ResourceWithConfigure      = &ArchivesResource{}
	_ resource.ResourceWithImportState    = &ArchivesResource{}
	_ resource.ResourceWithModifyPlan     = &ArchivesResource{}
	_ resource.ResourceWithValidateConfig = &ArchivesResource{}
)

// archivesID is the singleton's id and import ID, the name of its marker.
const archivesID = client.ArchiveConfigMarkerName

// archive-writer's validation (internal/api/server.go).
var (
	archiveNameRE   = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	archivePrefixRE = regexp.MustCompile(`^[a-zA-Z0-9_/-]*$`)
	// archiveOps are validOps (the ingester's ArchiveCondition ops),
	// matched case-insensitively and stored as written.
	archiveOps = []string{"==", "!=", "=~", "!~", "contains", "not contains", "startswith", "not startswith",
		"endswith", "not endswith", "in", "not in"}
	archiveCompressionFormats = []string{"zstd", "gzip", "tar", "tar.gz"}
)

const (
	archiveMaxNameLen   = 255
	archiveMaxPrefixLen = 128
)

// NewArchivesResource returns the kloudfuse_archives resource.
func NewArchivesResource() resource.Resource { return &ArchivesResource{} }

// ArchivesResource manages every log archive on the install, in
// archive-writer, as one ordered list.
type ArchivesResource struct {
	client *client.Client
}

// ArchivesResourceModel is the resource's state.
type ArchivesResourceModel struct {
	ID      types.String `tfsdk:"id"`
	Managed types.Bool   `tfsdk:"managed"`
	Archive types.List   `tfsdk:"archive"`
}

type archiveModel struct {
	Name              types.String `tfsdk:"name"`
	Prefix            types.String `tfsdk:"prefix"`
	Filter            types.List   `tfsdk:"filter"`
	IndexLogs         types.Bool   `tfsdk:"index_logs"`
	CompressionFormat types.String `tfsdk:"compression_format"`
	Enabled           types.Bool   `tfsdk:"enabled"`
	FullPath          types.String `tfsdk:"full_path"`
}

type archiveFilterModel struct {
	Field types.String `tfsdk:"field"`
	Op    types.String `tfsdk:"op"`
	Value types.String `tfsdk:"value"`
}

var (
	archiveFilterAttrTypes = map[string]attr.Type{"field": types.StringType, "op": types.StringType, "value": types.StringType}
	archiveFilterType      = types.ObjectType{AttrTypes: archiveFilterAttrTypes}
	archiveAttrTypes       = map[string]attr.Type{
		"name":               types.StringType,
		"prefix":             types.StringType,
		"filter":             types.ListType{ElemType: archiveFilterType},
		"index_logs":         types.BoolType,
		"compression_format": types.StringType,
		"enabled":            types.BoolType,
		"full_path":          types.StringType,
	}
	archiveType = types.ObjectType{AttrTypes: archiveAttrTypes}
)

func (r *ArchivesResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_archives"
}

func (r *ArchivesResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every log archive on the install, as one ordered list: the log archives the UI " +
			"lists, which copy matching logs to the install's archive bucket for later hydration. There is one " +
			"list per install, so declare this resource once.\n\n" +
			"It owns **every** archive, but creating it never deletes or changes one: when the install has " +
			"archives that aren't in the configuration (or are, with another prefix), or are configured " +
			"differently (filters, `index_logs`, `compression_format`, `enabled` or order), the plan and the apply " +
			"fail, naming them. Import the resource to adopt them (`terraform import kloudfuse_archives.<name> " +
			archivesID + "`); the plan then shows what changes. Once it's managed, an archive created in the UI " +
			"shows as a change that deletes it; an apply deletes only archives its plan showed, and fails, " +
			"changing nothing, on one created (or recreated with another prefix) since the plan. Destroying the resource deletes the archives in its state. Deleting an " +
			"archive never deletes what it has already written: its objects stay in the bucket.\n\n" +
			"The order of the `archive` blocks is the routing priority: each log goes to the **first** archive " +
			"whose filters match, and to no other. The bucket and its credentials are Helm values, not part of " +
			"this resource. Needs the logs stream, log archiving and remap enabled.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Always `" + archivesID + "`, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"managed": managedAttribute(),
		},
		Blocks: map[string]schema.Block{
			"archive": schema.ListNestedBlock{
				MarkdownDescription: "An archive. The blocks' order is the routing priority: the first block is " +
					"checked first. No blocks means no archives. Names must be unique.",
				NestedObject: schema.NestedBlockObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							MarkdownDescription: "Name of the archive, and of its directory in the bucket: 1 to 255 " +
								"letters, digits, `_`, `.` and `-`, not `.` or `..`. A new name is a new archive " +
								"(the old one is deleted).",
							Required: true,
							Validators: []validator.String{
								stringvalidator.LengthBetween(1, archiveMaxNameLen),
								stringvalidator.RegexMatches(archiveNameRE, "must contain only letters, digits, _, . and -"),
								stringvalidator.NoneOf(".", ".."),
							},
						},
						"prefix": schema.StringAttribute{
							MarkdownDescription: "Path in the bucket the archive's objects go under (before " +
								"`v2/data/<name>/`), for example `team/prod`. At most 128 letters, digits, `_`, `-` " +
								"and `/`, without empty, `.` or `..` segments (so no leading or trailing `/`). " +
								"Defaults to none. Kloudfuse can't change an archive's prefix: changing it deletes " +
								"the archive and creates it anew, and what it wrote under the old prefix stays " +
								"there but is no longer found by hydration.",
							Optional:   true,
							Computed:   true,
							Default:    stringdefault.StaticString(""),
							Validators: []validator.String{archivePrefixValidator{}},
						},
						"index_logs": schema.BoolAttribute{
							MarkdownDescription: "Whether the logs this archive takes are also indexed (searchable " +
								"in Kloudfuse). `false` archives them only. Defaults to `true`.",
							Optional: true,
							Computed: true,
							Default:  booldefault.StaticBool(true),
						},
						"compression_format": schema.StringAttribute{
							MarkdownDescription: "Format of the objects written: `zstd` (the default), `gzip`, " +
								"`tar` or `tar.gz`.",
							Optional:   true,
							Computed:   true,
							Default:    stringdefault.StaticString("zstd"),
							Validators: []validator.String{stringvalidator.OneOf(archiveCompressionFormats...)},
						},
						"enabled": schema.BoolAttribute{
							MarkdownDescription: "Whether the archive is started (archiving). `false` stops it: it " +
								"flushes what it has buffered and writes no more, but keeps its place in the order " +
								"and can be started again. Defaults to `true`.",
							Optional: true,
							Computed: true,
							Default:  booldefault.StaticBool(true),
						},
						"full_path": schema.StringAttribute{
							MarkdownDescription: "Where the archive's objects are: `<scheme>://<bucket>/[<prefix>/]" +
								"v2/data/<name>/`. Empty when archive-writer has no bucket configured.",
							Computed: true,
						},
					},
					Blocks: map[string]schema.Block{
						"filter": schema.ListNestedBlock{
							MarkdownDescription: "Conditions on the log, all of which must match (ANDed), in order. " +
								"No filters match every log.",
							NestedObject: schema.NestedBlockObject{
								Attributes: map[string]schema.Attribute{
									"field": schema.StringAttribute{
										MarkdownDescription: "The log field compared, as it is after remapping, for " +
											"example `source` or a label name.",
										Required:   true,
										Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
									},
									"op": schema.StringAttribute{
										MarkdownDescription: "The operator: `==`, `!=`, `=~`, `!~` (regular " +
											"expressions, RE2 syntax), `contains`, `not contains`, `startswith`, " +
											"`not startswith`, `endswith`, `not endswith`, `in` or `not in`. Case " +
											"doesn't matter; it is stored as written.",
										Required:   true,
										Validators: []validator.String{stringvalidator.OneOfCaseInsensitive(archiveOps...)},
									},
									"value": schema.StringAttribute{
										MarkdownDescription: "The value compared with. For `=~` and `!~`, a regular " +
											"expression.",
										Required: true,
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

// archivePrefixValidator is archive-writer's validatePrefixValue.
type archivePrefixValidator struct{}

func (archivePrefixValidator) Description(context.Context) string {
	return "must be a valid archive prefix"
}

func (v archivePrefixValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (archivePrefixValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if msg := archivePrefixProblem(req.ConfigValue.ValueString()); msg != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid archive prefix", msg)
	}
}

func archivePrefixProblem(prefix string) string {
	switch {
	case len(prefix) > archiveMaxPrefixLen:
		return fmt.Sprintf("The prefix is %d characters; at most %d are allowed.", len(prefix), archiveMaxPrefixLen)
	case !archivePrefixRE.MatchString(prefix):
		return "The prefix may contain only letters, digits, _, - and /."
	case prefix == "":
		return ""
	}
	for _, seg := range strings.Split(prefix, "/") {
		if seg == "" {
			return "The prefix must not have empty segments: no leading, trailing or doubled /."
		}
	}
	return ""
}

// ValidateConfig checks what the attribute validators can't: unique names,
// and that regular expressions compile (archive-writer compiles them with
// Go's regexp, as the provider does).
func (r *ArchivesResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data ArchivesResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.Archive.IsNull() || data.Archive.IsUnknown() {
		return
	}
	var archives []archiveModel
	resp.Diagnostics.Append(data.Archive.ElementsAs(ctx, &archives, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	seen := map[string]int{}
	for i, a := range archives {
		p := path.Root("archive").AtListIndex(i)
		if !a.Name.IsUnknown() && !a.Name.IsNull() {
			name := a.Name.ValueString()
			if first, dup := seen[name]; dup {
				resp.Diagnostics.AddAttributeError(p.AtName("name"), "Duplicate archive name",
					fmt.Sprintf("Archives %d and %d are both named %q; archive names must be unique.", first, i, name))
			} else {
				seen[name] = i
			}
		}
		if a.Filter.IsNull() || a.Filter.IsUnknown() {
			continue
		}
		var filters []archiveFilterModel
		resp.Diagnostics.Append(a.Filter.ElementsAs(ctx, &filters, false)...)
		for j, f := range filters {
			if f.Op.IsUnknown() || f.Value.IsUnknown() || f.Op.IsNull() {
				continue
			}
			if op := strings.ToLower(f.Op.ValueString()); op != "=~" && op != "!~" {
				continue
			}
			if _, err := regexp.Compile(f.Value.ValueString()); err != nil {
				resp.Diagnostics.AddAttributeError(p.AtName("filter").AtListIndex(j).AtName("value"),
					"Invalid regular expression", fmt.Sprintf("%q doesn't compile: %s.", f.Value.ValueString(), err))
			}
		}
	}
}

func (r *ArchivesResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ModifyPlan refuses the plan when the install reports the resource as
// unavailable; warns, on create, which archives the apply deletes and, on
// update, which archives a prefix change recreates; and keeps the
// full_path of every archive the plan doesn't recreate.
func (r *ArchivesResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_archives", req, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var plan ArchivesResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || plan.Archive.IsUnknown() || plan.Archive.IsNull() {
		return
	}
	var planned []archiveModel
	resp.Diagnostics.Append(plan.Archive.ElementsAs(ctx, &planned, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if req.State.Raw.IsNull() {
		if r.client == nil {
			return
		}
		// Best effort: a failure here fails the apply anyway, and Create
		// checks again before any change.
		have, err := r.client.ListArchives(ctx)
		if err != nil {
			return
		}
		want := map[string]archiveModel{}
		known := true
		for _, a := range planned {
			if a.Name.IsUnknown() {
				return // can't tell which archives stay
			}
			want[a.Name.ValueString()] = a
			known = known && archiveModelKnown(ctx, a)
		}
		if known {
			specs := plan.specs(ctx, &resp.Diagnostics)
			if resp.Diagnostics.HasError() {
				return
			}
			if gone, changed := createConflicts(planArchiveChanges(have, specs)); len(gone)+len(changed) > 0 {
				resp.Diagnostics.AddError("Archives exist that differ from the configuration", createConflictsDetail(gone, changed))
			}
			return
		}
		var gone []string
		for _, h := range have {
			w, ok := want[h.Name]
			switch {
			case !ok:
				gone = append(gone, h.Name)
			case !w.Prefix.IsUnknown() && normalizeArchivePrefix(w.Prefix.ValueString()) != normalizeArchivePrefix(h.Prefix):
				gone = append(gone, h.Name) // recreated with the new prefix
			}
		}
		if len(gone) > 0 {
			resp.Diagnostics.AddError("Archives exist that differ from the configuration", createConflictsDetail(gone, nil))
		}
		return
	}

	var state ArchivesResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || state.Archive.IsNull() || state.Archive.IsUnknown() {
		return
	}
	var prior []archiveModel
	resp.Diagnostics.Append(state.Archive.ElementsAs(ctx, &prior, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	byName := map[string]archiveModel{}
	for _, a := range prior {
		byName[a.Name.ValueString()] = a
	}
	changed := false
	for i, a := range planned {
		if a.Name.IsUnknown() || a.Prefix.IsUnknown() {
			continue
		}
		old, ok := byName[a.Name.ValueString()]
		if !ok {
			continue
		}
		if normalizeArchivePrefix(old.Prefix.ValueString()) != normalizeArchivePrefix(a.Prefix.ValueString()) {
			resp.Diagnostics.AddWarning("Archive prefix change recreates the archive",
				fmt.Sprintf("Kloudfuse can't change an archive's prefix, so the apply deletes archive %q and creates "+
					"it anew with the prefix %q. What it wrote under %q stays in the bucket, but hydration no longer "+
					"finds it.", a.Name.ValueString(), a.Prefix.ValueString(), old.Prefix.ValueString()))
			continue
		}
		if a.FullPath.IsUnknown() && !old.FullPath.IsUnknown() {
			planned[i].FullPath = old.FullPath
			changed = true
		}
	}
	if !changed {
		return
	}
	list, d := archivesListValue(planned)
	resp.Diagnostics.Append(d...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("archive"), list)...)
	}
}

// archiveModelKnown is whether everything planArchiveChanges compares in
// a planned archive is known.
func archiveModelKnown(ctx context.Context, a archiveModel) bool {
	if a.Name.IsUnknown() || a.Prefix.IsUnknown() || a.IndexLogs.IsUnknown() || a.CompressionFormat.IsUnknown() ||
		a.Enabled.IsUnknown() || a.Filter.IsUnknown() {
		return false
	}
	var filters []archiveFilterModel
	if d := a.Filter.ElementsAs(ctx, &filters, false); d.HasError() {
		return false
	}
	for _, f := range filters {
		if f.Field.IsUnknown() || f.Op.IsUnknown() || f.Value.IsUnknown() {
			return false
		}
	}
	return true
}

// createConflicts is what creating the resource would do to archives that
// already exist: delete them (not configured, or configured with another
// prefix), or change them (filters, index_logs, compression, enabled, or
// their order). A create's plan shows none of that, so Create refuses both.
func createConflicts(ch archiveChanges) (gone, changed []string) {
	gone = ch.deletes
	seen := map[string]bool{}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			changed = append(changed, n)
		}
	}
	for _, p := range ch.patches {
		add(p.name)
	}
	for _, n := range ch.stops {
		add(n)
	}
	for _, n := range ch.starts {
		add(n)
	}
	for _, st := range ch.steps {
		if st.create == nil {
			add(st.name)
		}
	}
	return gone, changed
}

// createConflictsDetail explains why creating the resource refuses to
// start while archives it would delete or change exist.
func createConflictsDetail(gone, changed []string) string {
	var what []string
	if len(gone) > 0 {
		what = append(what, fmt.Sprintf("these %d aren't in the configuration (or are, with another prefix), so "+
			"they would be deleted: %s", len(gone), quoteList(gone)))
	}
	if len(changed) > 0 {
		what = append(what, fmt.Sprintf("these %d are configured differently (filters, index_logs, "+
			"compression_format, enabled or order), so they would be changed: %s", len(changed), quoteList(changed)))
	}
	return fmt.Sprintf("kloudfuse_archives owns every archive on the install, and creating it changes no existing "+
		"archive, since a create's plan can't show it: %s. Import the resource to adopt the install's archives "+
		"(terraform import <address> %s), then the plan shows what changes. Or configure them as they are.",
		strings.Join(what, "; "), archivesID)
}

func quoteList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(q, ", ")
}

func normalizeArchivePrefix(p string) string { return strings.Trim(p, "/") }

func archivesListValue(archives []archiveModel) (types.List, diag.Diagnostics) {
	elems := make([]attr.Value, 0, len(archives))
	var diags diag.Diagnostics
	for _, a := range archives {
		v, d := types.ObjectValue(archiveAttrTypes, map[string]attr.Value{
			"name": a.Name, "prefix": a.Prefix, "filter": a.Filter, "index_logs": a.IndexLogs,
			"compression_format": a.CompressionFormat, "enabled": a.Enabled, "full_path": a.FullPath,
		})
		diags.Append(d...)
		elems = append(elems, v)
	}
	l, d := types.ListValue(archiveType, elems)
	diags.Append(d...)
	return l, diags
}

// archiveSpec is one configured archive.
type archiveSpec struct {
	client.ArchiveCreate
	Enabled bool
}

// specs is the plan's archives, in order.
func (m *ArchivesResourceModel) specs(ctx context.Context, diags *diag.Diagnostics) []archiveSpec {
	var archives []archiveModel
	diags.Append(m.Archive.ElementsAs(ctx, &archives, false)...)
	out := make([]archiveSpec, 0, len(archives))
	for i, a := range archives {
		var filters []archiveFilterModel
		diags.Append(a.Filter.ElementsAs(ctx, &filters, false)...)
		s := archiveSpec{
			ArchiveCreate: client.ArchiveCreate{
				Name:              a.Name.ValueString(),
				Prefix:            a.Prefix.ValueString(),
				Filters:           client.ArchiveFilters{Conditions: []client.ArchiveCondition{}},
				Priority:          i,
				IndexLogs:         a.IndexLogs.IsNull() || a.IndexLogs.ValueBool(),
				CompressionFormat: a.CompressionFormat.ValueString(),
			},
			Enabled: a.Enabled.IsNull() || a.Enabled.ValueBool(),
		}
		if s.CompressionFormat == "" {
			s.CompressionFormat = "zstd"
		}
		for _, f := range filters {
			s.Filters.Conditions = append(s.Filters.Conditions, client.ArchiveCondition{
				Field: f.Field.ValueString(), Op: f.Op.ValueString(), Value: f.Value.ValueString(),
			})
		}
		out = append(out, s)
	}
	return out
}

// archivesValue is archive-writer's archives (in priority order) as the
// archive attribute.
func archivesValue(have []client.Archive, diags *diag.Diagnostics) types.List {
	models := make([]archiveModel, 0, len(have))
	for _, a := range have {
		conds := make([]attr.Value, 0, len(a.Filters.Conditions))
		for _, c := range a.Filters.Conditions {
			conds = append(conds, types.ObjectValueMust(archiveFilterAttrTypes, map[string]attr.Value{
				"field": types.StringValue(c.Field), "op": types.StringValue(c.Op), "value": types.StringValue(c.Value),
			}))
		}
		compression := a.CompressionFormat
		if compression == "" {
			compression = "zstd"
		}
		models = append(models, archiveModel{
			Name:              types.StringValue(a.Name),
			Prefix:            types.StringValue(a.Prefix),
			Filter:            types.ListValueMust(archiveFilterType, conds),
			IndexLogs:         types.BoolValue(a.IndexLogs),
			CompressionFormat: types.StringValue(compression),
			Enabled:           types.BoolValue(a.LifecycleState != client.ArchiveStateStopped),
			FullPath:          types.StringValue(a.FullPath),
		})
	}
	l, d := archivesListValue(models)
	diags.Append(d...)
	return l
}

// archiveStep creates (create != nil) or moves an archive to a priority.
type archiveStep struct {
	name     string
	priority int
	create   *archiveSpec
}

type archivePatchOp struct {
	name  string
	patch client.ArchivePatch
}

// archiveChanges is what turns the archives there are into the configured
// ones, in the order it's applied: deletes (archives not configured, and
// archives whose prefix changes), content changes, starts and stops of the
// archives kept, then creates and moves into the configured order (a new
// archive configured as disabled is stopped as soon as it's created).
type archiveChanges struct {
	deletes  []string
	replaced []string // the deletes that are recreated (prefix changes)
	patches  []archivePatchOp
	starts   []string
	stops    []string
	steps    []archiveStep
}

func archiveFiltersEqual(a, b []client.ArchiveCondition) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// planArchiveChanges computes the changes from have (in priority order) to
// want (in order). The archives kept move as little as possible: those in
// a longest run already in the configured order stay put, and each other
// one is moved (or created) right after its predecessor in want. Every
// priority accounts for the shifts the steps before it cause.
func planArchiveChanges(have []client.Archive, want []archiveSpec) archiveChanges {
	var ch archiveChanges
	wantIdx := make(map[string]int, len(want))
	for i, w := range want {
		wantIdx[w.Name] = i
	}
	haveByName := make(map[string]client.Archive, len(have))
	var work []string // the archives kept, in priority order
	for _, h := range have {
		haveByName[h.Name] = h
		i, ok := wantIdx[h.Name]
		if !ok {
			ch.deletes = append(ch.deletes, h.Name)
			continue
		}
		if normalizeArchivePrefix(h.Prefix) != normalizeArchivePrefix(want[i].Prefix) {
			ch.deletes = append(ch.deletes, h.Name)
			ch.replaced = append(ch.replaced, h.Name)
			delete(haveByName, h.Name)
			continue
		}
		work = append(work, h.Name)
	}

	for _, name := range work {
		h, w := haveByName[name], want[wantIdx[name]]
		var p client.ArchivePatch
		if !archiveFiltersEqual(h.Filters.Conditions, w.Filters.Conditions) {
			f := w.Filters
			p.Filters = &f
		}
		if h.IndexLogs != w.IndexLogs {
			v := w.IndexLogs
			p.IndexLogs = &v
		}
		if h.CompressionFormat != w.CompressionFormat {
			v := w.CompressionFormat
			p.CompressionFormat = &v
		}
		if p.Filters != nil || p.IndexLogs != nil || p.CompressionFormat != nil {
			ch.patches = append(ch.patches, archivePatchOp{name: name, patch: p})
		}
		started := h.LifecycleState != client.ArchiveStateStopped
		switch {
		case w.Enabled && !started:
			ch.starts = append(ch.starts, name)
		case !w.Enabled && started:
			ch.stops = append(ch.stops, name)
		}
	}

	stable := archiveStableSet(work, wantIdx)
	for i, w := range want {
		if stable[w.Name] {
			continue
		}
		j := indexOf(work, w.Name)
		if j >= 0 {
			work = append(work[:j], work[j+1:]...)
		}
		p := 0
		if i > 0 {
			p = indexOf(work, want[i-1].Name) + 1
		}
		work = append(work[:p], append([]string{w.Name}, work[p:]...)...)
		switch {
		case j < 0:
			spec := w
			spec.Priority = p
			ch.steps = append(ch.steps, archiveStep{name: w.Name, priority: p, create: &spec})
		case j != p:
			ch.steps = append(ch.steps, archiveStep{name: w.Name, priority: p})
		}
	}
	return ch
}

// archiveStableSet is a longest subsequence of work (names) already in
// want's order: the archives that needn't move.
func archiveStableSet(work []string, wantIdx map[string]int) map[string]bool {
	n := len(work)
	length, prev := make([]int, n), make([]int, n)
	best := -1
	for i := range n {
		length[i], prev[i] = 1, -1
		for j := range i {
			if wantIdx[work[j]] < wantIdx[work[i]] && length[j]+1 > length[i] {
				length[i], prev[i] = length[j]+1, j
			}
		}
		if best < 0 || length[i] > length[best] {
			best = i
		}
	}
	out := map[string]bool{}
	for i := best; i >= 0; i = prev[i] {
		out[work[i]] = true
	}
	return out
}

func indexOf(s []string, v string) int {
	for i, e := range s {
		if e == v {
			return i
		}
	}
	return -1
}

// applyArchiveChanges makes the changes, stopping at the first failure.
func applyArchiveChanges(ctx context.Context, c *client.Client, ch archiveChanges) error {
	for _, name := range ch.deletes {
		if err := c.DeleteArchive(ctx, name); err != nil {
			return fmt.Errorf("deleting archive %q: %w", name, err)
		}
	}
	for _, p := range ch.patches {
		if _, err := c.PatchArchive(ctx, p.name, p.patch); err != nil {
			return fmt.Errorf("updating archive %q: %w", p.name, err)
		}
	}
	for _, name := range ch.stops {
		if err := c.StopArchive(ctx, name); err != nil {
			return fmt.Errorf("stopping archive %q: %w", name, err)
		}
	}
	for _, name := range ch.starts {
		if err := c.StartArchive(ctx, name); err != nil {
			return fmt.Errorf("starting archive %q: %w", name, err)
		}
	}
	for _, s := range ch.steps {
		if s.create == nil {
			p := s.priority
			if _, err := c.PatchArchive(ctx, s.name, client.ArchivePatch{Priority: &p}); err != nil {
				return fmt.Errorf("moving archive %q to priority %d: %w", s.name, p, err)
			}
			continue
		}
		if _, err := c.CreateArchive(ctx, s.create.ArchiveCreate); err != nil {
			if client.IsConflict(err) && !client.IsManagedConflict(err) {
				return fmt.Errorf("creating archive %q: %w (an archive of that name was created since the "+
					"archives were read; apply again)", s.name, err)
			}
			return fmt.Errorf("creating archive %q: %w", s.name, err)
		}
		if !s.create.Enabled {
			if err := c.StopArchive(ctx, s.name); err != nil {
				return fmt.Errorf("stopping new archive %q: %w", s.name, err)
			}
		}
	}
	return nil
}

// archiveWriteError is the detail of a failed write. The lock's refusal can
// only reach the provider if something on the way drops its managed-by
// header.
func archiveWriteError(err error) string {
	if client.IsManagedConflict(err) {
		return err.Error() + "\n\nThe archives are locked as Managed by Terraform, and the request reached " +
			"archive-writer without the provider's X-Kloudfuse-Managed-By header. Check that no proxy between " +
			"Terraform and Kloudfuse strips it."
	}
	return err.Error()
}

// reconcile turns the install's archives into want. known maps the archives
// in the prior state to their prefixes (normalized): only those, still with
// that prefix, may be deleted. With known nil (Create) no existing archive
// may be deleted or changed. Anything else fails it before any change.
func (r *ArchivesResource) reconcile(ctx context.Context, want []archiveSpec, known map[string]string, diags *diag.Diagnostics) {
	have, err := r.client.ListArchives(ctx)
	if err != nil {
		diags.AddError("Failed to read the archives", err.Error())
		return
	}
	ch := planArchiveChanges(have, want)
	if known == nil {
		if gone, changed := createConflicts(ch); len(gone)+len(changed) > 0 {
			diags.AddError("Archives exist that differ from the configuration", createConflictsDetail(gone, changed))
			return
		}
	}
	livePrefix := make(map[string]string, len(have))
	for _, h := range have {
		livePrefix[h.Name] = normalizeArchivePrefix(h.Prefix)
	}
	var unknown []string
	for _, n := range ch.deletes {
		if p, ok := known[n]; !ok || p != livePrefix[n] {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) > 0 {
		diags.AddError("Archives changed since the plan",
			fmt.Sprintf("These %d archives would be deleted, but weren't in the state the plan was made from, or "+
				"were there with another prefix (they were created, or recreated with another prefix, since): %s. "+
				"Nothing was changed. Plan again: the plan then shows their deletion, or add them to the "+
				"configuration.", len(unknown), quoteList(unknown)))
		return
	}
	if err := applyArchiveChanges(ctx, r.client, ch); err != nil {
		diags.AddError("Failed to apply the archives", archiveWriteError(err)+
			"\n\nThe changes before this one were applied; the next plan shows what's left.")
	}
}

// stateArchives maps the archives in a state to their prefixes
// (normalized).
func stateArchives(ctx context.Context, m ArchivesResourceModel, diags *diag.Diagnostics) map[string]string {
	out := map[string]string{}
	if m.Archive.IsNull() || m.Archive.IsUnknown() {
		return out
	}
	var archives []archiveModel
	diags.Append(m.Archive.ElementsAs(ctx, &archives, false)...)
	for _, a := range archives {
		out[a.Name.ValueString()] = normalizeArchivePrefix(a.Prefix.ValueString())
	}
	return out
}

// setState saves the install's archives (and the given lock state) as the
// resource's state.
func (r *ArchivesResource) setState(ctx context.Context, managed types.Bool, state interface {
	Set(context.Context, any) diag.Diagnostics
}, diags *diag.Diagnostics) {
	have, err := r.client.ListArchives(ctx)
	if err != nil {
		diags.AddError("Failed to read the archives", err.Error())
		return
	}
	m := ArchivesResourceModel{ID: types.StringValue(archivesID), Managed: managed, Archive: archivesValue(have, diags)}
	if diags.HasError() {
		return
	}
	diags.Append(state.Set(ctx, &m)...)
}

func (r *ArchivesResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ArchivesResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want := plan.specs(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.reconcile(ctx, want, nil, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	managed := lockAfterCreate(ctx, r.client, client.ManagedTypeArchiveConfig, client.ArchiveConfigMarkerName, &resp.Diagnostics)
	r.setState(ctx, managed, &resp.State, &resp.Diagnostics)
}

func (r *ArchivesResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	managed := readLocked(ctx, r.client, client.ManagedTypeArchiveConfig, client.ArchiveConfigMarkerName, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.setState(ctx, managed, &resp.State, &resp.Diagnostics)
}

func (r *ArchivesResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, prior ArchivesResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want := plan.specs(ctx, &resp.Diagnostics)
	known := stateArchives(ctx, prior, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.reconcile(ctx, want, known, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		// Save what was applied, from the install; resp.State holds the
		// prior state if that fails too.
		var readDiags diag.Diagnostics
		r.setState(ctx, prior.Managed, &resp.State, &readDiags)
		return
	}
	managed := lockObject(ctx, r.client, client.ManagedTypeArchiveConfig, client.ArchiveConfigMarkerName, &resp.Diagnostics)
	r.setState(ctx, managed, &resp.State, &resp.Diagnostics)
}

// Delete deletes the archives in the state and removes the lock. One
// created since the plan (not in the state, or there with another prefix)
// is left, with a warning.
func (r *ArchivesResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var prior ArchivesResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	known := stateArchives(ctx, prior, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	have, err := r.client.ListArchives(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the archives", err.Error())
		return
	}
	var deleted, left []string
	// From the last, so no archive's priority shifts.
	for i := len(have) - 1; i >= 0; i-- {
		if p, ok := known[have[i].Name]; !ok || p != normalizeArchivePrefix(have[i].Prefix) {
			left = append(left, have[i].Name)
			continue
		}
		if err := r.client.DeleteArchive(ctx, have[i].Name); err != nil {
			resp.Diagnostics.AddError("Failed to delete the archives",
				fmt.Sprintf("Deleting archive %q: %s", have[i].Name, archiveWriteError(err)))
			return
		}
		deleted = append(deleted, have[i].Name)
	}
	if len(deleted) > 0 {
		resp.Diagnostics.AddWarning("Archived data is kept",
			fmt.Sprintf("Deleted %d archives. What they wrote stays in the bucket: Kloudfuse doesn't delete archived "+
				"objects.", len(deleted)))
	}
	if len(left) > 0 {
		slices.Reverse(left)
		resp.Diagnostics.AddWarning("Archives left in place",
			fmt.Sprintf("These %d archives weren't in the state the plan was made from, or were there with another "+
				"prefix (created or recreated since), so they weren't deleted: %s.", len(left), quoteList(left)))
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeArchiveConfig, client.ArchiveConfigMarkerName); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the archives' Managed by Terraform marker",
			fmt.Sprintf("The archives were deleted, but their marker in user-mgmt-service wasn't removed, so the UI "+
				"still can't create archives: %s", err))
	}
}

// ImportState takes the singleton's id, "default".
func (r *ArchivesResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != archivesID {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Import with the ID %q.", archivesID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), archivesID)...)
}
