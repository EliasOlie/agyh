// Package workspace finds out where projects start, without assuming how
// people name or arrange their folders: a project is a Git repository, or a
// folder already used with an agent.
package workspace

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// maxDepth is how far below a configured workspace projects are looked for.
const maxDepth = 3

// Root is the project dir is in: the closest folder up with a .git, else dir
// itself. The home folder and the filesystem root never count as a project
// (people keep dotfiles in Git): there it returns "".
func Root(dir, home string) string {
	dir = filepath.Clean(dir)
	for d := dir; !isTop(d, home); d = filepath.Dir(d) {
		if isRepo(d) {
			return d
		}
	}
	if isTop(dir, home) {
		return ""
	}
	return dir
}

func isTop(d, home string) bool { return d == filepath.Dir(d) || d == filepath.Clean(home) }

// isRepo: .git is a folder, or a file in worktrees and submodules.
func isRepo(d string) bool {
	_, err := os.Stat(filepath.Join(d, ".git"))
	return err == nil
}

// Project is somewhere a task can run.
type Project struct {
	Name     string // unique in its list
	Dir      string
	LastUsed time.Time // zero: never used with an agent
	// Configured: listed in the config itself, not found inside a workspace.
	Configured bool
}

// Set is what the configured workspaces hold.
type Set struct {
	Projects []Project // most recently used first
	Groups   []string  // workspaces that only group projects
}

// Scan reads the configured workspaces. used maps a folder to its last session.
func Scan(workspaces []string, used map[string]time.Time) Set {
	var s Set
	var dirs []string // in the order they get to choose a name
	seen := map[string]bool{}
	add := func(d string) {
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	var found []string
	for _, w := range workspaces {
		w = filepath.Clean(w)
		if isRepo(w) {
			add(w)
			continue
		}
		inside := repos(w)
		if len(inside) == 0 {
			add(w)
			continue
		}
		s.Groups = append(s.Groups, w)
		found = append(found, inside...)
		for u := range used { // folders without Git count once they have a session
			if rel, ok := below(w, u); ok && !slices.ContainsFunc(inside, func(r string) bool { return within(r, u) || within(u, r) }) {
				first, _, _ := strings.Cut(rel, string(filepath.Separator))
				if d := filepath.Join(w, first); !skip(first) && isDir(d) &&
					!slices.ContainsFunc(inside, func(r string) bool { return within(d, r) }) {
					found = append(found, d)
				}
			}
		}
	}
	slices.SortFunc(found, func(a, b string) int {
		if d := strings.Count(a, string(filepath.Separator)) - strings.Count(b, string(filepath.Separator)); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	for _, d := range found {
		if !slices.Contains(s.Groups, d) {
			add(d)
		}
	}

	configured := map[string]bool{}
	for _, w := range workspaces {
		configured[filepath.Clean(w)] = true
	}
	names := map[string]bool{}
	for _, d := range dirs {
		name := filepath.Base(d)
		for p := filepath.Dir(d); names[name] && p != filepath.Dir(p); p = filepath.Dir(p) {
			name = filepath.Base(p) + "/" + name
		}
		names[name] = true
		s.Projects = append(s.Projects, Project{Name: name, Dir: d, Configured: configured[d]})
	}
	for u, at := range used {
		best := -1 // the innermost project holding this folder
		for i, p := range s.Projects {
			if within(p.Dir, u) && (best < 0 || len(p.Dir) > len(s.Projects[best].Dir)) {
				best = i
			}
		}
		if best >= 0 && at.After(s.Projects[best].LastUsed) {
			s.Projects[best].LastUsed = at
		}
	}
	slices.SortStableFunc(s.Projects, func(a, b Project) int { return b.LastUsed.Compare(a.LastUsed) })
	return s
}

// Names lists the projects worth offering (configured or already used) and
// counts the rest, which Find still accepts.
func (s Set) Names() (names []string, others int) {
	for _, p := range s.Projects {
		if p.Configured || !p.LastUsed.IsZero() {
			names = append(names, p.Name)
		} else {
			others++
		}
	}
	return names, others
}

// Find returns the project with that name or path.
func (s Set) Find(name string) (Project, bool) {
	for _, p := range s.Projects {
		if p.Name == name || p.Dir == name {
			return p, true
		}
	}
	return Project{}, false
}

// Group returns the grouping workspace with that name or path.
func (s Set) Group(name string) (string, bool) {
	for _, g := range s.Groups {
		if filepath.Base(g) == name || g == name {
			return g, true
		}
	}
	return "", false
}

// repos lists the repositories below dir, not looking inside them.
func repos(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fs.SkipDir
		}
		if !d.IsDir() || p == dir {
			return nil
		}
		if skip(d.Name()) {
			return fs.SkipDir
		}
		if isRepo(p) {
			out = append(out, p)
			return fs.SkipDir
		}
		if rel, _ := below(dir, p); strings.Count(rel, string(filepath.Separator)) >= maxDepth-1 {
			return fs.SkipDir
		}
		return nil
	})
	return out
}

func skip(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor"
}

func isDir(d string) bool {
	st, err := os.Stat(d)
	return err == nil && st.IsDir()
}

func within(dir, p string) bool {
	_, ok := below(dir, p)
	return ok || dir == p
}

func below(dir, p string) (string, bool) {
	return strings.CutPrefix(p, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}
