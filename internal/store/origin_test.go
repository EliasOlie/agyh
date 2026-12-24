package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/EliasOlie/agyh/internal/model"
)

func TestAgentSessionsAreHiddenAndCounted(t *testing.T) {
	st, ctx := open(t), context.Background()
	add := func(id, origin, ws, prompt string) {
		s := sess("agy", id, prompt, ws, time.Hour)
		s.Origin = origin
		if err := st.Upsert(ctx, s, []model.Message{{Role: "user", Text: prompt}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RememberPrompt(ctx, "agy", "sent from  my phone"); err != nil {
		t.Fatal(err)
	}
	add("aaaaaaaa", "", "/w/api", "typed narration")
	add("bbbbbbbb", model.OriginScript, "/w/api/sub", "narration one")
	add("cccccccc", "hub:mumu", "/w/api-old", "hub thing")
	add("dddddddd", model.OriginScript, "/w/api", "sent from my phone") // /new: headless, but yours

	yours := Filter{HideAgents: true}
	if hits, err := st.List(ctx, yours); err != nil || len(hits) != 2 {
		t.Fatalf("yours = %v %v", hits, err)
	}
	if hits, _ := st.List(ctx, Filter{OnlyAgents: true}); len(hits) != 2 {
		t.Fatalf("agents = %v", hits)
	}
	if n, _ := st.HiddenAgents(ctx, "", yours); n != 2 {
		t.Fatalf("hidden = %d", n)
	}
	if n, _ := st.HiddenAgents(ctx, "narration", yours); n != 1 {
		t.Fatalf("hidden in search = %d", n)
	}
	if hits, _ := st.List(ctx, Filter{Under: "/w/api"}); len(hits) != 3 {
		t.Fatalf("under = %v", hits)
	}
	if hits, _ := st.Search(ctx, "thing", Filter{NotUnder: "/w/api"}); len(hits) != 1 {
		t.Fatalf("not under = %v", hits)
	}
}

func TestUpgradeAddsOriginAndRereadsSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "i.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(t.Context(), sess("agy", "aaaaaaaa", "kept", "/w", 0), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`ALTER TABLE sessions DROP COLUMN origin`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var mtime int64
	if err := st.db.QueryRow(`SELECT mtime FROM sessions WHERE title = 'kept'`).Scan(&mtime); err != nil || mtime != 0 {
		t.Fatalf("mtime %d %v", mtime, err)
	}
}
