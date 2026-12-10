package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

var (
	_ resource.Resource                = &ContactPointResource{}
	_ resource.ResourceWithConfigure   = &ContactPointResource{}
	_ resource.ResourceWithImportState = &ContactPointResource{}
	_ resource.ResourceWithModifyPlan  = &ContactPointResource{}

	_ resource.ResourceWithValidateConfig = &ContactPointResource{}
)

// secretSettingKeys are the settings Grafana treats as secret, by
// integration type (lowercase), as dotted paths into the settings object:
// the Secure fields of grafana/alerting's receivers/<type>/v1 schemas
// (GetSecretFieldsPaths, at the commit Grafana v12.4.3 pins). Grafana
// returns them as [REDACTED], so in `settings` they could never be compared
// and would sit in state in plain text: they belong in secure_settings,
// under the same dotted path.
var secretSettingKeys = map[string][]string{
	"prometheus-alertmanager": {"basicAuthPassword"},
	"dingding":                {"url"},
	"discord":                 {"url"},
	"googlechat":              {"url"},
	"jira":                    {"user", "password", "api_token"},
	"kafka":                   {"password"},
	"line":                    {"token"},
	"mqtt":                    {"password", "tlsConfig.caCertificate", "tlsConfig.clientCertificate", "tlsConfig.clientKey"},
	"oncall":                  {"password", "authorization_credentials"},
	"opsgenie":                {"apiKey"},
	"pagerduty":               {"integrationKey"},
	"pushover":                {"apiToken", "userKey"},
	"sensugo":                 {"apikey"},
	"slack":                   {"token", "url"},
	"sns":                     {"sigv4.access_key", "sigv4.secret_key"},
	"telegram":                {"bottoken"},
	"threema":                 {"api_secret"},
	"victorops":               {"url"},
	"webex":                   {"bot_token"},
	"webhook": {"password", "authorization_credentials", "hmacConfig.secret",
		"tlsConfig.caCertificate", "tlsConfig.clientCertificate", "tlsConfig.clientKey",
		"http_config.oauth2.client_secret", "http_config.oauth2.tls_config.caCertificate",
		"http_config.oauth2.tls_config.clientCertificate", "http_config.oauth2.tls_config.clientKey"},
	"wecom": {"url", "secret"},
}

// isSecretSetting reports whether the dotted path is a secret setting of
// the type. Grafana matches settings keys case-insensitively.
func isSecretSetting(typ, path string) bool {
	for _, k := range secretSettingKeys[strings.ToLower(typ)] {
		if strings.EqualFold(k, path) {
			return true
		}
	}
	return false
}

// settingPaths calls fn with the dotted path of every value in settings,
// objects included, outermost first.
func settingPaths(settings map[string]any, prefix string, fn func(path string, v any)) {
	for k, v := range settings {
		p := prefix + k
		fn(p, v)
		if m, ok := v.(map[string]any); ok {
			settingPaths(m, p+".", fn)
		}
	}
}

// setSettingPath sets the value at a dotted path, creating the objects on
// the way; it does nothing when a non-object is in the way.
func setSettingPath(settings map[string]any, path string, v any) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := settings[p].(map[string]any)
		if !ok {
			if _, set := settings[p]; set {
				return
			}
			next = map[string]any{}
			settings[p] = next
		}
		settings = next
	}
	settings[parts[len(parts)-1]] = v
}

// NewContactPointResource returns the kloudfuse_contact_point resource.
func NewContactPointResource() resource.Resource { return &ContactPointResource{} }

// ContactPointResource manages a contact point (a Grafana receiver: the
// integrations sharing one name) and, as the Kloudfuse UI does, its route in
// the notification policy tree.
type ContactPointResource struct {
	client *client.Client
}

// ContactPointResourceModel is the resource's state.
type ContactPointResourceModel struct {
	ID           types.String       `tfsdk:"id"`
	Name         types.String       `tfsdk:"name"`
	Integrations []IntegrationModel `tfsdk:"integration"`
	MuteTimings  types.Set          `tfsdk:"mute_timings"`
	Routed       types.Bool         `tfsdk:"routed"`
	Managed      types.Bool         `tfsdk:"managed"`
}

// IntegrationModel is one integration block.
type IntegrationModel struct {
	UID                   types.String `tfsdk:"uid"`
	Type                  types.String `tfsdk:"type"`
	Settings              types.String `tfsdk:"settings"`
	SecureSettings        types.Map    `tfsdk:"secure_settings"`
	DisableResolveMessage types.Bool   `tfsdk:"disable_resolve_message"`
}

func (r *ContactPointResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_contact_point"
}

