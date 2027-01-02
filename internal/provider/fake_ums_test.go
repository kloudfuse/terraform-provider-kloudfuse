package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// fakeUMS is an in-memory stand-in for the user-mgmt-service REST API under
// /rbac. It mirrors the real handlers' status codes and plain-text errors
// (pkg/handlers/policy_handler.go, group_handler.go) closely enough to test
// full resource lifecycles through the Terraform CLI.
//
// It also reproduces two UMS behaviours the provider works around: renaming
// a team leaves its policy mappings under the old name, and deleting a team
// leaves its mappings behind.
type fakeUMS struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	policies map[string]client.Policy
	teams    map[string]*fakeTeam
	users    map[string]string // lower(email) -> email as stored
	// userInfo holds name and role for users who have signed in.
	userInfo map[string]*client.User
	// serverAdmins are Grafana server admins: GET /users/{email} reports
	// them as Admin whatever their org role, as UMS GetUserRole does.
	serverAdmins map[string]bool
	// failUserGets makes the next n GET /users/{email} fail as UMS does when
	// Grafana is unreachable: 404 "User not found", with the user list
	// failing with 500 right after.
	failUserGets int
	failUserList int
	mappings     map[mappingKey]bool
	sas          []*fakeSA
	nextID       int64
	// qp holds per-entity query priority rows: entityType|name -> class -> stream.
	qp            map[string]client.QuerySlots
	classDefaults client.QuerySlots
	// failGetAfterPut makes the first query-priority or class-defaults GET
	// after a successful PUT return 500 (a failed read-back).
	failGetAfterPut bool
	armedGetFailure bool
	// losePutResponse makes the next query-priority or class-defaults PUT
	// take effect but answer 503 (a lost response).
	losePutResponse bool
	// dropWritePuts makes the next n query-priority PUTs that delete nothing
	// fail with 503 before taking effect (a transient error).
	dropWritePuts int

	// Capabilities and lock settings (see serveCapabilities).
	capsMissing      bool              // the capabilities query doesn't exist (422, like gqlgen)
	capsAPIVersion   int               // 0 = 1
	capsUnavailable  map[string]string // type -> reason
	capsOmit         map[string]bool   // types not listed at all
	capsSchema       map[string]int    // type -> schemaVersion (default: the provider's)
	lockMissing      bool              // no /rbac/managed-objects endpoint
	capsRequestCount int

	// Grafana (through the UMS proxy).
	folders                   map[string]*client.Folder
	folderKFObjects           map[string]bool // folder uid -> holds Kloudfuse objects (delete refused)
	folderPerms               map[string][]client.FolderPermissionItem
	dashboards                map[string]*fakeDashboard
	grafanaIDs                int64
	loseFolderCreateResponse  bool // create the folder, then answer 502
	failFolderCreate502       bool // answer 502 without creating
	loseDashboardSaveResponse bool // save the dashboard, then answer 502
	failDashboardGets         int  // the next n dashboard GETs answer 502
	// rewriteDashboardOnSave, if set, changes a dashboard model as it's
	// stored, like a server-side migration (e.g. of schemaVersion).
	rewriteDashboardOnSave func(model map[string]any)
	detached               []string // managed-objects detach calls, "type/name"

	// notifications: contact points, policy tree, rules, mute timings,
	// templates (fake_notifications_test.go).
	notifications *fakeNotifications
	// extraSearchHits are added to /api/search results, for objects that are
	// listed but can't be read.
	extraSearchHits []client.SearchHit

	// failMarkerGet makes GETs of this "type/name" marker answer 500.
	failMarkerGet string
	// failDetach: a marker DELETE of this "type/name" fails with 500.
	failDetach string
	// markAfterGets sets a "type/name" marker once it has been read that many
	// times (a lock appearing between two reads).
	markAfterGets map[string]int
	markerGets    map[string]int
	// lockOnHeaderlessPut: the first header-less PUT of this alert rule uid
	// locks the rule just before it is checked (a lock racing the write).
	lockOnHeaderlessPut string
	// conflictOnRulePut: PUTs of this alert rule uid answer a plain 409.
	conflictOnRulePut string

	// apmState is the APM side (fake_apm_test.go).
	apmState *fakeAPM
	// rumState is the RUM side (fake_rum_test.go).
	rumState *fakeRum
	// archiveState is archive-writer (fake_archives_test.go).
	archiveState *fakeArchives
	// priceState is agent-query-service's model prices (fake_llm_price_test.go).
	priceState *fakePrices
	// sloFake is trace-query-service's SLOs (fake_slo_test.go).
	sloFake *fakeSLO
	// configStates is config-mgmt-service's objects, one entry per
	// resource's fake (configState, fake_config_test.go); configWrites
	// counts its mutations.
	configStates map[string]any
	configWrites int
	// logsWrites counts logs-query-service mutations (fake_logs_test.go).
	logsWrites int
	// beffeState is beffe's saved queries (fake_beffe_test.go).
	beffeState *fakeBeffe
	// failConfigOps makes the next n calls of a config-mgmt-service root
	// field (pauseMetricShapingRule, ...) answer a GraphQL error, unapplied.
	failConfigOps map[string]int
	// passConfigOps lets the next n calls of a root field through before
	// failConfigOps applies to it (to fail its second call, say).
	passConfigOps map[string]int
	// lostConfigOps makes the next n calls of a root field do their work and
	// then answer with an error, as when a response is lost after a commit.
	lostConfigOps map[string]int

	// markers holds "Managed by Terraform" locks, keyed "type/name".
	markers map[string]bool
	// failMarks makes the next n lock PUTs return 500.
	failMarks int

	// writesWithoutHeader counts writes missing X-Kloudfuse-Managed-By.
	writesWithoutHeader int
	// failGets makes the next n policy GETs return 500 (not retried).
	failGets int
	// loseRenameResponses makes the next n team renames take effect but
	// answer 503, as if the response was lost (the client retries the PUT).
	loseRenameResponses int
	// failUnassigns makes the next n mapping DELETEs return 500.
	failUnassigns int
	// failRenames makes the next n team renames fail with 500, unapplied.
	failRenames int
	// failTeamGetsAfterRenameError arms that many 500s on GET /groups/{name}
	// when a rename fails or its response is lost, so confirming the outcome
	// fails too.
	failTeamGetsAfterRenameError int
	// failTeamGets makes the next n GET /groups/{name} fail as UMS does when
	// Grafana is unreachable: 404 "Group not found", with the team list
	// (GET /groups) failing with 500 right after.
	failTeamGets int
	failTeamList int
	// claimAfterFirstGet: the first GET for this team name answers 404 (and
	// the team list, which the client checks next, agrees) and then the team
	// is created, as if another apply claimed the name.
	claimAfterFirstGet string
	// loseSADeleteResponses makes the next n service-account deletes take
	// effect but answer 503 (a lost response the client could retry).
	loseSADeleteResponses int
	claimAfterList        string
	// afterTeamPut runs once (under the lock) after the next successful
	// PUT /groups/{name}, to change the server mid-apply as SSO sync or a UI
	// user could.
	afterTeamPut func(f *fakeUMS)
	// afterNext runs a hook once (under the lock) after the next request
	// matching "METHOD /escaped/path", to change the server between
	// Terraform's plan and apply.
	afterNext map[string]func(f *fakeUMS)
}

type fakeTeam struct {
	email   string
	members map[string]client.TeamMember // lower(email) -> member
	id      int64                        // Grafana team id
}

type mappingKey struct{ policy, entityType, entityName string }

type fakeSA struct {
	client.ServiceAccount
	tokens []*fakeToken
}

type fakeToken struct {
	client.ServiceAccountToken
	key string
}

