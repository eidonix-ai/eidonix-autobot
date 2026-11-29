package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestWorkflowLibraryCRUD(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	admin, err := st.CreateUser("admin", "Admin", "password-1234", true)
	if err != nil {
		t.Fatal(err)
	}
	ws1, _ := st.CreateWorkspace("o/one", admin, "", "")
	ws2, _ := st.CreateWorkspace("o/two", admin, "", "")

	if _, err := st.SaveWorkflowSnapshot(ws1.ID, "pr", "   ", "", `{"nodes":[],"links":[]}`, 1, admin); err == nil {
		t.Fatal("blank name should fail")
	}
	s1, err := st.SaveWorkflowSnapshot(ws1.ID, "pr", "v554 baseline", "6 lenses + Neon", `{"nodes":[{"id":"a"}],"links":[]}`, 554, admin)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := st.SaveWorkflowSnapshot(ws1.ID, "pr", "v2 streamlined", "2 lenses + Neon", `{"nodes":[{"id":"b"}],"links":[]}`, 555, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveWorkflowSnapshot(ws1.ID, "issue", "issue v1", "", `{"nodes":[],"links":[]}`, 14, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveWorkflowSnapshot(ws2.ID, "pr", "other ws", "", `{"nodes":[],"links":[]}`, 1, admin); err != nil {
		t.Fatal(err)
	}

	// Scoped to workspace and kind, newest first.
	list, err := st.WorkflowSnapshots(ws1.ID, "pr")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != s2.ID || list[1].ID != s1.ID || list[1].SourceVersion != 554 {
		t.Fatalf("unexpected list: %+v", list)
	}
	// Cross-workspace lookup returns ErrNotFound.
	if _, err := st.WorkflowSnapshotByID(ws2.ID, s1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-workspace lookup: %v, want ErrNotFound", err)
	}
	if err := st.DeleteWorkflowSnapshot(ws1.ID, s1.ID, admin); err != nil {
		t.Fatal(err)
	}
	list, _ = st.WorkflowSnapshots(ws1.ID, "pr")
	if len(list) != 1 || list[0].ID != s2.ID {
		t.Fatalf("after delete: %+v", list)
	}
}
