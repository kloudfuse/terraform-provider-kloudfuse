package export

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// Listers for access (policies, teams, users, service accounts and their
// tokens, query priority), folder permissions, and alerting (alerts, mute
// timings, message templates).

func listPolicies(ctx context.Context, c *client.Client) ([]Object, error) {
	ps, err := c.ListPolicies(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ps))
	for _, p := range ps {
		out = append(out, Object{Type: "kloudfuse_policy", ID: p.Name, Label: p.Name})
	}
	return out, nil
}

func listTeams(ctx context.Context, c *client.Client) ([]Object, error) {
	ts, err := c.ListTeams(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(ts))
	for _, t := range ts {
		out = append(out, Object{Type: "kloudfuse_team", ID: t.Name, Label: t.Name})
	}
	return out, nil
}

// userID is a user's import ID: the email in lower case, or, for a local
// user without one, the login.
func userID(u client.User) string {
	if u.Email != "" {
		return strings.ToLower(u.Email)
	}
	return u.Login
}

func listUsers(ctx context.Context, c *client.Client) ([]Object, error) {
	us, err := c.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(us))
	for _, u := range us {
		id := userID(u)
		if id == "" {
			continue
		}
		label := u.Name
		if label == "" {
			label = id
		}
		out = append(out, Object{Type: "kloudfuse_user", ID: id, Label: label})
	}
	return out, nil
}

func listServiceAccounts(ctx context.Context, c *client.Client) ([]Object, error) {
	sas, err := c.ListServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(sas))
	for _, sa := range sas {
		out = append(out, Object{Type: "kloudfuse_service_account", ID: sa.Name, Label: sa.Name})
	}
	return out, nil
}

// listServiceAccountTokens lists every service account's tokens, by
// "<service_account>/<token_name>".
func listServiceAccountTokens(ctx context.Context, c *client.Client) ([]Object, error) {
	sas, err := c.ListServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	var out []Object
	for _, sa := range sas {
		// The tokens endpoint finds the account by name with Grafana's
		// substring search (kloudfuse/bugzilla#1831): check it reaches this
		// account before trusting the tokens it returns, as the token
		// resource does.
		if err := c.CheckResolves(ctx, &sa); err != nil {
			if !errors.Is(err, client.ErrNameResolvesElsewhere) {
				return nil, err
			}
			out = append(out, Object{Type: "kloudfuse_service_account_token", ID: sa.Name + "/*", Label: sa.Name + " (tokens)",
				Skip: "Its tokens can't be listed safely: " + err.Error() + "."})
			continue
		}
		tokens, err := c.ListServiceAccountTokens(ctx, sa.Name)
		if err != nil {
			return nil, err
		}
		for _, t := range tokens {
			id := sa.Name + "/" + t.Name
			out = append(out, Object{Type: "kloudfuse_service_account_token", ID: id, Label: sa.Name + " " + t.Name})
		}
	}
	return out, nil
}

// listQueryPriorities returns the users, teams and service accounts that
// have query priority rows, by "<entity_type>/<entity_name>".
func listQueryPriorities(ctx context.Context, c *client.Client) ([]Object, error) {
	type entity struct{ typ, apiType, name string }
	var entities []entity
	teams, err := c.ListTeams(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range teams {
		entities = append(entities, entity{"team", client.EntityTypeTeam, t.Name})
	}
	sas, err := c.ListServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, sa := range sas {
		entities = append(entities, entity{"service_account", client.EntityTypeServiceAccount, sa.Name})
	}
	users, err := c.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		// Query priority names a user by email only.
		if u.Email != "" {
			entities = append(entities, entity{"user", client.EntityTypeUser, strings.ToLower(u.Email)})
		}
	}
	var out []Object
	for _, e := range entities {
		slots, err := c.GetQueryPriority(ctx, e.apiType, e.name)
		if err != nil {
			if client.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		if len(slots) == 0 {
			continue
		}
		out = append(out, Object{Type: "kloudfuse_query_priority", ID: e.typ + "/" + e.name, Label: e.typ + " " + e.name})
	}
	return out, nil
}

func listQueryClassDefaults(context.Context, *client.Client) ([]Object, error) {
	return []Object{{Type: "kloudfuse_query_class_defaults", ID: "class-defaults", Label: "class defaults"}}, nil
}

// listFolderPermissions returns one object per folder: the resource holds the
// folder's whole permission list.
func listFolderPermissions(ctx context.Context, c *client.Client) ([]Object, error) {
	hits, err := c.ListFolders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(hits))
	for _, h := range hits {
		out = append(out, Object{Type: "kloudfuse_folder_permission", ID: h.UID, Label: h.Title, Folder: h.UID})
	}
	return out, nil
}

func listAlerts(ctx context.Context, c *client.Client) ([]Object, error) {
	rules, err := c.ListAlertRules(ctx)
	if err != nil {
		return nil, err
	}
	uids := map[string]bool{}
	for _, r := range rules {
		if uid, _ := r["uid"].(string); uid != "" {
			uids[uid] = true
		}
	}
	out := make([]Object, 0, len(rules))
	for _, r := range rules {
		uid, _ := r["uid"].(string)
		title, _ := r["title"].(string)
		folder, _ := r["folderUID"].(string)
		if uid == "" {
			continue
		}
		// A warning rule is part of its main alert, exported in that
		// resource's warning block: a resource of its own would fight the
		// main one over the rule.
		if parent, _ := r.Annotations()["parentRuleUid"].(string); parent != "" {
			if !uids[parent] {
				out = append(out, Object{Type: "kloudfuse_alert", ID: uid, Label: title, Folder: folder,
					Skip: fmt.Sprintf("It's the warning rule of alert %q, which no longer exists.", parent)})
			}
			continue
		}
		o := Object{Type: "kloudfuse_alert", ID: uid, Label: title, Folder: folder}
		if p, _ := r["provenance"].(string); p == "file" {
			o.Skip = "It's provisioned from a file, so it can't be changed through the API."
		}
		out = append(out, o)
	}
	return out, nil
}

func listMuteTimings(ctx context.Context, c *client.Client) ([]Object, error) {
	mts, err := c.ListMuteTimings(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(mts))
	for _, mt := range mts {
		o := Object{Type: "kloudfuse_mute_timing", ID: mt.Name, Label: mt.Name}
		if mt.Provenance == "file" {
			o.Skip = "It's provisioned from a file, so it can't be changed through the API."
		}
		out = append(out, o)
	}
	return out, nil
}

func listMessageTemplates(ctx context.Context, c *client.Client) ([]Object, error) {
	tgs, err := c.ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(tgs))
	for _, tg := range tgs {
		if tg.Spec.Title == "" {
			continue
		}
		out = append(out, Object{Type: "kloudfuse_message_template", ID: tg.Spec.Title, Label: tg.Spec.Title})
	}
	return out, nil
}
