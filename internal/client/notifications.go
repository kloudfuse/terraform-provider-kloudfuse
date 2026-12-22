package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Contact points, mute timings, the notification policy tree and alert rules
// live in Grafana and are reached through user-mgmt-service's Grafana proxy
// under /grafana, the same way the Kloudfuse UI (firebird) reaches them.
//
// Writes send X-Disable-Provenance, as firebird does, so the objects stay
// editable in the UI (the "Managed by Terraform" lock, not Grafana
// provenance, is what protects Terraform's objects). An object that already
// has a provenance (provisioned through the API or from files, then
// imported) is written without it: Grafana refuses to move a contact point
// or mute timing from a provenance to none, so the write keeps the stored
// provenance instead, as PutPolicyTree does for the tree.

const (
	headerDisableProvenance = "X-Disable-Provenance"
	provisioningBase        = "/grafana/api/v1/provisioning"
)

var disableProvenance = map[string]string{headerDisableProvenance: "true"}

// provenanceHeaders: X-Disable-Provenance unless the object already has a
// provenance. Without the header Grafana writes provenance "api", which it
// accepts over a stored "api" (a "file" object stays read-only to the API).
func provenanceHeaders(stored string) map[string]string {
	if stored == "" || stored == "none" {
		return disableProvenance
	}
	return nil
}

// ContactPointIntegration is one integration (Grafana's "embedded contact
// point"). A contact point is all the integrations that share a name.
type ContactPointIntegration struct {
	UID                   string         `json:"uid,omitempty"`
	Name                  string         `json:"name"`
	Type                  string         `json:"type"`
	Settings              map[string]any `json:"settings"`
	DisableResolveMessage bool           `json:"disableResolveMessage"`
	// Provenance is read only; on an update it picks the headers (see
	// provenanceHeaders) and isn't sent.
	Provenance string `json:"provenance,omitempty"`
}

// RedactedValue is what Grafana returns in place of a secret setting.
const RedactedValue = "[REDACTED]"

// ListContactPointIntegrations returns the integrations named name, in
// Grafana's order.
func (c *Client) ListContactPointIntegrations(ctx context.Context, name string) ([]ContactPointIntegration, error) {
	var all []ContactPointIntegration
	if err := c.Get(ctx, provisioningBase+"/contact-points", url.Values{"name": {name}}, &all); err != nil {
		return nil, err
	}
	out := all[:0]
	for _, ci := range all {
		if ci.Name == name { // the name filter is exact on current Grafana; don't rely on it
			out = append(out, ci)
		}
	}
	return out, nil
}

// ListAllContactPointIntegrations returns every contact point integration, in
// Grafana's order. Integrations sharing a name make up one contact point.
func (c *Client) ListAllContactPointIntegrations(ctx context.Context) ([]ContactPointIntegration, error) {
	var all []ContactPointIntegration
	if err := c.Get(ctx, provisioningBase+"/contact-points", nil, &all); err != nil {
		return nil, err
	}
	return all, nil
}

// CreateContactPointIntegration creates an integration. ci.UID should be set
// by the caller, so a create whose response is lost can be found again.
func (c *Client) CreateContactPointIntegration(ctx context.Context, ci ContactPointIntegration) (*ContactPointIntegration, error) {
	ci.Provenance = ""
	var out ContactPointIntegration
	if err := c.DoWithHeaders(ctx, "POST", provisioningBase+"/contact-points", disableProvenance, ci, &out); err != nil {
		return nil, err
	}
	if out.UID == "" {
		out.UID = ci.UID
	}
	return &out, nil
}

// UpdateContactPointIntegration replaces an integration. A changed name
// renames the receiver; Grafana repoints routes at the new receiver name but
// leaves their label matchers alone. ci.Provenance is the integration's
// current provenance, as read.
func (c *Client) UpdateContactPointIntegration(ctx context.Context, uid string, ci ContactPointIntegration) error {
	headers := provenanceHeaders(ci.Provenance)
	ci.UID, ci.Provenance = uid, ""
	return c.DoWithHeaders(ctx, "PUT", provisioningBase+"/contact-points/"+url.PathEscape(uid), headers, ci, nil)
}

