package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's SLO side: trace-query-service's getSLO, createSLO, editSLO and
// deleteSLO at /v1/trace/query, with its lock (a marked SLO written without
// the managed-by header is refused) and its folders (an SLO's alert folder is
// created inside the folder it's given, with folder mapping on).
//
// As trace-query-service (CreateSlo, EditSlo, GetSLO): createSLO and editSLO
// answer alertFolder as the alert folder's title and no folderUid, which only
// getSLO fills in; a window other than 30 (or 1 with short windows on) is
// stored as 7; editSLO checks the window only when one is sent; an unknown id
// is a NOT_FOUND error; with SLOs disabled getSLO answers an empty SLO.

type fakeSLO struct {
	slos   map[string]*client.SLO
	nextID int
	// lastInput is the sloParams literal of the last create or edit.
	lastInput map[string]any
	writes    int
	// shortWindows is AllowShortSLOWindows (off by default, as there).
	shortWindows bool
	// folderMappingOff ignores folderUid, filing alert folders at the root.
	folderMappingOff bool
	// disabled is SLOEnabled = false.
	disabled bool
	// getErr, when set, is getSLO's error message (an INTERNAL error).
	getErr string
	// deleteErr, when set, is deleteSLO's error message (a BAD_REQUEST
	// error, so the client doesn't retry it).
	deleteErr string
}

func (f *fakeUMS) sloState() *fakeSLO {
	if f.sloFake == nil {
		f.sloFake = &fakeSLO{slos: map[string]*client.SLO{}}
	}
	return f.sloFake
}

func (f *fakeUMS) withSLO(fn func(s *fakeSLO)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.sloState())
}

var (
	gqlKeyRE  = regexp.MustCompile(`([{,]\s*)([A-Za-z_][A-Za-z0-9_]*):`)
	gqlEnumRE = regexp.MustCompile(`"type": (Availability|Latency|Custom|Metrics)`)
	sloArgRE  = regexp.MustCompile(`sloId: ("(?:[^"\\]|\\.)*")`)
)

// gqlLiteralJSON turns a GraphQL input literal into JSON (enough for the
// literals the provider writes: quoted keys, quoted enum values).
func gqlLiteralJSON(lit string) (map[string]any, error) {
	js := gqlEnumRE.ReplaceAllString(gqlKeyRE.ReplaceAllString(lit, `$1"$2":`), `"type": "$1"`)
	var out map[string]any
	err := json.Unmarshal([]byte(js), &out)
	return out, err
}

// sloParamsLiteral is the {...} after "sloParams: ".
func sloParamsLiteral(q string) string {
	i := strings.Index(q, "sloParams: ")
	if i < 0 {
		return ""
	}
	s := q[i+len("sloParams: "):]
	depth, inStr, esc := 0, false, false
	for j, c := range s {
		switch {
		case esc:
			esc = false
		case c == '\\' && inStr:
			esc = true
		case c == '"':
			inStr = !inStr
		case c == '{' && !inStr:
			depth++
		case c == '}' && !inStr:
			depth--
			if depth == 0 {
				return s[:j+1]
			}
		}
	}
	return ""
}

func sloFromParams(id string, p map[string]any) *client.SLO {
	slo := &client.SLO{ID: id, Labels: map[string]any{}, Annotations: map[string]any{}, ContactPoints: []string{}}
	str := func(k string) *string {
		if v, ok := p[k].(string); ok {
			return &v
		}
		return nil
	}
	slo.Name, _ = p["name"].(string)
	slo.Type, _ = p["type"].(string)
	slo.Objective, _ = p["objective"].(float64)
	if tw, ok := p["timeWindow"].(float64); ok {
		slo.TimeWindow = int(tw)
	}
	if lt, ok := p["latencyThreshold"].(float64); ok {
		slo.LatencyThreshold = &lt
	}
	slo.Matchers, slo.Description = str("matchers"), str("description")
	slo.GoodEventsSLIQuery, slo.TotalEventsSLIQuery = str("goodEventsSLIQuery"), str("totalEventsSLIQuery")
	if svc, ok := p["service"].(map[string]any); ok {
		n, _ := svc["name"].(string)
		h, _ := svc["hash"].(string)
		slo.Service = &client.SLOService{Name: n, Hash: h}
	}
	if l, ok := p["labels"].(map[string]any); ok {
		slo.Labels = l
	}
	if a, ok := p["annotations"].(map[string]any); ok {
		slo.Annotations = a
	}
	if cps, ok := p["contactPoints"].([]any); ok {
		for _, cp := range cps {
			slo.ContactPoints = append(slo.ContactPoints, fmt.Sprint(cp))
		}
	}
	return slo
}

// sloAlertFolderTitle is the title CreateSLOAlert gives an SLO's alert folder.
func sloAlertFolderTitle(slo *client.SLO) string {
	if slo.Service != nil {
		return slo.Service.Name + "-" + slo.Service.Hash
	}
	return "customSLO"
}

