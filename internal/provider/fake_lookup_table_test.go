package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's lookup tables: logs-query-service's getLookUpTables,
// createDimensionTable (multipart; a create over an existing name replaces
// the table, as the server does), editLookupTable (folder, and a file with
// overwrite) and deleteDimensionTable. The lock is on every write, create
// included (checked on the name whether or not the table exists).

type fakeLookupTable struct {
	table client.LookupTable
	// sha256 of the last file uploaded, and its filename.
	sha256, filename string
	// uploads counts the files written into the table.
	uploads int
}

type fakeLookupTables struct {
	tables map[string]*fakeLookupTable
	// lastEdit is the editInfo of the last edit (without its file).
	lastEdit map[string]any
	// writes counts the mutations that changed something.
	writes int
	// pinotDown makes getLookUpTables fail, as logs-query-service does
	// when it can't read Pinot's controller or a table's config
	// (logs-query-service#1041: an error, not a short or empty list).
	pinotDown bool
	// failCreateAfterStore makes createDimensionTable fail after storing
	// the table, as when Pinot made the schema and table but the segment
	// upload failed (or the client timed out).
	failCreateAfterStore bool
	// pinotDownAfterFailedCreate sets pinotDown when failCreateAfterStore
	// fails a create, as when the controller went away mid-upload.
	pinotDownAfterFailedCreate bool
	// hiddenFolders leaves tables in these folders out of getLookUpTables,
	// as folder RBAC does for a token that can't see them.
	hiddenFolders map[string]bool
}

func lookupTableState(f *fakeUMS) *fakeLookupTables {
	return configState(f, "lookup_table", func() *fakeLookupTables {
		return &fakeLookupTables{tables: map[string]*fakeLookupTable{}}
	})
}

// withLookupTables runs fn on the fake's lookup tables, with f.mu held.
func (f *fakeUMS) withLookupTables(fn func(s *fakeLookupTables)) {
	f.withConfig(func() { fn(lookupTableState(f)) })
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// fakeNormalizeToProm is logs-query-service's NormalizeToProm.
func fakeNormalizeToProm(name string) string {
	if name == "" {
		return "_"
	}
	b := []byte(name)
	for i, c := range b {
		if (c >= '0' && c <= '9') || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		b[i] = '_'
	}
	return string(b)
}

func init() {
	name := func(vars map[string]any) string {
		var n string
		_ = decodeVar(vars, "tableName", &n)
		return n
	}
	registerLogsOp("getLookUpTables", func(f *fakeUMS, _ map[string]any, _ bool) (any, *configErr) {
		s := lookupTableState(f)
		if s.pinotDown {
			return nil, &configErr{msg: "Could not list the lookup tables"}
		}
		// No tables is null: the server's list starts as a nil slice.
		if len(s.tables) == 0 {
			return nil, nil
		}
		out := []client.LookupTable{}
		for _, t := range s.tables {
			if t.table.FolderUID != nil && s.hiddenFolders[*t.table.FolderUID] {
				continue
			}
			out = append(out, t.table)
		}
		return out, nil
	})
	registerLogsOp("createDimensionTable", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := lookupTableState(f)
		n := name(vars)
		if !lookupTableNameRE.MatchString(n) {
			return nil, &configErr{msg: "lookup Table names can only have (A-Z, a-z, 0-9), and _ after the first letter"}
		}
		if e := f.logsLocked(client.ManagedTypeLookupTable, n, terraform); e != nil {
			return nil, e
		}
		var file fakeUpload
		if err := decodeVar(vars, "file", &file); err != nil || file.Filename == "" {
			return nil, &configErr{msg: "file: must be an upload"}
		}
		var dims []client.LookupTableDimension
		var pks []string
		var folder string
		_ = decodeVar(vars, "dimensions", &dims)
		_ = decodeVar(vars, "primaryKeyColumns", &pks)
		_ = decodeVar(vars, "folderUid", &folder)
		for i := range dims {
			dims[i].Name = fakeNormalizeToProm(dims[i].Name)
			dims[i].DataType = strings.ToUpper(dims[i].DataType)
		}
		for i := range pks {
			pks[i] = fakeNormalizeToProm(pks[i])
		}
		s.tables[n] = &fakeLookupTable{
			table:  client.LookupTable{TableName: n, Dimensions: dims, PrimaryKeyColumns: pks, FolderUID: &folder},
			sha256: sha256Hex(file.Content), filename: file.Filename, uploads: 1,
		}
		s.writes++
		if s.failCreateAfterStore {
			s.pinotDown = s.pinotDownAfterFailedCreate
			return nil, &configErr{msg: "failed to upload segment"}
		}
		return true, nil
	})
	registerLogsOp("editLookupTable", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := lookupTableState(f)
		n := name(vars)
		if e := f.logsLocked(client.ManagedTypeLookupTable, n, terraform); e != nil {
			return nil, e
		}
		var edit struct {
			NewFolderUID *string     `json:"newFolderUid"`
			File         *fakeUpload `json:"file"`
			Overwrite    *bool       `json:"overwrite"`
		}
		_ = decodeVar(vars, "editInfo", &edit)
		s.lastEdit = nil
		_ = decodeVar(vars, "editInfo", &s.lastEdit)
		delete(s.lastEdit, "file")
		t := s.tables[n]
		if t == nil {
			return nil, &configErr{msg: "table " + n + " not found"}
		}
		if edit.NewFolderUID != nil {
			uid := strings.TrimSpace(*edit.NewFolderUID)
			t.table.FolderUID = &uid
		}
		if edit.File != nil {
			if edit.Overwrite == nil || !*edit.Overwrite {
				return nil, &configErr{msg: "the fake only replaces rows (overwrite: true)"}
			}
			t.sha256, t.filename = sha256Hex(edit.File.Content), edit.File.Filename
			t.uploads++
		}
		s.writes++
		return true, nil
	})
	registerLogsOp("deleteDimensionTable", func(f *fakeUMS, vars map[string]any, terraform bool) (any, *configErr) {
		s := lookupTableState(f)
		n := name(vars)
		if e := f.logsLocked(client.ManagedTypeLookupTable, n, terraform); e != nil {
			return nil, e
		}
		if s.tables[n] != nil {
			delete(s.tables, n)
			s.writes++
		}
		return true, nil
	})
}
