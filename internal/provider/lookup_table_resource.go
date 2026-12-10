package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                   = &LookupTableResource{}
	_ resource.ResourceWithConfigure      = &LookupTableResource{}
	_ resource.ResourceWithImportState    = &LookupTableResource{}
	_ resource.ResourceWithModifyPlan     = &LookupTableResource{}
	_ resource.ResourceWithValidateConfig = &LookupTableResource{}
)

var (
	// lookupTableNameRE is the table name logs-query-service accepts.
	lookupTableNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	// lookupTableColumnRE is a column name logs-query-service keeps as it
	// is (NormalizeToProm turns every other character into "_").
	lookupTableColumnRE = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
)

// lookupTableDataTypes are the column types the UI offers (Pinot's).
var lookupTableDataTypes = []string{"STRING", "INT", "LONG", "FLOAT", "DOUBLE", "BIG_DECIMAL", "BOOLEAN", "TIMESTAMP", "JSON"}

// lookupTableMaxFileBytes caps the CSV file. logs-query-service accepts up
// to 50 MB, but its GraphQL server reads at most 32 MiB of a multipart
// request; this leaves room for the request's other parts.
const lookupTableMaxFileBytes = 32_000_000

// NewLookupTableResource returns the kloudfuse_lookup_table resource.
func NewLookupTableResource() resource.Resource { return &LookupTableResource{} }

// LookupTableResource manages a lookup table in logs-query-service.
type LookupTableResource struct {
	client *client.Client
}

// LookupTableResourceModel is the resource's state.
type LookupTableResourceModel struct {
	ID                types.String           `tfsdk:"id"`
	TableName         types.String           `tfsdk:"table_name"`
	File              types.String           `tfsdk:"file"`
	FileSHA256        types.String           `tfsdk:"file_sha256"`
	PrimaryKeyColumns []types.String         `tfsdk:"primary_key_columns"`
	Dimensions        []LookupTableDimension `tfsdk:"dimensions"`
	Folder            types.String           `tfsdk:"folder"`
	Managed           types.Bool             `tfsdk:"managed"`
}

// LookupTableDimension is a column.
type LookupTableDimension struct {
	Name types.String `tfsdk:"name"`
	Type types.String `tfsdk:"type"`
}

func (r *LookupTableResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_lookup_table"
}

func (r *LookupTableResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	column := stringvalidator.RegexMatches(lookupTableColumnRE,
		"must contain only letters, digits and _ (Kloudfuse would turn any other character into _)")
	resp.Schema = schema.Schema{
		MarkdownDescription: "A lookup table: reference data uploaded from a CSV file, which log queries join on " +
			"with `lookup`. The table's rows are the file's: when the file's content changes, the next apply " +
			"uploads it and replaces every row. Changing the name, the columns or the primary key replaces the table.\n\n" +
			"Kloudfuse doesn't report a table's rows, so `file_sha256` is the hash of the local file as last applied: " +
			"rows changed outside Terraform aren't detected. The lock blocks uploads from the UI, but not a scheduled " +
			"search whose contact point writes into a lookup table (mode `REPLACE` or `MERGE`): pointing one at a " +
			"Terraform-managed table makes its rows differ from the file until the next upload.\n\n" +
			"Creating a table whose name is taken fails (Kloudfuse would replace that table): import it instead. An " +
			"import doesn't know the file, so the first apply after it uploads `file` in place, replacing the rows; " +
			"the columns and primary key must match the table's, or the table is replaced.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "The table name, and the import ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"table_name": schema.StringAttribute{
				MarkdownDescription: "Name of the table: a letter, then letters, digits and `_`. Changing it replaces " +
					"the table.",
				Required: true,
				Validators: []validator.String{stringvalidator.RegexMatches(lookupTableNameRE,
					"must start with a letter, followed by letters, digits and _")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"file": schema.StringAttribute{
				MarkdownDescription: "Path to the CSV file the rows are loaded from, for example " +
					"`\"${path.module}/regions.csv\"`. Its first line is the header, naming the columns as " +
					"`dimensions` does. At most 32 MB. It's read at plan time: a missing or larger file is a plan " +
					"error, except that a file removed after it was uploaded is only a warning (the table keeps its " +
					"rows, and can still be destroyed).",
				Required:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"file_sha256": schema.StringAttribute{
				MarkdownDescription: "SHA-256 of `file`'s content as last uploaded. When the file's content changes, " +
					"the plan shows a new hash, and applying uploads the file in place of every row. Kloudfuse " +
					"doesn't report the table's content, so rows changed outside Terraform aren't detected. Empty " +
					"after an import: the first apply then uploads the file.",
				Computed: true,
			},
			"primary_key_columns": schema.ListAttribute{
				MarkdownDescription: "The columns whose values identify a row, from `dimensions`. Changing them " +
					"replaces the table.",
				ElementType: types.StringType,
				Required:    true,
				Validators: []validator.List{listvalidator.SizeAtLeast(1), listvalidator.UniqueValues(),
					listvalidator.ValueStringsAre(column)},
				PlanModifiers: []planmodifier.List{listplanmodifier.RequiresReplace()},
			},
			"dimensions": schema.ListNestedAttribute{
				MarkdownDescription: "The table's columns, in the file's order. Changing them replaces the table.",
				Required:            true,
				Validators:          []validator.List{listvalidator.SizeAtLeast(1)},
				PlanModifiers:       []planmodifier.List{listplanmodifier.RequiresReplace()},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							MarkdownDescription: "Column name: letters, digits and `_` (Kloudfuse turns any other " +
								"character into `_`, so other names are refused rather than renamed).",
							Required:   true,
							Validators: []validator.String{column},
						},
						"type": schema.StringAttribute{
							MarkdownDescription: "Column type, in capitals: one of `STRING`, `INT`, `LONG`, `FLOAT`, " +
								"`DOUBLE`, `BIG_DECIMAL`, `BOOLEAN`, `TIMESTAMP` and `JSON`.",
							Required:   true,
							Validators: []validator.String{stringvalidator.OneOf(lookupTableDataTypes...)},
						},
					},
				},
			},
			"folder": schema.StringAttribute{
				MarkdownDescription: "Uid of the folder the table is filed in, for example " +
					"`kloudfuse_folder.logs.uid`. `\"\"` (the default) is the root folder. Changed in place. Needs " +
					"folder mapping on the install: without it, Kloudfuse doesn't keep the folder, and only `\"\"` is " +
					"stable.",
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString(""),
				Validators: []validator.String{logsFolderUID{}},
			},
		},
	}
}

