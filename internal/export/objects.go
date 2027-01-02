package export

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// Object is one existing object to import.
type Object struct {
	// Type is the resource type, such as kloudfuse_dashboard.
	Type string
	// ID is the import ID.
	ID string
	// Label is what people call it (a title or a name), for naming its block
	// and for the report.
	Label string
	// Name is the resource name in its address, set by assignNames.
	Name string
	// Folder is the uid of the folder the object is in: a dashboard's, or a
	// nested folder's parent. Empty for the General folder, a top-level
	// folder, and objects outside folders.
	Folder string
	// Skip, when set, says why the object can't be exported; it goes in the
	// report instead.
	Skip string
	// MustFix lists what has to be done before applying the generated
	// configuration, or applying changes the object.
	MustFix []string
	// Notes are said about this object in the report, under "Needs
	// attention".
	Notes []string
}

func (o Object) address() string { return o.Type + "." + o.Name }

// lister lists every object of one resource type.
type lister struct {
	typ string
	// file is the file its resource blocks go in, one per area.
	file string
	// list returns every object, with Skip set on those it can't export.
	list func(ctx context.Context, c *client.Client) ([]Object, error)
}

// listers covers the resource types the exporter supports, in the order
// their objects depend on each other.
var listers = []lister{
	{typ: "kloudfuse_policy", file: "access.tf", list: listPolicies},
	{typ: "kloudfuse_team", file: "access.tf", list: listTeams},
	{typ: "kloudfuse_user", file: "access.tf", list: listUsers},
	{typ: "kloudfuse_service_account", file: "access.tf", list: listServiceAccounts},
	{typ: "kloudfuse_service_account_token", file: "access.tf", list: listServiceAccountTokens},
	{typ: "kloudfuse_query_priority", file: "access.tf", list: listQueryPriorities},
	{typ: "kloudfuse_query_class_defaults", file: installFile, list: singleton("kloudfuse_query_class_defaults", "class-defaults", "class defaults")},
	{typ: "kloudfuse_folder", file: "folders.tf", list: listFolders},
	{typ: "kloudfuse_folder_permission", file: "folders.tf", list: listFolderPermissions},
	{typ: "kloudfuse_dashboard", file: "dashboards.tf", list: listDashboards},
	{typ: "kloudfuse_mute_timing", file: "alerting.tf", list: listMuteTimings},
	{typ: "kloudfuse_message_template", file: "alerting.tf", list: listMessageTemplates},
	{typ: "kloudfuse_contact_point", file: "alerting.tf", list: listContactPoints},
	{typ: "kloudfuse_alert", file: "alerting.tf", list: listAlerts},
	{typ: "kloudfuse_slo", file: "slos.tf", list: listSLOs},
	{typ: "kloudfuse_saved_query", file: "logs.tf", list: listSavedQueries},
	{typ: "kloudfuse_scheduled_search", file: "logs.tf", list: listScheduledSearches},
	{typ: "kloudfuse_scheduled_view", file: "logs.tf", list: listScheduledViews},
	{typ: "kloudfuse_favorite_facet", file: "logs.tf", list: listFavoriteFacets},
	{typ: "kloudfuse_lookup_table", file: "logs.tf", list: listLookupTables},
	{typ: "kloudfuse_derived_metric", file: "metrics.tf", list: listDerivedMetrics},
	{typ: "kloudfuse_metric_shaping_rule", file: "metrics.tf", list: listMetricShapingRules},
	{typ: "kloudfuse_ingest_key", file: "ingest.tf", list: listIngestKeys},
	{typ: "kloudfuse_rum_application", file: "rum.tf", list: listRumApplications},
	{typ: "kloudfuse_rum_custom_facet", file: "rum.tf", list: listRumCustomFacets},
	{typ: "kloudfuse_llm_model_price", file: "llm.tf", list: listLlmModelPrices},
	{typ: "kloudfuse_log_pipelines", file: installFile, list: singleton("kloudfuse_log_pipelines", "default", "log pipelines")},
	{typ: "kloudfuse_log_parser_settings", file: installFile, list: singleton("kloudfuse_log_parser_settings", "default", "log parser settings")},
	{typ: "kloudfuse_archives", file: installFile, list: singleton("kloudfuse_archives", "default", "archives")},
	{typ: "kloudfuse_remap_config", file: installFile, list: singleton("kloudfuse_remap_config", "default", "remap config")},
	{typ: "kloudfuse_rate_control_policy", file: installFile, list: listRateControlPolicies},
	{typ: "kloudfuse_tiered_storage_policy", file: installFile, list: listTieredStoragePolicies},
	{typ: "kloudfuse_tiered_storage_cache", file: installFile, list: singleton("kloudfuse_tiered_storage_cache", "default", "tiered storage cache")},
	{typ: "kloudfuse_retention_policy", file: installFile, list: listRetentionPolicies},
}

