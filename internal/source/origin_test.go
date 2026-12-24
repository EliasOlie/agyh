package source

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/EliasOlie/agyh/internal/model"
)

func TestOrigin(t *testing.T) {
	dir := t.TempDir()
	hub := `This task was sent by a remote assistant (mumu) on the owner's behalf.\nRules: x\n\nTask:\nfix the login`
	line := func(entry, text string) string {
		return `{"type":"user","entrypoint":"` + entry + `","message":{"role":"user","content":"` + text + `"}}` + "\n"
	}
	for name, c := range map[string]struct{ file, origin, title string }{
		"typed":                  {line("cli", "hello"), "", "hello"},
		"old":                    {line("", "hello"), "", "hello"},
		"headless":               {line("sdk-cli", "hello"), model.OriginScript, "hello"},
		"taken over by a person": {line("sdk-cli", "hello") + line("cli", "more"), "", "hello"},
		"hub":                    {line("sdk-cli", hub), "hub:mumu", "mumu: fix the login"},
	} {
		p := filepath.Join(dir, "s.jsonl")
		if err := os.WriteFile(p, []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		s, _, err := NewClaude(dir).Load(t.Context(), Ref{ID: "s", Path: p})
		if err != nil || s.Origin != c.origin || s.Title != c.title {
			t.Errorf("%s: origin %q title %q err %v", name, s.Origin, s.Title, err)
		}
	}
}
