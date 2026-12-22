package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// fakeNotifications mimics Grafana 12's contact point, notification policy,
// alert rule, mute timing and (k8s-style) template APIs, as reached through
// UMS's /grafana proxy, with the behaviours the provider depends on:
//
//   - secret settings (secretSettingKeys, per type, from Grafana's schemas)
//     come back as [REDACTED], at any depth; writing [REDACTED] keeps the
//     stored value of a top-level secret only (Grafana 12.4's
//     UpdateContactPoint looks the dotted path up as one key), so a nested
//     one is stored as the literal [REDACTED];
//   - renaming a receiver repoints routes at the new name but keeps their
//     label matchers;
//   - a receiver a route still names, or a mute timing a route uses, can't
//     be deleted;
//   - a policy tree naming an unknown receiver or mute timing is refused;
//   - mute timing ranges are stored in Alertmanager's text form, not as sent
//     (see amCanonical);
//   - provenance: a write with X-Disable-Provenance stores none, one without
//     stores "api"; a contact point can't change provenance unless it has
//     none (500, contactpoints.go UpdateContactPoint), and a mute timing
//     can't move from a provenance to none on update or delete (403,
//     ValidateProvenanceRelaxed).
type fakeNotifications struct {
	integrations []*client.ContactPointIntegration
	// failContactPointList answers a list of every contact point with a 500.
	failContactPointList bool
	tree                 client.PolicyTree
	rules                []client.AlertRule
	muteTimings          map[string]client.MuteTiming
	templates            map[string]*client.TemplateGroup // uid -> template
	tmplVersion          int

	// dropRouteAfterPut removes that contact point's route right after the
	// next policy PUT, as a concurrent UI save would.
	dropRouteAfterPut string
	policyPuts        int
	// writesWithoutDisableProvenance counts provisioning writes missing
	// X-Disable-Provenance.
	writesWithoutDisableProvenance int
	// secretsWritten records the last value written for each "name/key"
	// secret.
	secretsWritten map[string]string

	// losePolicyPutResponse applies the next policy PUT, then answers 502.
	losePolicyPutResponse bool
	// failContactPointPutsAfter fails contact point PUTs once that many have
	// succeeded (-1: never), unapplied, with 500.
	failContactPointPutsAfter int
	contactPointPuts          int
	// keepFailingContactPointPuts keeps failing them after the first failure
	// (so a rollback's writes fail too).
	keepFailingContactPointPuts bool
	// failContactPointDelete fails deletes of that integration uid with 500.
	failContactPointDelete string
	// loseContactPointPutResponse applies the next contact point PUT, then
	// answers 500 (a write that landed though the client saw a failure).
	loseContactPointPutResponse bool
	// refuseMuteDelete answers mute timing deletes with 409 (a rule uses it).
	refuseMuteDelete bool
	// onMuteDeleteRefused runs when a delete is refused, e.g. to change the
	// tree as a concurrent writer would before the provider's rollback.
	onMuteDeleteRefused func(n *fakeNotifications)
	// loseTemplatePutResponse applies the next template PUT, then answers 502.
	loseTemplatePutResponse bool
	// rulePutHeaders records every alert-rule PUT in order, "uid=<header>".
	rulePutHeaders []string
	// rulePutManagedBy records, per rule uid, the X-Kloudfuse-Managed-By
	// header of the last PUT ("" when absent).
	rulePutManagedBy map[string]string

	// alertState is the alert-rule side (fake_alerts_test.go).
	alertState *fakeAlerts
}

func newFakeNotifications() *fakeNotifications {
	n := &fakeNotifications{
		muteTimings:               map[string]client.MuteTiming{},
		templates:                 map[string]*client.TemplateGroup{},
		secretsWritten:            map[string]string{},
		failContactPointPutsAfter: -1,
	}
	n.integrations = []*client.ContactPointIntegration{{
		UID: "default", Name: "default-email", Type: "email",
		Settings: map[string]any{"addresses": "ops@example.com"},
	}}
	n.tree = client.PolicyTree{
		"receiver": "default-email",
		"group_by": []any{"grafana_folder", "alertname"},
		"routes":   []any{},
	}
	return n
}

func (f *fakeUMS) notif() *fakeNotifications {
	if f.notifications == nil {
		f.notifications = newFakeNotifications()
	}
	return f.notifications
}

// withNotif runs fn on the fake's notification state under the lock.
func (f *fakeUMS) withNotif(fn func(n *fakeNotifications)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.notif())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeBody(r *http.Request, v any) bool {
	return json.NewDecoder(r.Body).Decode(v) == nil
}

