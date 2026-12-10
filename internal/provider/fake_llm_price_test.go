package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's agent-query-service model prices: GraphQL at /v1/agent/query,
// genaiModelPrice, genaiModelPrices, upsertGenaiModelPrice and
// deleteGenaiModelPrice, with its validation (trimmed names, the default
// pattern, whole micro-cent rates up to 1e9), the effective table (a user
// row hides the built-in row of its model), the "no price of yours to
// delete" error, and the lock: a write to a marked model without the
// managed-by header is refused with extensions.code MANAGED_BY_TERRAFORM.

type fakePriceRow struct {
	pattern string
	rates   [4]int64
}

type fakePrices struct {
	builtin map[string]fakePriceRow
	user    map[string]fakePriceRow
	version int64
	writes  int
}

func (f *fakeUMS) prices() *fakePrices {
	if f.priceState == nil {
		f.priceState = &fakePrices{
			builtin: map[string]fakePriceRow{
				"gpt-4o":          {pattern: `gpt-4o`, rates: [4]int64{250, 1000, 125, 0}},
				"claude-sonnet-4": {pattern: `claude-sonnet-4`, rates: [4]int64{300, 1500, 30, 375}},
			},
			user: map[string]fakePriceRow{},
		}
	}
	return f.priceState
}

// withPrices runs fn on the fake's prices under the lock.
func (f *fakeUMS) withPrices(fn func(p *fakePrices)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.prices())
}

func (s *fakePrices) row(name string) map[string]any {
	row, source := s.user[name], "user"
	if _, ok := s.user[name]; !ok {
		b, ok := s.builtin[name]
		if !ok {
			return nil
		}
		row, source = b, "builtin"
	}
	_, hasBuiltin := s.builtin[name]
	return map[string]any{
		"modelName": name, "matchPattern": row.pattern, "source": source,
		"inputPerToken": strconv.FormatInt(row.rates[0], 10), "outputPerToken": strconv.FormatInt(row.rates[1], 10),
		"cacheReadPerToken": strconv.FormatInt(row.rates[2], 10), "cacheWritePerToken": strconv.FormatInt(row.rates[3], 10),
		"updatedBy": nil, "updatedAt": nil, "overridesBuiltin": source == "user" && hasBuiltin,
	}
}

func (s *fakePrices) table() map[string]any {
	names := map[string]bool{}
	for n := range s.builtin {
		names[n] = true
	}
	for n := range s.user {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	rows := make([]any, 0, len(sorted))
	for _, n := range sorted {
		rows = append(rows, s.row(n))
	}
	return map[string]any{"version": s.version, "rows": rows}
}

var priceOps = map[string]configOp{}

func init() {
	userErr := func(msg string) *configErr { return &configErr{msg: msg, errType: "BAD_REQUEST"} }
	locked := func(f *fakeUMS, name string, terraform bool) *configErr {
		if f.markers[client.ManagedTypeLlmModelPrice+"/"+name] && !terraform {
			return &configErr{msg: "Managed by Terraform. Change it in Terraform, or ask an admin to detach it.",
				code: client.ConfigGraphQLCodeManagedByTerraform, errType: "FORBIDDEN"}
		}
		return nil
	}
	priceOps["genaiModelPrice"] = func(f *fakeUMS, vars map[string]any, _ bool) (any, *configErr) {
		var name string
		_ = decodeVar(vars, "modelName", &name)
		if row := f.prices().row(strings.TrimSpace(name)); row != nil {
			return row, nil
		}
		return nil, nil
	}
	priceOps["genaiModelPrices"] = func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		return f.prices().table(), nil
	}
	priceOps["upsertGenaiModelPrice"] = func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		var in struct {
			ModelName          string  `json:"modelName"`
			MatchPattern       *string `json:"matchPattern"`
			InputPerToken      string  `json:"inputPerToken"`
			OutputPerToken     string  `json:"outputPerToken"`
			CacheReadPerToken  string  `json:"cacheReadPerToken"`
			CacheWritePerToken string  `json:"cacheWritePerToken"`
		}
		if err := decodeVar(vars, "input", &in); err != nil {
			return nil, userErr("bad input")
		}
		name := strings.TrimSpace(in.ModelName)
		if name == "" {
			return nil, userErr("modelName is required")
		}
		if e := locked(f, name, terraform); e != nil {
			return nil, e
		}
		pattern := regexp.QuoteMeta(name)
		if in.MatchPattern != nil && strings.TrimSpace(*in.MatchPattern) != "" {
			pattern = strings.TrimSpace(*in.MatchPattern)
		}
		if _, err := regexp.Compile(`^(?:` + pattern + `)(?:[-@:/._]|$)`); err != nil {
			return nil, userErr(fmt.Sprintf("matchPattern %q does not compile: %v", pattern, err))
		}
		row := fakePriceRow{pattern: pattern}
		for i, r := range []struct{ field, v string }{{"inputPerToken", in.InputPerToken}, {"outputPerToken", in.OutputPerToken},
			{"cacheReadPerToken", in.CacheReadPerToken}, {"cacheWritePerToken", in.CacheWritePerToken}} {
			v, err := strconv.ParseInt(strings.TrimSpace(r.v), 10, 64)
			if err != nil || v < 0 || v > 1_000_000_000 {
				return nil, userErr(fmt.Sprintf("%s must be a whole number of micro-cents from 0 to 1000000000; got %q", r.field, r.v))
			}
			row.rates[i] = v
		}
		s := f.prices()
		s.user[name] = row
		s.version++
		s.writes++
		return s.table(), nil
	}
	priceOps["deleteGenaiModelPrice"] = func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		var name string
		_ = decodeVar(vars, "modelName", &name)
		name = strings.TrimSpace(name)
		if e := locked(f, name, terraform); e != nil {
			return nil, e
		}
		s := f.prices()
		if _, ok := s.user[name]; !ok {
			return nil, userErr(fmt.Sprintf("%q has no price of yours to delete", name))
		}
		delete(s.user, name)
		s.version++
		s.writes++
		return s.table(), nil
	}
}

func (f *fakeUMS) serveAgentQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	root := gqlRootField(body.Query)
	op, ok := priceOps[root]
	if !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": `Cannot query field "` + root + `"`}}})
		return
	}
	res, gerr := op(f, body.Variables, r.Header.Get(client.HeaderManagedBy) == "terraform")
	if gerr != nil {
		ext := map[string]any{"errorType": gerr.errType}
		if gerr.code != "" {
			ext["code"] = gerr.code
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": []any{map[string]any{"message": gerr.msg, "extensions": ext}}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{root: res}})
}

// rawAgentGraph sends a GraphQL request to the fake's agent-query-service as
// the UI would: without the managed-by header.
func rawAgentGraph(t *testing.T, ums *fakeUMS, query string, vars map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequest(http.MethodPost, ums.URL()+client.AgentGraphQLPath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