func newFakeUMS(t *testing.T) *fakeUMS {
	t.Helper()
	f := &fakeUMS{
		t:               t,
		policies:        map[string]client.Policy{},
		teams:           map[string]*fakeTeam{},
		users:           map[string]string{},
		userInfo:        map[string]*client.User{},
		serverAdmins:    map[string]bool{},
		mappings:        map[mappingKey]bool{},
		qp:              map[string]client.QuerySlots{},
		folders:         map[string]*client.Folder{},
		folderKFObjects: map[string]bool{},
		folderPerms:     map[string][]client.FolderPermissionItem{},
		dashboards:      map[string]*fakeDashboard{},
		// The shipped defaults (UMS migration 000011), with no updated_by
		// since a migration, not an API caller, wrote them.
		classDefaults: client.QuerySlots{
			client.QueryClassInteractive: {"*": qslot("medium", 180000)},
			client.QueryClassMachine:     {"*": qslot("low", 90000)},
			client.QueryClassScheduled:   {"*": qslot("high", 50000)},
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUMS) URL() string { return f.srv.URL }

func (f *fakeUMS) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	defer func() {
		key := r.Method + " " + r.URL.EscapedPath()
		if fn := f.afterNext[key]; fn != nil {
			delete(f.afterNext, key)
			fn(f)
		}
	}()

	if r.Method != http.MethodGet && r.Header.Get(client.HeaderManagedBy) != "terraform" {
		f.writesWithoutHeader++
	}

	// Split the escaped path into decoded segments, as a router using
	// UseEncodedPath would. (Real UMS routes on the decoded path, which is
	// why the provider rejects "/" in names.)
	var seg []string
	for _, s := range strings.Split(strings.Trim(r.URL.EscapedPath(), "/"), "/") {
		d, err := url.PathUnescape(s)
		if err != nil {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		seg = append(seg, d)
	}
	if len(seg) == 3 && seg[0] == "config" && seg[1] == "graph" && seg[2] == "api" && r.Method == http.MethodPost {
		f.serveConfigGraph(w, r)
		return
	}
	if len(seg) == 1 && seg[0] == "query" && r.Method == http.MethodPost {
		f.serveLogsGraph(w, r)
		return
	}
	if len(seg) == 2 && seg[0] == "rbac" && seg[1] == "managed-objects" && r.Method == http.MethodGet {
		if f.lockMissing {
			http.Error(w, "404 page not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"managed_objects":[],"total":0}`))
		return
	}
	if len(seg) == 4 && seg[0] == "rbac" && seg[1] == "managed-objects" {
		f.serveMarker(w, r, seg[2], seg[3])
		return
	}
	if len(seg) == 3 && seg[0] == "v1" && seg[1] == "trace" && seg[2] == "query" && r.Method == http.MethodPost {
		f.serveTraceQuery(w, r)
		return
	}
	if len(seg) >= 2 && seg[0] == "archive-writer" && seg[1] == "archives" {
		f.serveArchives(w, r, seg[2:])
		return
	}
	if len(seg) == 3 && seg[0] == "v1" && seg[1] == "agent" && seg[2] == "query" && r.Method == http.MethodPost {
		f.serveAgentQuery(w, r)
		return
	}
	if len(seg) == 3 && seg[0] == "rum" && seg[1] == "graph" && seg[2] == "api" && r.Method == http.MethodPost {
		f.serveRumQuery(w, r)
		return
	}
	if len(seg) >= 2 && seg[0] == "beffe" && seg[1] == "workbooks" {
		f.serveWorkbooks(w, r, seg[2:])
		return
	}
	if len(seg) == 2 && seg[0] == "conf" && seg[1] == "config.json" && r.Method == http.MethodGet {
		f.servePlatformConfig(w)
		return
	}
	if len(seg) >= 4 && seg[0] == "grafana" && seg[1] == "api" && seg[2] == "v1" && seg[3] == "provisioning" && len(seg) >= 5 {
		f.serveProvisioning(w, r, seg[4:])
		return
	}
	if len(seg) >= 3 && seg[0] == "grafana" && seg[1] == "apis" && seg[2] == "notifications.alerting.grafana.app" {
		f.serveTemplateAPI(w, r, seg[2:])
		return
	}
	// Grafana's GET /api/serviceaccounts/{id}, through UMS's /grafana proxy:
	// the one place the login is returned for an exact account.
	if len(seg) == 4 && seg[0] == "grafana" && seg[1] == "api" && seg[2] == "serviceaccounts" && r.Method == http.MethodGet {
		f.serveGrafanaServiceAccount(w, seg[3])
		return
	}
	if len(seg) >= 3 && seg[0] == "grafana" && seg[1] == "api" {
		f.serveGrafana(w, r, seg[2:])
		return
	}
	if len(seg) < 2 || seg[0] != "rbac" {
		f.unexpected(w, r)
		return
	}

	switch seg[1] {
	case "policies":
		f.servePolicies(w, r, seg[2:])
	case "groups":
		if len(seg) == 4 && seg[3] == "query-priority" {
			f.serveQueryPriority(w, r, client.EntityTypeTeam, seg[2])
			return
		}
		f.serveTeams(w, r, seg[2:])
	case "service-accounts":
		if len(seg) == 4 && seg[3] == "query-priority" {
			f.serveQueryPriority(w, r, client.EntityTypeServiceAccount, seg[2])
			return
		}
		f.serveServiceAccounts(w, r, seg[2:])
	case "users":
		if len(seg) == 4 && seg[3] == "query-priority" {
			f.serveQueryPriority(w, r, client.EntityTypeUser, seg[2])
			return
		}
		f.serveUsers(w, r, seg[2:])
	case "admin":
		if len(seg) == 3 && seg[2] == "class-defaults" {
			f.serveClassDefaults(w, r)
			return
		}
		f.unexpected(w, r)
	default:
		f.unexpected(w, r)
	}
}

func (f *fakeUMS) unexpected(w http.ResponseWriter, r *http.Request) {
	f.t.Errorf("fakeUMS: unexpected request %s %s", r.Method, r.URL.String())
	http.Error(w, "not found", http.StatusNotFound)
}

func (f *fakeUMS) servePolicies(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 0 && r.Method == http.MethodGet:
		out := []client.Policy{}
		for _, name := range sortedKeys(f.policies) {
			out = append(out, f.policies[name])
		}
		writeJSON(w, http.StatusOK, map[string]any{"policies": out})
	case len(seg) == 0 && r.Method == http.MethodPost:
		var p client.Policy
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Name == "" {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}
		if msg := validateFakePolicy(p); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		if _, ok := f.policies[p.Name]; ok {
			http.Error(w, "policy already exists with the given name", http.StatusConflict)
			return
		}
		f.policies[p.Name] = p
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(p)

	case len(seg) == 1:
		name := seg[0]
		p, ok := f.policies[name]
		if !ok {
			http.Error(w, "RbacPolicy '"+name+"' not found", http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if f.failGets > 0 {
				f.failGets--
				http.Error(w, "Failed to get policy", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(p)
		case http.MethodPut:
			var in client.Policy
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, "Invalid request payload", http.StatusBadRequest)
				return
			}
			in.Name = name // the path wins: policies can't be renamed
			if msg := validateFakePolicy(in); msg != "" {
				http.Error(w, msg, http.StatusBadRequest)
				return
			}
			f.policies[name] = in
			_ = json.NewEncoder(w).Encode(in)
		case http.MethodDelete:
			delete(f.policies, name)
			for k := range f.mappings { // cascade, like the real FK
				if k.policy == name {
					delete(f.mappings, k)
				}
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case len(seg) == 2 && seg[1] == "mappings" && r.Method == http.MethodPost:
		var m struct {
			EntityType string `json:"entity_type"`
			EntityName string `json:"entity_name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}
		if _, ok := f.policies[seg[0]]; !ok {
			http.Error(w, "RbacPolicy '"+seg[0]+"' or entity does not exist", http.StatusNotFound)
			return
		}
		f.mappings[mappingKey{seg[0], m.EntityType, m.EntityName}] = true // duplicates succeed
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"message":"RbacPolicy mapping created successfully"}`))

	case len(seg) == 4 && seg[1] == "mappings" && r.Method == http.MethodDelete:
		if f.failUnassigns > 0 {
			f.failUnassigns--
			http.Error(w, "Failed to delete policy mapping", http.StatusInternalServerError)
			return
		}
		k := mappingKey{seg[0], seg[2], seg[3]}
		if !f.mappings[k] {
			http.Error(w, "mapping not found", http.StatusNotFound)
			return
		}
		delete(f.mappings, k)
		w.WriteHeader(http.StatusNoContent)

	default:
		f.unexpected(w, r)
	}
}

func (f *fakeUMS) serveTeams(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) == 0 && r.Method == http.MethodGet {
		if f.failTeamList > 0 {
			f.failTeamList--
			http.Error(w, "Failed to get groups", http.StatusInternalServerError)
			return
		}
		out := struct {
			Groups []client.Team `json:"groups"`
			Total  int           `json:"total"`
		}{Groups: []client.Team{}}
		for n, t := range f.teams {
			out.Groups = append(out.Groups, client.Team{Name: n, Email: t.email, MemberCount: len(t.members)})
		}
		sort.Slice(out.Groups, func(i, j int) bool { return out.Groups[i].Name < out.Groups[j].Name })
		out.Total = len(out.Groups)
		_ = json.NewEncoder(w).Encode(out)
		if n := f.claimAfterList; n != "" {
			f.claimAfterList = ""
			f.teams[n] = &fakeTeam{members: map[string]client.TeamMember{}}
		}
		return
	}
	if len(seg) == 0 {
		if r.Method != http.MethodPost {
			f.unexpected(w, r)
			return
		}
		var req client.TeamRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			http.Error(w, "Group name is required", http.StatusBadRequest)
			return
		}
		if _, ok := f.teams[req.Name]; ok {
			http.Error(w, "Group already exists", http.StatusConflict)
			return
		}
		f.grafanaIDs++
		f.teams[req.Name] = &fakeTeam{email: req.Email, members: map[string]client.TeamMember{}, id: f.grafanaIDs}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(client.Team{Name: req.Name, Email: req.Email})
		return
	}

	name := seg[0]
	// GET /groups/{name}/policies reads mappings and doesn't check the team.
	if len(seg) == 2 && seg[1] == "policies" && r.Method == http.MethodGet {
		var names []string
		for k := range f.mappings {
			if k.entityType == client.EntityTypeTeam && k.entityName == name {
				names = append(names, k.policy)
			}
		}
		sort.Strings(names)
		out := struct {
			Policies []client.Policy `json:"policies"`
		}{Policies: []client.Policy{}}
		for _, n := range names {
			out.Policies = append(out.Policies, f.policies[n])
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}

	if len(seg) == 1 && r.Method == http.MethodGet && name == f.claimAfterFirstGet {
		f.claimAfterFirstGet = ""
		f.claimAfterList = name
		http.Error(w, "Group not found", http.StatusNotFound)
		return
	}
	if len(seg) == 1 && r.Method == http.MethodGet && f.failTeamGets > 0 {
		f.failTeamGets--
		f.failTeamList++
		http.Error(w, "Group not found", http.StatusNotFound)
		return
	}

	team, ok := f.teams[name]
	if !ok {
		http.Error(w, "Group not found", http.StatusNotFound)
		return
	}

	switch {
	case len(seg) == 1 && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(client.Team{Name: name, Email: team.email, MemberCount: len(team.members), LocalGrafanaID: team.id})

	case len(seg) == 1 && r.Method == http.MethodPut:
		var req client.TeamRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			http.Error(w, "Group name is required in request body", http.StatusBadRequest)
			return
		}
		if req.Name != name && f.failRenames > 0 {
			f.failRenames--
			f.failTeamGets = f.failTeamGetsAfterRenameError
			http.Error(w, "Failed to update group", http.StatusInternalServerError)
			return
		}
		if req.Name != name {
			if _, taken := f.teams[req.Name]; taken {
				http.Error(w, "Failed to update group", http.StatusInternalServerError)
				return
			}
			delete(f.teams, name) // mappings stay under the old name (UMS behaviour)
			// UMS moves the lock with the name and drops any stale one on
			// the new name.
			oldKey, newKey := client.ManagedTypeGroup+"/"+name, client.ManagedTypeGroup+"/"+req.Name
			if f.markers[oldKey] {
				f.markers[newKey] = true
			} else {
				delete(f.markers, newKey)
			}
			delete(f.markers, oldKey)
		}
		team.email = req.Email
		f.teams[req.Name] = team
		if req.Name != name && f.loseRenameResponses > 0 {
			f.loseRenameResponses--
			f.failTeamGets = f.failTeamGetsAfterRenameError
			http.Error(w, "upstream timeout", http.StatusServiceUnavailable)
			return
		}
		if fn := f.afterTeamPut; fn != nil {
			f.afterTeamPut = nil
			fn(f)
		}
		_ = json.NewEncoder(w).Encode(client.Team{Name: req.Name, Email: team.email})

	case len(seg) == 1 && r.Method == http.MethodDelete:
		delete(f.teams, name) // mappings are left behind (UMS behaviour)
		w.WriteHeader(http.StatusNoContent)

	case len(seg) == 2 && seg[1] == "users" && r.Method == http.MethodGet:
		out := struct {
			Members []client.TeamMember `json:"members"`
		}{Members: []client.TeamMember{}}
		for _, m := range team.members {
			out.Members = append(out.Members, m)
		}
		sort.Slice(out.Members, func(i, j int) bool { return out.Members[i].Email < out.Members[j].Email })
		_ = json.NewEncoder(w).Encode(out)

	case len(seg) == 3 && seg[1] == "users" && r.Method == http.MethodPut:
		stored, ok := f.users[strings.ToLower(seg[2])]
		if !ok {
			http.Error(w, "User not found", http.StatusNotFound)
			return
		}
		var body struct {
			Role string `json:"role"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Role == "" {
			body.Role = client.TeamRoleMember
		}
		if body.Role != client.TeamRoleMember && body.Role != client.TeamRoleAdmin {
			http.Error(w, "Role must be either 'Member' or 'Admin'", http.StatusBadRequest)
			return
		}
		team.members[strings.ToLower(stored)] = client.TeamMember{Email: stored, Login: stored, Role: body.Role}
		_, _ = w.Write([]byte(`{"message":"ok"}`))

	case len(seg) == 3 && seg[1] == "users" && r.Method == http.MethodDelete:
		key := strings.ToLower(seg[2])
		if _, ok := team.members[key]; !ok {
			http.Error(w, "User not found", http.StatusNotFound)
			return
		}
		delete(team.members, key)
		_, _ = w.Write([]byte(`{"message":"ok"}`))

	default:
		f.unexpected(w, r)
	}
}

// validateFakePolicy mirrors PolicyScope.ValidateScope in user-mgmt-service.
func validateFakePolicy(p client.Policy) string {
	if p.Scope == nil {
		return ""
	}
	hasStream, data := false, 0
	for _, f := range p.Scope.Filters {
		if f.Key == client.PolicyStreamKey {
			hasStream = true
		} else {
			data++
		}
	}
	if !hasStream {
		return "policy scope is invalid"
	}
	if p.Scope.Type != client.PolicyTypeCustom && data > 0 {
		return "policy scope is invalid"
	}
	return ""
}

// --- helpers for tests (all take the lock) ---

func (f *fakeUMS) policy(name string) (client.Policy, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.policies[name]
	return p, ok
}

// setPolicy changes a policy behind Terraform's back (simulates a UI edit).
func (f *fakeUMS) setPolicy(p client.Policy) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies[p.Name] = p
}

// addUser makes a user exist, as if they signed in (role Viewer).
func (f *fakeUMS) addUser(email string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[strings.ToLower(email)] = email
	f.grafanaIDs++
	f.userInfo[strings.ToLower(email)] = &client.User{
		LocalGrafanaID: f.grafanaIDs,
		Email:          strings.ToLower(email), Name: email, Role: client.RoleViewer,
		Login: strings.Split(strings.ToLower(email), "@")[0], AuthType: "sso",
	}
}

// userState returns a signed-in user's record, or nil.
func (f *fakeUMS) userState(email string) *client.User {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.userInfo[strings.ToLower(email)]; ok {
		c := *u
		return &c
	}
	return nil
}

func (f *fakeUMS) setUserRole(email, role string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userInfo[strings.ToLower(email)].Role = role
}

// userMappings returns the policies mapped to a user email, sorted.
func (f *fakeUMS) userMappings(email string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.mappings {
		if k.entityType == client.EntityTypeUser && k.entityName == strings.ToLower(email) {
			out = append(out, k.policy)
		}
	}
	sort.Strings(out)
	return out
}

// serveUsers mimics /users/{email}: GET 404 until the user has signed in,
// PUT 500 for an unknown user (as UMS does), DELETE 403 for the built-in
// admin; /users/{email}/policies reads mappings by email.
func (f *fakeUMS) serveUsers(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) == 0 && r.Method == http.MethodGet {
		if f.failUserList > 0 {
			f.failUserList--
			http.Error(w, "Failed to get users", http.StatusInternalServerError)
			return
		}
		out := struct {
			Users []client.User `json:"users"`
			Total int           `json:"total"`
		}{Users: []client.User{}}
		for _, u := range f.userInfo {
			out.Users = append(out.Users, *u) // the org role, even for server admins
		}
		sort.Slice(out.Users, func(i, j int) bool { return out.Users[i].Email < out.Users[j].Email })
		out.Total = len(out.Users)
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	if len(seg) == 0 {
		f.unexpected(w, r)
		return
	}
	email := strings.ToLower(strings.TrimSpace(seg[0]))
	if len(seg) == 2 && seg[1] == "policies" && r.Method == http.MethodGet {
		var names []string
		for k := range f.mappings {
			if k.entityType == client.EntityTypeUser && k.entityName == email {
				names = append(names, k.policy)
			}
		}
		sort.Strings(names)
		out := struct {
			Policies []client.Policy `json:"policies"`
		}{Policies: []client.Policy{}}
		for _, n := range names {
			out.Policies = append(out.Policies, f.policies[n])
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	if len(seg) != 1 {
		f.unexpected(w, r)
		return
	}
	u, ok := f.userInfo[email]
	if !ok && r.Method == http.MethodGet {
		// UMS looks users up with Grafana's /api/users/lookup?loginOrEmail=,
		// so a login finds the user too.
		for _, cand := range f.userInfo {
			if cand.Login == email {
				u, ok = cand, true
			}
		}
	}
	switch r.Method {
	case http.MethodGet:
		if f.failUserGets > 0 {
			f.failUserGets--
			f.failUserList++
			http.Error(w, "User not found", http.StatusNotFound)
			return
		}
		if !ok {
			http.Error(w, "User not found", http.StatusNotFound)
			return
		}
		out := *u
		if f.serverAdmins[email] {
			out.Role = client.RoleAdmin
		}
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPut:
		if !ok {
			http.Error(w, "Failed to update user", http.StatusInternalServerError)
			return
		}
		var req client.UserUpdate
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}
		if req.Name != "" {
			u.Name = req.Name
		}
		if req.Role != "" {
			u.Role = req.Role
		}
		_ = json.NewEncoder(w).Encode(u)
	case http.MethodDelete:
		if email == "admin@localhost" {
			http.Error(w, "Cannot delete admin user", http.StatusForbidden)
			return
		}
		if !ok {
			http.Error(w, "Failed to delete user", http.StatusInternalServerError)
			return
		}
		delete(f.userInfo, email) // policy mappings stay (UMS behaviour)
		delete(f.users, email)
		w.WriteHeader(http.StatusNoContent)
	default:
		f.unexpected(w, r)
	}
}

func (f *fakeUMS) hasTeam(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.teams[name]
	return ok
}

// teamMembers returns the team's member emails, sorted.
func (f *fakeUMS) teamMembers(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	if t, ok := f.teams[name]; ok {
		for _, m := range t.members {
			out = append(out, m.Email)
		}
	}
	sort.Strings(out)
	return out
}

// addTeamMember changes membership behind Terraform's back.
func (f *fakeUMS) addTeamMember(team, email, role string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teams[team].members[strings.ToLower(email)] = client.TeamMember{Email: email, Login: email, Role: role}
}

// mappingsFor returns the policies mapped to a team name, sorted.
func (f *fakeUMS) mappingsFor(team string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.mappings {
		if k.entityType == client.EntityTypeTeam && k.entityName == team {
			out = append(out, k.policy)
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeUMS) addMapping(policy, team string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mappings[mappingKey{policy, client.EntityTypeTeam, team}] = true
}

func (f *fakeUMS) createTeam(name, email string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teams[name] = &fakeTeam{email: email, members: map[string]client.TeamMember{}}
}

func (f *fakeUMS) set(fn func(f *fakeUMS)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// resolveSA mimics UMS's GetServiceAccountByName: Grafana's substring search
// (case-insensitive) sorted by name, first hit wins (bugzilla#1831).
func (f *fakeUMS) resolveSA(name string) *fakeSA {
	var hits []*fakeSA
	for _, sa := range f.sas {
		if strings.Contains(strings.ToLower(sa.Name), strings.ToLower(name)) {
			hits = append(hits, sa)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Name < hits[j].Name })
	return hits[0]
}

func (f *fakeUMS) serveServiceAccounts(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) == 0 {
		switch r.Method {
		case http.MethodGet:
			out := struct {
				SAs []client.ServiceAccount `json:"service-accounts"`
			}{SAs: []client.ServiceAccount{}}
			for _, sa := range f.sas {
				listed := sa.ServiceAccount
				listed.Login = "" // UMS GetServiceAccounts leaves the login out
				out.SAs = append(out.SAs, listed)
			}
			_ = json.NewEncoder(w).Encode(out)
		case http.MethodPost:
			var req client.ServiceAccountRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
				http.Error(w, "Name is required", http.StatusBadRequest)
				return
			}
			for _, sa := range f.sas {
				if strings.EqualFold(sa.Name, req.Name) {
					http.Error(w, "failed to create service account: serviceaccounts.ErrAlreadyExists", http.StatusBadRequest)
					return
				}
			}
			if req.Role == "" {
				req.Role = client.RoleViewer
			}
			f.nextID++
			sa := &fakeSA{ServiceAccount: client.ServiceAccount{
				Name: req.Name, Login: "sa-1-" + strings.ToLower(strings.ReplaceAll(req.Name, " ", "-")),
				Role: req.Role, IsDisabled: req.IsDisabled, LocalGrafanaID: 100 + f.nextID,
			}}
			f.sas = append(f.sas, sa)
			w.WriteHeader(http.StatusCreated)
			created := sa.ServiceAccount
			created.Login = "" // UMS CreateServiceAccount leaves it out too
			_ = json.NewEncoder(w).Encode(created)
		default:
			f.unexpected(w, r)
		}
		return
	}

	// Policies are read from the mappings table by exact name, no lookup.
	if len(seg) == 2 && seg[1] == "policies" && r.Method == http.MethodGet {
		var names []string
		for k := range f.mappings {
			if k.entityType == client.EntityTypeServiceAccount && k.entityName == seg[0] {
				names = append(names, k.policy)
			}
		}
		sort.Strings(names)
		out := struct {
			Policies []client.Policy `json:"policies"`
		}{Policies: []client.Policy{}}
		for _, n := range names {
			out.Policies = append(out.Policies, f.policies[n])
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}

	sa := f.resolveSA(seg[0])
	if sa == nil {
		http.Error(w, "Service account not found", http.StatusNotFound)
		return
	}
	switch {
	case len(seg) == 1 && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(sa.ServiceAccount)
	case len(seg) == 1 && r.Method == http.MethodPut:
		var req client.ServiceAccountRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if req.Name != "" {
			sa.Name = req.Name
		}
		if req.Role != "" {
			sa.Role = req.Role
		}
		sa.IsDisabled = req.IsDisabled
		_ = json.NewEncoder(w).Encode(sa.ServiceAccount)
	case len(seg) == 1 && r.Method == http.MethodDelete:
		for i, x := range f.sas {
			if x == sa {
				f.sas = append(f.sas[:i], f.sas[i+1:]...) // mappings left behind (UMS behaviour)
				break
			}
		}
		if f.loseSADeleteResponses > 0 {
			f.loseSADeleteResponses--
			http.Error(w, "upstream timeout", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"message":"Service account deleted"}`))
	case len(seg) == 2 && seg[1] == "tokens" && r.Method == http.MethodGet:
		out := struct {
			Tokens []client.ServiceAccountToken `json:"tokens"`
		}{Tokens: []client.ServiceAccountToken{}}
		for _, t := range sa.tokens {
			out.Tokens = append(out.Tokens, t.ServiceAccountToken)
		}
		_ = json.NewEncoder(w).Encode(out)
	case len(seg) == 2 && seg[1] == "tokens" && r.Method == http.MethodPost:
		var req struct {
			Name          string `json:"name"`
			SecondsToLive int64  `json:"secondsToLive"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
			http.Error(w, "Token name is required", http.StatusBadRequest)
			return
		}
		for _, t := range sa.tokens {
			if t.Name == req.Name {
				http.Error(w, "service account token with given name already exists", http.StatusInternalServerError)
				return
			}
		}
		f.nextID++
		tok := &fakeToken{key: fmt.Sprintf("glsa_fake%d_%s", f.nextID, req.Name)}
		tok.ID, tok.Name, tok.Created = f.nextID, req.Name, time.Now().UTC()
		if req.SecondsToLive > 0 {
			exp := tok.Created.Add(time.Duration(req.SecondsToLive) * time.Second).Truncate(time.Second)
			tok.Expiration = &exp
		}
		sa.tokens = append(sa.tokens, tok)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(client.CreatedServiceAccountToken{ID: tok.ID, Name: tok.Name, Key: tok.key})
	case len(seg) == 3 && seg[1] == "tokens" && r.Method == http.MethodDelete:
		for i, t := range sa.tokens {
			if t.Name == seg[2] {
				sa.tokens = append(sa.tokens[:i], sa.tokens[i+1:]...)
				_, _ = w.Write([]byte(`{"message":"Token deleted"}`))
				return
			}
		}
		http.Error(w, "Token not found", http.StatusNotFound)
	default:
		f.unexpected(w, r)
	}
}

func (f *fakeUMS) serveGrafanaServiceAccount(w http.ResponseWriter, id string) {
	for _, sa := range f.sas {
		if fmt.Sprint(sa.LocalGrafanaID) == id {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": sa.LocalGrafanaID, "name": sa.Name, "login": sa.Login, "orgId": 1,
				"isDisabled": sa.IsDisabled, "role": sa.Role,
			})
			return
		}
	}
	http.Error(w, `{"message":"service account not found"}`, http.StatusNotFound)
}

// --- service account helpers for tests ---

func (f *fakeUMS) addSA(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.sas = append(f.sas, &fakeSA{ServiceAccount: client.ServiceAccount{
		Name: name, Login: "sa-1-" + name, Role: client.RoleViewer, LocalGrafanaID: 100 + f.nextID,
	}})
}

func (f *fakeUMS) sa(name string) (client.ServiceAccount, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sa := range f.sas {
		if sa.Name == name {
			return sa.ServiceAccount, true
		}
	}
	return client.ServiceAccount{}, false
}

func (f *fakeUMS) removeSA(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, sa := range f.sas {
		if sa.Name == name {
			f.sas = append(f.sas[:i], f.sas[i+1:]...)
			return
		}
	}
}

// tokenNames lists an account's token names (exact account name).
func (f *fakeUMS) tokenNames(saName string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, sa := range f.sas {
		if sa.Name == saName {
			for _, t := range sa.tokens {
				out = append(out, t.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeUMS) deleteToken(saName, tokenName string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sa := range f.sas {
		if sa.Name != saName {
			continue
		}
		for i, t := range sa.tokens {
			if t.Name == tokenName {
				sa.tokens = append(sa.tokens[:i], sa.tokens[i+1:]...)
				return
			}
		}
	}
}

func (f *fakeUMS) saMappings(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.mappings {
		if k.entityType == client.EntityTypeServiceAccount && k.entityName == name {
			out = append(out, k.policy)
		}
	}
	sort.Strings(out)
	return out
}

// recreateToken deletes and recreates a token under the same name (new id
// and key), as if someone did it in the UI.
func (f *fakeUMS) recreateToken(saName, tokenName string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sa := range f.sas {
		if sa.Name != saName {
			continue
		}
		for _, t := range sa.tokens {
			if t.Name == tokenName {
				f.nextID++
				t.ID, t.key = f.nextID, fmt.Sprintf("glsa_recreated%d", f.nextID)
				return
			}
		}
	}
}

// addToken creates a token directly (as if made in the UI) and returns its id.
func (f *fakeUMS) addToken(saName, tokenName string, secondsToLive int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sa := range f.sas {
		if sa.Name != saName {
			continue
		}
		f.nextID++
		tok := &fakeToken{key: fmt.Sprintf("glsa_ui%d", f.nextID)}
		tok.ID, tok.Name, tok.Created = f.nextID, tokenName, time.Now().UTC()
		if secondsToLive > 0 {
			exp := tok.Created.Add(time.Duration(secondsToLive) * time.Second).Truncate(time.Second)
			tok.Expiration = &exp
		}
		sa.tokens = append(sa.tokens, tok)
		return tok.ID
	}
	panic("no such service account: " + saName)
}

// tokenID returns a token's id, or 0.
func (f *fakeUMS) tokenID(saName, tokenName string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sa := range f.sas {
		if sa.Name == saName {
			for _, t := range sa.tokens {
				if t.Name == tokenName {
					return t.ID
				}
			}
		}
	}
	return 0
}

func hasDelete(u client.QuerySlotsUpdate) bool {
	for _, streams := range u {
		for _, slot := range streams {
			if slot == nil {
				return true
			}
		}
	}
	return false
}

func qslot(priority string, timeout int64) client.QuerySlot {
	return client.QuerySlot{Priority: &priority, TimeoutMs: &timeout}
}

var fakeStreams = map[string]bool{"agent": true, "apm": true, "events": true, "logs": true, "metrics": true, "rum": true, "*": true}

// serveQueryPriority mimics the per-entity endpoints: GET returns the rows,
// PUT merges (object = upsert present fields, null = delete row), slot by
// slot without a transaction, rejecting interactive for service accounts.
func (f *fakeUMS) serveQueryPriority(w http.ResponseWriter, r *http.Request, entityType, name string) {
	key := entityType + "|" + name
	switch r.Method {
	case http.MethodGet:
		if f.armedGetFailure {
			f.armedGetFailure, f.failGetAfterPut = false, false
			http.Error(w, "Failed to read query priority", http.StatusInternalServerError)
			return
		}
		// UMS looks users up by email for a GET (404 if unknown); teams and
		// service accounts are read by name without a lookup.
		if _, ok := f.users[strings.ToLower(name)]; entityType == client.EntityTypeUser && !ok {
			http.Error(w, fmt.Sprintf("User '%s' not found", name), http.StatusNotFound)
			return
		}
		out := struct {
			EntityType string            `json:"entity_type"`
			EntityName string            `json:"entity_name"`
			Slots      client.QuerySlots `json:"slots"`
		}{entityType, name, client.QuerySlots{}}
		// Like user-mgmt-service's GetEntitySlots: every class, an empty map
		// for a class without rows.
		for _, class := range []string{client.QueryClassInteractive, client.QueryClassMachine, client.QueryClassScheduled} {
			out.Slots[class] = map[string]client.QuerySlot{}
			for stream, slot := range f.qp[key][class] {
				out.Slots[class][stream] = slot
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPut:
		exists := false
		switch entityType {
		case client.EntityTypeTeam:
			_, exists = f.teams[name]
		case client.EntityTypeServiceAccount:
			exists = f.resolveSA(name) != nil // substring check, like UMS
		case client.EntityTypeUser:
			_, exists = f.users[strings.ToLower(name)]
		}
		if !exists {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var req client.QuerySlotsUpdate
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}
		if f.dropWritePuts > 0 && !hasDelete(req) {
			f.dropWritePuts--
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		if f.qp[key] == nil {
			f.qp[key] = client.QuerySlots{}
		}
		rows := f.qp[key]
		for class, streams := range req {
			if class != client.QueryClassInteractive && class != client.QueryClassMachine {
				http.Error(w, "invalid query class", http.StatusBadRequest)
				return
			}
			if entityType == client.EntityTypeServiceAccount && class == client.QueryClassInteractive {
				http.Error(w, "service accounts cannot have interactive rows", http.StatusBadRequest)
				return
			}
			for stream, slot := range streams {
				if !fakeStreams[stream] {
					http.Error(w, "invalid query stream", http.StatusBadRequest)
					return
				}
				if slot == nil {
					delete(rows[class], stream)
					continue
				}
				if rows[class] == nil {
					rows[class] = map[string]client.QuerySlot{}
				}
				cur := rows[class][stream]
				if slot.Priority != nil {
					cur.Priority = slot.Priority
				}
				if slot.TimeoutMs != nil {
					cur.TimeoutMs = slot.TimeoutMs
				}
				rows[class][stream] = cur
			}
		}
		for class, streams := range rows {
			if len(streams) == 0 {
				delete(rows, class)
			}
		}
		f.armedGetFailure = f.failGetAfterPut
		if f.losePutResponse {
			f.losePutResponse = false
			http.Error(w, "upstream timeout", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"message":"ok"}`))
	default:
		f.unexpected(w, r)
	}
}

// serveClassDefaults mimics /admin/class-defaults: both fields required,
// "*" rows can't be deleted.
func (f *fakeUMS) serveClassDefaults(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if f.armedGetFailure {
			f.armedGetFailure, f.failGetAfterPut = false, false
			http.Error(w, "Failed to read class defaults", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(f.classDefaults)
	case http.MethodPut:
		var req client.QuerySlotsUpdate
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}
		for class, streams := range req {
			for stream, slot := range streams {
				if slot == nil {
					if stream == "*" {
						http.Error(w, "the wildcard row cannot be deleted", http.StatusBadRequest)
						return
					}
					delete(f.classDefaults[class], stream)
					continue
				}
				if slot.Priority == nil || slot.TimeoutMs == nil {
					http.Error(w, "priority and timeout_ms are required", http.StatusBadRequest)
					return
				}
				if f.classDefaults[class] == nil {
					f.classDefaults[class] = map[string]client.QuerySlot{}
				}
				written := *slot
				written.UpdatedBy = "sa-1-terraform" // UMS records the caller of every API write
				f.classDefaults[class][stream] = written
			}
		}
		f.armedGetFailure = f.failGetAfterPut
		if f.losePutResponse {
			f.losePutResponse = false
			http.Error(w, "upstream timeout", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"message":"ok"}`))
	default:
		f.unexpected(w, r)
	}
}

// qpRows returns an entity's rows as "class/stream=priority,timeout" strings.
func (f *fakeUMS) qpRows(entityType, name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return describeSlots(f.qp[entityType+"|"+name])
}

func (f *fakeUMS) defaultRows() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return describeSlots(f.classDefaults)
}

func describeSlots(s client.QuerySlots) []string {
	var out []string
	for class, streams := range s {
		for stream, slot := range streams {
			p, t := "-", "-"
			if slot.Priority != nil {
				p = *slot.Priority
			}
			if slot.TimeoutMs != nil {
				t = fmt.Sprint(*slot.TimeoutMs)
			}
			out = append(out, fmt.Sprintf("%s/%s=%s,%s", class, stream, p, t))
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeUMS) setQPRow(entityType, name, class, stream string, slot client.QuerySlot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := entityType + "|" + name
	if f.qp[key] == nil {
		f.qp[key] = client.QuerySlots{}
	}
	if f.qp[key][class] == nil {
		f.qp[key][class] = map[string]client.QuerySlot{}
	}
	f.qp[key][class][stream] = slot
}

// addUserMapping assigns a policy to a user email behind Terraform's back.
func (f *fakeUMS) addUserMapping(policy, email string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mappings[mappingKey{policy, client.EntityTypeUser, strings.ToLower(email)}] = true
}

// allResourceTypes is what a current install reports.
var allResourceTypes = []struct{ typ, kind string }{
	{"kloudfuse_folder", "data_source"},
	{"kloudfuse_policy", "resource"},
	{"kloudfuse_team", "resource"},
	{"kloudfuse_service_account", "resource"},
	{"kloudfuse_service_account_token", "resource"},
	{"kloudfuse_query_priority", "resource"},
	{"kloudfuse_query_class_defaults", "resource"},
	{"kloudfuse_user", "resource"},
	{"kloudfuse_folder", "resource"},
	{"kloudfuse_folder_permission", "resource"},
	{"kloudfuse_dashboard", "resource"},
	{"kloudfuse_contact_point", "resource"},
	{"kloudfuse_contact_point", "data_source"},
	{"kloudfuse_mute_timing", "resource"},
	{"kloudfuse_message_template", "resource"},
	{"kloudfuse_alert", "resource"},
	{"kloudfuse_apm_service", "data_source"},
	{"kloudfuse_rum_application", "data_source"},
	{"kloudfuse_slo", "resource"},
	{"kloudfuse_derived_metric", "resource"},
	{"kloudfuse_metric_shaping_rule", "resource"},
	{"kloudfuse_rate_control_policy", "resource"},
	{"kloudfuse_remap_config", "resource"},
	{"kloudfuse_ingest_key", "resource"},
	{"kloudfuse_log_pipelines", "resource"}, {"kloudfuse_log_parser_settings", "resource"},
	{"kloudfuse_scheduled_search", "resource"}, {"kloudfuse_scheduled_view", "resource"},
	{"kloudfuse_favorite_facet", "resource"},
	{"kloudfuse_lookup_table", "resource"},
	{"kloudfuse_rum_application", "resource"},
	{"kloudfuse_rum_custom_facet", "resource"},
	{"kloudfuse_archives", "resource"},
	{"kloudfuse_llm_model_price", "resource"},
	{"kloudfuse_saved_query", "resource"},
	{"kloudfuse_tiered_storage_policy", "resource"},
	{"kloudfuse_tiered_storage_cache", "resource"},
	{"kloudfuse_retention_policy", "resource"},
}

// capabilitiesJSON builds a capabilities response.
func capabilitiesJSON(apiVersion int, unavailable map[string]string, omit map[string]bool, versions ...map[string]int) []byte {
	if apiVersion == 0 {
		apiVersion = 1
	}
	var res []map[string]any
	for _, t := range allResourceTypes {
		if omit[t.typ] {
			continue
		}
		version := schemaVersion(t.typ, t.kind)
		for _, m := range versions {
			if v, ok := m[t.typ]; ok {
				version = v
			}
		}
		e := map[string]any{"type": t.typ, "kind": t.kind, "schemaVersion": version, "available": true, "reason": nil}
		if reason, ok := unavailable[t.typ]; ok {
			e["available"], e["reason"] = false, reason
		}
		res = append(res, e)
	}
	out, _ := json.Marshal(map[string]any{"data": map[string]any{"capabilities": map[string]any{
		"kfuseVersion": "4.4.0", "apiVersion": apiVersion, "features": []string{}, "resources": res,
	}}})
	return out
}

// serveCapabilities answers the capabilities GraphQL query.
func (f *fakeUMS) serveCapabilities(w http.ResponseWriter) {
	f.capsRequestCount++
	if f.capsMissing {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"errors":[{"message":"Cannot query field \"capabilities\" on type \"Query\".","extensions":{"code":"GRAPHQL_VALIDATION_FAILED"}}],"data":null}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(capabilitiesJSON(f.capsAPIVersion, f.capsUnavailable, f.capsOmit, f.capsSchema))
}

type fakeDashboard struct {
	model     map[string]any
	folderUID string
	version   int64
}

// serveGrafana mimics the Grafana folder, dashboard and permission APIs as
// reached through UMS, including the folder proxy's duplicate-title and
// Kloudfuse-objects rules.
func (f *fakeUMS) serveGrafana(w http.ResponseWriter, r *http.Request, seg []string) {
	switch seg[0] {
	case "folders":
		f.serveFolders(w, r, seg[1:])
	case "dashboards":
		f.serveDashboards(w, r, seg[1:])
	case "ruler":
		f.serveRuler(w, r, seg)
	case "datasources":
		f.serveDatasourceByName(w, r, seg)
	case "search":
		f.serveSearch(w, r)
	default:
		f.unexpected(w, r)
	}
}

// serveSearch mimics Grafana's GET /api/search for type=dash-folder and
// type=dash-db, with limit and page, sorted by title as Grafana sorts.
func (f *fakeUMS) serveSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.unexpected(w, r)
		return
	}
	q := r.URL.Query()
	var hits []client.SearchHit
	switch q.Get("type") {
	case "dash-folder":
		for uid, fl := range f.folders {
			hits = append(hits, client.SearchHit{ID: fl.ID, UID: uid, Title: fl.Title, Type: "dash-folder", FolderUID: fl.ParentUID})
		}
	case "dash-db":
		for uid, d := range f.dashboards {
			title, _ := d.model["title"].(string)
			hits = append(hits, client.SearchHit{UID: uid, Title: title, Type: "dash-db", FolderUID: d.folderUID})
		}
	default:
		f.unexpected(w, r)
		return
	}
	for _, h := range f.extraSearchHits {
		if h.Type == q.Get("type") {
			hits = append(hits, h)
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Title != hits[j].Title {
			return hits[i].Title < hits[j].Title
		}
		return hits[i].UID < hits[j].UID
	})
	limit, page := 1000, 1
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if v, err := strconv.Atoi(q.Get("page")); err == nil && v > 0 {
		page = v
	}
	start := min((page-1)*limit, len(hits))
	end := min(start+limit, len(hits))
	writeJSON(w, http.StatusOK, append([]client.SearchHit{}, hits[start:end]...))
}

func (f *fakeUMS) titleTaken(title, parent, except string) bool {
	for uid, fl := range f.folders {
		if uid != except && fl.Title == title && fl.ParentUID == parent {
			return true
		}
	}
	return false
}

func (f *fakeUMS) serveFolders(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) == 0 && r.Method == http.MethodPost {
		var req struct{ UID, Title, ParentUID string }
		var raw map[string]string
		_ = json.NewDecoder(r.Body).Decode(&raw)
		req.UID, req.Title, req.ParentUID = raw["uid"], raw["title"], raw["parentUid"]
		if f.failFolderCreate502 {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		if f.titleTaken(req.Title, req.ParentUID, "") {
			http.Error(w, "Folder with this title already exists", http.StatusConflict)
			return
		}
		if req.UID == "" {
			f.grafanaIDs++
			req.UID = fmt.Sprintf("gen%d", f.grafanaIDs)
		}
		if _, exists := f.folders[req.UID]; exists {
			http.Error(w, "a folder with the same uid already exists", http.StatusPreconditionFailed)
			return
		}
		f.grafanaIDs++
		fl := &client.Folder{UID: req.UID, ID: f.grafanaIDs, Title: req.Title, ParentUID: req.ParentUID,
			URL: fakeFolderURL(req.UID, req.Title), Version: 1}
		f.folders[req.UID] = fl
		// Grafana grants Editor/Viewer on a new top-level folder; a nested
		// folder gets no role grants and inherits its parent's.
		f.folderPerms[req.UID] = []client.FolderPermissionItem{}
		if req.ParentUID == "" {
			f.folderPerms[req.UID] = append(f.folderPerms[req.UID], topLevelFolderPermissions...)
		}
		if f.loseFolderCreateResponse {
			f.loseFolderCreateResponse = false
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(fl)
		return
	}
	if len(seg) == 0 {
		f.unexpected(w, r)
		return
	}
	uid := seg[0]
	fl, ok := f.folders[uid]
	if !ok {
		http.Error(w, "folder not found", http.StatusNotFound)
		return
	}
	switch {
	case len(seg) == 1 && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(fl)
	case len(seg) == 1 && r.Method == http.MethodPut:
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		title, _ := raw["title"].(string)
		if f.titleTaken(title, fl.ParentUID, uid) {
			http.Error(w, "Folder with this title already exists", http.StatusConflict)
			return
		}
		fl.Title = title
		fl.URL = fakeFolderURL(uid, title)
		fl.Version++
		_ = json.NewEncoder(w).Encode(fl)
	case len(seg) == 1 && r.Method == http.MethodDelete:
		if f.folderKFObjects[uid] {
			http.Error(w, "Folder contains KF objects and cannot be deleted", http.StatusConflict)
			return
		}
		delete(f.folders, uid)
		delete(f.folderPerms, uid)
		for duid, d := range f.dashboards { // Grafana deletes a folder's dashboards
			if d.folderUID == uid {
				delete(f.dashboards, duid)
			}
		}
		_, _ = w.Write([]byte(`{"message":"Folder deleted"}`))
	case len(seg) == 2 && seg[1] == "move" && r.Method == http.MethodPost:
		var raw map[string]string
		_ = json.NewDecoder(r.Body).Decode(&raw)
		if f.titleTaken(fl.Title, raw["parentUid"], uid) {
			http.Error(w, "Folder with this title already exists", http.StatusConflict)
			return
		}
		fl.ParentUID = raw["parentUid"]
		_ = json.NewEncoder(w).Encode(fl)
	case len(seg) == 2 && seg[1] == "permissions" && r.Method == http.MethodGet:
		// The folder's own grants, then those inherited from its ancestors.
		out := []client.FolderPermission{}
		for cur, inherited := uid, false; cur != ""; cur, inherited = f.folders[cur].ParentUID, true {
			for _, it := range f.folderPerms[cur] {
				p := client.FolderPermission{Role: it.Role, TeamID: it.TeamID, UserID: it.UserID, Permission: it.Permission, Inherited: inherited}
				for name, t := range f.teams {
					if it.TeamID != 0 && t.id == it.TeamID {
						p.Team = name
					}
				}
				for _, u := range f.userInfo {
					if it.UserID != 0 && u.LocalGrafanaID == it.UserID {
						p.UserEmail, p.UserLogin = u.Email, u.Login
					}
				}
				out = append(out, p)
			}
			if f.folders[cur] == nil {
				break
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case len(seg) == 2 && seg[1] == "permissions" && r.Method == http.MethodPost:
		var body struct {
			Items []client.FolderPermissionItem `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		f.folderPerms[uid] = body.Items
		_, _ = w.Write([]byte(`{"message":"Folder permissions updated"}`))
	default:
		f.unexpected(w, r)
	}
}

func (f *fakeUMS) serveDashboards(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 1 && seg[0] == "db" && r.Method == http.MethodPost:
		var body struct {
			Dashboard map[string]any `json:"dashboard"`
			FolderUID string         `json:"folderUid"`
			Overwrite bool           `json:"overwrite"`
		}
		// Grafana keeps numbers as written (simplejson decodes with
		// UseNumber): 10.0 comes back as 10.0, large integers exactly.
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		if err := dec.Decode(&body); err != nil || body.Dashboard == nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if body.FolderUID != "" {
			if _, ok := f.folders[body.FolderUID]; !ok {
				http.Error(w, "folder not found", http.StatusBadRequest)
				return
			}
		}
		uid, _ := body.Dashboard["uid"].(string)
		existing, exists := f.dashboards[uid]
		if !exists { // Grafana also matches by title within the folder
			title, _ := body.Dashboard["title"].(string)
			for duid, d := range f.dashboards {
				if d.model["title"] == title && d.folderUID == body.FolderUID {
					existing, exists = d, true
					if uid == "" || body.Overwrite {
						if body.Overwrite {
							delete(f.dashboards, duid)
							exists = false
							if uid == "" {
								uid = duid
							}
						}
					}
					break
				}
			}
		}
		if exists && !body.Overwrite {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`{"message":"A dashboard with the same uid already exists","status":"name-exists"}`))
			return
		}
		if uid == "" {
			f.grafanaIDs++
			uid = fmt.Sprintf("dash%d", f.grafanaIDs)
		}
		version := int64(1)
		if exists {
			version = existing.version + 1
		}
		model := map[string]any{}
		for k, v := range body.Dashboard {
			model[k] = v
		}
		f.grafanaIDs++
		model["uid"], model["id"], model["version"] = uid, f.grafanaIDs, version
		if f.rewriteDashboardOnSave != nil {
			f.rewriteDashboardOnSave(model)
		}
		f.dashboards[uid] = &fakeDashboard{model: model, folderUID: body.FolderUID, version: version}
		if f.loseDashboardSaveResponse {
			f.loseDashboardSaveResponse = false
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(client.DashboardSaveResult{UID: uid, ID: f.grafanaIDs, URL: "/grafana/d/" + uid, Version: version})
	case len(seg) == 2 && seg[0] == "uid":
		if r.Method == http.MethodGet && f.failDashboardGets > 0 {
			f.failDashboardGets--
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		d, ok := f.dashboards[seg[1]]
		if !ok {
			http.Error(w, "Dashboard not found", http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			out := map[string]any{"dashboard": d.model, "meta": map[string]any{"folderUid": d.folderUID, "url": "/grafana/d/" + seg[1]}}
			_ = json.NewEncoder(w).Encode(out)
		case http.MethodDelete:
			delete(f.dashboards, seg[1])
			_, _ = w.Write([]byte(`{"title":"deleted"}`))
		default:
			f.unexpected(w, r)
		}
	default:
		f.unexpected(w, r)
	}
}

// --- Grafana helpers for tests ---

func (f *fakeUMS) folder(uid string) *client.Folder {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fl, ok := f.folders[uid]; ok {
		c := *fl
		return &c
	}
	return nil
}

func (f *fakeUMS) dashboard(uid string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.dashboards[uid]; ok {
		return d.model
	}
	return nil
}

func (f *fakeUMS) dashboardCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dashboards)
}