// SupportedTypes returns the resource types the exporter can list.
func SupportedTypes() []string {
	out := make([]string, len(listers))
	for i, l := range listers {
		out[i] = l.typ
	}
	return out
}

func listFolders(ctx context.Context, c *client.Client) ([]Object, error) {
	hits, err := c.ListFolders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(hits))
	for _, h := range hits {
		out = append(out, Object{Type: "kloudfuse_folder", ID: h.UID, Label: h.Title, Folder: h.FolderUID})
	}
	return out, nil
}

func listDashboards(ctx context.Context, c *client.Client) ([]Object, error) {
	hits, err := c.ListDashboards(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(hits))
	for _, h := range hits {
		out = append(out, Object{Type: "kloudfuse_dashboard", ID: h.UID, Label: h.Title, Folder: h.FolderUID})
	}
	return out, nil
}

// listContactPoints returns one object per contact point name; its
// integrations share the name. Contact points provisioned from files can't be
// changed through the API, so they're skipped.
func listContactPoints(ctx context.Context, c *client.Client) ([]Object, error) {
	all, err := c.ListAllContactPointIntegrations(ctx)
	if err != nil {
		return nil, err
	}
	var out []Object
	index := map[string]int{}
	for _, ci := range all {
		i, seen := index[ci.Name]
		if !seen {
			i = len(out)
			index[ci.Name] = i
			out = append(out, Object{Type: "kloudfuse_contact_point", ID: ci.Name, Label: ci.Name})
		}
		if ci.Provenance == "file" {
			out[i].Skip = "It's provisioned from a file, so it can't be changed through the API."
		}
		// By UID: the generated blocks are sorted by type and UID, not in
		// the API's order, so a position could name the wrong block.
		for _, path := range nestedSecrets(ci.Settings, "") {
			out[i].MustFix = append(out[i].MustFix, fmt.Sprintf("`%s` in the %s integration with `uid = %q`", path, ci.Type, ci.UID))
		}
	}
	return out, nil
}

// nestedSecrets returns the dotted paths of the redacted values inside
// objects in settings. Grafana keeps a stored secret on an update only when
// it's a top-level setting.
func nestedSecrets(settings map[string]any, prefix string) []string {
	var out []string
	for _, k := range sortedTypes(settings) {
		switch v := settings[k].(type) {
		case string:
			if prefix != "" && v == client.RedactedValue {
				out = append(out, prefix+k)
			}
		case map[string]any:
			out = append(out, nestedSecrets(v, prefix+k+".")...)
		}
	}
	return out
}

// discover runs the listers the filter needs and returns the objects it
// picks, and whether any lister failed. Picked objects that can't be
// exported, and a lister's error, are reported; the other types still
// export. A --folder that can't be resolved is an error.
func discover(ctx context.Context, cfg Config, res *Result) ([]Object, bool, error) {
	ctx = withListCache(ctx)
	var all []Object
	listed := map[string]bool{}
	failed := false
	for _, l := range listers {
		if !cfg.Filter.wantsType(l.typ) {
			continue
		}
		logf(cfg, "Listing %s.", l.typ)
		found, err := l.list(ctx, cfg.Client)
		if err != nil {
			failed = true
			res.Problems = append(res.Problems, Problem{Kind: NotExported, Type: l.typ,
				Detail: fmt.Sprintf("Listing failed: %v", err)})
			continue
		}
		listed[l.typ] = true
		all = append(all, found...)
	}
	// Names first, so the filter can match them.
	assignNames(all)
	inFolders, err := folderSet(ctx, cfg, all)
	if err != nil {
		return nil, failed, fmt.Errorf("--folder: %w", err)
	}
	var picked []Object
	for _, o := range all {
		if !cfg.Filter.wants(o.Type, o.Name, o.ID) {
			// Named in the IDs file, but a pattern leaves it out: say so,
			// rather than drop it quietly.
			if cfg.Filter.IDs != nil && contains(cfg.Filter.IDs[o.Type], o.ID) && cfg.Filter.wantsType(o.Type) {
				res.Problems = append(res.Problems, Problem{Kind: NotExported, Type: o.Type, Object: o.Label,
					Detail: "It's in the IDs file, but --include or --exclude leaves it out."})
			}
			continue
		}
		if inFolders != nil && !inFolders.contains(o) {
			continue
		}
		if o.Skip != "" {
			res.Problems = append(res.Problems, Problem{Kind: NotExported, Type: o.Type, Object: o.Label, Detail: o.Skip})
			continue
		}
		picked = append(picked, o)
	}
	for _, missing := range cfg.Filter.missingIDs(all) {
		detail := "It's in the IDs file, but the install has no such object, or the token can't see it."
		switch {
		case !cfg.Filter.wantsType(missing[0]):
			detail = "It's in the IDs file, but --include or --exclude leaves its type out."
		case !listed[missing[0]]:
			// The listing failure is reported already.
			continue
		}
		res.Problems = append(res.Problems, Problem{Kind: NotExported, Type: missing[0], Object: missing[1], Detail: detail})
	}
	for _, p := range cfg.Filter.unmatchedPatterns(all) {
		res.Problems = append(res.Problems, Problem{Kind: NeedsAttention, Type: strings.SplitN(p, ".", 2)[0],
			Object: p, Detail: "This --include pattern matched no object."})
	}
	return picked, failed, nil
}