// serveProvisioning serves /grafana/api/v1/provisioning/{seg...}.
func (f *fakeUMS) serveProvisioning(w http.ResponseWriter, r *http.Request, seg []string) {
	n := f.notif()
	if r.Method != http.MethodGet && seg[0] != "policies" && r.Header.Get("X-Disable-Provenance") != "true" {
		n.writesWithoutDisableProvenance++
	}
	if seg[0] == "alert-rules" && len(seg) == 2 && r.Method == http.MethodPut {
		n.rulePutHeaders = append(n.rulePutHeaders, seg[1]+"="+r.Header.Get(client.HeaderManagedBy))
		if seg[1] == f.conflictOnRulePut {
			writeJSON(w, http.StatusConflict, map[string]string{"message": "rule was updated concurrently"})
			return
		}
		if seg[1] == f.lockOnHeaderlessPut && r.Header.Get(client.HeaderManagedBy) != "terraform" {
			if f.markers == nil {
				f.markers = map[string]bool{}
			}
			f.markers[client.ManagedTypeAlertRule+"/"+seg[1]] = true
			f.lockOnHeaderlessPut = ""
		}
	}
	// Like user-mgmt-service#401: a header-less write to a locked rule is refused.
	if seg[0] == "alert-rules" && len(seg) == 2 && r.Method == http.MethodPut &&
		r.Header.Get(client.HeaderManagedBy) != "terraform" && f.markers[client.ManagedTypeAlertRule+"/"+seg[1]] {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "managed_by_terraform", "message": "Managed by Terraform."})
		return
	}
	switch seg[0] {
	case "contact-points":
		n.serveContactPoints(w, r, seg[1:])
	case "policies":
		n.servePolicies(w, r)
	case "alert-rules":
		if len(seg) == 2 && n.serveAlertRule(w, r, seg[1], f.umsUnmark) {
			return
		}
		n.serveAlertRules(w, r, seg[1:])
	case "folder":
		if len(seg) != 4 || seg[2] != "rule-groups" {
			f.unexpected(w, r)
			return
		}
		f.serveRuleGroup(w, r, seg[1], seg[3])
	case "mute-timings":
		n.serveMuteTimings(w, r, seg[1:])
	default:
		f.unexpected(w, r)
	}
}

func (n *fakeNotifications) redacted(ci *client.ContactPointIntegration) client.ContactPointIntegration {
	out := *ci
	out.Settings = deepCopySettings(ci.Settings)
	for _, p := range secretSettingKeys[strings.ToLower(ci.Type)] {
		if v, ok := settingAt(out.Settings, p); ok {
			if str, isStr := v.(string); isStr && str != "" {
				setSettingPath(out.Settings, p, client.RedactedValue)
			}
		}
	}
	return out
}

func deepCopySettings(in map[string]any) map[string]any {
	b, _ := json.Marshal(in)
	out := map[string]any{}
	_ = json.Unmarshal(b, &out)
	return out
}

// settingAt returns the value at a dotted path.
func settingAt(settings map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := settings[p].(map[string]any)
		if !ok {
			return nil, false
		}
		settings = next
	}
	v, ok := settings[parts[len(parts)-1]]
	return v, ok
}

func (n *fakeNotifications) integration(uid string) *client.ContactPointIntegration {
	for _, ci := range n.integrations {
		if ci.UID == uid {
			return ci
		}
	}
	return nil
}

func (n *fakeNotifications) receiverExists(name string) bool {
	for _, ci := range n.integrations {
		if ci.Name == name {
			return true
		}
	}
	return false
}

// keepSecrets replaces a top-level [REDACTED] secret with the stored value
// and records secrets.
func (n *fakeNotifications) keepSecrets(in *client.ContactPointIntegration, stored *client.ContactPointIntegration) {
	for _, p := range secretSettingKeys[strings.ToLower(in.Type)] {
		v, ok := settingAt(in.Settings, p)
		if !ok {
			continue
		}
		if v == client.RedactedValue && !strings.Contains(p, ".") {
			if stored != nil {
				in.Settings[p] = stored.Settings[p]
			}
			continue
		}
		n.secretsWritten[in.Name+"/"+p] = fmt.Sprint(v)
	}
}

func walkRoutes(routes []any, fn func(route map[string]any)) {
	for _, r := range routes {
		if route, ok := r.(map[string]any); ok {
			fn(route)
			sub, _ := route["routes"].([]any)
			walkRoutes(sub, fn)
		}
	}
}