func (r *LookupTableResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	// Lists, not slices: either may be unknown (from another resource)
	// until apply, and is then checked at apply's validation.
	var dimsList, pksList types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("dimensions"), &dimsList)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("primary_key_columns"), &pksList)...)
	if resp.Diagnostics.HasError() || dimsList.IsNull() || dimsList.IsUnknown() || pksList.IsNull() || pksList.IsUnknown() {
		return
	}
	for _, e := range dimsList.Elements() {
		if e.IsUnknown() {
			return
		}
	}
	var dims []LookupTableDimension
	var pks []types.String
	resp.Diagnostics.Append(dimsList.ElementsAs(ctx, &dims, false)...)
	resp.Diagnostics.Append(pksList.ElementsAs(ctx, &pks, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(lookupColumnDiags(dims, pks)...)
}

// lookupColumnDiags checks the columns as a whole: no dimension listed
// twice, and every primary key column a dimension. Values not known yet are
// skipped, so ValidateConfig checks what planning knows and Create checks
// the resolved values (a list from another resource is known only then).
func lookupColumnDiags(dims []LookupTableDimension, pks []types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	names := map[string]bool{}
	for i, d := range dims {
		if d.Name.IsUnknown() || d.Name.IsNull() {
			return diags // can't check the primary key yet
		}
		n := d.Name.ValueString()
		if names[n] {
			diags.AddAttributeError(path.Root("dimensions").AtListIndex(i).AtName("name"),
				"Duplicate column", fmt.Sprintf("Column %q is listed twice.", n))
		}
		names[n] = true
	}
	for i, pk := range pks {
		if pk.IsUnknown() || pk.IsNull() {
			continue
		}
		if !names[pk.ValueString()] {
			diags.AddAttributeError(path.Root("primary_key_columns").AtListIndex(i),
				"Unknown primary key column", fmt.Sprintf("%q isn't one of the table's dimensions.", pk.ValueString()))
		}
	}
	return diags
}

// ModifyPlan plans file_sha256 from the file's current content: a changed
// hash is an in-place upload.
func (r *LookupTableResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_lookup_table", req, &resp.Diagnostics)
	var file types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("file"), &file)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if file.IsUnknown() || file.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("file_sha256"), types.StringUnknown())...)
		return
	}
	// The file of an existing table, gone since: a warning, so that
	// destroying (whose refresh plans the resource too) still works. A
	// replacement isn't affected: Terraform plans the new table as a create
	// (no prior state), which needs the file.
	if !req.State.Raw.IsNull() {
		var prior LookupTableResourceModel
		resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if _, err := os.Stat(file.ValueString()); errors.Is(err, fs.ErrNotExist) &&
			prior.File.ValueString() == file.ValueString() && !prior.FileSHA256.IsNull() {
			resp.Diagnostics.AddAttributeWarning(path.Root("file"), "Lookup table file not found",
				fmt.Sprintf("%s doesn't exist. The table keeps the rows last uploaded from it; restore the file, or "+
					"point file at another, to change them.", file.ValueString()))
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("file_sha256"), prior.FileSHA256)...)
			return
		}
	}
	_, sum, diags := readLookupTableFile(file.ValueString())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("file_sha256"), sum)...)
}