// assignNames gives each object a resource name made from its label: lower
// case, with runs of anything but letters and digits as one underscore.
// Objects of one type whose labels clean to the same name get _2, _3 and so
// on, in ID order, so a rerun names them the same.
func assignNames(objs []Object) {
	sort.SliceStable(objs, func(i, j int) bool {
		if objs[i].Type != objs[j].Type {
			return typeOrder(objs[i].Type) < typeOrder(objs[j].Type)
		}
		return objs[i].ID < objs[j].ID
	})
	taken := map[string]bool{}
	for i := range objs {
		base := cleanName(objs[i].Label)
		if base == "" {
			base = cleanName(objs[i].ID)
		}
		short := strings.TrimPrefix(objs[i].Type, "kloudfuse_")
		if base == "" || base[0] >= '0' && base[0] <= '9' {
			base = short + "_" + base
			base = strings.TrimSuffix(base, "_")
		}
		name := base
		for n := 2; taken[objs[i].Type+"."+name]; n++ {
			name = fmt.Sprintf("%s_%d", base, n)
		}
		taken[objs[i].Type+"."+name] = true
		objs[i].Name = name
	}
}

func cleanName(s string) string {
	var b strings.Builder
	underscore := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			underscore = false
			continue
		}
		if !underscore && b.Len() > 0 {
			b.WriteByte('_')
			underscore = true
		}
	}
	return strings.TrimSuffix(b.String(), "_")
}

// areaFile returns the file a resource type's blocks go in.
func areaFile(typ string) string {
	for _, l := range listers {
		if l.typ == typ {
			return l.file
		}
	}
	return "other.tf"
}

func typeOrder(typ string) int {
	for i, l := range listers {
		if l.typ == typ {
			return i
		}
	}
	return len(listers)
}

// installFile holds the install-wide resources: one object per install,
// which belongs in exactly one Terraform configuration.
const installFile = "install.tf"

// typeNotes are the report's notes on every exported object of a type, said
// once per type.
// destroyDeletes are the install-wide resources whose destroy deletes what
// they hold, not just their lock: tidy gives them
// lifecycle { prevent_destroy = true }, and the report says what destroy
// would delete.
var destroyDeletes = map[string]string{
	"kloudfuse_log_pipelines":       "every log parser pipeline, so logs aren't parsed by them",
	"kloudfuse_log_parser_settings": "every parser setting, so the built-in defaults apply",
	"kloudfuse_remap_config":        "every remap rule",
	"kloudfuse_archives":            "every archive it holds (logs already archived stay in the bucket)",
	"kloudfuse_rate_control_policy": "the stream's policy and its label rules",
}

var typeNotes = map[string]string{
	"kloudfuse_contact_point": "Secrets can't be read back, so `secure_settings` is empty. Applying keeps the top-level " +
		"secrets they have, such as a webhook URL or a token; add `secure_settings` to manage them with Terraform.",
	"kloudfuse_team": "Applying makes Terraform own each team's `members` and `policies`. If your identity provider " +
		"manages team membership, delete `members`.",
	"kloudfuse_user": "Applying makes Terraform own each user's `role` and `policies`. If your identity provider assigns " +
		"roles, delete `role`. Destroying one (or removing its block) unassigns its policies; the user stays.",
	"kloudfuse_service_account_token": "A token's key can't be read back, so `key` stays empty: keep the key you " +
		"already have. A changed token configuration replaces the token, with a new key.",
	"kloudfuse_folder_permission": "Applying makes Terraform own each folder's whole permission list, so grants " +
		"added in the UI afterwards are removed on the next apply. Destroying one (or removing its block) resets the " +
		"folder to the default permissions.",
}