// DeleteContactPointIntegration deletes an integration.
func (c *Client) DeleteContactPointIntegration(ctx context.Context, uid string) error {
	return c.DoWithHeaders(ctx, "DELETE", provisioningBase+"/contact-points/"+url.PathEscape(uid), disableProvenance, nil, nil)
}

// --- notification policy tree ---

// PolicyTree is Grafana's notification policy tree, kept as generic JSON so
// fields this provider doesn't know about survive a read-modify-write.
type PolicyTree map[string]any

// GetPolicyTree reads the notification policy tree.
func (c *Client) GetPolicyTree(ctx context.Context) (PolicyTree, error) {
	var t PolicyTree
	if err := c.Get(ctx, provisioningBase+"/policies", nil, &t); err != nil {
		return nil, err
	}
	if t == nil {
		t = PolicyTree{}
	}
	return t, nil
}

// PutPolicyTree writes the tree. Like firebird, provenance is disabled only
// when the tree isn't already provisioned, so a provisioned tree keeps it.
// Never retried automatically: the body is a whole tree read earlier, so a
// retry after a lost response could overwrite another writer's edit made in
// between. UpdatePolicyTree re-reads instead.
func (c *Client) PutPolicyTree(ctx context.Context, t PolicyTree) error {
	body := PolicyTree{}
	for k, v := range t {
		if k != "provenance" {
			body[k] = v
		}
	}
	var headers map[string]string
	if p, _ := t["provenance"].(string); p == "" || p == "none" {
		headers = disableProvenance
	}
	return c.DoOnceWithHeaders(ctx, "PUT", provisioningBase+"/policies", headers, body, nil)
}

// AmbiguousWrite reports whether a failed write may still have taken effect:
// no HTTP response, or a 5xx.
func AmbiguousWrite(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= 500
	}
	return err != nil
}

// maxPolicyAttempts bounds UpdatePolicyTree's retries.
const maxPolicyAttempts = 4

// UpdatePolicyTree applies mutate to the current tree and writes it back if
// it changed, then re-reads the tree and checks done. The tree has no
// version, so a concurrent writer (a UI save of another contact point) can
// overwrite this change; when done fails, the whole read-modify-write is
// retried. Calls are serialized across the client, so the provider's own
// parallel writes (one per contact point or mute timing) can't race each
// other; the retry is for writers outside this provider.
func (c *Client) UpdatePolicyTree(ctx context.Context, mutate func(PolicyTree) bool, done func(PolicyTree) bool) error {
	c.policyMu.Lock()
	defer c.policyMu.Unlock()
	for attempt := 1; ; attempt++ {
		t, err := c.GetPolicyTree(ctx)
		if err != nil {
			return err
		}
		if !mutate(t) {
			// Nothing to write: fine only if the tree is already as wanted. A
			// mutation that couldn't apply (e.g. its target route became
			// ambiguous) mustn't pass as success.
			if done(t) {
				return nil
			}
			return errors.New("the notification policy tree couldn't be brought to the wanted state: the routes to change can no longer be identified")
		}
		putErr := c.PutPolicyTree(ctx, t)
		if putErr != nil && !AmbiguousWrite(putErr) {
			return putErr
		}
		// Re-read either way: after an ambiguous failure the write may or may
		// not have landed, and only the current tree can tell.
		after, err := c.GetPolicyTree(ctx)
		if err != nil {
			return err
		}
		if done(after) {
			return nil
		}
		if attempt >= maxPolicyAttempts {
			if putErr != nil {
				return putErr
			}
			return fmt.Errorf("the notification policy tree kept changing while it was being updated (%d attempts); retry the apply", attempt)
		}
	}
}

