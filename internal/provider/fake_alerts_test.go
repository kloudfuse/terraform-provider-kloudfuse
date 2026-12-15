package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
	"github.com/prometheus/common/model"
)

// The fake's alert-rule side: the AlertProxy routes the provider uses, with
// the Grafana behaviours it depends on.
//
//   - A provisioning rule-group PUT replaces the group: rules missing from
//     the body are deleted, a uid that lives in another group (or folder) is
//     moved, and the group's interval is set.
//   - Reads come back as Grafana returns them: with id, orgID, updated,
//     provenance, keep_firing_for, a {0,0} relativeTimeRange on expression
//     queries, "__expr__" for the expression datasource and maxDataPoints
//     added to every model, so the provider's drift check must ignore them.
//   - Deleting a rule or group that doesn't exist answers 500, as the
//     AlertProxy does (its lookup error isn't an HTTP error).
//   - Like user-mgmt-service's alert lock (#401), a group PUT sent as
//     Terraform marks the group and every rule in it, and rules dropped from
//     a group or deleted lose their markers (umsMarks; a test turns it off
//     to check the provider's own lock calls).

type alertGroupKey struct{ folder, group string }

type fakeAlerts struct {
	intervals map[alertGroupKey]int64
	// dsTimeInterval is KfuseDatasource's jsonData.timeInterval.
	dsTimeInterval string
	groupPuts      int
	// rulerReadsWithoutEnrichHeader counts Ruler reads missing
	// X-Kloudfuse-Enrich-Alert: false.
	rulerReadsWithoutEnrichHeader int
	// failGroupPut fails the next group PUT with this status, unapplied.
	failGroupPut int
	// umsMarks: group writes and deletes keep the markers, as UMS does.
	umsMarks bool
	// failDeleteOnce fails the next DELETE of this rule uid with 500.
	failDeleteOnce string
}

func (n *fakeNotifications) alerts() *fakeAlerts {
	if n.alertState == nil {
		n.alertState = &fakeAlerts{intervals: map[alertGroupKey]int64{}, dsTimeInterval: "15s", umsMarks: true}
	}
	return n.alertState
}

func ruleKey(rule client.AlertRule) alertGroupKey {
	f, _ := rule["folderUID"].(string)
	g, _ := rule["ruleGroup"].(string)
	return alertGroupKey{f, g}
}

func (n *fakeNotifications) rulesIn(k alertGroupKey) []client.AlertRule {
	var out []client.AlertRule
	for _, r := range n.rules {
		if ruleKey(r) == k {
			out = append(out, r)
		}
	}
	return out
}

func (n *fakeNotifications) ruleByUID(uid string) client.AlertRule {
	for _, r := range n.rules {
		if r.UID() == uid {
			return r
		}
	}
	return nil
}

