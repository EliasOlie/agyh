package bridge

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/EliasOlie/agyh/internal/workspace"
)

// maxOffered is how many project names a list shows.
const maxOffered = 30

// projectSet finds what is inside the configured workspaces. Nothing outside
// them is ever accepted, so chat can't point a runner anywhere else.
func (b *Bridge) projectSet() workspace.Set {
	used, err := b.store.LastUsed(context.Background())
	if err != nil {
		b.log.Warn("read used workspaces", "err", err)
	}
	return workspace.Scan(b.cfg.Workspaces, used)
}

// workspace resolves "@name" of /new: a configured workspace or a project in one.
func (b *Bridge) workspace(name string) (string, error) {
	for _, w := range b.cfg.Workspaces {
		if filepath.Base(w) == name || w == name {
			return w, nil
		}
	}
	if p, ok := b.projectSet().Find(name); ok {
		return p.Dir, nil
	}
	return "", fmt.Errorf("unknown workspace %q: see /ws", name)
}

// wholeGroup after a workspace name asks for a task in the whole folder.
const wholeGroup = "/*"

// taskDir resolves the workspace of a hub task. A folder that only groups
// projects is refused unless asked for as "name/*", so each session is
// recorded in its own project.
func (b *Bridge) taskDir(name string) (dir string, whole bool, err error) {
	set := b.projectSet()
	if group, ok := strings.CutSuffix(name, wholeGroup); ok {
		if g, ok := set.Group(group); ok {
			return g, true, nil
		}
	}
	if p, ok := set.Find(name); ok {
		return p.Dir, false, nil
	}
	why := fmt.Sprintf("unknown workspace %q", name)
	hint := ""
	if g, ok := set.Group(name); ok {
		why = fmt.Sprintf("%q only groups projects", name)
		hint = fmt.Sprintf(" If the task really spans several projects, use %q.", filepath.Base(g)+wholeGroup)
	}
	names, others := offered(set)
	more := ""
	if others > 0 {
		more = fmt.Sprintf(" (and %d more, accepted by folder name)", others)
	}
	return "", false, fmt.Errorf("%s: choose the project of the task: %s%s.%s", why, strings.Join(names, ", "), more, hint)
}

func offered(set workspace.Set) (names []string, others int) {
	names, others = set.Names()
	if n := len(names); n > maxOffered {
		names, others = names[:maxOffered], others+n-maxOffered
	}
	return names, others
}
