package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/EliasOlie/agyh/internal/bridge"
	"github.com/EliasOlie/agyh/internal/config"
	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/source"
)

func (a *app) digestCmd() *cobra.Command {
	var (
		days int
		send bool
	)
	cmd := &cobra.Command{
		Use:   "digest",
		Short: "Summarize recent sessions across all agents by project",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if days <= 0 {
				days = 1
			}
			st, err := a.openSynced(cmd.Context(), false)
			if err != nil {
				return err
			}
			defer st.Close()
			rep, err := st.Digest(cmd.Context(), time.Now().AddDate(0, 0, -days))
			if err != nil {
				return err
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "# agyh digest (last %d day(s))\n\n", days)
			fmt.Fprintf(&sb, "**%d sessions** · **%d messages**\n", rep.TotalSessions, rep.TotalMessages)
			agents := make([]string, 0, len(rep.ByAgent))
			for ag := range rep.ByAgent {
				agents = append(agents, ag)
			}
			slices.Sort(agents)
			for _, ag := range agents {
				fmt.Fprintf(&sb, "- `%s`: %d\n", ag, rep.ByAgent[ag])
			}
			for _, g := range rep.Groups {
				fmt.Fprintf(&sb, "\n## %s (%d sessions, %d messages)\n", g.Project, len(g.Sessions), g.Messages)
				for _, h := range g.Sessions {
					fmt.Fprintf(&sb, "- `%s` [%s] %s (%s)\n", h.ShortID(), h.Agent, model.Truncate(h.Title, 90), bridge.Ago(h.UpdatedAt))
				}
			}
			out := sb.String()
			if send {
				cfg, err := config.Load()
				if err != nil {
					return err
				}
				if err := bridge.NewClient(cfg).Notify(cmd.Context(), out, true); err != nil {
					return fmt.Errorf("send digest to bridge: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), "✓ Digest sent to phone")
				return nil
			}
			fmt.Fprint(cmd.OutOrStdout(), out)
			return nil
		},
	}
	cmd.Flags().IntVarP(&days, "days", "d", 1, "number of days to summarize (e.g. 1 for daily, 7 for weekly)")
	cmd.Flags().BoolVar(&send, "send", false, "also send the digest to Telegram/WhatsApp via the running bridge")
	return cmd
}

func (a *app) exportCmd() *cobra.Command {
	var (
		outPath string
		send    bool
	)
	cmd := &cobra.Command{
		Use:   "export <id>",
		Short: "Export a session transcript as clean Markdown",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.openSynced(cmd.Context(), false)
			if err != nil {
				return err
			}
			defer st.Close()
			sess, err := st.Resolve(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			full, msgs, err := source.LoadSessionOrArchive(cmd.Context(), sess)
			if err != nil {
				return err
			}
			if full.Title == "" {
				full.Title = sess.Title
			}
			if full.Workspace == "" {
				full.Workspace = sess.Workspace
			}
			md := source.RenderMarkdown(full, msgs)
			if outPath != "" {
				if err := os.WriteFile(outPath, []byte(md), 0o600); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "✓ Exported %s (%d messages) to %s\n", sess.ShortID(), len(msgs), outPath)
			} else if !send {
				fmt.Fprint(cmd.OutOrStdout(), md)
			}
			if send {
				target := outPath
				if target == "" {
					tmpDir, err := os.MkdirTemp("", "agyh-export-*")
					if err != nil {
						return err
					}
					defer os.RemoveAll(tmpDir)
					target = filepath.Join(tmpDir, fmt.Sprintf("%s-%s.md", sess.Agent, sess.ShortID()))
					if err := os.WriteFile(target, []byte(md), 0o600); err != nil {
						return err
					}
				}
				cfg, err := config.Load()
				if err != nil {
					return err
				}
				results, err := bridge.NewClient(cfg).SendFiles(cmd.Context(), bridge.FileRequest{
					Paths:   []string{target},
					Caption: fmt.Sprintf("📝 %s (%s) · %d messages", model.Truncate(full.Title, 80), sess.ShortID(), len(msgs)),
				})
				if err != nil {
					return err
				}
				if len(results) > 0 && results[0].Error != "" {
					return fmt.Errorf("bridge: %s", results[0].Error)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "✓ Sent %s to phone\n", filepath.Base(target))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "write Markdown to a file instead of stdout")
	cmd.Flags().BoolVar(&send, "send", false, "send the exported Markdown file to your phone via the bridge")
	return cmd
}
