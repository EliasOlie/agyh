package bridge

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/EliasOlie/agyh/internal/limits"
)

const (
	limitsInterval = 15 * time.Minute // background refresh, for alerts and the hub
	limitsFresh    = time.Minute      // /limits reuses a reading this recent
	limitsCritical = 95
)

// readLimits returns the last reading if it is recent, else asks the agents.
func (b *Bridge) readLimits(ctx context.Context, maxAge time.Duration) []limits.Report {
	b.limitsMu.Lock()
	defer b.limitsMu.Unlock()
	if time.Since(b.limitsAt) > maxAge {
		b.limitsLast, b.limitsAt = b.limitsRead(ctx), time.Now()
	}
	return b.limitsLast
}

func cmdLimits(ctx context.Context, b *Bridge, m Markup, _ string) string {
	return RenderLimits(m, b.readLimits(ctx, limitsFresh), time.Now()) +
		"\n\nClaude: " + m.Code("/rate-limit-options") + " mostra as saídas / shows your options."
}

// RenderLimits lists what is left of each window.
func RenderLimits(m Markup, reports []limits.Report, now time.Time) string {
	if len(reports) == 0 {
		return "No supported agent found (claude, agy). / Nenhum agente encontrado."
	}
	var sb strings.Builder
	sb.WriteString(m.Bold("Limites / Limits"))
	for _, r := range reports {
		fmt.Fprintf(&sb, "\n\n%s %s", agentEmoji(r.Agent), m.Bold(r.Agent))
		if r.Err != "" {
			sb.WriteString("\n⚠️ não consegui ler / " + m.Escape(r.Err))
		}
		for _, w := range r.Windows {
			fmt.Fprintf(&sb, "\n%s %d%% livre / left · %s%s", limitDot(w.UsedPercent), 100-w.UsedPercent,
				m.Escape(w.Name), m.Escape(resetPhrase(w, now)))
		}
	}
	return sb.String()
}

func limitDot(used int) string {
	switch {
	case used >= limitsCritical:
		return "🔴"
	case used >= 80:
		return "🟡"
	}
	return "🟢"
}

func resetPhrase(w limits.Window, now time.Time) string {
	if w.ResetsAt.IsZero() {
		if w.ResetText == "" {
			return ""
		}
		return " · ↻ " + w.ResetText
	}
	left := max(w.ResetsAt.Sub(now), 0).Round(time.Minute)
	in := fmt.Sprintf("%dh%02d", int(left.Hours()), int(left.Minutes())%60)
	if left >= 24*time.Hour {
		in = fmt.Sprintf("%dd %dh", int(left.Hours())/24, int(left.Hours())%24)
	}
	return fmt.Sprintf(" · ↻ %s (%s)", w.ResetsAt.In(now.Location()).Format("02/01 15:04"), in)
}

// limitAlerts compares a reading with the levels already announced (0, warn or
// critical, by window) and returns what is new. A window that was announced
// and is low again has renewed. Failed readings change nothing.
func limitAlerts(level map[string]int, reports []limits.Report, warn int) (alerts []string) {
	for _, r := range reports {
		for _, w := range r.Windows {
			key := r.Agent + " · " + w.Name
			now := 0
			switch {
			case w.UsedPercent >= max(limitsCritical, warn):
				now = 2
			case w.UsedPercent >= warn:
				now = 1
			}
			switch was := level[key]; {
			case now > was:
				alerts = append(alerts, fmt.Sprintf("⚠️ %s: %d%% usado / used", key, w.UsedPercent))
				level[key] = now
			case now == 0 && was > 0:
				alerts = append(alerts, fmt.Sprintf("✅ %s: renovado / renewed", key))
				level[key] = 0
			}
		}
	}
	return alerts
}

// watchLimits keeps the reading fresh and, with alerts on, tells the phone
// when a window is running out and when it renews.
func (b *Bridge) watchLimits(ctx context.Context) {
	level := map[string]int{}
	t := time.NewTicker(limitsInterval)
	defer t.Stop()
	for {
		reports := b.readLimits(ctx, limitsFresh)
		if ctx.Err() != nil {
			return
		}
		if b.cfg.Limits.Alerts {
			if alerts := limitAlerts(level, reports, b.cfg.Limits.Warn()); len(alerts) > 0 {
				sctx := ctx
				if InQuietHours(b.cfg.Bridge.QuietHours, time.Now()) {
					sctx = WithSilent(ctx)
				}
				b.Broadcast(sctx, func(m Markup) string {
					return m.Escape(strings.Join(alerts, "\n")) + "\n\n" + RenderLimits(m, reports, time.Now())
				})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