func (n *fakeNotifications) receiverUsed(name string) bool {
	if n.tree["receiver"] == name {
		return true
	}
	used := false
	routes, _ := n.tree["routes"].([]any)
	walkRoutes(routes, func(route map[string]any) {
		if route["receiver"] == name {
			used = true
		}
	})
	return used
}

func (n *fakeNotifications) serveContactPoints(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 0 && r.Method == http.MethodGet:
		name := r.URL.Query().Get("name")
		if name == "" && n.failContactPointList {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "list failed"})
			return
		}
		out := []client.ContactPointIntegration{}
		for _, ci := range n.integrations {
			if name == "" || ci.Name == name {
				out = append(out, n.redacted(ci))
			}
		}
		writeJSON(w, http.StatusOK, out)
	case len(seg) == 0 && r.Method == http.MethodPost:
		var ci client.ContactPointIntegration
		if !decodeBody(r, &ci) || ci.Name == "" || ci.Type == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid contact point"})
			return
		}
		if ci.UID == "" {
			ci.UID = fmt.Sprintf("gen-%d", len(n.integrations)+1)
		}
		if n.integration(ci.UID) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "uid already exists"})
			return
		}
		n.keepSecrets(&ci, nil)
		ci.Provenance = requestedProvenance(r)
		n.integrations = append(n.integrations, &ci)
		writeJSON(w, http.StatusAccepted, n.redacted(&ci))
	case len(seg) == 1 && r.Method == http.MethodPut:
		stored := n.integration(seg[0])
		if stored == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "contact point not found"})
			return
		}
		if n.failContactPointPutsAfter >= 0 && n.contactPointPuts >= n.failContactPointPutsAfter {
			if !n.keepFailingContactPointPuts {
				n.failContactPointPutsAfter = -1
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "boom"})
			return
		}
		n.contactPointPuts++
		var ci client.ContactPointIntegration
		if !decodeBody(r, &ci) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid body"})
			return
		}
		if want := requestedProvenance(r); stored.Provenance != want && stored.Provenance != "" {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"message": fmt.Sprintf("cannot change provenance from '%s' to '%s'", stored.Provenance, want)})
			return
		}
		ci.Provenance = requestedProvenance(r)
		n.keepSecrets(&ci, stored)
		lose := n.loseContactPointPutResponse
		n.loseContactPointPutResponse = false
		oldName := stored.Name
		ci.UID = stored.UID
		*stored = ci
		if oldName != ci.Name && !n.receiverExists(oldName) {
			// Grafana renames the receiver in routes (keeping matchers) and
			// in rules' simplified routing.
			routes, _ := n.tree["routes"].([]any)
			walkRoutes(routes, func(route map[string]any) {
				if route["receiver"] == oldName {
					route["receiver"] = ci.Name
				}
			})
			for _, rule := range n.rules {
				if ns, ok := rule["notification_settings"].(map[string]any); ok && ns["receiver"] == oldName {
					ns["receiver"] = ci.Name
				}
			}
		}
		if lose {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "response lost"})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"message": "contactpoint updated"})
	case len(seg) == 1 && r.Method == http.MethodDelete:
		stored := n.integration(seg[0])
		if stored == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "contact point not found"})
			return
		}
		if n.failContactPointDelete == stored.UID {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "boom"})
			return
		}
		last := true
		for _, ci := range n.integrations {
			if ci != stored && ci.Name == stored.Name {
				last = false
			}
		}
		if last && n.receiverUsed(stored.Name) {
			writeJSON(w, http.StatusConflict, map[string]string{"message": "contact point is referenced by a notification policy"})
			return
		}
		kept := n.integrations[:0]
		for _, ci := range n.integrations {
			if ci != stored {
				kept = append(kept, ci)
			}
		}
		n.integrations = kept
		w.WriteHeader(http.StatusAccepted)
	default:
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