// readLookupTableFile reads a lookup table's CSV file, checking its size,
// and returns its content and SHA-256.
func readLookupTableFile(name string) ([]byte, string, diag.Diagnostics) {
	var diags diag.Diagnostics
	fail := func(summary, detail string) ([]byte, string, diag.Diagnostics) {
		diags.AddAttributeError(path.Root("file"), summary, detail)
		return nil, "", diags
	}
	st, err := os.Stat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fail("Lookup table file not found", fmt.Sprintf("%s doesn't exist.", name))
	case err != nil:
		return fail("Can't read the lookup table file", err.Error())
	case st.IsDir():
		return fail("Lookup table file is a directory", fmt.Sprintf("%s is a directory, not a CSV file.", name))
	case st.Size() > lookupTableMaxFileBytes:
		return fail("Lookup table file too large",
			fmt.Sprintf("%s is %d bytes; a lookup table's file can be at most %d bytes (32 MB).", name, st.Size(), lookupTableMaxFileBytes))
	case st.Size() == 0:
		return fail("Lookup table file is empty", fmt.Sprintf("%s is empty: it needs at least a header line.", name))
	}
	content, err := os.ReadFile(name)
	if err != nil {
		return fail("Can't read the lookup table file", err.Error())
	}
	if len(content) > lookupTableMaxFileBytes {
		return fail("Lookup table file too large", fmt.Sprintf("%s is over %d bytes.", name, lookupTableMaxFileBytes))
	}
	h := sha256.Sum256(content)
	return content, hex.EncodeToString(h[:]), diags
}

// readPlannedFile reads the file for an apply, refusing one that changed
// since the plan.
func readPlannedFile(plan *LookupTableResourceModel, diags *diag.Diagnostics) []byte {
	content, sum, d := readLookupTableFile(plan.File.ValueString())
	diags.Append(d...)
	if diags.HasError() {
		return nil
	}
	if !plan.FileSHA256.IsUnknown() && plan.FileSHA256.ValueString() != sum {
		diags.AddAttributeError(path.Root("file"), "Lookup table file changed since the plan",
			fmt.Sprintf("%s changed after the plan was made. Plan again.", plan.File.ValueString()))
		return nil
	}
	plan.FileSHA256 = types.StringValue(sum)
	return content
}