func (r *ContactPointResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A contact point: one or more integrations (Slack, PagerDuty, email, webhook and the " +
			"other Grafana notifiers) sharing a name. As in the Kloudfuse UI, the contact point owns a route at the " +
			"root of the notification policy tree that matches the label `<name>=\"true\"`, so an alert rule " +
			"notifies it by carrying that label. Renaming relabels the alert rules that select it, as the UI does. " +
			"A contact point that alert rules still select can't be destroyed.\n\n" +
			"Integration blocks are matched to the existing integrations by `uid` when it is set, otherwise by " +
			"type (preferring the integration whose settings match), never by position: reordering the blocks " +
			"updates the integrations in place, and changing a block's type replaces that integration (Grafana " +
			"can't change an integration's type). Two integrations of the same type with the same non-secret settings can't be told apart " +
			"that way; give their blocks a `uid` (or their secrets in `secure_settings`).\n\n" +
			"An import lists the integrations by type, then `uid` (Grafana's own order isn't stable). Write the " +
			"blocks in that order and the first plan after the import is empty. In another order it shows the " +
			"blocks reordered: the apply updates each integration in place (nothing is deleted or recreated, and " +
			"secrets not in the configuration are kept) and records the configuration's order.",
		Attributes: map[string]schema.Attribute{
			"managed": managedAttribute(),
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `name`.",
				Computed:            true,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Contact point name, unique. Alert rules select it with the label `<name>=\"true\"`.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1), noSlash(), notDotSegment()},
			},
			"mute_timings": schema.SetAttribute{
				MarkdownDescription: "Names of mute timings (suppress schedules) applied to the contact point's route.",
				ElementType:         types.StringType,
				Optional:            true,
				Computed:            true,
				Default:             setdefault.StaticValue(types.SetValueMust(types.StringType, []attr.Value{})),
			},
			"routed": schema.BoolAttribute{
				MarkdownDescription: "Whether the contact point's route is in the notification policy tree as " +
					"configured. Reads `false` when the route was removed or changed outside Terraform (for " +
					"example by a UI save of another contact point racing this one); the next apply restores it. " +
					"Contact points in one Terraform run update the tree one at a time, but separate runs (two " +
					"workspaces or configurations applying at once) aren't serialized: one can overwrite the " +
					"other's route change, which then shows here.",
				Computed:      true,
				PlanModifiers: []planmodifier.Bool{planManagedTrue{}},
			},
		},
		Blocks: map[string]schema.Block{
			"integration": schema.ListNestedBlock{
				MarkdownDescription: "An integration. At least one.",
				Validators:          []validator.List{listvalidator.IsRequired(), listvalidator.SizeAtLeast(1)},
				NestedObject: schema.NestedBlockObject{
					Attributes: map[string]schema.Attribute{
						"uid": schema.StringAttribute{
							MarkdownDescription: "Grafana's uid for the integration. Optional: set it to tie the block " +
								"to one existing integration (useful for two integrations of the same type whose " +
								"secrets aren't in the configuration), or to choose a new integration's uid. When " +
								"it isn't set, blocks are matched to the existing integrations by type, preferring " +
								"one whose settings match, not by position; see the resource description. When a " +
								"block's settings don't single out one integration of its type (say, one of two " +
								"Slack integrations removed and the other's settings changed), the plan fails and " +
								"asks for `uid` rather than guess.",
							Optional:      true,
							Computed:      true,
							PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
							Validators: []validator.String{
								stringvalidator.RegexMatches(integrationUIDRE, "must be 1-40 letters, digits, '-' or '_'"),
							},
						},
						"type": schema.StringAttribute{
							MarkdownDescription: "Notifier type, e.g. `slack`, `pagerduty`, `email`, `webhook`, `opsgenie`, `teams`.",
							Required:            true,
							Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
						},
						"settings": schema.StringAttribute{
							MarkdownDescription: "Non-secret settings as a JSON object (use `jsonencode`), in Grafana's " +
								"format for the notifier type. Only the keys set here are compared on read, so " +
								"defaults Grafana adds don't show as drift. A setting Grafana treats as secret " +
								"(e.g. Slack's `url` or `token`, PagerDuty's `integrationKey`) is refused here: put it " +
								"in `secure_settings`.",
							Optional:   true,
							Computed:   true,
							Default:    stringdefault.StaticString("{}"),
							Validators: []validator.String{jsonObject()},
						},
						"secure_settings": schema.MapAttribute{
							MarkdownDescription: "Secret settings (webhook URLs, tokens, passwords), merged into " +
								"`settings` when written. Grafana never returns them, so changes made outside " +
								"Terraform aren't detected. Removing a key here leaves the stored secret in place. " +
								"A secret inside an object takes its dotted path as the key (a webhook's " +
								"`tlsConfig.clientKey`, `hmacConfig.secret` or `http_config.oauth2.client_secret`, " +
								"SNS's `sigv4.secret_key`). Keep those here for as long as they're needed: Grafana " +
								"(12.4) keeps a stored secret on an update only when it's a top-level setting, so an " +
								"update without a nested one clears it.",
							ElementType: types.StringType,
							Optional:    true,
							Sensitive:   true,
						},
						"disable_resolve_message": schema.BoolAttribute{
							MarkdownDescription: "Don't send a message when the alert resolves.",
							Optional:            true,
							Computed:            true,
							Default:             booldefault.StaticBool(false),
						},
					},
				},
			},
		},
	}
}

func (r *ContactPointResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	requirePlanAvailable(ctx, r.client, "kloudfuse_contact_point", req, resp)
	// id follows name.
	var name types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("name"), &name)...)
	if !name.IsUnknown() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), name)...)
	}
	if req.State.Raw.IsNull() {
		return
	}
	var plan, state ContactPointResourceModel
	var config []IntegrationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("integration"), &config)...)
	if resp.Diagnostics.HasError() || len(config) != len(plan.Integrations) {
		return
	}
	// Each block is planned with the uid of the existing integration it
	// updates in place (see pairIntegrations); a block paired with none is
	// created, so its uid is unknown until apply.
	uids, diags := pairIntegrations(config, state.Integrations)
	resp.Diagnostics.Append(diags...)
	for i, uid := range uids {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx,
			path.Root("integration").AtListIndex(i).AtName("uid"), uid)...)
	}
}

