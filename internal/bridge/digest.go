package bridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/source"
	vaultsync "github.com/EliasOlie/agyh/internal/sync"
)

func (b *Bridge) machineTag() string {
	if b.cfg == nil {
		return ""
	}
	if b.cfg.Bridge.Machine == "" && !b.cfg.Sync.Enabled {
		return ""
	}
	name := strings.TrimSpace(b.cfg.MachineName())
	if name == "" {
		return ""
	}
	return "💻 " + name
}

func (b *Bridge) digestCmd(ctx context.Context, m Markup, rest string) string {
	days := 1
	if rest != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && n > 0 && n <= 90 {
			days = n
		}
	}
	since := time.Now().AddDate(0, 0, -days)
	rep, err := b.store.Digest(ctx, since)
	if err != nil {
		return "Error: " + m.Escape(err.Error())
	}
	label := fmt.Sprintf("last %d day(s)", days)
	if days == 1 {
		label = "last 24h"
	} else if days == 7 {
		label = "last 7 days"
	}
	if rep.TotalSessions == 0 {
		return fmt.Sprintf("📊 Digest (%s): no sessions found.", label)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "📊 %s (%s)\n%d sessions · %d messages",
		m.Bold("Digest"), label, rep.TotalSessions, rep.TotalMessages)
	agents := make([]string, 0, len(rep.ByAgent))
	for a := range rep.ByAgent {
		agents = append(agents, a)
	}
	slices.Sort(agents)
	var byA []string
	for _, a := range agents {
		byA = append(byA, fmt.Sprintf("%s %s: %d", agentEmoji(a), a, rep.ByAgent[a]))
	}
	if len(byA) > 0 {
		sb.WriteString("\n" + strings.Join(byA, " · "))
	}
	for _, g := range rep.Groups {
		fmt.Fprintf(&sb, "\n\n%s (%d sessões, %d msgs)", m.Bold(m.Escape(g.Project)), len(g.Sessions), g.Messages)
		limit := min(len(g.Sessions), 5)
		for _, h := range g.Sessions[:limit] {
			fmt.Fprintf(&sb, "\n• %s %s %s", m.Code(h.ShortID()), agentEmoji(h.Agent), m.Escape(model.Truncate(h.Title, 65)))
		}
		if len(g.Sessions) > limit {
			fmt.Fprintf(&sb, "\n  … +%d more", len(g.Sessions)-limit)
		}
	}
	return sb.String()
}

func (b *Bridge) exportCmd(ctx context.Context, m Markup, rest string) string {
	ref := strings.TrimSpace(rest)
	if ref == "" {
		return "Usage / Uso: /export <id>"
	}
	sess, err := b.resolve(ctx, ref)
	if err != nil {
		return m.Escape(err.Error())
	}
	full, msgs, err := source.LoadSessionOrArchive(ctx, sess)
	if err != nil {
		return "Error loading session: " + m.Escape(err.Error())
	}
	if full.Title == "" {
		full.Title = sess.Title
	}
	if full.Workspace == "" {
		full.Workspace = sess.Workspace
	}
	md := source.RenderMarkdown(full, msgs)
	tmpDir, err := os.MkdirTemp("", "agyh-export-*")
	if err != nil {
		return "Error: " + m.Escape(err.Error())
	}
	defer os.RemoveAll(tmpDir)
	fileName := fmt.Sprintf("%s-%s.md", sess.Agent, sess.ShortID())
	path := filepath.Join(tmpDir, fileName)
	if err := os.WriteFile(path, []byte(md), 0o600); err != nil {
		return "Error: " + m.Escape(err.Error())
	}
	results := b.SendFiles(ctx, FileRequest{
		Paths:     []string{path},
		Caption:   fmt.Sprintf("📝 %s (%s) · %d messages", model.Truncate(full.Title, 80), sess.ShortID(), len(msgs)),
		Ephemeral: true,
	})
	if len(results) > 0 && results[0].Error != "" {
		return "Error sending export: " + m.Escape(results[0].Error)
	}
	return ""
}

func (b *Bridge) machinesCmd(ctx context.Context, m Markup) string {
	var sb strings.Builder
	sb.WriteString(m.Bold("Machines / Máquinas") + "\n")
	fmt.Fprintf(&sb, "\n• 💻 %s (this bridge · %s)", m.Bold(m.Escape(b.cfg.MachineName())), m.Code(b.cfg.Bridge.Addr))
	if b.cfg.Sync.Enabled {
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if eng, err := vaultsync.NewEngine(b.cfg.Sync, b.store); err == nil {
			if st, err := eng.Status(sctx); err == nil && len(st.KitMachines) > 0 {
				sb.WriteString("\n\n" + m.Bold("Cloud Vault snapshots"))
				for _, mach := range st.KitMachines {
					fmt.Fprintf(&sb, "\n• %s — %d skills, %d MCP, %d files (%s)",
						m.Code(mach.Name), mach.Skills, mach.MCP, mach.Files, Ago(mach.UpdatedAt))
				}
			}
		}
	}
	return sb.String()
}

// FileCleaner is an optional Channel extension that can bulk-delete bot file
// messages sent within the platform's deletion window (48h on Telegram).
type FileCleaner interface {
	CleanFiles(ctx context.Context) (deleted, failed int)
}

func (b *Bridge) cleanCmd(ctx context.Context, _ Markup) string {
	totalDel, totalFail := 0, 0
	found := false
	for _, c := range b.Channels() {
		if fc, ok := c.(FileCleaner); ok {
			found = true
			d, f := fc.CleanFiles(ctx)
			totalDel += d
			totalFail += f
		}
	}
	if !found {
		return "No connected channel supports file cleanup."
	}
	if totalDel == 0 && totalFail == 0 {
		return "✨ Nenhum arquivo recente (< 48h) para apagar no chat."
	}
	if totalFail > 0 {
		return fmt.Sprintf("🧹 %d arquivo(s) apagado(s) do chat (%d não puderam ser removidos — limite de 48h ou já apagados).", totalDel, totalFail)
	}
	return fmt.Sprintf("🧹 %d arquivo(s) apagado(s) do chat.", totalDel)
}
