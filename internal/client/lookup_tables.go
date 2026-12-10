package client

import (
	"context"
	"fmt"
)

// LookupTable is logs-query-service's lookup (dimension) table: CSV
// reference data, queried with `lookup` in FuseQL.
type LookupTable struct {
	TableName         string                 `json:"TableName"`
	Dimensions        []LookupTableDimension `json:"Dimensions"`
	PrimaryKeyColumns []string               `json:"PrimaryKeyColumns"`
	// FolderUID is the folder's uid; nil when folder mapping is off.
	FolderUID *string `json:"FolderUid"`
}

// LookupTableDimension is a lookup table column: its name and Pinot data
// type (STRING, INT, ...).
type LookupTableDimension struct {
	Name     string `json:"Name"`
	DataType string `json:"DataType"`
}

// GetLookupTable reads a lookup table by name: getLookUpTables lists them
// all. A missing one is (nil, nil).
func (c *Client) GetLookupTable(ctx context.Context, name string) (*LookupTable, error) {
	var list []*LookupTable
	q := `query { getLookUpTables { TableName PrimaryKeyColumns FolderUid Dimensions { Name DataType } } }`
	if err := c.LogsGraphQL(ctx, q, nil, "getLookUpTables", &list); err != nil {
		return nil, err
	}
	for _, t := range list {
		if t != nil && t.TableName == name {
			return t, nil
		}
	}
	return nil, nil
}

// LookupTableInput is createDimensionTable's arguments.
type LookupTableInput struct {
	TableName         string
	Filename          string
	Content           []byte
	PrimaryKeyColumns []string
	Dimensions        []LookupTableDimension
	FolderUID         string
}

// CreateLookupTable creates a lookup table from a CSV file. The server
// replaces a table that already has the name: check first.
func (c *Client) CreateLookupTable(ctx context.Context, in LookupTableInput) error {
	dims := make([]map[string]any, 0, len(in.Dimensions))
	for _, d := range in.Dimensions {
		dims = append(dims, map[string]any{"Name": d.Name, "DataType": d.DataType})
	}
	pks := in.PrimaryKeyColumns
	if pks == nil {
		pks = []string{}
	}
	q := `mutation($tableName: String!, $file: Upload!, $primaryKeyColumns: [String!]!, $dimensions: [NameAndDataTypeInput!]!, $folderUid: String) {
  createDimensionTable(tableName: $tableName, file: $file, primaryKeyColumns: $primaryKeyColumns, dimensions: $dimensions, folderUid: $folderUid)
}`
	vars := map[string]any{"tableName": in.TableName, "primaryKeyColumns": pks, "dimensions": dims, "folderUid": in.FolderUID}
	var ok bool
	if err := c.LogsGraphQLUpload(ctx, q, vars, []Upload{{Variable: "file", Filename: in.Filename, Content: in.Content}}, "createDimensionTable", &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("createDimensionTable answered false")
	}
	return nil
}

// EditLookupTableInput is editLookupTable's editInfo. NewFolderUID nil
// leaves the folder; "" moves the table to the root folder. A file
// (Content non-nil) replaces the table's rows (overwrite: true).
type EditLookupTableInput struct {
	NewFolderUID *string
	Filename     string
	Content      []byte
}

// EditLookupTable moves a lookup table, or replaces its rows with a file's.
func (c *Client) EditLookupTable(ctx context.Context, name string, in EditLookupTableInput) error {
	edit := map[string]any{}
	if in.NewFolderUID != nil {
		edit["newFolderUid"] = *in.NewFolderUID
	}
	q := `mutation($tableName: String!, $editInfo: EditLookupTableInput!) { editLookupTable(tableName: $tableName, editInfo: $editInfo) }`
	var ok bool
	var err error
	if in.Content != nil {
		edit["overwrite"] = true
		vars := map[string]any{"tableName": name, "editInfo": edit}
		err = c.LogsGraphQLUpload(ctx, q, vars, []Upload{{Variable: "editInfo.file", Filename: in.Filename, Content: in.Content}}, "editLookupTable", &ok)
	} else {
		err = c.LogsGraphQL(ctx, q, map[string]any{"tableName": name, "editInfo": edit}, "editLookupTable", &ok)
	}
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("editLookupTable answered false")
	}
	return nil
}

// DeleteLookupTable deletes a lookup table.
func (c *Client) DeleteLookupTable(ctx context.Context, name string) error {
	q := `mutation($tableName: String!) { deleteDimensionTable(tableName: $tableName) }`
	return c.LogsGraphQL(ctx, q, map[string]any{"tableName": name}, "deleteDimensionTable", nil)
}
