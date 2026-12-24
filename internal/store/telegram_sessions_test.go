package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestTelegramMsgSessionsPersistAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.SaveTelegramMsgSession(ctx, 101, "aaaa1111"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveTelegramMsgSession(ctx, 102, "bbbb2222"); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Reopen simulates a bridge restart.
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	if ref, ok := st2.LookupTelegramMsgSession(ctx, 101); !ok || ref != "aaaa1111" {
		t.Fatalf("msg 101: got (%q, %v), want (aaaa1111, true)", ref, ok)
	}
	if ref, ok := st2.LookupTelegramMsgSession(ctx, 102); !ok || ref != "bbbb2222" {
		t.Fatalf("msg 102: got (%q, %v), want (bbbb2222, true)", ref, ok)
	}
	if _, ok := st2.LookupTelegramMsgSession(ctx, 999); ok {
		t.Fatal("unknown msg id must not match")
	}
}

func TestTelegramSentFilesTrackingAndDueDeletes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now()

	// 1. Export already due (sent 7h ago, delete_at 1h ago).
	if err := st.RecordTelegramSentFile(ctx, 201, "export", now.Add(-7*time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// 2. Export not yet due (delete_at 5h from now).
	if err := st.RecordTelegramSentFile(ctx, 202, "export", now.Add(-time.Hour), now.Add(5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// 3. Regular file without TTL (manual only).
	if err := st.RecordTelegramSentFile(ctx, 203, "file", now.Add(-2*time.Hour), time.Time{}); err != nil {
		t.Fatal(err)
	}
	// 4. Stale (>48h) file should be pruned automatically.
	if err := st.RecordTelegramSentFile(ctx, 204, "export", now.Add(-49*time.Hour), now.Add(-43*time.Hour)); err != nil {
		t.Fatal(err)
	}

	due, err := st.DueTelegramDeletes(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0] != 201 {
		t.Fatalf("DueTelegramDeletes = %v, want [201]", due)
	}

	recent, err := st.RecentTelegramSentFiles(ctx, now.Add(-47*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 3 {
		t.Fatalf("RecentTelegramSentFiles = %v, want 3 entries (201,202,203)", recent)
	}

	if err := st.DeleteTelegramSentFileRecord(ctx, 201); err != nil {
		t.Fatal(err)
	}
	due2, _ := st.DueTelegramDeletes(ctx, now)
	if len(due2) != 0 {
		t.Fatalf("after delete record: due = %v", due2)
	}
}
