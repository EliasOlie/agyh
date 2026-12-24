package store

import (
	"context"
	"path/filepath"
	"testing"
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
