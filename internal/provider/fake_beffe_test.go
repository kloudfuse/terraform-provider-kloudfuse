package provider

import (
	"fmt"
	"net/http"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// The fake's beffe side: saved log queries (workbooks) at /beffe/workbooks,
// with beffe's edit lock: an edit or delete of a workbook with a
// saved_logs_query marker, without the managed-by header, is a 409.
//
// As beffe (beffe#114): the folder isn't stored with the row but mapped in
// user-mgmt-service, so a create answers no folderUid; with folder mapping or
// RBAC off folderUid is ignored; and a workbook in a folder the caller can't
// see is a 404 on get, like a missing one.

type fakeBeffe struct {
	workbooks map[string]*client.SavedQuery
	nextID    int
	// writes counts creates and edits.
	writes int
	// folderMappingOff is EnableFolderMapping or RBACEnabled off.
	folderMappingOff bool
	// hidden workbooks are in folders the caller can't see.
	hidden map[string]bool
	// deleteFails makes deletes fail with a 500.
	deleteFails bool
}

func (f *fakeUMS) beffe() *fakeBeffe {
	if f.beffeState == nil {
		f.beffeState = &fakeBeffe{workbooks: map[string]*client.SavedQuery{}}
	}
	return f.beffeState
}

// withBeffe runs fn on the fake's beffe state under the lock.
func (f *fakeUMS) withBeffe(fn func(b *fakeBeffe)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.beffe())
}

// workbook returns a copy of a stored workbook, or nil.
func (f *fakeUMS) workbook(id string) *client.SavedQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	wb := f.beffe().workbooks[id]
	if wb == nil {
		return nil
	}
	c := *wb
	return &c
}

// addWorkbook stores a workbook as the UI would save it, and returns its id.
func (f *fakeUMS) addWorkbook(wb client.SavedQuery) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.beffe()
	if wb.ID == "" {
		b.nextID++
		wb.ID = fmt.Sprintf("ui-%d", b.nextID)
	}
	b.workbooks[wb.ID] = &wb
	return wb.ID
}

func (f *fakeUMS) serveWorkbooks(w http.ResponseWriter, r *http.Request, rest []string) {
	b := f.beffe()
	locked := func(id string) bool {
		if f.markers[client.ManagedTypeSavedQuery+"/"+id] && r.Header.Get(client.HeaderManagedBy) != "terraform" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "managed_by_terraform", "message": "Managed by Terraform."})
			return true
		}
		return false
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodPost:
		var body client.SavedQueryWrite
		if !decodeBody(r, &body) || body.Name == "" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		b.nextID++
		b.writes++
		wb := &client.SavedQuery{ID: fmt.Sprintf("wb-%d", b.nextID), Name: body.Name, LogsState: body.LogsState,
			FolderName: body.FolderName, SubfolderName: body.SubfolderName, IsFreeText: &body.IsFreeText}
		if body.FolderUID != nil && *body.FolderUID != "" && !b.folderMappingOff {
			wb.FolderUID = body.FolderUID
		}
		b.workbooks[wb.ID] = wb
		out := *wb
		out.FolderUID = nil
		writeJSON(w, http.StatusOK, &out)
	case len(rest) == 0 && r.Method == http.MethodPut:
		var body client.SavedQueryWrite
		if !decodeBody(r, &body) || body.ID == "" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if locked(body.ID) {
			return
		}
		wb := b.workbooks[body.ID]
		if wb == nil {
			http.Error(w, `{"message":"saved query not found"}`, http.StatusNotFound)
			return
		}
		b.writes++
		wb.Name, wb.LogsState, wb.FolderName, wb.SubfolderName = body.Name, body.LogsState, body.FolderName, body.SubfolderName
		wb.IsFreeText = &body.IsFreeText
		if body.FolderUID != nil && !b.folderMappingOff {
			wb.FolderUID = nil
			if *body.FolderUID != "" {
				uid := *body.FolderUID
				wb.FolderUID = &uid
			}
		}
		writeJSON(w, http.StatusOK, wb)
	case len(rest) == 0 && r.Method == http.MethodGet:
		out := []*client.SavedQuery{}
		for _, id := range sortedKeys(b.workbooks) {
			if !b.hidden[id] {
				out = append(out, b.workbooks[id])
			}
		}
		writeJSON(w, http.StatusOK, out)
	case len(rest) == 1 && r.Method == http.MethodGet:
		wb := b.workbooks[rest[0]]
		if wb == nil || b.hidden[rest[0]] {
			http.Error(w, `{"message":"saved query not found"}`, http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, wb)
	case len(rest) == 1 && r.Method == http.MethodDelete:
		if locked(rest[0]) {
			return
		}
		if b.deleteFails {
			http.Error(w, `{"message":"delete failed"}`, http.StatusInternalServerError)
			return
		}
		delete(b.workbooks, rest[0])
		_, _ = w.Write([]byte("null"))
	default:
		f.unexpected(w, r)
	}
}