// sloAlertFolder is the alert folder Kloudfuse makes for an SLO inside parent
// (or at the root): one per service, reused.
func (f *fakeUMS) sloAlertFolder(slo *client.SLO, parent string) string {
	if f.sloState().folderMappingOff {
		parent = ""
	}
	title := sloAlertFolderTitle(slo)
	for uid, fl := range f.folders {
		if fl.Title == title && fl.ParentUID == parent {
			return uid
		}
	}
	f.grafanaIDs++
	uid := fmt.Sprintf("slo-folder-%d", f.grafanaIDs)
	f.folders[uid] = &client.Folder{UID: uid, ID: f.grafanaIDs, Title: title, ParentUID: parent, Version: 1}
	return uid
}

func (f *fakeUMS) serveSLOQuery(w http.ResponseWriter, r *http.Request, q string) {
	s := f.sloState()
	gqlErrType := func(msg, typ string) {
		writeJSON(w, http.StatusOK, map[string]any{"data": nil, "errors": []map[string]any{
			{"message": msg, "extensions": map[string]string{"errorType": typ}}}})
	}
	gqlErr := func(msg string) { gqlErrType(msg, "BAD_REQUEST") }
	id := ""
	if m := sloArgRE.FindStringSubmatch(q); m != nil {
		_ = json.Unmarshal([]byte(m[1]), &id)
	}
	notFound := func() { gqlErrType("SLO "+id+" not found", "NOT_FOUND") }
	terraform := r.Header.Get(client.HeaderManagedBy) == "terraform"
	locked := func() bool {
		if f.markers[client.ManagedTypeSLO+"/"+id] && !terraform {
			gqlErr("Managed by Terraform. Change it in Terraform, or ask an admin to detach it.")
			return true
		}
		return false
	}
	params := func() (map[string]any, bool) {
		p, err := gqlLiteralJSON(sloParamsLiteral(q))
		if err != nil {
			gqlErr("bad sloParams: " + err.Error())
			return nil, false
		}
		s.lastInput = p
		return p, true
	}
	reply := func(field string, slo *client.SLO) {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{field: slo}})
	}
	// A write answers the SLO as saved: alertFolder is the title, no folderUid.
	replyWrite := func(field string, slo *client.SLO) {
		out := *slo
		out.FolderUID = nil
		reply(field, &out)
	}
	switch {
	case strings.Contains(q, "listSLOs"):
		out := []*client.SLO{}
		for _, id := range sortedKeys(s.slos) {
			out = append(out, s.slos[id])
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"listSLOs": out}})
	case strings.Contains(q, "getSLO("):
		if s.disabled {
			reply("getSLO", &client.SLO{})
			return
		}
		if s.getErr != "" {
			gqlErrType(s.getErr, "INTERNAL")
			return
		}
		slo := s.slos[id]
		if slo == nil {
			notFound()
			return
		}
		reply("getSLO", slo)
	case strings.Contains(q, "createSLO("):
		p, ok := params()
		if !ok {
			return
		}
		s.nextID++
		s.writes++
		slo := sloFromParams(fmt.Sprintf("slo-%d", s.nextID), p)
		if slo.TimeWindow != 30 && (slo.TimeWindow != 1 || !s.shortWindows) {
			slo.TimeWindow = 7
		}
		parent, _ := p["folderUid"].(string)
		uid := f.sloAlertFolder(slo, parent)
		slo.FolderUID, slo.AlertFolder = &uid, sloAlertFolderTitle(slo)
		s.slos[slo.ID] = slo
		replyWrite("createSLO", slo)
	case strings.Contains(q, "editSLO("):
		if locked() {
			return
		}
		cur := s.slos[id]
		if cur == nil {
			notFound()
			return
		}
		p, ok := params()
		if !ok {
			return
		}
		next := sloFromParams(id, p)
		if next.Name != cur.Name || (next.TimeWindow != 0 && next.TimeWindow != cur.TimeWindow) || (next.Service == nil) != (cur.Service == nil) ||
			next.Service != nil && next.Service.Hash != cur.Service.Hash {
			gqlErr("Name, service and timeWindow cannot be changed for existing SLO " + id)
			return
		}
		next.Type, next.TimeWindow = cur.Type, cur.TimeWindow
		parent, _ := p["folderUid"].(string)
		uid := f.sloAlertFolder(next, parent)
		next.FolderUID, next.AlertFolder = &uid, sloAlertFolderTitle(next)
		s.writes++
		s.slos[id] = next
		replyWrite("editSLO", next)
	case strings.Contains(q, "deleteSLO("):
		if locked() {
			return
		}
		if s.slos[id] == nil {
			notFound()
			return
		}
		if s.deleteErr != "" {
			gqlErr(s.deleteErr)
			return
		}
		delete(s.slos, id)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"deleteSLO": true}})
	default:
		gqlErr("unexpected SLO query: " + q)
	}
}
