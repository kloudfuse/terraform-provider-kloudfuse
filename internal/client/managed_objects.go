package client

import (
	"context"
	"net/url"
)

// Edit-lock marker types in user-mgmt-service ("Managed by Terraform").
const (
	ManagedTypePolicy           = "policy"
	ManagedTypeGroup            = "group"
	ManagedTypeUser             = "user"
	ManagedTypeServiceAccount   = "service_account"
	ManagedTypeFolder           = "folder"
	ManagedTypeDashboard        = "dashboard"
	ManagedTypeFolderPermission = "folder_permission"
	ManagedTypeContactPoint     = "contact_point"
	ManagedTypeMuteTiming       = "mute_timing"
	ManagedTypeMessageTemplate  = "message_template"
	ManagedTypeAlertRule        = "alert_rule"
	// ManagedTypeAlertRuleGroup is keyed AlertRuleGroupKey(folder, group).
	ManagedTypeAlertRuleGroup = "alert_rule_group"
)

// AlertRuleGroupKey is a rule group's alert_rule_group marker name.
func AlertRuleGroupKey(folderUID, group string) string { return folderUID + ":" + group }

func managedObjectPath(entityType, name string) string {
	return "/rbac/managed-objects/" + url.PathEscape(entityType) + "/" + url.PathEscape(name)
}

// MarkManagedObject sets the "Managed by Terraform" marker on an object
// (PUT /rbac/managed-objects/{type}/{name}). It's idempotent, and doesn't
// require the object to exist (a user may not have signed in yet).
func (c *Client) MarkManagedObject(ctx context.Context, entityType, name string) error {
	return c.Put(ctx, managedObjectPath(entityType, name), nil, nil)
}

// IsManagedObject reports whether an object carries the marker.
func (c *Client) IsManagedObject(ctx context.Context, entityType, name string) (bool, error) {
	if err := c.Get(ctx, managedObjectPath(entityType, name), nil, nil); err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DetachManagedObject removes the marker of an object
// (DELETE /rbac/managed-objects/{type}/{name}). Used where destroying a
// resource leaves the object in place. Not being marked is success.
func (c *Client) DetachManagedObject(ctx context.Context, entityType, name string) error {
	if err := c.Delete(ctx, managedObjectPath(entityType, name)); err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}
