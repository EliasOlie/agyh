package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func mk(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRoot(t *testing.T) {
	home := t.TempDir()
	mk(t, home, ".git", "dev/shop/.git", "dev/shop/src/api", "docs/site")
	for dir, want := range map[string]string{
		"dev/shop/src/api": "dev/shop",
		"dev/shop":         "dev/shop",
		"docs/site":        "docs/site", // no Git: the folder itself
		"dev":              "dev",
	} {
		if got := Root(filepath.Join(home, dir), home); got != filepath.Join(home, want) {
			t.Errorf("Root(%s) = %s", dir, got)
		}
	}
	if got := Root(home, home); got != "" {
		t.Errorf("home (with dotfiles in Git) must not be a project: %s", got)
	}
}

func TestScan(t *testing.T) {
	w := t.TempDir()
	mk(t, w, "all/api/.git", "all/api/lib/.git", "all/clients/api/.git", "all/yay/.git", "all/notes/2026", "all/empty",
		"all/.cache/tool/.git", "all/web/node_modules/dep/.git", "all/web/.git", "solo", "one/.git")
	p := func(s string) string { return filepath.Join(w, s) }
	now := time.Now()
	set := Scan([]string{p("all"), p("solo"), p("one")}, map[string]time.Time{
		p("all"): now, p("all/api/lib"): now.Add(-time.Hour), p("all/notes/2026"): now.Add(-2 * time.Hour), p("all/clients"): now, "/elsewhere": now})
	names, others := set.Names()
	if want := []string{"api", "notes", "solo", "one"}; !slices.Equal(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	if others != 3 || len(set.Projects) != 7 { // clients/api, web, yay
		t.Fatalf("others = %d of %+v", others, set.Projects)
	}
	if got, ok := set.Find("clients/api"); !ok || got.Dir != p("all/clients/api") {
		t.Fatalf("same name twice: %+v", set.Projects)
	}
	if _, ok := set.Find("yay"); !ok {
		t.Fatal("an unused repository is still accepted by name")
	}
	if _, ok := set.Group("all"); !ok || len(set.Groups) != 1 {
		t.Fatalf("groups = %v", set.Groups)
	}
	if _, ok := set.Find("../x"); ok {
		t.Fatal("found something outside")
	}
}