func (n *fakeNotifications) servePolicies(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, n.tree)
	case http.MethodPut:
		var t client.PolicyTree
		if !decodeBody(r, &t) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid tree"})
			return
		}
		var bad string
		routes, _ := t["routes"].([]any)
		walkRoutes(routes, func(route map[string]any) {
			if recv, _ := route["receiver"].(string); recv != "" && !n.receiverExists(recv) {
				bad = "receiver '" + recv + "' does not exist"
			}
			mutes, _ := route["mute_time_intervals"].([]any)
			for _, m := range mutes {
				if _, ok := n.muteTimings[fmt.Sprint(m)]; !ok {
					bad = "mute time interval '" + fmt.Sprint(m) + "' does not exist"
				}
			}
		})
		if bad != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": bad})
			return
		}
		n.tree = t
		n.policyPuts++
		if n.dropRouteAfterPut != "" {
			client.RemoveContactPointRoute(n.tree, n.dropRouteAfterPut)
			n.dropRouteAfterPut = ""
		}
		if n.losePolicyPutResponse {
			n.losePolicyPutResponse = false
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": "bad gateway"})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"message": "policies updated"})
	default:
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

func (n *fakeNotifications) serveAlertRules(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 0 && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, n.rules)
	case len(seg) == 1 && r.Method == http.MethodPut:
		var rule client.AlertRule
		if !decodeBody(r, &rule) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid rule"})
			return
		}
		for i := range n.rules {
			if n.rules[i].UID() == seg[0] {
				if n.rulePutManagedBy == nil {
					n.rulePutManagedBy = map[string]string{}
				}
				n.rulePutManagedBy[seg[0]] = r.Header.Get(client.HeaderManagedBy)
				rule["uid"] = seg[0]
				n.rules[i] = rule
				writeJSON(w, http.StatusOK, rule)
				return
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "rule not found"})
	default:
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

func (n *fakeNotifications) muteTimingUsed(name string) bool {
	used := false
	routes, _ := n.tree["routes"].([]any)
	walkRoutes(routes, func(route map[string]any) {
		mutes, _ := route["mute_time_intervals"].([]any)
		for _, m := range mutes {
			if m == name {
				used = true
			}
		}
	})
	return used
}

func (n *fakeNotifications) serveMuteTimings(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 0 && r.Method == http.MethodGet:
		out := []client.MuteTiming{}
		for _, name := range sortedKeys(n.muteTimings) {
			out = append(out, n.muteTimings[name])
		}
		writeJSON(w, http.StatusOK, out)
	case len(seg) == 0 && r.Method == http.MethodPost:
		var mt client.MuteTiming
		if !decodeBody(r, &mt) || mt.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid mute timing"})
			return
		}
		if _, ok := n.muteTimings[mt.Name]; ok {
			writeJSON(w, http.StatusConflict, map[string]string{"message": "a mute timing with this name already exists"})
			return
		}
		mt.Version, mt.Provenance = "v1", requestedProvenance(r)
		n.muteTimings[mt.Name] = amCanonical(mt)
		writeJSON(w, http.StatusCreated, mt)
	case len(seg) == 1 && r.Method == http.MethodGet:
		mt, ok := n.muteTimings[seg[0]]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "mute timing not found"})
			return
		}
		writeJSON(w, http.StatusOK, mt)
	case len(seg) == 1 && r.Method == http.MethodPut:
		cur, ok := n.muteTimings[seg[0]]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "mute timing not found"})
			return
		}
		if cur.Provenance != "" && requestedProvenance(r) == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"message": "Resource with provenance status '" +
				cur.Provenance + "' cannot be managed via API that handles resources with provenance status 'none'"})
			return
		}
		var mt client.MuteTiming
		if !decodeBody(r, &mt) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid mute timing"})
			return
		}
		mt.Name, mt.Version, mt.Provenance = seg[0], "v2", requestedProvenance(r)
		n.muteTimings[seg[0]] = amCanonical(mt)
		writeJSON(w, http.StatusAccepted, mt)
	case len(seg) == 1 && r.Method == http.MethodDelete:
		cur, ok := n.muteTimings[seg[0]]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "mute timing not found"})
			return
		}
		if cur.Provenance != "" && requestedProvenance(r) == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"message": "Resource with provenance status '" +
				cur.Provenance + "' cannot be managed via API that handles resources with provenance status 'none'"})
			return
		}
		if n.refuseMuteDelete {
			if n.onMuteDeleteRefused != nil {
				n.onMuteDeleteRefused(n)
			}
			writeJSON(w, http.StatusConflict, map[string]string{"message": "mute timing is used by an alert rule"})
			return
		}
		if n.muteTimingUsed(seg[0]) {
			writeJSON(w, http.StatusConflict, map[string]string{"message": "mute timing is used by a notification policy"})
			return
		}
		delete(n.muteTimings, seg[0])
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

