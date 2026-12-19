package state

import (
	"path/filepath"
	"testing"
)

func TestStoreSessionLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if got, err := st.GetSession("sess_missing"); err != nil || got != nil {
		t.Fatalf("GetSession missing = %v, %v", got, err)
	}
	rec := &SessionRecord{
		ID:         "sess_1",
		AccountID:  "acct_a",
		UpstreamID: "up_1",
		Generation: 1,
		Cwd:        "/tmp/project",
		ConfigOps: []ConfigOp{{
			Method: "session/set_model",
			Params: []byte(`{"modelId":"m"}`),
		}},
	}
	if err := st.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSession("sess_1")
	if err != nil || got == nil {
		t.Fatalf("GetSession = %v, %v", got, err)
	}
	if got.AccountID != "acct_a" || got.UpstreamID != "up_1" || len(got.ConfigOps) != 1 {
		t.Fatalf("unexpected record: %+v", got)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not set: %+v", got)
	}

	rec.AccountID = "acct_b"
	rec.UpstreamID = "up_2"
	rec.Generation = 2
	if err := st.SaveSession(rec); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetSession("sess_1")
	if got.AccountID != "acct_b" || got.Generation != 2 {
		t.Fatalf("update not saved: %+v", got)
	}

	list, err := st.ListSessions()
	if err != nil || len(list) != 1 || list[0].ID != "sess_1" {
		t.Fatalf("ListSessions = %v, %v", list, err)
	}
	if err := st.DeleteSession("sess_1"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetSession("sess_1"); err != nil || got != nil {
		t.Fatalf("after delete GetSession = %v, %v", got, err)
	}
}
