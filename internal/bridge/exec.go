package bridge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EliasOlie/agyh/internal/chatfmt"
	"github.com/EliasOlie/agyh/internal/model"
)

const tailBufferLimit = 16 * 1024

// tailBuffer is a concurrency-safe rolling byte buffer for live /tail output.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailBufferLimit {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-tailBufferLimit:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) Tail(n int) string {
	t.mu.Lock()
	s := string(t.buf)
	t.mu.Unlock()
	return tail(s, n)
}

type activeRun struct {
	ID        string
	Kind      string // "new" or "reply"
	Agent     string
	SessionID string
	Dir       string
	Title     string
	StartedAt time.Time
	env       []string // extra environment, see withRunEnv
	cancel    context.CancelFunc
	out       *tailBuffer
}

func (b *Bridge) registerRun(r *activeRun) {
	b.runsMu.Lock()
	if b.runs == nil {
		b.runs = make(map[string]*activeRun)
	}
	b.runs[r.ID] = r
	b.runsMu.Unlock()
}

func (b *Bridge) unregisterRun(id string) {
	b.runsMu.Lock()
	delete(b.runs, id)
	b.runsMu.Unlock()
}

func (b *Bridge) snapshotRuns() []*activeRun {
	b.runsMu.Lock()
	out := make([]*activeRun, 0, len(b.runs))
	for _, r := range b.runs {
		out = append(out, r)
	}
	b.runsMu.Unlock()
	slices.SortFunc(out, func(a, b *activeRun) int {
		if a.StartedAt.Before(b.StartedAt) {
			return -1
		}
		if a.StartedAt.After(b.StartedAt) {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (b *Bridge) findRun(ref string) (*activeRun, error) {
	ref = strings.TrimSpace(ref)
	runs := b.snapshotRuns()
	if ref == "" {
		if len(runs) == 1 {
			return runs[0], nil
		}
		return nil, nil
	}
	var matches []*activeRun
	for _, r := range runs {
		if r.ID == ref || r.SessionID == ref {
			return r, nil
		}
		if strings.HasPrefix(r.ID, ref) || (r.SessionID != "" && strings.HasPrefix(r.SessionID, ref)) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("ambiguous id %q (%d running tasks)", ref, len(matches))
	}
	return nil, nil
}

func (b *Bridge) nextRunID(prefix string) string {
	n := b.runSeq.Add(1)
	return fmt.Sprintf("%s%d", prefix, n)
}

// running lists active background runs and queued follow-ups.
func (b *Bridge) running(m Markup) string {
	runs := b.snapshotRuns()
	queued := b.QueuedFollowups()
	if len(runs) == 0 && len(queued) == 0 {
		return "No tasks running or queued. / Nenhuma tarefa em execução ou na fila."
	}
	var sb strings.Builder
	if len(runs) > 0 {
		sb.WriteString(m.Bold("Running tasks / Tarefas em execução") + "\n")
		for _, r := range runs {
			elapsed := time.Since(r.StartedAt).Round(time.Second)
			fmt.Fprintf(&sb, "\n• %s %s %s · %s · %s",
				m.Code(r.ID), agentEmoji(r.Agent), m.Bold(r.Agent), m.Code(shortWS(r.Dir)), elapsed)
			if r.Title != "" {
				sb.WriteString("\n  " + m.Escape(model.Truncate(r.Title, 80)))
			}
		}
		sb.WriteString("\n\nUse /tail <id> or /cancel <id>.")
	}
	if len(queued) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(m.Bold("Queued follow-ups / Na fila (PC ocupado)") + "\n")
		for _, q := range queued {
			short := model.Session{ID: q.SessionID}.ShortID()
			preview := model.Truncate(strings.Join(q.Messages, " | "), 80)
			fmt.Fprintf(&sb, "\n• %s [%s] (%d msg): %s", m.Code(short), q.Agent, len(q.Messages), m.Escape(preview))
		}
		sb.WriteString("\n\nUse /cancel <id> to drop from queue.")
	}
	return sb.String()
}

// cancelTask cancels an active background run or drops a queued follow-up.
func (b *Bridge) cancelTask(m Markup, ref string) string {
	ref = strings.TrimSpace(ref)
	r, err := b.findRun(ref)
	if err != nil {
		return m.Escape(err.Error())
	}
	if r != nil {
		r.cancel()
		return fmt.Sprintf("🛑 Cancelando %s %s (%s) em %s…",
			agentEmoji(r.Agent), m.Bold(r.Agent), m.Code(r.ID), m.Code(shortWS(r.Dir)))
	}
	if ref != "" {
		if q, ok := b.CancelFollowup(ref); ok {
			short := model.Session{ID: q.SessionID}.ShortID()
			return fmt.Sprintf("🗑️ Follow-up removido da fila para %s (%s, %d msg).",
				m.Bold(q.Agent), m.Code(short), len(q.Messages))
		}
		return fmt.Sprintf("No running task or queued follow-up matches %s. See /running.", m.Code(ref))
	}
	// No ref given and not a single running task: check if there's a single queued follow-up.
	if queued := b.QueuedFollowups(); len(queued) == 1 {
		q, _ := b.CancelFollowup(queued[0].SessionID)
		short := model.Session{ID: q.SessionID}.ShortID()
		return fmt.Sprintf("🗑️ Follow-up removido da fila para %s (%s, %d msg).",
			m.Bold(q.Agent), m.Code(short), len(q.Messages))
	}
	return "Usage / Uso: /cancel <id> (see /running / veja /running)"
}

// tailTask returns the latest live output of a running background task.
func (b *Bridge) tailTask(m Markup, ref string) string {
	r, err := b.findRun(ref)
	if err != nil {
		return m.Escape(err.Error())
	}
	if r == nil {
		if strings.TrimSpace(ref) == "" {
			return "Usage / Uso: /tail <id> (see /running / veja /running)"
		}
		return fmt.Sprintf("No running task matches %s. See /running.", m.Code(ref))
	}
	elapsed := time.Since(r.StartedAt).Round(time.Second)
	header := fmt.Sprintf("📟 %s %s (%s) · %s · %s",
		agentEmoji(r.Agent), m.Bold(r.Agent), m.Code(r.ID), m.Code(shortWS(r.Dir)), elapsed)
	snippet := r.out.Tail(2000)
	if snippet == "" {
		return header + "\n\n_(sem saída ainda)_"
	}
	return header + "\n\n" + m.Pre(snippet, "")
}

// newSession parses "/new [agent] [@workspace] <prompt>" and starts a runner in the background.
func (b *Bridge) newSession(ctx context.Context, m Markup, rest string) string {
	f := strings.Fields(rest)
	agent := ""
	if len(f) > 0 {
		if b.hasRunner(f[0]) {
			agent, f = f[0], f[1:]
		}
	}
	if agent == "" {
		agent = b.defaultRunner()
	}
	if agent == "" {
		return "No runner configured. Add one under \"runners\" in the config."
	}
	dir := ""
	if len(f) > 0 && strings.HasPrefix(f[0], "@") {
		ws, err := b.workspace(strings.TrimPrefix(f[0], "@"))
		if err != nil {
			return m.Escape(err.Error())
		}
		dir, f = ws, f[1:]
	}
	if dir == "" {
		if len(b.cfg.Workspaces) > 0 {
			dir = b.cfg.Workspaces[0]
		} else {
			dir, _ = os.UserHomeDir()
		}
	}
	prompt := strings.Join(f, " ")
	if prompt == "" {
		return "Usage: /new [agent] [@workspace] <prompt>"
	}
	attached := b.attached.take()
	argv := runnerArgv(b.cfg.Runners[agent], prompt, attached)
	if err := b.store.RememberPrompt(ctx, agent, formatFollowupPrompt(prompt, attached)); err != nil {
		b.log.Warn("remember prompt", "err", err)
	}
	runID := b.nextRunID("n")
	b.launchTrackedRun(activeRun{
		ID:        runID,
		Kind:      "new",
		Agent:     agent,
		Dir:       dir,
		Title:     model.Truncate(prompt, 100),
		StartedAt: time.Now(),
	}, argv, false, func(out string, err error, runCtx context.Context, took, timeout time.Duration) {
		b.broadcastRun(agent, dir, out, err, runCtx, took, timeout)
	})
	with := ""
	if len(attached) > 0 {
		with = fmt.Sprintf(" with %d file(s) from your phone", len(attached))
	}
	return fmt.Sprintf("🚀 Started %s (%s) in %s%s. I'll send the result here.",
		m.Bold(agent), m.Code(runID), m.Escape(shortWS(dir)), with)
}

// broadcastRun tells every channel how a new session ended.
func (b *Bridge) broadcastRun(agent, dir, out string, err error, runCtx context.Context, took, timeout time.Duration) {
	b.Broadcast(context.Background(), func(m Markup) string {
		status := "✅ " + agentEmoji(agent) + " " + m.Bold(agent)
		if err != nil {
			switch {
			case errors.Is(runCtx.Err(), context.Canceled):
				status = "🛑 " + agentEmoji(agent) + " " + m.Bold(agent) + " cancelada"
			case errors.Is(runCtx.Err(), context.DeadlineExceeded):
				status = fmt.Sprintf("⏱️ %s %s encerrada (%s)", agentEmoji(agent), m.Bold(agent), formatDurationShort(timeout))
			default:
				status = "❌ " + agentEmoji(agent) + " " + m.Bold(agent) + " falhou: " + m.Escape(err.Error())
			}
		}
		header := fmt.Sprintf("%s · %s · %s", status, m.Code(shortFolder(dir)), took)
		if tag := b.machineTag(); tag != "" {
			header = tag + " · " + header
		}
		body, _ := renderCollapsibleBody(m, out, 800, 3400)
		if body == "" {
			return header
		}
		return header + "\n\n" + body
	})
}

// replySession parses "/reply <id> <prompt>" (or a Telegram swipe-reply on a
// session notification) and sends a follow-up to the existing session.
func (b *Bridge) replySession(ctx context.Context, m Markup, rest string) string {
	ref, prompt, ok := strings.Cut(strings.TrimSpace(rest), " ")
	prompt = strings.TrimSpace(prompt)
	if !ok || ref == "" || prompt == "" {
		return "Usage / Uso: /reply <id> <prompt> (or reply directly to a session message / ou responda direto na mensagem da sessão)"
	}
	sess, err := b.resolve(ctx, ref)
	if err != nil {
		return m.Escape(err.Error())
	}
	attached := b.attached.take()
	fullPrompt := formatFollowupPrompt(prompt, attached)
	argv, err := followupArgv(sess, prompt, attached)
	if err != nil {
		return m.Escape(err.Error())
	}
	shortID := sess.ShortID()
	badge := agentEmoji(sess.Agent)
	with := ""
	if len(attached) > 0 {
		with = fmt.Sprintf(" (+%d arquivo(s))", len(attached))
	}

	var live LiveSession
	openOnPC := false
	if b.liveSession != nil {
		live, openOnPC = b.liveSession(sess.Agent, sess.ID)
	}
	if openOnPC && live.Busy() && sess.Agent == "claude" {
		if err := b.EnqueueFollowup(sess.Agent, sess.ID, fullPrompt); err != nil {
			return "Error: " + m.Escape(err.Error())
		}
		return fmt.Sprintf("📥 %s %s (%s) está trabalhando no PC (PID %d). Mensagem na fila — será entregue assim que a tarefa atual terminar, e eu aviso aqui%s.",
			badge, m.Bold(sess.Agent), m.Code(shortID), live.PID, with)
	}

	dir := b.continueSession(sess, argv)
	msg := fmt.Sprintf("↩️ Enviado para %s %s (%s) em %s%s…",
		badge, m.Bold(sess.Agent), m.Code(shortID), m.Code(shortWS(dir)), with)
	if openOnPC && live.Busy() {
		msg += fmt.Sprintf("\n⚠️ Sessão parece estar ativa no PC (PID %d) — executando em paralelo (sem fila de Stop hook para %s).", live.PID, sess.Agent)
	} else if openOnPC {
		msg += fmt.Sprintf("\n⚠️ Sessão ainda está aberta no PC (parada, PID %d) — rodando em paralelo.", live.PID)
	}
	return msg
}

// continueSession runs a follow-up headlessly and reports the answer. It
// returns the directory it runs in.
func (b *Bridge) continueSession(sess model.Session, argv []string) string {
	dir := sess.Workspace
	if dir != "" {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			dir = ""
		}
	}
	if dir == "" {
		if len(b.cfg.Workspaces) > 0 {
			dir = b.cfg.Workspaces[0]
		} else {
			dir, _ = os.UserHomeDir()
		}
	}
	shortID, badge := sess.ShortID(), agentEmoji(sess.Agent)
	runID := shortID
	if existing, _ := b.findRun(runID); existing != nil {
		runID = b.nextRunID("r")
	}
	b.launchTrackedRun(activeRun{
		ID:        runID,
		Kind:      "reply",
		Agent:     sess.Agent,
		SessionID: sess.ID,
		Dir:       dir,
		Title:     sess.Title,
		StartedAt: time.Now(),
	}, argv, true, func(out string, err error, runCtx context.Context, took, timeout time.Duration) {
		b.BroadcastButtons(context.Background(), func(m Markup) (string, [][]InlineButton) {
			header := fmt.Sprintf("✅ %s %s · %s · %s", badge, m.Bold(sess.Agent), m.Code(shortFolder(dir)), took)
			if err != nil {
				switch {
				case errors.Is(runCtx.Err(), context.Canceled):
					header = fmt.Sprintf("🛑 %s %s cancelada · %s · %s", badge, m.Bold(sess.Agent), m.Code(shortFolder(dir)), took)
				case errors.Is(runCtx.Err(), context.DeadlineExceeded):
					header = fmt.Sprintf("⏱️ %s %s encerrada após limite de %s · %s · %s",
						badge, m.Bold(sess.Agent), formatDurationShort(timeout), m.Code(shortFolder(dir)), took)
				default:
					header = fmt.Sprintf("❌ %s %s falhou · %s · %s\n%s", badge, m.Bold(sess.Agent), m.Code(shortFolder(dir)), took, m.Escape(err.Error()))
				}
			}
			if tag := b.machineTag(); tag != "" {
				header = tag + " · " + header
			}
			var sb strings.Builder
			sb.WriteString(header)
			if sess.Title != "" {
				sb.WriteString(" · " + m.Escape(model.Truncate(sess.Title, 70)))
			}
			body, truncated := renderCollapsibleBody(m, out, 800, 3300)
			if body != "" {
				sb.WriteString("\n\n" + body)
			}
			sb.WriteString("\n\n↩️ " + m.Code("agyh resume "+shortID))
			var rows [][]InlineButton
			if truncated {
				rows = [][]InlineButton{{
					{Text: "📝 Baixar .md", Data: "cmd:/export " + shortID},
				}}
			}
			return sb.String(), rows
		})
	})
	return dir
}

func (b *Bridge) launchTrackedRun(
	meta activeRun,
	argv []string,
	kickSync bool,
	onFinish func(out string, err error, runCtx context.Context, took, timeout time.Duration),
) {
	timeout, warnBefore, heartbeat := b.runLimits()
	runCtx, cancel := context.WithTimeout(withRunEnv(context.Background(), meta.env), timeout)
	run := &activeRun{
		ID:        meta.ID,
		Kind:      meta.Kind,
		Agent:     meta.Agent,
		SessionID: meta.SessionID,
		Dir:       meta.Dir,
		Title:     meta.Title,
		StartedAt: meta.StartedAt,
		cancel:    cancel,
		out:       &tailBuffer{},
	}
	b.registerRun(run)
	go func() {
		defer cancel()
		defer b.unregisterRun(run.ID)

		if warnBefore > 0 && timeout > warnBefore {
			warnTimer := time.AfterFunc(timeout-warnBefore, func() {
				b.Broadcast(context.Background(), func(m Markup) string {
					return fmt.Sprintf("⏳ %s %s (%s) em %s está perto do limite de %s e será encerrada em %s se não terminar.",
						agentEmoji(run.Agent), m.Bold(run.Agent), m.Code(run.ID), m.Code(shortWS(run.Dir)),
						formatDurationShort(timeout), formatDurationShort(warnBefore))
				})
			})
			defer warnTimer.Stop()
		}

		stopHB := make(chan struct{})
		if heartbeat > 0 {
			go func() {
				ticker := time.NewTicker(heartbeat)
				defer ticker.Stop()
				for {
					select {
					case <-ticker.C:
						elapsed := time.Since(run.StartedAt).Round(time.Second)
						snippet := run.out.Tail(400)
						hbCtx := context.Background()
						if InQuietHours(b.cfg.Bridge.QuietHours, time.Now()) {
							hbCtx = WithSilent(hbCtx)
						}
						b.BroadcastButtons(hbCtx, func(m Markup) (string, [][]InlineButton) {
							prefix := ""
							if tag := b.machineTag(); tag != "" {
								prefix = tag + " · "
							}
							msg := fmt.Sprintf("⏱️ %s%s %s (%s) ainda rodando há %s em %s · /tail %s · /cancel %s",
								prefix, agentEmoji(run.Agent), m.Bold(run.Agent), m.Code(run.ID), elapsed, m.Code(shortWS(run.Dir)), run.ID, run.ID)
							if snippet != "" {
								msg += "\n\n" + m.Pre(snippet, "")
							}
							rows := [][]InlineButton{{
								{Text: "📟 Tail", Data: "cmd:/tail " + run.ID},
								{Text: "🛑 Cancel", Data: "cmd:/cancel " + run.ID},
							}}
							return msg, rows
						})
					case <-stopHB:
						return
					case <-runCtx.Done():
						return
					}
				}
			}()
		}

		var (
			out string
			err error
		)
		if sr, ok := b.runner.(StreamRunner); ok {
			out, err = sr.RunStream(runCtx, run.Dir, argv, run.out)
		} else {
			out, err = b.runner.Run(runCtx, run.Dir, argv)
		}
		close(stopHB)
		took := time.Since(run.StartedAt).Round(time.Second)
		if kickSync {
			b.kickSync()
		}
		onFinish(out, err, runCtx, took, timeout)
	}()
}

func (b *Bridge) runLimits() (timeout, warnBefore, heartbeat time.Duration) {
	timeout = b.runTimeout
	if timeout <= 0 {
		timeout = 3 * time.Hour
	}
	warnBefore = b.runWarnBefore
	if warnBefore < 0 {
		warnBefore = 0
	}
	heartbeat = b.runHeartbeat
	if heartbeat < 0 {
		heartbeat = 0
	}
	return timeout, warnBefore, heartbeat
}

func formatDurationShort(d time.Duration) string {
	if d >= time.Hour && d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dmin", int(d/time.Minute))
	}
	return d.Round(time.Second).String()
}

func formatFollowupPrompt(prompt string, paths []string) string {
	if len(paths) == 0 {
		return prompt
	}
	prompt += "\n\nFiles I sent from my phone (read them from these paths):"
	for _, p := range paths {
		prompt += "\n- " + p
	}
	return prompt
}

func agentEmoji(agent string) string {
	switch agent {
	case "claude":
		return "🟣"
	case "agy":
		return "⚡"
	case "codex":
		return "🟢"
	default:
		return "🤖"
	}
}

func followupArgv(sess model.Session, prompt string, paths []string) ([]string, error) {
	prompt = formatFollowupPrompt(prompt, paths)
	var argv []string
	switch sess.Agent {
	case "claude":
		argv = []string{"claude", "--resume", sess.ID, "--dangerously-skip-permissions", "-p", prompt}
	case "agy":
		argv = []string{"agy", "--conversation", sess.ID, "--dangerously-skip-permissions", "-p", prompt}
	case "codex":
		argv = []string{"codex", "exec", "resume", sess.ID, prompt}
	default:
		return nil, fmt.Errorf("follow-up is not supported for agent %q", sess.Agent)
	}
	if sess.Agent == "claude" || sess.Agent == "agy" {
		seen := map[string]bool{}
		for _, p := range paths {
			if d := filepath.Dir(p); !seen[d] {
				seen[d] = true
				argv = append(argv, "--add-dir", d)
			}
		}
	}
	return argv, nil
}

func (b *Bridge) defaultRunner() string {
	if b.hasRunner("claude") {
		return "claude"
	}
	// Map order is random: pick the alphabetically first so /new is predictable.
	for _, name := range slices.Sorted(maps.Keys(b.cfg.Runners)) {
		if b.hasRunner(name) {
			return name
		}
	}
	return ""
}

// hasRunner: an agent with a non-empty runner (an empty list disables it).
func (b *Bridge) hasRunner(agent string) bool { return len(b.cfg.Runners[agent]) > 0 }

func expandRunner(tmpl []string, prompt string) []string {
	argv := make([]string, len(tmpl))
	for i, a := range tmpl {
		argv[i] = strings.ReplaceAll(a, "{prompt}", prompt)
	}
	return argv
}

func shortFolder(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "no workspace"
	}
	base := filepath.Base(p)
	if base == "" || base == "." || base == "/" {
		return shortWS(p)
	}
	return base
}

func renderCollapsibleBody(m Markup, raw string, visibleLimit, maxTotal int) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if _, isTG := m.(tgMarkup); isTG {
		return chatfmt.TelegramCollapsible(raw, visibleLimit, maxTotal)
	}
	truncated := len(raw) > maxTotal
	if truncated {
		raw = model.Truncate(raw, maxTotal)
	}
	return m.Markdown(raw), truncated
}

// renderNotificationMarkdown renders a Stop notification cleanly: keeps the
// header and resume footer outside the collapsible blockquote on Telegram.
func renderNotificationMarkdown(m Markup, md string) (string, bool) {
	if _, isTG := m.(tgMarkup); !isTG {
		return m.Markdown(md), false
	}
	footer := ""
	body := md
	if idx := strings.LastIndex(body, "\n\n↩️ "); idx > 0 {
		footer = body[idx+2:]
		body = body[:idx]
	}
	rendered, truncated := chatfmt.TelegramCollapsible(body, 850, 3400)
	if footer != "" {
		rendered += "\n\n" + chatfmt.Telegram(footer)
	}
	return rendered, truncated
}
