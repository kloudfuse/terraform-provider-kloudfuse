package client

import (
	"context"
	"fmt"
	"net/url"
)

// Teams are user-mgmt-service "groups" (Grafana teams underneath), reached at
// /rbac/groups. See user-mgmt-service api/usergroup.yaml and
// pkg/handlers/group_handler.go.

const teamsPath = "/rbac/groups"

// Team member roles accepted by PUT /groups/{name}/users/{email}.
const (
	TeamRoleMember = "Member"
	TeamRoleAdmin  = "Admin"
)

// Team is a team as returned by GET /groups/{name}.
type Team struct {
	Name           string `json:"name"`
	Email          string `json:"email"`
	MemberCount    int    `json:"member_count"`
	LocalGrafanaID int64  `json:"local_grafana_id"`
}

// TeamRequest creates or updates (and renames) a team.
type TeamRequest struct {
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
}

// TeamMember is one member of a team.
type TeamMember struct {
	Email string `json:"email"`
	Login string `json:"login"`
	Role  string `json:"role"`
}

func teamPath(name string) string { return teamsPath + "/" + url.PathEscape(name) }

// GetTeam returns the named team (404 → IsNotFound).
//
// UMS answers GET /groups/{name} with 404 for any lookup failure, Grafana
// being unreachable included (group_handler.go GetGroup), so a 404 is
// confirmed against GET /groups, which reports failures as 500. Only a team
// missing from the list is IsNotFound; a list failure, or a team the list
// shows, is an ordinary error, so a blip never looks like a deleted team.
func (c *Client) GetTeam(ctx context.Context, name string) (*Team, error) {
	var t Team
	err := c.Get(ctx, teamPath(name), nil, &t)
	if err == nil {
		return &t, nil
	}
	if !IsNotFound(err) {
		return nil, err
	}
	teams, lerr := c.ListTeams(ctx)
	if lerr != nil {
		return nil, fmt.Errorf("team %q answered 404, and confirming that with the team list failed: %v", name, lerr)
	}
	for _, t := range teams {
		if t.Name == name {
			return nil, fmt.Errorf("team %q answered 404 but is in the team list; the server may be having trouble, try again", name)
		}
	}
	return nil, err
}

// ListTeams lists all teams.
func (c *Client) ListTeams(ctx context.Context) ([]Team, error) {
	var out struct {
		Groups []Team `json:"groups"`
	}
	if err := c.Get(ctx, teamsPath, nil, &out); err != nil {
		return nil, err
	}
	return out.Groups, nil
}

// CreateTeam creates a team (409 → IsConflict).
func (c *Client) CreateTeam(ctx context.Context, req TeamRequest) (*Team, error) {
	var t Team
	if err := c.Post(ctx, teamsPath, req, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// UpdateTeam updates the team currently named name; req.Name may rename it.
func (c *Client) UpdateTeam(ctx context.Context, name string, req TeamRequest) (*Team, error) {
	var t Team
	if err := c.Put(ctx, teamPath(name), req, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// DeleteTeam deletes the named team.
func (c *Client) DeleteTeam(ctx context.Context, name string) error {
	return c.Delete(ctx, teamPath(name))
}

// GetTeamMembers lists the team's members.
func (c *Client) GetTeamMembers(ctx context.Context, name string) ([]TeamMember, error) {
	var out struct {
		Members []TeamMember `json:"members"`
	}
	if err := c.Get(ctx, teamPath(name)+"/users", nil, &out); err != nil {
		return nil, err
	}
	return out.Members, nil
}

// SetTeamMember adds a user (by email) to the team with role, or updates the
// role of an existing member. A missing user is a 404.
func (c *Client) SetTeamMember(ctx context.Context, name, email, role string) error {
	body := struct {
		Role string `json:"role"`
	}{Role: role}
	return c.Put(ctx, teamPath(name)+"/users/"+url.PathEscape(email), body, nil)
}

// RemoveTeamMember removes a user from the team.
func (c *Client) RemoveTeamMember(ctx context.Context, name, email string) error {
	return c.Delete(ctx, teamPath(name)+"/users/"+url.PathEscape(email))
}