// Route helpers. The Kloudfuse UI gives every contact point a flat route at
// the root of the tree: object_matchers [[<name>, "=", "true"]], receiver
// <name>, continue: true, plus the contact point's mute timings. Alert rules
// select a contact point with the label <name>="true".

const (
	matcherEquals = "="
	matcherTrue   = "true"
)

func rootRoutes(t PolicyTree) []any {
	routes, _ := t["routes"].([]any)
	return routes
}

// legacyMatcherKeys are the route fields that hold matchers besides
// object_matchers. Grafana still accepts them (Alertmanager's match,
// match_re and string matchers); a route using them isn't matcher-less.
var legacyMatcherKeys = []string{"match", "match_re", "matchers"}

// matcherRE splits one Alertmanager string matcher: name, operator, value.
var matcherRE = regexp.MustCompile(`^\s*("(?:[^"\\]|\\.)*"|[^\s=!~"]+)\s*(=~|!~|!=|=)\s*(.*?)\s*$`)

// matchers returns all of a route's matchers as [name, op, value]:
// object_matchers, then the legacy match (=), match_re (=~) and string
// matchers. A string matcher that can't be parsed is kept as ["", "", raw],
// so it still counts and never equals a label matcher.
func matchers(route map[string]any) [][]string {
	raw, _ := route["object_matchers"].([]any)
	var out [][]string
	for _, m := range raw {
		parts, _ := m.([]any)
		var s []string
		for _, p := range parts {
			str, _ := p.(string)
			s = append(s, str)
		}
		out = append(out, s)
	}
	for _, kv := range []struct{ key, op string }{{"match", matcherEquals}, {"match_re", "=~"}} {
		m, _ := route[kv.key].(map[string]any)
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, _ := m[k].(string)
			out = append(out, []string{k, kv.op, v})
		}
	}
	strs, _ := route["matchers"].([]any)
	for _, m := range strs {
		str, _ := m.(string)
		out = append(out, parseMatcher(str))
	}
	return out
}

func parseMatcher(s string) []string {
	g := matcherRE.FindStringSubmatch(s)
	if g == nil {
		return []string{"", "", s}
	}
	name, value := g[1], g[3]
	if strings.HasPrefix(name, `"`) {
		u, err := strconv.Unquote(name)
		if err != nil {
			return []string{"", "", s}
		}
		name = u
	}
	if strings.HasPrefix(value, `"`) {
		u, err := strconv.Unquote(value)
		if err != nil {
			return []string{"", "", s}
		}
		value = u
	}
	return []string{name, g[2], value}
}

// dropLegacyMatchers removes the legacy matcher fields from a route the
// provider rewrites as its flat route: they hold only the label matcher the
// route was found by (or an old name's), which object_matchers now carries.
func dropLegacyMatchers(route map[string]any) {
	for _, k := range legacyMatcherKeys {
		delete(route, k)
	}
}

// isLabelRoute: the route matches exactly <name>="true". After a rename
// Grafana points the old route at the new receiver, so only the matcher
// identifies it. A route with any other matcher beside it is an operator's
// own policy, not the contact point's.
func isLabelRoute(route map[string]any, name string) bool {
	m := matchers(route)
	return len(m) == 1 && len(m[0]) == 3 && m[0][0] == name && m[0][1] == matcherEquals && m[0][2] == matcherTrue
}

// isOwnRoute: the contact point's flat route, found by its label matcher, or
// (firebird's older lookup) by receiver for a route without the retired
// kfuse_policy matcher.
func isOwnRoute(route map[string]any, name string) bool {
	if isLabelRoute(route, name) {
		return true
	}
	// Firebird's older lookup found the route by receiver alone. Only a route
	// with no matchers at all is safe to claim that way: one with any other
	// matcher is an operator's own policy for that receiver.
	recv, _ := route["receiver"].(string)
	return recv == name && len(matchers(route)) == 0
}

// ContactPointRoute returns the contact point's flat route.
func ContactPointRoute(t PolicyTree, name string) (map[string]any, bool) {
	for _, r := range rootRoutes(t) {
		if route, ok := r.(map[string]any); ok && isLabelRoute(route, name) {
			return route, true
		}
	}
	return nil, false
}