// attentionNotes are the report's notes on exported objects that need a
// human before applying: what must be fixed, per object; the type's note,
// once per type; and a note per install-wide resource.
func attentionNotes(objs []Object, kept map[string]bool) []Problem {
	var out []Problem
	counts := map[string]int{}
	for _, o := range objs {
		if !kept[o.address()] {
			continue
		}
		counts[o.Type]++
		if len(o.MustFix) > 0 {
			out = append(out, Problem{Kind: MustFix, Type: o.Type, Object: o.Label,
				Detail: "Add these secrets to the integration's `secure_settings` before applying: " +
					strings.Join(o.MustFix, "; ") + ". Grafana clears a secret inside an object when the contact " +
					"point is updated, and applying updates it, so without them the secret is lost."})
		}
		for _, n := range o.Notes {
			out = append(out, Problem{Kind: NeedsAttention, Type: o.Type, Object: o.Label, Detail: n})
		}
		if areaFile(o.Type) == installFile {
			detail := "Install-wide: keep it in exactly one Terraform configuration. It's in " + installFile +
				", so leaving it out of this one means deleting that file's block and its import."
			if what, ok := destroyDeletes[o.Type]; ok {
				detail += " Destroying it deletes " + what + ": its block has `lifecycle { prevent_destroy = true }`, " +
					"which stops `terraform destroy`, but deleting the block still destroys it. To stop managing it " +
					"without that, use `terraform state rm` and detach it in the UI."
			}
			out = append(out, Problem{Kind: NeedsAttention, Type: o.Type, Object: o.Label, Detail: detail})
		}
	}
	for _, typ := range sortedTypes(counts) {
		if note, ok := typeNotes[typ]; ok {
			out = append(out, Problem{Kind: NeedsAttention, Type: typ, Object: fmt.Sprintf("all %d", counts[typ]), Detail: note})
		}
	}
	return out
}

// folders is a set of folder uids.
type folders map[string]bool

// contains says whether o is one of the folders or in one of them. Objects
// outside folders aren't.
func (f folders) contains(o Object) bool {
	if o.Type == "kloudfuse_folder" && f[o.ID] {
		return true
	}
	return o.Folder != "" && f[o.Folder]
}

// folderSet resolves --folder: each value is a folder uid or its title path
// ("Team/On-call"), and its subfolders count too. It returns nil without
// --folder. The folders are listed even when they aren't being exported.
func folderSet(ctx context.Context, cfg Config, listed []Object) (folders, error) {
	if len(cfg.Filter.Folders) == 0 {
		return nil, nil
	}
	var all []Object
	for _, o := range listed {
		if o.Type == "kloudfuse_folder" {
			all = append(all, o)
		}
	}
	// List them here when they weren't, or their listing failed, so a
	// failure shows the API's error, not "no folder".
	if !cfg.Filter.wantsType("kloudfuse_folder") || len(all) == 0 {
		var err error
		if all, err = listFolders(ctx, cfg.Client); err != nil {
			return nil, fmt.Errorf("listing folders: %w", err)
		}
	}
	byUID := map[string]Object{}
	children := map[string][]string{}
	for _, o := range all {
		byUID[o.ID] = o
		children[o.Folder] = append(children[o.Folder], o.ID)
	}
	path := func(uid string) string {
		var parts []string
		for seen := map[string]bool{}; uid != "" && !seen[uid]; uid = byUID[uid].Folder {
			seen[uid] = true
			parts = append([]string{byUID[uid].Label}, parts...)
		}
		return strings.Join(parts, "/")
	}
	out := folders{}
	var add func(uid string)
	add = func(uid string) {
		if out[uid] {
			return
		}
		out[uid] = true
		for _, c := range children[uid] {
			add(c)
		}
	}
	for _, want := range cfg.Filter.Folders {
		want = strings.TrimSpace(want)
		// A uid, exactly, names one folder.
		if _, ok := byUID[want]; ok {
			add(want)
			continue
		}
		// Otherwise a title path, without regard to case. Titles can contain
		// "/", so a path can name more than one folder: that's an error.
		trimmed := strings.Trim(want, "/")
		var matches []string
		for _, o := range all {
			if strings.EqualFold(path(o.ID), trimmed) {
				matches = append(matches, o.ID)
			}
		}
		switch len(matches) {
		case 0:
			return nil, fmt.Errorf("no folder has the uid or path %q", want)
		case 1:
			add(matches[0])
		default:
			sort.Strings(matches)
			return nil, fmt.Errorf("the path %q names more than one folder (uids %s): pass a uid instead",
				want, strings.Join(matches, ", "))
		}
	}
	return out, nil
}