// integrationUIDRE is Grafana's uid rule (util.IsValidShortUID, at most 40).
var integrationUIDRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`)

// pairIntegrations picks, for each configured block, the existing
// integration (from state) it updates in place, and returns the planned uids:
// that integration's uid, the configured uid, or unknown (created). Pairing
// never goes by position, so reordering the blocks, or removing one of two
// integrations of a type, doesn't write one integration's settings onto
// another (whose stored secrets, kept by sending [REDACTED], would then go
// with the wrong settings). In order:
//
//  1. a block that sets uid takes that integration (which must have the
//     same type; a uid not in state is a new integration created with it);
//  2. an unchanged block takes the first unpaired integration of its type
//     whose settings are exactly the block's, and whose secure_settings (as
//     configured earlier) match the block's: the integration's settings
//     stay as they are, so no secret goes with other settings;
//  3. any other block takes the integration of its type that shares the
//     most settings values with it (see sharedSettings), when that
//     integration is the block's only best one and the block is the
//     integration's only best one;
//  4. the one block of a type left takes the one integration of that type
//     left (an edit of it).
//
// Anything else is a guess: a block left with more than one integration of
// its type to choose from (say, one of two Slack integrations removed and
// the other's settings edited), or one integration left for more than one
// block. Pairing the wrong one would write the block's settings onto an
// integration whose stored secrets then go with them, while the plan shows
// only a settings change. So the plan fails and asks for `uid` instead.
// Blocks of a type with no integration left are created; integrations left
// unpaired are deleted by the apply.
func pairIntegrations(config, state []IntegrationModel) ([]types.String, diag.Diagnostics) {
	var diags diag.Diagnostics
	out := make([]types.String, len(config))
	used := make([]bool, len(state))
	done := make([]bool, len(config))
	for i, c := range config {
		out[i] = types.StringUnknown()
		if c.UID.IsUnknown() {
			done[i] = true
			continue
		}
		if c.UID.IsNull() {
			if c.Type.IsUnknown() {
				done[i] = true // can't pair it yet: created, or paired at apply
			}
			continue
		}
		done[i] = true
		out[i] = c.UID
		for j, st := range state {
			if st.UID.Equal(c.UID) {
				used[j] = true
				if !c.Type.IsUnknown() && !strings.EqualFold(st.Type.ValueString(), c.Type.ValueString()) {
					diags.AddAttributeError(path.Root("integration").AtListIndex(i).AtName("uid"),
						"Integration type can't change",
						fmt.Sprintf("Integration %q is a %s integration; Grafana can't change its type. Remove "+
							"`uid` to replace it with a new %s integration.", c.UID.ValueString(),
							st.Type.ValueString(), c.Type.ValueString()))
				}
			}
		}
	}
	// candidate: state integration j is unpaired and of block c's type.
	candidate := func(c IntegrationModel, j int) bool {
		st := state[j]
		return !used[j] && !st.UID.IsNull() && !st.UID.IsUnknown() &&
			strings.EqualFold(st.Type.ValueString(), c.Type.ValueString())
	}
	for i, c := range config {
		if done[i] {
			continue
		}
		for j, st := range state {
			if candidate(c, j) && sameSettings(c, st) && sameSecureSettings(c, st) {
				used[j], done[i] = true, true
				out[i] = st.UID
				break
			}
		}
	}
	for progress := true; progress; {
		progress = false
		for i, c := range config {
			if done[i] {
				continue
			}
			best, bestScore, tie := -1, 0, false
			for j := range state {
				if !candidate(c, j) {
					continue
				}
				switch score := sharedSettings(c, state[j]); {
				case score > bestScore:
					best, bestScore, tie = j, score, false
				case score == bestScore && score > 0:
					tie = true
				}
			}
			if best < 0 || tie {
				continue
			}
			unique := true
			for k, other := range config {
				if k != i && !done[k] && candidate(other, best) && sharedSettings(other, state[best]) >= bestScore {
					unique = false
					break
				}
			}
			if unique {
				used[best], done[i] = true, true
				out[i] = state[best].UID
				progress = true
			}
		}
	}
	// What's left, by type.
	blocksOf, leftOf := map[string][]int{}, map[string][]int{}
	var typeOrder []string
	for i, c := range config {
		if done[i] {
			continue
		}
		t := strings.ToLower(c.Type.ValueString())
		if _, seen := blocksOf[t]; !seen {
			typeOrder = append(typeOrder, t)
		}
		blocksOf[t] = append(blocksOf[t], i)
	}
	for _, t := range typeOrder {
		blocks := blocksOf[t]
		for j := range state {
			if candidate(config[blocks[0]], j) {
				leftOf[t] = append(leftOf[t], j)
			}
		}
		left := leftOf[t]
		switch {
		case len(left) == 0:
			// created
		case len(blocks) == 1 && len(left) == 1:
			used[left[0]] = true
			out[blocks[0]] = state[left[0]].UID
		default:
			uids := make([]string, len(left))
			for n, j := range left {
				uids[n] = strconv.Quote(state[j].UID.ValueString())
			}
			for _, i := range blocks {
				diags.AddAttributeError(path.Root("integration").AtListIndex(i).AtName("uid"),
					"Can't tell which integration this block updates",
					fmt.Sprintf("This %s block could update any of the existing %s integrations %s: its settings "+
						"don't match one of them. Updating the wrong one would keep that integration's stored "+
						"secrets (a webhook URL or token not in the configuration) with this block's settings. "+
						"Set `uid` to the integration this block updates (`terraform state show` lists them), or "+
						"to a new uid to create a new integration.", config[i].Type.ValueString(),
						config[i].Type.ValueString(), strings.Join(uids, ", ")))
			}
		}
	}
	return out, diags
}

// sharedSettings counts the settings keys the block sets to the value the
// integration has as last read, plus one when the block sets
// secure_settings and they are the ones state recorded for it.
func sharedSettings(c, st IntegrationModel) int {
	n := 0
	if !c.Settings.IsUnknown() && !c.Settings.IsNull() {
		var want, have map[string]any
		if json.Unmarshal([]byte(c.Settings.ValueString()), &want) == nil &&
			json.Unmarshal([]byte(st.Settings.ValueString()), &have) == nil {
			for k, v := range want {
				if hv, ok := have[k]; ok && reflect.DeepEqual(normalizeJSON(v), normalizeJSON(hv)) {
					n++
				}
			}
		}
	}
	if !c.SecureSettings.IsNull() && !c.SecureSettings.IsUnknown() && len(c.SecureSettings.Elements()) > 0 &&
		c.SecureSettings.Equal(st.SecureSettings) {
		n++
	}
	return n
}

// sameSettings: the block's settings are the integration's settings as last
// read (same keys, same values). Unknown settings never match.
func sameSettings(c, st IntegrationModel) bool {
	if c.Settings.IsUnknown() {
		return false
	}
	var want, have map[string]any
	if json.Unmarshal([]byte(c.Settings.ValueString()), &want) != nil ||
		json.Unmarshal([]byte(st.Settings.ValueString()), &have) != nil {
		return false
	}
	if len(want) != len(have) {
		return false
	}
	for k, v := range want {
		if !reflect.DeepEqual(normalizeJSON(v), normalizeJSON(have[k])) {
			return false
		}
	}
	return true
}

// sameSecureSettings: the block's secure_settings are the ones state
// recorded for the integration, or the block sets none (or unknown ones).
func sameSecureSettings(c, st IntegrationModel) bool {
	if c.SecureSettings.IsNull() || c.SecureSettings.IsUnknown() || len(c.SecureSettings.Elements()) == 0 {
		return true
	}
	return c.SecureSettings.Equal(st.SecureSettings)
}

// ValidateConfig refuses two blocks with one uid, and a known secret in
// `settings` (see secretSettingKeys): it would show as a change on every
// plan, and sit in state in plain text.
func (r *ContactPointResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var integrations []IntegrationModel
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("integration"), &integrations)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// One block per uid: two would both update (or create) the same
	// integration, the last one winning.
	firstWithUID := map[string]int{}
	for i, m := range integrations {
		if m.UID.IsNull() || m.UID.IsUnknown() {
			continue
		}
		uid := m.UID.ValueString()
		if first, dup := firstWithUID[uid]; dup {
			resp.Diagnostics.AddAttributeError(path.Root("integration").AtListIndex(i).AtName("uid"),
				"Duplicate integration uid",
				fmt.Sprintf("Integration blocks %d and %d both have uid %q; each integration has one block.", first+1, i+1, uid))
			continue
		}
		firstWithUID[uid] = i
	}
	for i, m := range integrations {
		if m.Type.IsNull() || m.Type.IsUnknown() || m.Settings.IsNull() || m.Settings.IsUnknown() {
			continue
		}
		var settings map[string]any
		if json.Unmarshal([]byte(m.Settings.ValueString()), &settings) != nil {
			continue // jsonObject reports it
		}
		var keys []string
		settingPaths(settings, "", func(p string, _ any) {
			if isSecretSetting(m.Type.ValueString(), p) {
				keys = append(keys, p)
			}
		})
		if len(keys) == 0 {
			continue
		}
		sort.Strings(keys)
		resp.Diagnostics.AddAttributeError(path.Root("integration").AtListIndex(i).AtName("settings"),
			"Secret setting in settings",
			fmt.Sprintf("%s: secret for a %s integration. Grafana returns secrets redacted, so in `settings` they "+
				"show as a change on every plan and are kept in state in plain text. Move them to `secure_settings`.",
				strings.Join(keys, ", "), m.Type.ValueString()))
	}
}

func (r *ContactPointResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *ContactPointResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ContactPointResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()
	existing, err := r.client.ListContactPointIntegrations(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create contact point", err.Error())
		return
	}
	if len(existing) > 0 {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Contact point already exists",
			fmt.Sprintf("A contact point named %q already exists. To manage it with Terraform, import it: "+
				"terraform import <address> %s", name, name))
		return
	}

	plan.ID = types.StringValue(name)
	for i := range plan.Integrations {
		uid, err := r.createIntegration(ctx, name, plan.Integrations[i], nil)
		if err != nil {
			// Keep what was created: the resource is tainted and the next
			// apply replaces it, deleting these integrations.
			plan.Integrations = plan.Integrations[:i]
			plan.Routed, plan.Managed = types.BoolValue(false), types.BoolValue(false)
			if i > 0 {
				resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
			}
			resp.Diagnostics.AddError("Failed to create contact point integration", err.Error())
			return
		}
		plan.Integrations[i].UID = types.StringValue(uid)
	}

	mutes := sortedStrings(ctx, plan.MuteTimings, &resp.Diagnostics)
	plan.Routed = types.BoolValue(true)
	if err := r.upsertRoute(ctx, name, mutes); err != nil {
		// A warning, not an error: an error would taint the contact point.
		// "routed" saves false and the next apply retries the route.
		resp.Diagnostics.AddWarning("Contact point created but not routed",
			fmt.Sprintf("Contact point %q was created, but its route in the notification policy tree couldn't be "+
				"written, so alert rules labelled %s=\"true\" don't reach it yet. The next apply retries. Error: %s",
				name, name, err))
		plan.Routed = types.BoolValue(false)
	}
	plan.Managed = lockAfterCreate(ctx, r.client, client.ManagedTypeContactPoint, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ContactPointResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ContactPointResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()
	if name == "" {
		name = state.ID.ValueString()
	}
	server, err := r.integrationsOf(ctx, name, getPendingRename(ctx, req.Private.GetKey))
	if err != nil {
		resp.Diagnostics.AddError("Failed to read contact point", err.Error())
		return
	}
	if len(server) == 0 {
		resp.State.RemoveResource(ctx)
		return
	}
	state.ID, state.Name = types.StringValue(name), types.StringValue(name)
	state.Integrations = mergeIntegrations(state.Integrations, server, &resp.Diagnostics)

	tree, err := r.client.GetPolicyTree(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the notification policy tree", err.Error())
		return
	}
	if route, ok := client.ContactPointRoute(tree, name); ok {
		mutes := client.RouteMuteTimings(route)
		state.MuteTimings = stringSetOf(mutes)
		state.Routed = types.BoolValue(client.RouteMatches(route, name, mutes))
	} else {
		state.Routed = types.BoolValue(false)
		if state.MuteTimings.IsNull() || state.MuteTimings.IsUnknown() {
			state.MuteTimings = stringSetOf(nil)
		}
	}
	if getPendingRename(ctx, req.Private.GetKey) != nil {
		// A rename whose routing didn't finish: rules may still carry the old
		// label. Not routed, so the next apply finishes it (see Update).
		state.Routed = types.BoolValue(false)
	}
	state.Managed = readLocked(ctx, r.client, client.ManagedTypeContactPoint, name, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *ContactPointResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ContactPointResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	from, to := state.Name.ValueString(), plan.Name.ValueString()
	renaming := from != to
	mutes := sortedStrings(ctx, plan.MuteTimings, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// The names whose routing moves to `to`: this rename's old name, and the
	// old name of an earlier rename whose routing didn't finish (the
	// integrations were renamed, then relabelling or retiring the old route
	// failed; see failAfterRename).
	var routeFrom []string
	pending := getPendingRename(ctx, req.Private.GetKey)
	if pending != nil && pending.From != to {
		routeFrom = append(routeFrom, pending.From)
	}
	if renaming {
		routeFrom = append(routeFrom, from)
	}

	var rules []client.AlertRule
	managedRules := map[string]bool{}
	if len(routeFrom) > 0 {
		var err error
		if rules, err = r.client.ListAlertRules(ctx); err != nil {
			resp.Diagnostics.AddError("Failed to read alert rules before renaming the contact point", err.Error())
			return
		}
		var conflicts []string
		for _, rule := range rules {
			for _, old := range routeFrom {
				if client.RelabelConflict(rule, old, to) {
					conflicts = append(conflicts, fmt.Sprintf("%q", rule.Title()))
					break
				}
			}
		}
		if len(conflicts) > 0 {
			resp.Diagnostics.AddAttributeError(path.Root("name"), "Rename would overwrite alert rule labels",
				fmt.Sprintf("Renaming %q to %q would overwrite the existing %q label on %s.",
					routeFrom[len(routeFrom)-1], to, to, strings.Join(conflicts, ", ")))
			return
		}
		// Which of the rules to relabel Terraform manages, read before anything
		// changes, so a failed lookup can't stop the rename halfway.
		for _, rule := range rules {
			needs := false
			for _, old := range routeFrom {
				needs = needs || client.RuleNeedsRelabel(rule, old)
			}
			if !needs {
				continue
			}
			m, err := r.client.IsManagedObject(ctx, client.ManagedTypeAlertRule, rule.UID())
			if err != nil {
				resp.Diagnostics.AddError("Failed to rename contact point",
					fmt.Sprintf("Checking whether alert rule %q is managed by Terraform: %s. Nothing was changed.", rule.Title(), err))
				return
			}
			managedRules[rule.UID()] = m
		}
	}
	if renaming {
		if taken, err := r.client.ListContactPointIntegrations(ctx, to); err != nil {
			resp.Diagnostics.AddError("Failed to rename contact point", err.Error())
			return
		} else if len(taken) > 0 {
			resp.Diagnostics.AddAttributeError(path.Root("name"), "Contact point already exists",
				fmt.Sprintf("A contact point named %q already exists.", to))
			return
		}
	}

	// Current integrations, to keep secrets the configuration doesn't mention
	// (with those an unfinished rename left under the old name).
	current, err := r.integrationsOf(ctx, from, pending)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read contact point", err.Error())
		return
	}
	byUID := map[string]client.ContactPointIntegration{}
	for _, ci := range current {
		byUID[ci.UID] = ci
	}

	// Blocks pair with integrations by the uid ModifyPlan planned (see
	// pairIntegrations): a block with the uid of an existing integration of
	// its type updates it in place; any other block is created (under its
	// planned uid, if it has one); integrations no block names are deleted
	// (after routing has moved, since Grafana refuses to delete a receiver a
	// route still names). A notifier type is never changed in place, so no
	// stored secret of one integration (kept by sending [REDACTED]) is
	// carried over to another.
	plan.ID = types.StringValue(to)
	planned := map[string]bool{}
	for _, m := range plan.Integrations {
		if !m.UID.IsUnknown() && !m.UID.IsNull() {
			planned[m.UID.ValueString()] = true
		}
	}
	var removed []string
	for _, st := range state.Integrations {
		uid := st.UID.ValueString()
		if _, exists := byUID[uid]; exists && !planned[uid] {
			removed = append(removed, uid)
		}
	}
	// What this apply changed, to undo a rename that fails partway: a
	// half-renamed contact point is split across two receivers.
	var renamedUIDs, createdUIDs []string
	rollback := func(cause error) string {
		if !renaming {
			return cause.Error()
		}
		var failed []string
		for _, uid := range renamedUIDs {
			prev := byUID[uid]
			prev.Name = from
			if err := r.client.UpdateContactPointIntegration(ctx, uid, prev); err != nil {
				failed = append(failed, uid)
			}
		}
		for _, uid := range createdUIDs {
			if err := r.client.DeleteContactPointIntegration(ctx, uid); err != nil && !client.IsNotFound(err) {
				failed = append(failed, uid)
			}
		}
		if len(failed) > 0 {
			// Split between the two names: track it under the new one, with the
			// old one pending, so Read finds the integrations under either name
			// and the next apply finishes the rename (as after a routing
			// failure). Blocks not written yet have no integration to track.
			saved := plan
			saved.Integrations = nil
			for _, m := range plan.Integrations {
				if !m.UID.IsUnknown() && !m.UID.IsNull() {
					saved.Integrations = append(saved.Integrations, m)
				}
			}
			saved.Routed, saved.Managed = types.BoolValue(false), types.BoolValue(false)
			raw, _ := json.Marshal(pendingRename{From: from, To: to})
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyPendingRename, raw)...)
			resp.Diagnostics.Append(resp.State.Set(ctx, &saved)...)
			return fmt.Sprintf("%s. Undoing the partial rename also failed for integrations %s, so the contact point is "+
				"split between %q and %q. Terraform now tracks it under %q; the next apply finishes the rename.",
				cause, strings.Join(failed, ", "), from, to, to)
		}
		return fmt.Sprintf("%s. The rename was undone; %q is unchanged.", cause, from)
	}
	for i := range plan.Integrations {
		if uid := plan.Integrations[i].UID; !uid.IsUnknown() && !uid.IsNull() {
			uid := uid.ValueString()
			cur, exists := byUID[uid]
			if exists && !strings.EqualFold(cur.Type, plan.Integrations[i].Type.ValueString()) {
				// Changed type outside Terraform since the plan.
				resp.Diagnostics.AddError("Failed to update contact point integration", rollback(fmt.Errorf(
					"integration %q is now a %s integration, not %s; refresh and plan again", uid, cur.Type,
					plan.Integrations[i].Type.ValueString())))
				return
			}
			if exists {
				ci, err := buildIntegration(to, plan.Integrations[i], cur.Settings)
				if err != nil {
					resp.Diagnostics.AddError("Failed to update contact point integration", rollback(err))
					return
				}
				ci.Provenance = cur.Provenance
				// A rollback candidate before the write: a failure after Grafana
				// applied it (lost response) must still be undone. Renaming an
				// integration that wasn't renamed back to its own name is harmless.
				if renaming {
					renamedUIDs = append(renamedUIDs, uid)
				}
				if err := r.client.UpdateContactPointIntegration(ctx, uid, ci); err != nil {
					resp.Diagnostics.AddError("Failed to update contact point integration", rollback(err))
					return
				}
				plan.Integrations[i].UID = types.StringValue(uid)
				continue
			}
		}
		uid, err := r.createIntegration(ctx, to, plan.Integrations[i], nil)
		if err != nil {
			resp.Diagnostics.AddError("Failed to create contact point integration", rollback(err))
			return
		}
		createdUIDs = append(createdUIDs, uid)
		plan.Integrations[i].UID = types.StringValue(uid)
	}

	// From here the integrations carry the new name and the configured
	// settings. A failure must still save state under that name: state left
	// under the old name would find nothing on the next refresh and drop the
	// resource, and the following create would fail on the existing name.
	// Unrouted (when routing failed) or unlocked, so the next apply retries
	// what's left.
	failAfterRename := func(routed bool, summary, detail string) {
		plan.Routed = types.BoolValue(routed)
		if renaming {
			plan.Managed = types.BoolValue(false)
		} else {
			plan.Managed = state.Managed
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		resp.Diagnostics.AddError(summary, detail)
	}
	plan.Routed = types.BoolValue(true)
	for _, old := range routeFrom {
		if err := r.renameRouting(ctx, old, to, mutes, rules, managedRules); err != nil {
			// Remember the old name: the next apply moves the rest of the
			// routing (relabel the remaining rules, retire the old route).
			raw, _ := json.Marshal(pendingRename{From: old, To: to})
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyPendingRename, raw)...)
			failAfterRename(false, "Failed to move the contact point's routing to its new name",
				fmt.Sprintf("%s. The integrations are already named %q, so Terraform now tracks it under that name; "+
					"alert rules may still carry the label %s=\"true\" until the next apply finishes the move.", err, to, old))
			return
		}
	}
	for _, uid := range removed {
		if err := r.client.DeleteContactPointIntegration(ctx, uid); err != nil && !client.IsNotFound(err) {
			if len(routeFrom) > 0 {
				// A removed integration still carries the old name (it wasn't
				// renamed): keep that name pending so Read lists it and the
				// next apply deletes it.
				raw, _ := json.Marshal(pendingRename{From: routeFrom[len(routeFrom)-1], To: to})
				resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyPendingRename, raw)...)
			}
			failAfterRename(true, "Failed to delete contact point integration", err.Error())
			return
		}
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyPendingRename, nil)...)
	if len(routeFrom) == 0 {
		if err := r.upsertRoute(ctx, to, mutes); err != nil {
			failAfterRename(false, "Failed to write the contact point's route", err.Error())
			return
		}
	}
	plan.Managed = lockObject(ctx, r.client, client.ManagedTypeContactPoint, to, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ContactPointResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ContactPointResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()
	// After a rename whose routing didn't finish, the old name's route (now
	// pointing at this receiver) and its labelled rules are this contact
	// point's too.
	names := []string{name}
	if p := getPendingRename(ctx, req.Private.GetKey); p != nil && p.From != name {
		names = append(names, p.From)
	}
	rules, err := r.client.ListAlertRules(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read alert rules before deleting the contact point", err.Error())
		return
	}
	var users []string
	for _, rule := range rules {
		for _, n := range names {
			if client.SelectsContactPoint(rule, n) {
				users = append(users, fmt.Sprintf("%q", rule.Title()))
				break
			}
		}
	}
	if len(users) > 0 {
		sort.Strings(users)
		more := ""
		if len(users) > 10 {
			more = fmt.Sprintf(" and %d more", len(users)-10)
			users = users[:10]
		}
		resp.Diagnostics.AddError("Contact point is still used by alert rules",
			fmt.Sprintf("Alert rules still notify %q: %s%s. Point them at another contact point first; deleting it "+
				"would send their notifications to the default contact point.", name, strings.Join(users, ", "), more))
		return
	}

	server, err := r.integrationsOf(ctx, name, getPendingRename(ctx, req.Private.GetKey))
	if err != nil {
		resp.Diagnostics.AddError("Failed to read contact point", err.Error())
		return
	}
	if err := r.client.UpdatePolicyTree(ctx,
		func(t client.PolicyTree) bool {
			changed := client.RemoveContactPointRoute(t, name)
			for _, old := range names[1:] {
				changed = client.RemoveLabelRoute(t, old) || changed
			}
			return changed
		},
		func(t client.PolicyTree) bool {
			for _, n := range names {
				if _, ok := client.ContactPointRoute(t, n); ok {
					return false
				}
			}
			return true
		},
	); err != nil {
		resp.Diagnostics.AddError("Failed to remove the contact point's route", err.Error())
		return
	}
	for _, ci := range server {
		if err := r.client.DeleteContactPointIntegration(ctx, ci.UID); err != nil && !client.IsNotFound(err) {
			detail := err.Error()
			mutes := sortedStrings(ctx, state.MuteTimings, &resp.Diagnostics)
			if rerr := r.upsertRoute(ctx, name, mutes); rerr != nil {
				detail += fmt.Sprintf(". Its route was removed and couldn't be put back (%s), so alerts labelled %s=\"true\" "+
					"now go to the default contact point.", rerr, name)
			}
			resp.Diagnostics.AddError("Failed to delete contact point", detail)
			return
		}
	}
}

// integrationsOf lists the contact point's integrations: those named name
// and, after a rename that didn't finish (p), any still under the old name
// (not renamed back by a failed undo, or removed from the configuration but
// not yet deleted).
func (r *ContactPointResource) integrationsOf(ctx context.Context, name string, p *pendingRename) ([]client.ContactPointIntegration, error) {
	out, err := r.client.ListContactPointIntegrations(ctx, name)
	if err != nil || p == nil || p.From == name {
		return out, err
	}
	old, err := r.client.ListContactPointIntegrations(ctx, p.From)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, ci := range out {
		seen[ci.UID] = true
	}
	for _, ci := range old {
		if !seen[ci.UID] {
			out = append(out, ci)
		}
	}
	return out, nil
}

func (r *ContactPointResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validNameID(req.ID) {
		resp.Diagnostics.AddError("Invalid import ID", invalidNameIDDetail(req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// createIntegration creates one integration under a uid picked here (or the
// block's planned uid), so a create whose response is lost is found again by
// uid.
func (r *ContactPointResource) createIntegration(ctx context.Context, name string, m IntegrationModel, stored map[string]any) (string, error) {
	ci, err := buildIntegration(name, m, stored)
	if err != nil {
		return "", err
	}
	ci.UID = newFolderUID()
	if !m.UID.IsUnknown() && !m.UID.IsNull() {
		ci.UID = m.UID.ValueString() // configured, or planned for a recreated integration
	}
	created, err := r.client.CreateContactPointIntegration(ctx, ci)
	if err == nil {
		return created.UID, nil
	}
	if !ambiguousFailure(err) {
		return "", err
	}
	all, lerr := r.client.ListContactPointIntegrations(ctx, name)
	if lerr != nil {
		return "", err
	}
	for _, got := range all {
		if got.UID == ci.UID {
			return ci.UID, nil // created, but the response was lost
		}
	}
	return "", err
}

func (r *ContactPointResource) upsertRoute(ctx context.Context, name string, mutes []string) error {
	return r.client.UpdatePolicyTree(ctx,
		func(t client.PolicyTree) bool { return client.UpsertContactPointRoute(t, name, mutes) },
		func(t client.PolicyTree) bool {
			route, ok := client.ContactPointRoute(t, name)
			return ok && client.RouteMatches(route, name, mutes)
		},
	)
}

// renameRouting moves routing from `from` to `to` in the UI's order: route
// the new label, relabel the alert rules, then retire the old label's route,
// so no rule is ever labelled for a route that doesn't exist.
func (r *ContactPointResource) renameRouting(ctx context.Context, from, to string, mutes []string, rules []client.AlertRule, managedRules map[string]bool) error {
	if err := r.client.UpdatePolicyTree(ctx,
		func(t client.PolicyTree) bool { return client.AddRenamedContactPointRoute(t, from, to, mutes) },
		func(t client.PolicyTree) bool {
			route, ok := client.ContactPointRoute(t, to)
			return ok && client.RouteMatches(route, to, mutes)
		},
	); err != nil {
		return err
	}
	for _, rule := range rules {
		if !client.RelabelRule(rule, from, to) {
			continue
		}
		// A rule Terraform manages is written as Terraform; any other rule
		// without the Terraform header, so the write doesn't mark it managed.
		// The marker is read again right before the write (the up-front read
		// only proves the lookup works), and a header-less write refused by
		// the lock (managed_by_terraform, not any 409) because the rule was
		// locked meanwhile is retried as Terraform: the rule is Terraform's
		// now, and the rename must reach it.
		managed := managedRules[rule.UID()]
		if now, err := r.client.IsManagedObject(ctx, client.ManagedTypeAlertRule, rule.UID()); err == nil {
			managed = now
		}
		err := r.client.UpdateAlertRule(ctx, rule, managed)
		if err != nil && !managed && client.IsManagedConflict(err) {
			err = r.client.UpdateAlertRule(ctx, rule, true)
		}
		if err != nil {
			return fmt.Errorf("relabelling alert rule %q: %w", rule.Title(), err)
		}
	}
	return r.client.UpdatePolicyTree(ctx,
		func(t client.PolicyTree) bool { return client.RemoveLabelRoute(t, from) },
		func(t client.PolicyTree) bool { _, ok := client.ContactPointRoute(t, from); return !ok },
	)
}

// buildIntegration turns a block into the API shape. Secrets ride in
// settings (Grafana validates an integration against settings alone). For an
// existing integration, a secret Grafana holds ([REDACTED] in stored) that
// the configuration doesn't mention is sent back as [REDACTED], which keeps
// the stored value instead of clearing it.
func buildIntegration(name string, m IntegrationModel, stored map[string]any) (client.ContactPointIntegration, error) {
	settings := map[string]any{}
	if s := m.Settings.ValueString(); s != "" {
		if err := json.Unmarshal([]byte(s), &settings); err != nil {
			return client.ContactPointIntegration{}, fmt.Errorf("settings: %w", err)
		}
	}
	for k, v := range stored {
		if _, set := settings[k]; !set && v == client.RedactedValue {
			settings[k] = client.RedactedValue
		}
	}
	if !m.SecureSettings.IsNull() && !m.SecureSettings.IsUnknown() {
		for k, v := range m.SecureSettings.Elements() {
			if s, ok := v.(types.String); ok && !s.IsNull() {
				setSettingPath(settings, k, s.ValueString())
			}
		}
	}
	return client.ContactPointIntegration{
		Name:                  name,
		Type:                  m.Type.ValueString(),
		Settings:              settings,
		DisableResolveMessage: m.DisableResolveMessage.ValueBool(),
	}, nil
}

// mergeIntegrations builds the read state: integrations in state order (by
// uid), then any added outside Terraform, sorted by type and then uid. On
// import there is no state, so every integration is in that sorted order:
// Grafana doesn't return a receiver's integrations in the order they were
// written, so its order would make imports (and generated configuration)
// differ from run to run. Secrets come from state; settings keep the
// configured string when every configured key still has its value.
func mergeIntegrations(prior []IntegrationModel, server []client.ContactPointIntegration, diags *diag.Diagnostics) []IntegrationModel {
	byUID := map[string]client.ContactPointIntegration{}
	for _, ci := range server {
		byUID[ci.UID] = ci
	}
	used := map[string]bool{}
	var out []IntegrationModel
	add := func(ci client.ContactPointIntegration, p *IntegrationModel) {
		used[ci.UID] = true
		m := IntegrationModel{
			UID:                   types.StringValue(ci.UID),
			Type:                  types.StringValue(ci.Type),
			DisableResolveMessage: types.BoolValue(ci.DisableResolveMessage),
			SecureSettings:        types.MapNull(types.StringType),
		}
		secure := map[string]bool{}
		priorSettings := ""
		if p != nil {
			m.SecureSettings = p.SecureSettings
			if !p.SecureSettings.IsNull() && !p.SecureSettings.IsUnknown() {
				for k := range p.SecureSettings.Elements() {
					secure[k] = true
				}
			}
			priorSettings = p.Settings.ValueString()
		}
		m.Settings = types.StringValue(readSettings(priorSettings, ci.Settings, secure, diags))
		out = append(out, m)
	}
	for i := range prior {
		if ci, ok := byUID[prior[i].UID.ValueString()]; ok {
			add(ci, &prior[i])
		}
	}
	var rest []client.ContactPointIntegration
	for _, ci := range server {
		if !used[ci.UID] {
			rest = append(rest, ci)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool {
		if rest[i].Type != rest[j].Type {
			return rest[i].Type < rest[j].Type
		}
		return rest[i].UID < rest[j].UID
	})
	for _, ci := range rest {
		add(ci, nil)
	}
	return out
}

// readSettings returns prior when every key it sets still has that value on
// the server; otherwise the server's non-secret settings as JSON.
func readSettings(prior string, server map[string]any, secure map[string]bool, diags *diag.Diagnostics) string {
	visible := withoutSecrets(server, secure, "")
	if prior != "" {
		var want map[string]any
		if err := json.Unmarshal([]byte(prior), &want); err == nil {
			match := true
			for k, v := range want {
				if !reflect.DeepEqual(normalizeJSON(v), normalizeJSON(visible[k])) {
					match = false
					break
				}
			}
			if match {
				return prior
			}
		}
	}
	b, err := json.Marshal(visible)
	if err != nil {
		diags.AddError("Failed to encode contact point settings", err.Error())
		return prior
	}
	return string(b)
}

// withoutSecrets copies settings without the redacted values and the paths
// secure_settings sets, at any depth. An object left empty by that is
// dropped (a webhook's tlsConfig holding only its client key, say).
func withoutSecrets(settings map[string]any, secure map[string]bool, prefix string) map[string]any {
	out := map[string]any{}
	for k, v := range settings {
		if secure[prefix+k] || v == client.RedactedValue {
			continue
		}
		if m, ok := v.(map[string]any); ok && len(m) > 0 {
			rest := withoutSecrets(m, secure, prefix+k+".")
			if len(rest) == 0 {
				continue
			}
			v = rest
		}
		out[k] = v
	}
	return out
}

// normalizeJSON round-trips a value through JSON so numbers and nested types
// compare the same whichever side they came from.
func normalizeJSON(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// sortedStrings is setStrings, sorted, never nil.
func sortedStrings(ctx context.Context, s types.Set, diags *diag.Diagnostics) []string {
	out := setStrings(ctx, s, diags)
	if out == nil {
		out = []string{}
	}
	sort.Strings(out)
	return out
}

func stringSetOf(ss []string) types.Set {
	vals := make([]attr.Value, 0, len(ss))
	for _, s := range ss {
		vals = append(vals, types.StringValue(s))
	}
	return types.SetValueMust(types.StringType, vals)
}

// validNameID: an import ID that names a contact point, mute timing or
// template. It is used in request paths (lock markers), so "", "/", "." and
// ".." are refused, as the schema refuses them in configuration.
func validNameID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

func invalidNameIDDetail(id string) string {
	return fmt.Sprintf("%q isn't a valid name: it must not be empty, \".\" or \"..\", or contain \"/\".", id)
}

// jsonObject validates that a string is a JSON object.
func jsonObject() validator.String { return jsonObjectValidator{} }

type jsonObjectValidator struct{}

func (jsonObjectValidator) Description(context.Context) string { return "must be a JSON object" }
func (v jsonObjectValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (jsonObjectValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(req.ConfigValue.ValueString()), &m); err != nil || m == nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid JSON object",
			"Must be a JSON object, for example jsonencode({ recipient = \"#oncall\" }).")
	}
}