// RouteMuteTimings returns a route's mute timings, sorted.
func RouteMuteTimings(route map[string]any) []string {
	raw, _ := route["mute_time_intervals"].([]any)
	out := []string{}
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// RouteMatches reports whether route is the contact point's flat route as
// the provider would write it.
func RouteMatches(route map[string]any, name string, muteTimings []string) bool {
	if !isLabelRoute(route, name) {
		return false
	}
	if recv, _ := route["receiver"].(string); recv != name {
		return false
	}
	if cont, _ := route["continue"].(bool); !cont {
		return false
	}
	want := append([]string{}, muteTimings...)
	sort.Strings(want)
	return reflect.DeepEqual(RouteMuteTimings(route), want)
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func flatRoute(name string, muteTimings []string) map[string]any {
	return map[string]any{
		"receiver":            name,
		"object_matchers":     []any{[]any{name, matcherEquals, matcherTrue}},
		"continue":            true,
		"mute_time_intervals": toAnySlice(muteTimings),
	}
}

// UpsertContactPointRoute makes the contact point's flat route match name and
// muteTimings, replacing the existing one in place (other fields on it are
// kept) or appending one. It reports whether the tree changed.
func UpsertContactPointRoute(t PolicyTree, name string, muteTimings []string) bool {
	routes := rootRoutes(t)
	for _, r := range routes {
		route, ok := r.(map[string]any)
		if !ok || !isOwnRoute(route, name) {
			continue
		}
		if RouteMatches(route, name, muteTimings) {
			return false
		}
		dropLegacyMatchers(route)
		for k, v := range flatRoute(name, muteTimings) {
			route[k] = v
		}
		return true
	}
	t["routes"] = append(routes, flatRoute(name, muteTimings))
	return true
}

// RemoveContactPointRoute drops the contact point's flat route(s) from the
// root of the tree. It reports whether the tree changed.
func RemoveContactPointRoute(t PolicyTree, name string) bool {
	routes := rootRoutes(t)
	kept := make([]any, 0, len(routes))
	for _, r := range routes {
		if route, ok := r.(map[string]any); ok && isOwnRoute(route, name) {
			continue
		}
		kept = append(kept, r)
	}
	if len(kept) == len(routes) {
		return false
	}
	t["routes"] = kept
	return true
}

// AddRenamedContactPointRoute adds the flat route for the new name `to`,
// cloned from the old name's route (found by its matcher) so its settings
// carry over, and placed right after it. The old route stays until the
// rules are relabelled: at no point is a rule labelled for a route that
// doesn't exist.
func AddRenamedContactPointRoute(t PolicyTree, from, to string, muteTimings []string) bool {
	routes := rootRoutes(t)
	src := -1
	for i, r := range routes {
		if route, ok := r.(map[string]any); ok && isLabelRoute(route, from) {
			src = i
			break
		}
	}
	var next map[string]any
	if srcRoute, ok := routeAt(routes, src); ok {
		next = map[string]any{}
		for k, v := range srcRoute {
			next[k] = v
		}
		dropLegacyMatchers(next)
		for k, v := range flatRoute(to, muteTimings) {
			next[k] = v
		}
	} else {
		next = flatRoute(to, muteTimings)
	}
	kept := make([]any, 0, len(routes)+1)
	inserted := false
	for i, r := range routes {
		if route, ok := r.(map[string]any); ok && isLabelRoute(route, to) {
			continue // replaced below
		}
		kept = append(kept, r)
		if i == src {
			kept = append(kept, next)
			inserted = true
		}
	}
	if !inserted {
		kept = append(kept, next)
	}
	before, _ := json.Marshal(routes)
	after, _ := json.Marshal(kept)
	t["routes"] = kept
	return string(before) != string(after)
}

func routeAt(routes []any, i int) (map[string]any, bool) {
	if i < 0 || i >= len(routes) {
		return nil, false
	}
	r, ok := routes[i].(map[string]any)
	return r, ok
}

// RemoveLabelRoute drops the route that matches exactly <name>="true".
func RemoveLabelRoute(t PolicyTree, name string) bool {
	routes := rootRoutes(t)
	kept := make([]any, 0, len(routes))
	for _, r := range routes {
		if route, ok := r.(map[string]any); ok && isLabelRoute(route, name) {
			continue
		}
		kept = append(kept, r)
	}
	if len(kept) == len(routes) {
		return false
	}
	t["routes"] = kept
	return true
}

// DetachMuteTiming removes a mute timing from every route in the tree, at
// any depth. It reports whether the tree changed.
func DetachMuteTiming(t PolicyTree, name string) bool {
	changed := false
	var walk func(routes []any)
	walk = func(routes []any) {
		for _, r := range routes {
			route, ok := r.(map[string]any)
			if !ok {
				continue
			}
			if raw, ok := route["mute_time_intervals"].([]any); ok {
				kept := raw[:0:0]
				for _, v := range raw {
					if v != name {
						kept = append(kept, v)
					}
				}
				if len(kept) != len(raw) {
					route["mute_time_intervals"] = kept
					changed = true
				}
			}
			if sub, ok := route["routes"].([]any); ok {
				walk(sub)
			}
		}
	}
	walk(rootRoutes(t))
	return changed
}

// routeKey is a route's receiver and matchers, which is all that survives
// another writer's read-modify-write of the tree.
func routeKey(route map[string]any) string {
	b, _ := json.Marshal(map[string]any{"receiver": route["receiver"], "matchers": matchers(route)})
	return string(b)
}

// walkTree visits every route with its identity, the keys of its ancestors
// and itself (so identical child routes under different parents differ),
// and whether that identity is unique in the tree. Positions aren't part of
// it: they shift when another writer adds, removes or reorders routes, so
// identical sibling routes can't be told apart and are reported as such.
func walkTree(t PolicyTree, fn func(route map[string]any, identity string, unique bool)) {
	type visit struct {
		route map[string]any
		id    string
	}
	var visits []visit
	count := map[string]int{}
	var walk func(routes []any, prefix string)
	walk = func(routes []any, prefix string) {
		for _, r := range routes {
			route, ok := r.(map[string]any)
			if !ok {
				continue
			}
			id := prefix + "/" + routeKey(route)
			visits = append(visits, visit{route, id})
			count[id]++
			sub, _ := route["routes"].([]any)
			walk(sub, id)
		}
	}
	walk(rootRoutes(t), "")
	for _, v := range visits {
		fn(v.route, v.id, count[v.id] == 1)
	}
}

// RoutesUsingMuteTiming returns the identities of the routes (any depth)
// that use the mute timing, for ReattachMuteTiming. A route whose identity
// isn't unique (an identical sibling exists) is returned as "" : it can't be
// found again reliably, so it is never restored automatically.
func RoutesUsingMuteTiming(t PolicyTree, name string) []string {
	var out []string
	walkTree(t, func(route map[string]any, id string, unique bool) {
		raw, _ := route["mute_time_intervals"].([]any)
		for _, v := range raw {
			if v == name {
				if !unique {
					id = ""
				}
				out = append(out, id)
				return
			}
		}
	})
	return out
}

// ReattachMuteTiming adds the mute timing back to the routes identified by
// RoutesUsingMuteTiming. It reports whether the tree changed. A route that
// can't be found by its identity, or whose identity is no longer unique, is
// left alone rather than guessed at (HasAllRoutes then reports the restore
// as incomplete).
func ReattachMuteTiming(t PolicyTree, name string, identities []string) bool {
	want := map[string]bool{}
	for _, id := range identities {
		if id != "" {
			want[id] = true
		}
	}
	changed := false
	walkTree(t, func(route map[string]any, id string, unique bool) {
		if !want[id] || !unique {
			return
		}
		raw, _ := route["mute_time_intervals"].([]any)
		for _, v := range raw {
			if v == name {
				return
			}
		}
		route["mute_time_intervals"] = append(raw, name)
		changed = true
	})
	return changed
}

// HasAllRoutes reports whether every identity in want is in have. An
// unidentifiable route ("") is never there.
func HasAllRoutes(have, want []string) bool {
	set := map[string]bool{}
	for _, id := range have {
		if id != "" {
			set[id] = true
		}
	}
	for _, id := range want {
		if id == "" || !set[id] {
			return false
		}
	}
	return true
}

// MuteTimingUsed reports whether any route in the tree uses the mute timing.
func MuteTimingUsed(t PolicyTree, name string) bool {
	probe := PolicyTree{}
	b, _ := json.Marshal(t)
	_ = json.Unmarshal(b, &probe)
	return DetachMuteTiming(probe, name)
}

// --- alert rules (only what contact points need: relabel and usage) ---

// AlertRule is a provisioning-API alert rule kept as generic JSON, so a
// relabel writes back every field it read.
type AlertRule map[string]any

// UID returns the rule's uid.
func (r AlertRule) UID() string { s, _ := r["uid"].(string); return s }

// Title returns the rule's title.
func (r AlertRule) Title() string { s, _ := r["title"].(string); return s }

// Labels returns the rule's labels (nil if none).
func (r AlertRule) Labels() map[string]any { m, _ := r["labels"].(map[string]any); return m }

// Annotations returns the rule's annotations (nil if none).
func (r AlertRule) Annotations() map[string]any { m, _ := r["annotations"].(map[string]any); return m }

// ListAlertRules returns every alert rule.
func (c *Client) ListAlertRules(ctx context.Context) ([]AlertRule, error) {
	var out []AlertRule
	if err := c.Get(ctx, provisioningBase+"/alert-rules", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateAlertRule writes a rule back by uid. Only a rule Terraform manages
// (asTerraform) is written with X-Kloudfuse-Managed-By: user-mgmt-service
// marks every rule (and its group) a Terraform write touches as managed,
// so a rule created in the UI is written without it and stays editable there.
func (c *Client) UpdateAlertRule(ctx context.Context, r AlertRule, asTerraform bool) error {
	headers := map[string]string{headerDisableProvenance: "true"}
	if !asTerraform {
		headers[HeaderManagedBy] = omitHeader
	}
	return c.DoWithHeaders(ctx, "PUT", provisioningBase+"/alert-rules/"+url.PathEscape(r.UID()), headers, r, nil)
}

// warningContacts parses the warning tier's contact points (a JSON array in
// the warningContacts annotation).
func warningContacts(r AlertRule) ([]string, bool) {
	raw, _ := r.Annotations()["warningContacts"].(string)
	if raw == "" {
		return nil, false
	}
	var names []string
	if json.Unmarshal([]byte(raw), &names) != nil {
		return nil, false
	}
	return names, true
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// SelectsContactPoint reports whether the rule notifies the contact point:
// its <name>="true" label, the warning tier's warningContacts, or Grafana's
// simplified routing (notification_settings.receiver).
func SelectsContactPoint(r AlertRule, name string) bool {
	if v, _ := r.Labels()[name].(string); v == matcherTrue {
		return true
	}
	if names, ok := warningContacts(r); ok && contains(names, name) {
		return true
	}
	if ns, ok := r["notification_settings"].(map[string]any); ok {
		if recv, _ := ns["receiver"].(string); recv == name {
			return true
		}
	}
	return false
}

// RelabelConflict reports whether moving the rule's label from `from` to
// `to` would overwrite a label `to` the rule already has with another value.
func RelabelConflict(r AlertRule, from, to string) bool {
	if !SelectsContactPoint(r, from) {
		return false
	}
	v, ok := r.Labels()[to]
	return ok && v != matcherTrue
}

// RuleNeedsRelabel reports whether RelabelRule would change the rule: its
// <from>="true" label or a warningContacts entry. (notification_settings.
// receiver isn't relabelled: Grafana renames it with the receiver.)
func RuleNeedsRelabel(r AlertRule, from string) bool {
	if v, _ := r.Labels()[from].(string); v == matcherTrue {
		return true
	}
	names, ok := warningContacts(r)
	return ok && contains(names, from)
}

// RelabelRule moves the rule's contact-point label and warningContacts entry
// from `from` to `to`, as firebird does on a rename. It reports whether the
// rule changed. (notification_settings.receiver is renamed by Grafana.)
func RelabelRule(r AlertRule, from, to string) bool {
	changed := false
	if labels := r.Labels(); labels != nil {
		if v, _ := labels[from].(string); v == matcherTrue {
			delete(labels, from)
			labels[to] = matcherTrue
			changed = true
		}
	}
	if names, ok := warningContacts(r); ok && contains(names, from) {
		for i, n := range names {
			if n == from {
				names[i] = to
			}
		}
		b, _ := json.Marshal(names)
		r.Annotations()["warningContacts"] = string(b)
		changed = true
	}
	return changed
}

// --- mute timings ---

// TimeRange is a time of day range, "HH:MM".
type TimeRange struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
}

// TimeInterval is one interval of a mute timing.
type TimeInterval struct {
	Times       []TimeRange `json:"times,omitempty"`
	Weekdays    []string    `json:"weekdays,omitempty"`
	DaysOfMonth []string    `json:"days_of_month,omitempty"`
	Months      []string    `json:"months,omitempty"`
	Years       []string    `json:"years,omitempty"`
	Location    string      `json:"location,omitempty"`
}

// MuteTiming is a Grafana mute timing (a "suppress schedule" in the UI).
type MuteTiming struct {
	Name          string         `json:"name"`
	TimeIntervals []TimeInterval `json:"time_intervals"`
	Version       string         `json:"version,omitempty"`
	// Provenance is read only; on an update it picks the headers (see
	// provenanceHeaders) and isn't sent.
	Provenance string `json:"provenance,omitempty"`
}

// ListMuteTimings returns every mute timing (a suppress schedule in the UI).
func (c *Client) ListMuteTimings(ctx context.Context) ([]MuteTiming, error) {
	var out []MuteTiming
	if err := c.Get(ctx, provisioningBase+"/mute-timings", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func muteTimingPath(name string) string {
	return provisioningBase + "/mute-timings/" + url.PathEscape(name)
}

// GetMuteTiming returns a mute timing (404 → IsNotFound).
func (c *Client) GetMuteTiming(ctx context.Context, name string) (*MuteTiming, error) {
	var mt MuteTiming
	if err := c.Get(ctx, muteTimingPath(name), nil, &mt); err != nil {
		return nil, err
	}
	return &mt, nil
}

// CreateMuteTiming creates a mute timing.
func (c *Client) CreateMuteTiming(ctx context.Context, mt MuteTiming) error {
	mt.Version, mt.Provenance = "", ""
	return c.DoWithHeaders(ctx, "POST", provisioningBase+"/mute-timings", disableProvenance, mt, nil)
}

// UpdateMuteTiming replaces a mute timing's intervals. mt.Provenance is the
// mute timing's current provenance, as read.
func (c *Client) UpdateMuteTiming(ctx context.Context, mt MuteTiming) error {
	headers := provenanceHeaders(mt.Provenance)
	mt.Version, mt.Provenance = "", "" // last write wins, like the UI
	return c.DoWithHeaders(ctx, "PUT", muteTimingPath(mt.Name), headers, mt, nil)
}

// DeleteMuteTiming deletes a mute timing whose current provenance is
// provenance. Grafana refuses while a route still uses it.
func (c *Client) DeleteMuteTiming(ctx context.Context, name, provenance string) error {
	return c.DoWithHeaders(ctx, "DELETE", muteTimingPath(name), provenanceHeaders(provenance), nil, nil)
}