// amCanonical stores a mute timing as Grafana does: it parses each range
// with Alertmanager's timeinterval package and keeps the parsed value, so a
// read returns that package's marshalled text. Weekdays are lowercased names
// (WeekdayRange.MarshalText); months, days and years go through
// InclusiveRange.MarshalText, which writes numbers ("january:march" -> "1:3");
// a range whose ends are equal is written once.
func amCanonical(mt client.MuteTiming) client.MuteTiming {
	months := []string{"", "january", "february", "march", "april", "may", "june", "july", "august",
		"september", "october", "november", "december"}
	conv := func(in []string, member func(string) string) []string {
		var out []string
		for _, r := range in {
			ends := strings.Split(strings.ToLower(r), ":")
			for i := range ends {
				ends[i] = member(ends[i])
			}
			if len(ends) == 2 && ends[0] == ends[1] {
				ends = ends[:1]
			}
			out = append(out, strings.Join(ends, ":"))
		}
		return out
	}
	number := func(s string) string {
		var n int
		if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
			return s
		}
		return fmt.Sprint(n)
	}
	month := func(s string) string {
		for i, m := range months {
			if i > 0 && m == s {
				return fmt.Sprint(i)
			}
		}
		return number(s)
	}
	out := mt
	out.TimeIntervals = nil
	for _, ti := range mt.TimeIntervals {
		ti.Weekdays = conv(ti.Weekdays, func(s string) string { return s })
		ti.Months = conv(ti.Months, month)
		ti.DaysOfMonth = conv(ti.DaysOfMonth, number)
		ti.Years = conv(ti.Years, number)
		out.TimeIntervals = append(out.TimeIntervals, ti)
	}
	return out
}

// requestedProvenance is the provenance Grafana's provisioning API writes
// for the request (determineProvenance).
func requestedProvenance(r *http.Request) string {
	if _, disabled := r.Header["X-Disable-Provenance"]; disabled {
		return ""
	}
	return "api"
}

// templateUID derives a uid from the title, as Grafana does (its exact
// encoding differs; what matters is that a rename changes it).
func templateUID(title string) string {
	return "tmpl-" + strings.ToLower(strings.ReplaceAll(title, " ", "-"))
}

// serveTemplateAPI serves /grafana/apis/notifications.alerting.grafana.app[/...].
func (f *fakeUMS) serveTemplateAPI(w http.ResponseWriter, r *http.Request, seg []string) {
	n := f.notif()
	if len(seg) == 1 && r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{
			"versions":         []map[string]string{{"version": "v0alpha1"}},
			"preferredVersion": map[string]string{"version": "v0alpha1"},
		})
		return
	}
	// seg: [group, v0alpha1, namespaces, default, templategroups, (uid)]
	if len(seg) < 5 || seg[1] != "v0alpha1" || seg[4] != "templategroups" {
		f.unexpected(w, r)
		return
	}
	rest := seg[5:]
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		items := []client.TemplateGroup{}
		var uids []string
		for uid := range n.templates {
			uids = append(uids, uid)
		}
		sort.Strings(uids)
		for _, uid := range uids {
			items = append(items, *n.templates[uid])
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	case len(rest) == 0 && r.Method == http.MethodPost:
		var tg client.TemplateGroup
		if !decodeBody(r, &tg) || tg.Spec.Title == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid template"})
			return
		}
		if tg.Metadata.Name != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "metadata.name must be empty"})
			return
		}
		uid := templateUID(tg.Spec.Title)
		if _, ok := n.templates[uid]; ok {
			writeJSON(w, http.StatusConflict, map[string]string{"message": "template already exists"})
			return
		}
		n.tmplVersion++
		tg.Metadata = client.TemplateMetadata{Name: uid, ResourceVersion: fmt.Sprint(n.tmplVersion)}
		n.templates[uid] = &tg
		writeJSON(w, http.StatusCreated, tg)
	case len(rest) == 1 && r.Method == http.MethodGet:
		tg, ok := n.templates[rest[0]]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, tg)
	case len(rest) == 1 && r.Method == http.MethodPut:
		cur, ok := n.templates[rest[0]]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
			return
		}
		var tg client.TemplateGroup
		if !decodeBody(r, &tg) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid template"})
			return
		}
		if tg.Metadata.ResourceVersion != cur.Metadata.ResourceVersion {
			writeJSON(w, http.StatusConflict, map[string]string{"message": "resourceVersion conflict"})
			return
		}
		delete(n.templates, rest[0])
		uid := templateUID(tg.Spec.Title)
		n.tmplVersion++
		tg.Metadata = client.TemplateMetadata{Name: uid, ResourceVersion: fmt.Sprint(n.tmplVersion)}
		n.templates[uid] = &tg
		if n.loseTemplatePutResponse {
			n.loseTemplatePutResponse = false
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": "bad gateway"})
			return
		}
		writeJSON(w, http.StatusOK, tg)
	case len(rest) == 1 && r.Method == http.MethodDelete:
		if _, ok := n.templates[rest[0]]; !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
			return
		}
		delete(n.templates, rest[0])
		writeJSON(w, http.StatusOK, map[string]string{"status": "Success"})
	default:
		f.unexpected(w, r)
	}
}
