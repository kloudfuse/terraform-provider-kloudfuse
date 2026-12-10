package client

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// ScheduledSearch is logs-query-service's scheduled search: a FuseQL query
// run on a cron schedule over a trailing time range, whose result is
// e-mailed or written to a lookup table. Its name is its identity.
type ScheduledSearch struct {
	Name string `json:"name"`
	// Query is FuseQL.
	Query string `json:"query"`
	// TimeRangeOffset is the trailing range each run queries, a Go
	// duration such as "1h".
	TimeRangeOffset string `json:"timeRangeOffset"`
	// Schedule is a 6-field (seconds-first) cron expression.
	Schedule  string              `json:"schedule"`
	Threshold *ScheduledThreshold `json:"threshold"`
	// ContactPoint is decoded from the GraphQL union by __typename.
	ContactPoint ScheduledContactPoint `json:"contactPoint"`
	// FolderUID is the folder's uid; "" is the root folder.
	FolderUID string `json:"folderUid"`
	// Status is ACTIVE or PAUSED.
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
	CreatedBy string    `json:"createdBy"`
}

// Scheduled search statuses.
const (
	ScheduledSearchActive = "ACTIVE"
	ScheduledSearchPaused = "PAUSED"
)

// ScheduledThreshold gates delivery on the row count: the contact point fires
// only when "<row count> <Operator> <Value>" holds.
type ScheduledThreshold struct {
	// Operator is GT, GTE, LT, LTE or EQ.
	Operator string `json:"operator"`
	Value    int64  `json:"value"`
}

// ScheduledContactPoint is where a scheduled search's result goes: exactly
// one of Email and LookupTable is set.
type ScheduledContactPoint struct {
	Email       *ScheduledEmail       `json:"email,omitempty"`
	LookupTable *ScheduledLookupTable `json:"lookupTable,omitempty"`
}

// ScheduledEmail e-mails the result.
type ScheduledEmail struct {
	Recipients []string `json:"recipients"`
}

// ScheduledLookupTable writes the result to a lookup table.
type ScheduledLookupTable struct {
	TableName string `json:"tableName"`
	// Mode is MERGE or REPLACE.
	Mode string `json:"mode"`
}

// UnmarshalJSON decodes the ContactPoint union (EmailContactPoint |
// LookupTableContactPoint), told apart by __typename.
func (cp *ScheduledContactPoint) UnmarshalJSON(b []byte) error {
	var u struct {
		Typename   string   `json:"__typename"`
		Recipients []string `json:"recipients"`
		TableName  string   `json:"tableName"`
		Mode       string   `json:"mode"`
	}
	if err := json.Unmarshal(b, &u); err != nil {
		return err
	}
	*cp = ScheduledContactPoint{}
	switch u.Typename {
	case "EmailContactPoint":
		cp.Email = &ScheduledEmail{Recipients: u.Recipients}
	case "LookupTableContactPoint":
		cp.LookupTable = &ScheduledLookupTable{TableName: u.TableName, Mode: u.Mode}
	case "":
		// null
	default:
		return fmt.Errorf("unknown contact point type %q", u.Typename)
	}
	return nil
}

// ScheduledSearchInput is createScheduledSearch's input, and (with Name as
// the key) editScheduledSearch's: the provider always sends every field.
type ScheduledSearchInput struct {
	Name            string
	Query           string
	TimeRangeOffset string
	Schedule        string
	// Threshold nil: none (create), or cleared (edit).
	Threshold    *ScheduledThreshold
	ContactPoint ScheduledContactPoint
	FolderUID    string
}

func (in ScheduledSearchInput) vars(edit bool) map[string]any {
	cp := map[string]any{}
	if in.ContactPoint.Email != nil {
		recipients := in.ContactPoint.Email.Recipients
		if recipients == nil {
			recipients = []string{}
		}
		cp["email"] = map[string]any{"recipients": recipients}
	}
	if in.ContactPoint.LookupTable != nil {
		cp["lookupTable"] = map[string]any{"tableName": in.ContactPoint.LookupTable.TableName, "mode": in.ContactPoint.LookupTable.Mode}
	}
	m := map[string]any{
		"name":            in.Name,
		"query":           in.Query,
		"timeRangeOffset": in.TimeRangeOffset,
		"schedule":        in.Schedule,
		"contactPoint":    cp,
		"folderUid":       in.FolderUID,
	}
	if in.Threshold != nil {
		m["threshold"] = map[string]any{"operator": in.Threshold.Operator, "value": in.Threshold.Value}
	} else if edit {
		m["clearThreshold"] = true
	}
	return m
}

const scheduledSearchFields = `name query timeRangeOffset schedule threshold { operator value } ` +
	`contactPoint { __typename ... on EmailContactPoint { recipients } ... on LookupTableContactPoint { tableName mode } } ` +
	`folderUid status createdAt createdBy`

// GetScheduledSearch reads a scheduled search by name. A missing one (or one
// the caller can't see) is (nil, nil): getScheduledSearch answers null.
func (c *Client) GetScheduledSearch(ctx context.Context, name string) (*ScheduledSearch, error) {
	var s *ScheduledSearch
	q := `query($name: String!) { getScheduledSearch(name: $name) { ` + scheduledSearchFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"name": name}, "getScheduledSearch", &s); err != nil {
		return nil, err
	}
	return s, nil
}

// CreateScheduledSearch creates a scheduled search (active) and returns it.
func (c *Client) CreateScheduledSearch(ctx context.Context, in ScheduledSearchInput) (*ScheduledSearch, error) {
	var s *ScheduledSearch
	q := `mutation($input: CreateScheduledSearchInput!) { createScheduledSearch(input: $input) { ` + scheduledSearchFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"input": in.vars(false)}, "createScheduledSearch", &s); err != nil {
		return nil, err
	}
	if s == nil || s.Name == "" {
		return nil, fmt.Errorf("createScheduledSearch returned no scheduled search")
	}
	return s, nil
}

// EditScheduledSearch replaces every editable field of a scheduled search
// (a nil Threshold clears it) and returns it.
func (c *Client) EditScheduledSearch(ctx context.Context, in ScheduledSearchInput) (*ScheduledSearch, error) {
	var s *ScheduledSearch
	q := `mutation($input: EditScheduledSearchInput!) { editScheduledSearch(input: $input) { ` + scheduledSearchFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"input": in.vars(true)}, "editScheduledSearch", &s); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("editScheduledSearch returned no scheduled search")
	}
	return s, nil
}

// SetScheduledSearchEnabled resumes (true) or pauses (false) a scheduled
// search.
func (c *Client) SetScheduledSearchEnabled(ctx context.Context, name string, enabled bool) (*ScheduledSearch, error) {
	field := "pauseScheduledSearch"
	if enabled {
		field = "resumeScheduledSearch"
	}
	var s *ScheduledSearch
	q := `mutation($name: String!) { ` + field + `(name: $name) { ` + scheduledSearchFields + ` } }`
	if err := c.LogsGraphQL(ctx, q, map[string]any{"name": name}, field, &s); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("%s returned no scheduled search", field)
	}
	return s, nil
}

// DeleteScheduledSearch deletes a scheduled search. Deleting a missing one
// succeeds (the server answers false).
func (c *Client) DeleteScheduledSearch(ctx context.Context, name string) error {
	q := `mutation($name: String!) { deleteScheduledSearch(name: $name) }`
	return c.LogsGraphQL(ctx, q, map[string]any{"name": name}, "deleteScheduledSearch", nil)
}