func deepCopyJSON(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// grafanaView is a stored rule as Grafana's provisioning GET returns it.
func grafanaView(r client.AlertRule) map[string]any {
	out, _ := deepCopyJSON(r).(map[string]any)
	out["id"] = 1
	out["orgID"] = 1
	out["updated"] = "2026-12-01T10:00:00Z"
	out["provenance"] = ""
	out["keep_firing_for"] = "0s"
	// user-mgmt-service's rule conversion stores 2 for an unset or zero
	// value. notification_settings durations are Prometheus model.Duration
	// in Grafana and read back canonical (24h as 1d, 90m as 1h30m).
	if v, _ := out["missingSeriesEvalsToResolve"].(float64); v <= 0 {
		out["missingSeriesEvalsToResolve"] = 2
	}
	if ns, ok := out["notification_settings"].(map[string]any); ok {
		for _, k := range []string{"group_wait", "group_interval", "repeat_interval"} {
			if v, ok := ns[k].(string); ok {
				if d, err := model.ParseDuration(v); err == nil {
					ns[k] = d.String()
				}
			}
		}
	}
	if _, ok := out["notification_settings"]; !ok {
		out["notification_settings"] = nil
	}
	data, _ := out["data"].([]any)
	for _, d := range data {
		q, _ := d.(map[string]any)
		if q == nil {
			continue
		}
		if q["relativeTimeRange"] == nil {
			q["relativeTimeRange"] = map[string]any{"from": 0, "to": 0}
		}
		if q["datasourceUid"] == "-100" {
			q["datasourceUid"] = "__expr__"
		}
		if m, ok := q["model"].(map[string]any); ok {
			m["maxDataPoints"] = 43200
			if _, ok := m["intervalMs"]; !ok {
				m["intervalMs"] = 1000
			}
		}
	}
	return out
}

func (n *fakeNotifications) deleteRuleAt(i int) {
	n.rules = append(n.rules[:i], n.rules[i+1:]...)
}

// serveAlertRule serves GET and DELETE /provisioning/alert-rules/{uid}.
func (n *fakeNotifications) serveAlertRule(w http.ResponseWriter, r *http.Request, uid string, unmark func(typ, name string)) bool {
	switch r.Method {
	case http.MethodGet:
		rule := n.ruleByUID(uid)
		if rule == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "could not find alert rule"})
			return true
		}
		writeJSON(w, http.StatusOK, grafanaView(rule))
		return true
	case http.MethodDelete:
		if uid == n.alerts().failDeleteOnce {
			n.alerts().failDeleteOnce = ""
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "boom"})
			return true
		}
		for i, rule := range n.rules {
			if rule.UID() == uid {
				k := ruleKey(rule)
				n.deleteRuleAt(i)
				unmark(client.ManagedTypeAlertRule, uid)
				if len(n.rulesIn(k)) == 0 {
					delete(n.alerts().intervals, k)
					unmark(client.ManagedTypeAlertRuleGroup, client.AlertRuleGroupKey(k.folder, k.group))
				}
				w.WriteHeader(http.StatusNoContent)
				return true
			}
		}
		http.Error(w, "failed to find rule group: alert rule not found", http.StatusInternalServerError)
		return true
	}
	return false
}

// serveRuleGroup serves /provisioning/folder/{folder}/rule-groups/{group}.
func (f *fakeUMS) serveRuleGroup(w http.ResponseWriter, r *http.Request, folder, group string) {
	n := f.notif()
	a := n.alerts()
	k := alertGroupKey{folder, group}
	switch r.Method {
	case http.MethodGet:
		rules := n.rulesIn(k)
		if len(rules) == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "rule group does not exist"})
			return
		}
		views := []map[string]any{}
		for _, rule := range rules {
			views = append(views, grafanaView(rule))
		}
		writeJSON(w, http.StatusOK, map[string]any{"title": group, "folderUid": folder, "interval": a.intervals[k], "rules": views})
	case http.MethodPut:
		if _, ok := f.folders[folder]; !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "folder not found"})
			return
		}
		if a.failGroupPut != 0 {
			status := a.failGroupPut
			a.failGroupPut = 0
			writeJSON(w, status, map[string]string{"message": "group write failed"})
			return
		}
		var body struct {
			Interval int64              `json:"interval"`
			Rules    []client.AlertRule `json:"rules"`
		}
		if !decodeBody(r, &body) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid rule group"})
			return
		}
		incoming := map[string]bool{}
		for _, rule := range body.Rules {
			if rule.UID() == "" || rule.Title() == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "rule needs a uid and a title"})
				return
			}
			if _, ok := rule["data"].([]any); !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "rule has no data"})
				return
			}
			incoming[rule.UID()] = true
		}
		kept := n.rules[:0]
		for _, rule := range n.rules {
			// Replaced (here or moved from elsewhere), or dropped from this group.
			if incoming[rule.UID()] || ruleKey(rule) == k {
				if !incoming[rule.UID()] {
					f.umsUnmark(client.ManagedTypeAlertRule, rule.UID())
				}
				continue
			}
			kept = append(kept, rule)
		}
		if a.umsMarks && r.Header.Get(client.HeaderManagedBy) == "terraform" {
			f.umsMark(client.ManagedTypeAlertRuleGroup, client.AlertRuleGroupKey(folder, group))
			for uid := range incoming {
				f.umsMark(client.ManagedTypeAlertRule, uid)
			}
		}
		n.rules = kept
		for _, rule := range body.Rules {
			rule["folderUID"], rule["ruleGroup"] = folder, group
			n.rules = append(n.rules, rule)
		}
		for key := range a.intervals {
			if len(n.rulesIn(key)) == 0 {
				delete(a.intervals, key)
			}
		}
		if len(body.Rules) > 0 {
			interval := body.Interval
			if interval <= 0 {
				interval = 60
			}
			a.intervals[k] = interval
		}
		a.groupPuts++
		writeJSON(w, http.StatusOK, map[string]any{"title": group, "folderUid": folder, "interval": body.Interval})
	case http.MethodDelete:
		if len(n.rulesIn(k)) == 0 {
			http.Error(w, "unexpected status code 404: rule group not found", http.StatusInternalServerError)
			return
		}
		kept := n.rules[:0]
		for _, rule := range n.rules {
			if ruleKey(rule) != k {
				kept = append(kept, rule)
			} else {
				f.umsUnmark(client.ManagedTypeAlertRule, rule.UID())
			}
		}
		n.rules = kept
		delete(a.intervals, k)
		f.umsUnmark(client.ManagedTypeAlertRuleGroup, client.AlertRuleGroupKey(folder, group))
		w.WriteHeader(http.StatusNoContent)
	default:
		f.unexpected(w, r)
	}
}

