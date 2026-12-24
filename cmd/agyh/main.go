// Command agyh: search, organize, resume and remote-control your coding-agent
// sessions (Antigravity, Claude Code, Codex) from the terminal, Telegram or WhatsApp.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/EliasOlie/agyh/internal/bridge"
	"github.com/EliasOlie/agyh/internal/config"
	"github.com/EliasOlie/agyh/internal/index"
	"github.com/EliasOlie/agyh/internal/source"
	"github.com/EliasOlie/agyh/internal/store"
	"github.com/EliasOlie/agyh/internal/tui"
	"github.com/EliasOlie/agyh/internal/workspace"
)

var version = "dev"

func init() {
	// `go install …@version` records the module version; use it when no -ldflags version was set.
	if version == "dev" {
		if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			version = bi.Main.Version
		}
	}
}

type app struct {
	dbPath string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newRoot().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "agyh:", err)
		os.Exit(1)
	}
}

func newRoot() *cobra.Command {
	a := &app{}
	var project string
	root := &cobra.Command{
		Use:   "agyh [search words]",
		Short: "Search, organize, resume and remote-control your coding-agent sessions",
		Long: `agyh indexes the local history of your coding agents (Antigravity, Claude Code,
Codex) into one searchable place, lets you group sessions into projects, resume
any of them, and approve agent actions from Telegram or WhatsApp.

Run without arguments for the interactive browser.`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.openSynced(cmd.Context(), false)
			if err != nil {
				return err
			}
			var workspaces []string
			if cfg, err := config.Load(); err == nil {
				workspaces = cfg.Workspaces
			}
			here := ""
			if wd, err := os.Getwd(); err == nil {
				home, _ := os.UserHomeDir()
				here = workspace.Root(wd, home)
			}
			res, err := tui.Run(cmd.Context(), st, tui.Options{Query: joinArgs(args), Project: project, Here: here,
				Remote: remoteStatus(cmd.Context()), Workspaces: workspaces})
			st.Close()
			if err != nil {
				return err
			}
			switch {
			case res.Resume != nil:
				return a.resume(*res.Resume)
			case res.New != nil:
				n := res.New
				return a.startSession(cmd.Context(), NewSession{Agent: n.Agent, Dir: n.Dir, Prompt: n.Prompt, Project: n.Project})
			}
			return nil
		},
	}
	root.PersistentFlags().StringVar(&a.dbPath, "db", store.DefaultPath(), "index database path")
	root.Flags().StringVarP(&project, "project", "p", "", "open the browser inside one project")
	root.AddCommand(
		a.lsCmd(), a.searchCmd(), a.showCmd(), a.resumeCmd(), a.newCmd(), a.indexCmd(), a.projectCmd(),
		a.digestCmd(), a.exportCmd(), a.limitsCmd(),
		a.hookCmd(), a.bridgeCmd(), a.connectCmd(), installHooksCmd(), sendCmd(), kitCmd(), a.syncCmd(), a.doctorCmd(), skillsCmd(), mcpCmd(),
	)
	return root
}

func (a *app) open() (*store.Store, error) { return store.Open(a.dbPath) }

// remoteStatus summarizes chat channels for the TUI footer ("" = none configured).
func remoteStatus(ctx context.Context) string {
	cfg, err := config.Load()
	if err != nil {
		return ""
	}
	var parts []string
	if cfg.Telegram.Token != "" && cfg.Telegram.ChatID != 0 {
		parts = append(parts, "telegram ✓")
	}
	if cfg.WhatsApp.Enabled {
		parts = append(parts, "whatsapp ✓")
	}
	if cfg.Sync.Enabled {
		parts = append(parts, "vault sync ✓")
	}
	if len(parts) == 0 {
		return ""
	}
	if cfg.Bridge.Secret != "" && bridge.NewClient(cfg).Available(ctx) {
		parts = append(parts, "bridge running")
	} else {
		parts = append(parts, "bridge stopped: run agyh bridge")
	}
	return strings.Join(parts, " · ")
}

// openSynced opens the index and brings it up to date (fast: only changed files are parsed).
func (a *app) openSynced(ctx context.Context, full bool) (*store.Store, error) {
	st, err := a.open()
	if err != nil {
		return nil, err
	}
	if _, err := index.Sync(ctx, st, source.All(), full); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "agyh: index warning:", err)
	}
	// Sessions started with `agyh new --project` join their project once indexed.
	if _, err := st.ResolvePending(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "agyh: project warning:", err)
	}
	return st, nil
}