func (r *LookupTableResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *LookupTableResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan LookupTableResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Columns from another resource were unknown when the config was
	// validated: check them now, resolved, before anything is created.
	resp.Diagnostics.Append(lookupColumnDiags(plan.Dimensions, plan.PrimaryKeyColumns)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.TableName.ValueString()
	content := readPlannedFile(&plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// A create over an existing name replaces that table.
	existing, err := r.client.GetLookupTable(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create lookup table", err.Error())
		return
	}
	if existing != nil {
		resp.Diagnostics.AddError("Lookup table already exists",
			fmt.Sprintf("A lookup table named %q already exists. Import it instead: terraform import <address> %s. "+
				"(Creating it would replace that table's rows.)", name, name))
		return
	}
	in := client.LookupTableInput{
		TableName: name,
		Filename:  filepath.Base(plan.File.ValueString()),
		Content:   content,
		FolderUID: plan.Folder.ValueString(),
	}
	for _, pk := range plan.PrimaryKeyColumns {
		in.PrimaryKeyColumns = append(in.PrimaryKeyColumns, pk.ValueString())
	}
	for _, d := range plan.Dimensions {
		in.Dimensions = append(in.Dimensions, client.LookupTableDimension{Name: d.Name.ValueString(), DataType: d.Type.ValueString()})
	}
	if err := r.client.CreateLookupTable(ctx, in); err != nil {
		resp.Diagnostics.AddError("Failed to create lookup table", err.Error())
		// logs-query-service makes the schema and the table before it
		// uploads the rows, and doesn't undo them when the upload fails (or
		// the response is lost): keep a table that exists now in the state,
		// so Terraform marks it tainted and the next apply replaces it,
		// rather than refusing to create over it.
		t, gerr := r.client.GetLookupTable(ctx, name)
		if gerr != nil {
			// The list fails as a whole when Pinot can't be read: whether
			// the table was made is unknown.
			resp.Diagnostics.AddError("Lookup table may have been created incompletely",
				fmt.Sprintf("Creating lookup table %q failed, and the lookup tables couldn't be listed afterwards "+
					"to tell whether it was made anyway: %s. If it exists now, the next apply refuses to create "+
					"over it: import it (terraform import <address> %s) and apply, which uploads the file again.",
					name, gerr, name))
			return
		}
		if t != nil {
			plan.ID = types.StringValue(name)
			plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLookupTable, name, &resp.Diagnostics)
			resp.Diagnostics.AddError("Lookup table created incompletely",
				fmt.Sprintf("Lookup table %q exists although its creation failed, so its rows may be missing. It's "+
					"saved in the state as tainted: the next apply deletes it and creates it again.", name))
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		}
		return
	}
	plan.ID = types.StringValue(name)
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeLookupTable, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *LookupTableResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state LookupTableResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	t, err := r.client.GetLookupTable(ctx, state.TableName.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read lookup table", err.Error())
		return
	}
	if t == nil {
		if goneFromState(ctx, r.client, client.ManagedTypeLookupTable, state.TableName.ValueString(), "lookup table",
			"logs-query-service leaves a table out of its list when the token can't see its folder (the "+
				"folder's permissions).",
			&resp.Diagnostics) {
			resp.State.RemoveResource(ctx)
		}
		return
	}
	state.ID = types.StringValue(t.TableName)
	state.TableName = types.StringValue(t.TableName)
	state.PrimaryKeyColumns = make([]types.String, 0, len(t.PrimaryKeyColumns))
	for _, pk := range t.PrimaryKeyColumns {
		state.PrimaryKeyColumns = append(state.PrimaryKeyColumns, types.StringValue(pk))
	}
	state.Dimensions = make([]LookupTableDimension, 0, len(t.Dimensions))
	for _, d := range t.Dimensions {
		state.Dimensions = append(state.Dimensions, LookupTableDimension{Name: types.StringValue(d.Name), Type: types.StringValue(d.DataType)})
	}
	folder := ""
	if t.FolderUID != nil {
		folder = *t.FolderUID
	}
	state.Folder = types.StringValue(folder)
	// file and file_sha256 stay: Kloudfuse doesn't report the content.
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeLookupTable, t.TableName, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *LookupTableResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state LookupTableResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.TableName.ValueString()
	var edit client.EditLookupTableInput
	// After an import file_sha256 is null: the file is uploaded.
	if plan.FileSHA256.IsUnknown() || plan.FileSHA256.ValueString() != state.FileSHA256.ValueString() || state.FileSHA256.IsNull() {
		edit.Content = readPlannedFile(&plan, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		if plan.FileSHA256.ValueString() == state.FileSHA256.ValueString() {
			edit.Content = nil // unknown at plan time, unchanged after all
		}
		edit.Filename = filepath.Base(plan.File.ValueString())
	}
	if f := plan.Folder.ValueString(); f != state.Folder.ValueString() {
		edit.NewFolderUID = &f
	}
	if edit.Content != nil || edit.NewFolderUID != nil {
		if err := r.client.EditLookupTable(ctx, name, edit); err != nil {
			resp.Diagnostics.AddError("Failed to update lookup table", err.Error())
			return
		}
	}
	plan.ID = types.StringValue(name)
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeLookupTable, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *LookupTableResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state LookupTableResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.TableName.ValueString()
	if err := r.client.DeleteLookupTable(ctx, name); err != nil {
		resp.Diagnostics.AddError("Failed to delete lookup table", err.Error())
		return
	}
	if err := r.client.DetachManagedObject(ctx, client.ManagedTypeLookupTable, name); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the lookup table's Managed by Terraform marker",
			fmt.Sprintf("Lookup table %s was deleted, but its marker in user-mgmt-service wasn't removed: %s", name, err))
	}
}

// ImportState takes the table name. The file isn't known: the first apply
// after the import uploads it, replacing the table's rows in place.
func (r *LookupTableResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !lookupTableNameRE.MatchString(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected a lookup table's name (a letter, then letters, digits and _), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("table_name"), req.ID)...)
}