// umsMark and umsUnmark keep markers as UMS's alert lock does (the lock is
// held by the caller); both do nothing when umsMarks is off.
func (f *fakeUMS) umsMark(typ, name string) {
	if f.notif().alerts().umsMarks {
		if f.markers == nil {
			f.markers = map[string]bool{}
		}
		f.markers[typ+"/"+name] = true
	}
}

func (f *fakeUMS) umsUnmark(typ, name string) {
	if f.notif().alerts().umsMarks {
		delete(f.markers, typ+"/"+name)
	}
}

func intervalString(secs int64) string {
	switch {
	case secs%3600 == 0:
		return fmt.Sprintf("%dh", secs/3600)
	case secs%60 == 0:
		return fmt.Sprintf("%dm", secs/60)
	}
	return fmt.Sprintf("%ds", secs)
}

// serveRuler serves GET /grafana/api/ruler/grafana/api/v1/rules/{folder}/{group}.
func (f *fakeUMS) serveRuler(w http.ResponseWriter, r *http.Request, seg []string) {
	// seg: [ruler, grafana, api, v1, rules, folder, group]
	if r.Method != http.MethodGet || len(seg) != 7 || strings.Join(seg[:5], "/") != "ruler/grafana/api/v1/rules" {
		f.unexpected(w, r)
		return
	}
	n := f.notif()
	a := n.alerts()
	if r.Header.Get("X-Kloudfuse-Enrich-Alert") != "false" {
		a.rulerReadsWithoutEnrichHeader++
	}
	if r.URL.Query().Get("subtype") != "cortex" {
		f.unexpected(w, r)
		return
	}
	k := alertGroupKey{seg[5], seg[6]}
	rules := n.rulesIn(k)
	if len(rules) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "rule group not found"})
		return
	}
	var out []map[string]any
	for _, rule := range rules {
		out = append(out, map[string]any{
			"annotations": rule["annotations"],
			"labels":      rule["labels"],
			"grafana_alert": map[string]any{
				"uid": rule.UID(), "title": rule.Title(), "namespace_uid": seg[5], "rule_group": seg[6], "provenance": "",
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": seg[6], "interval": intervalString(a.intervals[k]), "rules": out})
}

// serveDatasourceByName serves GET /grafana/api/datasources/name/{name}.
func (f *fakeUMS) serveDatasourceByName(w http.ResponseWriter, r *http.Request, seg []string) {
	if r.Method != http.MethodGet || len(seg) != 3 || seg[1] != "name" {
		f.unexpected(w, r)
		return
	}
	switch seg[2] {
	case "KfuseDatasource":
		writeJSON(w, http.StatusOK, map[string]any{
			"uid": "kfuse-ds", "name": "KfuseDatasource", "type": "prometheus",
			"jsonData": map[string]any{"timeInterval": f.notif().alerts().dsTimeInterval},
		})
	case "KfuseRumAlertsDatasource":
		writeJSON(w, http.StatusOK, map[string]any{"uid": "kfuse-rum-ds", "name": "KfuseRumAlertsDatasource", "type": "prometheus", "jsonData": map[string]any{}})
	case "KfuseTraceAlertsDatasource":
		writeJSON(w, http.StatusOK, map[string]any{"uid": "kfuse-trace-ds", "name": "KfuseTraceAlertsDatasource", "type": "prometheus", "jsonData": map[string]any{}})
	case "KfuseEventsAlertsDatasource":
		writeJSON(w, http.StatusOK, map[string]any{"uid": "kfuse-events-ds", "name": "KfuseEventsAlertsDatasource", "type": "prometheus", "jsonData": map[string]any{}})
	case "KfuseQLDatasource":
		// The logs datasource is loki-typed and sets no timeInterval (15s applies).
		writeJSON(w, http.StatusOK, map[string]any{"uid": "kfuseql-ds", "name": "KfuseQLDatasource", "type": "loki", "jsonData": map[string]any{}})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Data source not found"})
	}
}

// --- test helpers ---

// alertRule returns a copy of a stored rule, or nil.
func (f *fakeUMS) alertRule(uid string) client.AlertRule {
	var out client.AlertRule
	f.withNotif(func(n *fakeNotifications) {
		if r := n.ruleByUID(uid); r != nil {
			out, _ = deepCopyJSON(r).(map[string]any)
		}
	})
	return out
}

// editAlertRule changes a stored rule in place, as an edit in the UI would.
func (f *fakeUMS) editAlertRule(uid string, edit func(r client.AlertRule)) {
	f.withNotif(func(n *fakeNotifications) {
		if r := n.ruleByUID(uid); r != nil {
			edit(r)
		}
	})
}

// groupInterval returns the interval of an alert's group, tf_<uid>, and
// whether it exists.
func (f *fakeUMS) groupInterval(folder, uid string) (int64, bool) {
	var secs int64
	var ok bool
	f.withNotif(func(n *fakeNotifications) {
		secs, ok = n.alerts().intervals[alertGroupKey{folder, "tf_" + uid}]
	})
	return secs, ok
}

// rulesInGroup returns the uids in a group.
func (f *fakeUMS) rulesInGroup(folder, group string) []string {
	var out []string
	f.withNotif(func(n *fakeNotifications) {
		for _, r := range n.rulesIn(alertGroupKey{folder, group}) {
			out = append(out, r.UID())
		}
	})
	return out
}

// addFolder adds a folder directly.
func (f *fakeUMS) addFolder(uid, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grafanaIDs++
	f.folders[uid] = &client.Folder{UID: uid, ID: f.grafanaIDs, Title: title, URL: fakeFolderURL(uid, title), Version: 1}
}

// fakeFolderURL builds a folder's page path the way Grafana does, ending in a
// slug of the title, so a rename changes it.
func fakeFolderURL(uid, title string) string {
	slug := strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(title), "-"), "-")
	return "/grafana/dashboards/f/" + uid + "/" + slug
}

// addForeignRule stores a rule Terraform doesn't manage, in folder f1.
func (f *fakeUMS) addForeignRule(group, uid, title string, annotations map[string]any) {
	const folder = "f1"
	f.withNotif(func(n *fakeNotifications) {
		n.rules = append(n.rules, client.AlertRule{
			"uid": uid, "title": title, "folderUID": folder, "ruleGroup": group, "condition": "C",
			"data": []any{}, "labels": map[string]any{}, "annotations": annotations,
		})
		n.alerts().intervals[alertGroupKey{folder, group}] = 60
	})
}