func (f *fakeUMS) dashboardFolder(uid string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dashboards[uid].folderUID
}

// editDashboard changes a stored dashboard behind Terraform's back.
func (f *fakeUMS) editDashboard(uid, key string, value any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.dashboards[uid]
	d.model[key] = value
	d.version++
	d.model["version"] = d.version
}

func (f *fakeUMS) perms(uid string) []client.FolderPermissionItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]client.FolderPermissionItem(nil), f.folderPerms[uid]...)
}

// serveMarker serves PUT/GET/DELETE /rbac/managed-objects/{type}/{name}.
// fakeManagedTypes are the entity types UMS accepts (ManagedEntityTypes).
var fakeManagedTypes = map[string]bool{
	client.ManagedTypeGroup: true, client.ManagedTypeUser: true, client.ManagedTypeServiceAccount: true,
	client.ManagedTypePolicy: true, client.ManagedTypeFolder: true, client.ManagedTypeDashboard: true,
	client.ManagedTypeFolderPermission: true, client.ManagedTypeContactPoint: true, client.ManagedTypeMuteTiming: true,
	client.ManagedTypeMessageTemplate: true, client.ManagedTypeAlertRule: true, client.ManagedTypeAlertRuleGroup: true,
	client.ManagedTypeSLO:           true,
	client.ManagedTypeDerivedMetric: true, client.ManagedTypeMetricShapingRule: true, client.ManagedTypeRateControlPolicy: true,
	client.ManagedTypeRemapConfig: true, client.ManagedTypeIngestKey: true,
	client.ManagedTypeLogPipelines: true, client.ManagedTypeLogParserSettings: true,
	client.ManagedTypeScheduledSearch: true, client.ManagedTypeScheduledView: true,
	client.ManagedTypeFavoriteFacet: true, client.ManagedTypeLookupTable: true,
	client.ManagedTypeRumApplication: true, client.ManagedTypeRumCustomFacet: true,
	client.ManagedTypeArchiveConfig: true, client.ManagedTypeLlmModelPrice: true,
	client.ManagedTypeSavedQuery:        true,
	client.ManagedTypeObjectStorePolicy: true, client.ManagedTypeObjectStoreCache: true,
	client.ManagedTypeRetentionPolicy:    true,
	client.ManagedTypeQueryClassDefaults: true, client.ManagedTypeQueryPriority: true,
}

