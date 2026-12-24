package bridge

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/EliasOlie/agyh/internal/config"
)

// CronMatch evaluates a standard 5-field cron expression ("min hour dom month dow")
// against t. Supports "*", "*/N", "N", "A-B", and comma-separated lists.
func CronMatch(expr string, t time.Time) (bool, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return false, fmt.Errorf("cron %q must have 5 fields", expr)
	}
	checks := []struct {
		spec     string
		val      int
		min, max int
		dow      bool
	}{
		{fields[0], t.Minute(), 0, 59, false},
		{fields[1], t.Hour(), 0, 23, false},
		{fields[2], t.Day(), 1, 31, false},
		{fields[3], int(t.Month()), 1, 12, false},
		{fields[4], int(t.Weekday()), 0, 7, true},
	}
	for _, c := range checks {
		ok, err := cronFieldMatch(c.spec, c.val, c.min, c.max, c.dow)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func cronFieldMatch(spec string, val, minV, maxV int, dow bool) (bool, error) {
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return false, fmt.Errorf("empty cron token in %q", spec)
		}
		base, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return false, fmt.Errorf("invalid cron step %q", part)
			}
			step = n
		}
		var lo, hi int
		if base == "*" {
			lo, hi = minV, maxV
			if dow {
				hi = 6
			}
		} else if a, b, isRange := strings.Cut(base, "-"); isRange {
			var err1, err2 error
			lo, err1 = strconv.Atoi(a)
			hi, err2 = strconv.Atoi(b)
			if err1 != nil || err2 != nil || lo < minV || hi > maxV || lo > hi {
				return false, fmt.Errorf("invalid cron range %q", part)
			}
		} else {
			n, err := strconv.Atoi(base)
			if err != nil || n < minV || n > maxV {
				return false, fmt.Errorf("invalid cron value %q", part)
			}
			lo, hi = n, n
		}
		// In cron, Sunday is both 0 and 7.
		checkVal := val
		if dow && checkVal == 0 && lo == 7 && hi == 7 {
			checkVal = 7
		}
		if checkVal >= lo && checkVal <= hi && (checkVal-lo)%step == 0 {
			return true, nil
		}
		if dow && val == 0 && lo <= 7 && 7 <= hi && (7-lo)%step == 0 {
			return true, nil
		}
	}
	return false, nil
}

// runScheduler checks configured schedules once per minute and launches matching tasks.
func (b *Bridge) runScheduler(ctx context.Context) {
	if len(b.cfg.Schedules) == 0 {
		return
	}
	lastMinute := ""
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			key := now.Format("2006-01-02 15:04")
			if key == lastMinute {
				continue
			}
			lastMinute = key
			for _, sc := range b.cfg.Schedules {
				if sc.Disabled || strings.TrimSpace(sc.Prompt) == "" {
					continue
				}
				ok, err := CronMatch(sc.Cron, now)
				if err != nil {
					b.log.Warn("invalid schedule cron", "name", sc.Name, "cron", sc.Cron, "err", err)
					continue
				}
				if ok {
					b.log.Info("running scheduled task", "name", sc.Name, "cron", sc.Cron)
					b.runScheduleNow(ctx, sc)
				}
			}
		}
	}
}

func (b *Bridge) runScheduleNow(ctx context.Context, sc config.Schedule) string {
	var parts []string
	if sc.Agent != "" {
		parts = append(parts, sc.Agent)
	}
	if sc.Workspace != "" {
		ws := sc.Workspace
		if !strings.HasPrefix(ws, "@") {
			ws = "@" + ws
		}
		parts = append(parts, ws)
	}
	parts = append(parts, sc.Prompt)
	return b.newSession(ctx, waMarkup{}, strings.Join(parts, " "))
}

func (b *Bridge) schedulesCmd(ctx context.Context, m Markup, rest string) string {
	f := strings.Fields(rest)
	if len(f) >= 2 && (f[0] == "run" || f[0] == "rodar") {
		name := strings.Join(f[1:], " ")
		for _, sc := range b.cfg.Schedules {
			if strings.EqualFold(sc.Name, name) {
				res := b.runScheduleNow(ctx, sc)
				return fmt.Sprintf("⏰ Agendamento %s disparado:\n%s", m.Bold(m.Escape(sc.Name)), res)
			}
		}
		return fmt.Sprintf("Schedule %s not found. See /schedules.", m.Code(name))
	}
	if len(b.cfg.Schedules) == 0 {
		return "No schedules configured. Add \"schedules\" to ~/.config/agyh/config.json."
	}
	var sb strings.Builder
	sb.WriteString(m.Bold("Schedules / Agendamentos") + "\n")
	for _, sc := range b.cfg.Schedules {
		state := "✅"
		if sc.Disabled {
			state = "⏸️"
		}
		agent := sc.Agent
		if agent == "" {
			agent = b.defaultRunner()
		}
		fmt.Fprintf(&sb, "\n%s %s · %s · %s", state, m.Bold(m.Escape(sc.Name)), m.Code(sc.Cron), m.Code(agent))
		if sc.Workspace != "" {
			sb.WriteString(" · @" + m.Escape(sc.Workspace))
		}
		sb.WriteString("\n   " + m.Escape(sc.Prompt))
	}
	sb.WriteString("\n\nRun now: /schedules run <name>")
	return sb.String()
}