func fakeManagedTypeNames() []string {
	var out []string
	for t := range fakeManagedTypes {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func (f *fakeUMS) serveMarker(w http.ResponseWriter, r *http.Request, typ, name string) {
	key := typ + "/" + name
	if !fakeManagedTypes[typ] {
		http.Error(w, "invalid entity_type, must be one of: "+strings.Join(fakeManagedTypeNames(), ", "), http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if r.Header.Get("X-Kloudfuse-Managed-By") != "terraform" {
			http.Error(w, "the Terraform header is required", http.StatusBadRequest)
			return
		}
		if f.failMarks > 0 {
			f.failMarks--
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		if f.markers == nil {
			f.markers = map[string]bool{}
		}
		f.markers[key] = true
		_, _ = w.Write([]byte(`{"entity_type":"` + typ + `","entity_name":"` + name + `","managed_by":"terraform"}`))
	case http.MethodGet:
		if key == f.failMarkerGet {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		if f.markerGets == nil {
			f.markerGets = map[string]int{}
		}
		f.markerGets[key]++
		if n, ok := f.markAfterGets[key]; ok && f.markerGets[key] >= n {
			if f.markers == nil {
				f.markers = map[string]bool{}
			}
			f.markers[key] = true
		}
		if !f.markers[key] {
			http.Error(w, "not managed", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"entity_type":"` + typ + `","entity_name":"` + name + `","managed_by":"terraform"}`))
	case http.MethodDelete:
		f.detached = append(f.detached, key)
		if key == f.failDetach {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		if !f.markers[key] {
			http.Error(w, "not managed", http.StatusNotFound)
			return
		}
		delete(f.markers, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		f.unexpected(w, r)
	}
}

// isMarked reports whether the object carries the lock.
func (f *fakeUMS) isMarked(typ, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.markers[typ+"/"+name]
}

// detachMarker removes a lock, as an admin's "Detach from Terraform" would.
func (f *fakeUMS) detachMarker(typ, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.markers, typ+"/"+name)
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
