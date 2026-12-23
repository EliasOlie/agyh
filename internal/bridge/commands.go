package bridge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EliasOlie/agyh/internal/colors"
	"github.com/EliasOlie/agyh/internal/hook"
	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/policy"
	"github.com/EliasOlie/agyh/internal/store"
	vaultsync "github.com/EliasOlie/agyh/internal/sync"
)

// Command is one entry of Telegram's command menu.
type Command struct {
	Name, Args, Help string
}

// chatCommand is one chat command. names are advertised in /help and in
// Telegram's menu, so they must be Telegram-safe ([a-z0-9_], max 32);
// aliases are accepted but not advertised (accented spellings, synonyms).
type chatCommand struct {
	names   []string
	aliases []string
	args    string
	help    string
	run     func(ctx context.Context, b *Bridge, m Markup, rest string) string
}

// registry is the single source of truth for routing, /help and the Telegram
// menu. It is built in init because handlers (help) read it back.
var (
	registry []chatCommand
	byName   map[string]*chatCommand
	// Commands is Telegram's menu, one entry per advertised name.
	Commands []Command
)

func init() {
	registry = []chatCommand{
		{names: []string{"chats", "sessoes"}, aliases: []string{"history", "sessões", "historico", "histórico"},
			args: "[n]", help: "recent sessions / sessões recentes", run: cmdChats},
		{names: []string{"search", "buscar"}, aliases: []string{"pesquisar", "busca"},
			args: "<words>", help: "full-text search / busca em todo o histórico", run: cmdSearch},
		{names: []string{"show", "ver"}, aliases: []string{"exibir"},
			args: "<id>", help: "details and messages / detalhes e mensagens", run: cmdShow},
		{names: []string{"projects", "projetos"},
			help: "list projects / listar projetos", run: cmdProjects},
		{names: []string{"project", "projeto"},
			args: "<name>", help: "sessions saved in a project / sessões de um projeto", run: cmdProject},
		{names: []string{"save", "salvar"},
			args: "<id> <project> [note]", help: "save a session into a project / salvar sessão em um projeto", run: cmdSave},
		{names: []string{"new", "novo"}, aliases: []string{"run", "iniciar"},
			args: "[agent] [@workspace] <prompt>", help: "start a headless agent task / iniciar tarefa em background", run: cmdNew},
		{names: []string{"reply", "responder"}, aliases: []string{"r", "continuar", "continue", "followup", "follow"},
			args: "<id> <prompt>", help: "send a follow-up to a session / continuar uma sessão", run: cmdReply},
		{names: []string{"ws"}, aliases: []string{"cd", "workspaces"},
			help: "workspaces available to /new / workspaces disponíveis", run: cmdWorkspaces},
		{names: []string{"pending", "pendentes"}, aliases: []string{"fila"},
			help: "approvals waiting for you / aprovações aguardando", run: cmdPending},
		{names: []string{"auto"}, aliases: []string{"autonomo", "autônomo"},
			args: "[off <id>]", help: "sessions in autonomous mode / sessões em modo autônomo", run: cmdAuto},
		{names: []string{"get", "arquivo"}, aliases: []string{"baixar", "file"},
			args: "<path>", help: "send me a file from this machine / receber um arquivo desta máquina", run: cmdGet},
		{names: []string{"sync", "sincronizar"},
			help: "sync with the encrypted cloud vault / sincronizar com o vault", run: cmdSync},
		{names: []string{"help", "ajuda"},
			help: "command guide / guia de comandos", run: cmdHelp},
		// Telegram sends /start on first contact; it has its own menu entry built in.
		{aliases: []string{"start"}, run: cmdStart},
	}
	byName = map[string]*chatCommand{}
	Commands = nil
	for i := range registry {
		c := &registry[i]
		for _, n := range append(append([]string(nil), c.names...), c.aliases...) {
			if _, dup := byName[n]; dup {
				panic("bridge: duplicate chat command " + n)
			}
			byName[n] = c
		}
		for _, n := range c.names {
			Commands = append(Commands, Command{Name: n, Args: c.args, Help: c.help})
		}
	}
}

func cmdStart(_ context.Context, b *Bridge, m Markup, _ string) string { return b.onboarding(m) }
func cmdHelp(_ context.Context, b *Bridge, m Markup, _ string) string  { return b.help(m) }

func cmdChats(ctx context.Context, b *Bridge, m Markup, rest string) string {
	n := 8
	if v, err := strconv.Atoi(rest); err == nil && v > 0 && v <= 30 {
		n = v
	}
	hits, err := b.store.List(ctx, store.Filter{Limit: n})
	return b.listReply(m, "Recent sessions / Sessões recentes", hits, err)
}

func cmdSearch(ctx context.Context, b *Bridge, m Markup, rest string) string {
	if rest == "" {
		return "Usage / Uso: /search <words> ou /buscar <termos>"
	}
	hits, err := b.store.Search(ctx, rest, store.Filter{Limit: 8})
	return b.listReply(m, "Results for / Resultados para "+m.Bold(m.Escape(rest)), hits, err)
}

func cmdProject(ctx context.Context, b *Bridge, m Markup, rest string) string {
	if rest == "" {
		return "Usage / Uso: /project <name> ou /projeto <nome>"
	}
	hits, err := b.store.List(ctx, store.Filter{Project: rest, Limit: 20, IncludeSubs: true})
	return b.listReply(m, "Project / Projeto "+m.Bold(m.Escape(rest)), hits, err)
}

func cmdShow(ctx context.Context, b *Bridge, m Markup, rest string) string {
	return b.show(ctx, m, rest)
}
func cmdProjects(ctx context.Context, b *Bridge, m Markup, _ string) string {
	return b.projects(ctx, m)
}
func cmdSave(ctx context.Context, b *Bridge, m Markup, rest string) string {
	return b.save(ctx, m, rest)
}
func cmdNew(ctx context.Context, b *Bridge, m Markup, rest string) string {
	return b.newSession(ctx, m, rest)
}
func cmdReply(ctx context.Context, b *Bridge, m Markup, rest string) string {
	return b.replySession(ctx, m, rest)
}
func cmdWorkspaces(_ context.Context, b *Bridge, m Markup, _ string) string { return b.workspaces(m) }
func cmdPending(_ context.Context, b *Bridge, m Markup, _ string) string    { return b.pending(m) }
func cmdAuto(ctx context.Context, b *Bridge, m Markup, rest string) string {
	return b.auto(ctx, m, rest)
}
func cmdSync(ctx context.Context, b *Bridge, m Markup, _ string) string { return b.syncVault(ctx, m) }

// HandleText processes one inbound chat message and replies on the same channel.
func (b *Bridge) HandleText(ctx context.Context, ch Channel, text string) {
	reply := b.Execute(withOrigin(ctx, ch), ch.Markup(), ch.Name(), strings.TrimSpace(text))
	if reply == "" {
		return
	}
	if err := ch.Send(ctx, reply); err != nil {
		b.log.Warn("reply failed", "channel", ch.Name(), "err", err)
	}
}

// Execute runs a command and returns the reply text (empty for no reply).
func (b *Bridge) Execute(ctx context.Context, m Markup, origin, text string) string {
	if text == "" {
		return ""
	}
	// Text approvals ("y a1b2c3", "n", "a a1b2c3") for channels without buttons.
	if r, ok := b.textApproval(ctx, origin, text); ok {
		return r
	}
	if !strings.HasPrefix(text, "/") {
		return "Unknown message. Send /help for commands."
	}
	name, rest, _ := strings.Cut(text[1:], " ")
	name, _, _ = strings.Cut(name, "@") // Telegram appends @botname in groups
	rest = strings.TrimSpace(rest)

	if c, ok := byName[strings.ToLower(name)]; ok {
		return c.run(ctx, b, m, rest)
	}
	return "Unknown command /" + m.Escape(name) + ". Send /help or /ajuda."
}

// syncVault runs in the background and reports on every channel. It must not
// block: Telegram handles updates one at a time, so a long sync would hold
// approval button taps until it finished. Only one sync runs at a time.
func (b *Bridge) syncVault(_ context.Context, m Markup) string {
	if !b.cfg.Sync.Enabled {
		return "Cloud vault is not configured. Add \"sync\" to your config."
	}
	if !b.syncing.CompareAndSwap(false, true) {
		return "☁️ A sync is already running. / Já existe uma sincronização em andamento."
	}
	go func() {
		defer b.syncing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		res, err := b.vaultSync(ctx)
		b.Broadcast(context.Background(), func(m Markup) string {
			if err != nil {
				return "❌ Sync failed: " + m.Escape(err.Error())
			}
			msg := fmt.Sprintf("☁️ Synced with vault: %d uploaded, %d downloaded (%d total)",
				res.Uploaded, res.Downloaded, res.Total)
			if res.Kit != nil {
				msg += fmt.Sprintf("\n🧰 Kit: %d skills (%d new), %d agent files, %d MCP servers, %d plugins",
					res.Kit.Skills, res.Kit.NewSkills, res.Kit.Files, res.Kit.MCP, res.Kit.Plugins)
			}
			for _, w := range res.Warnings {
				msg += "\n⚠️ " + m.Escape(w)
			}
			return msg
		})
	}()
	return "☁️ Sync started. I'll report here when it finishes. / Sincronização iniciada."
}

// runVaultSync is the default vaultSync: one bidirectional sync of the configured vault.
func (b *Bridge) runVaultSync(ctx context.Context) (vaultsync.SyncResult, error) {
	engine, err := vaultsync.NewEngine(b.cfg.Sync, b.store)
	if err != nil {
		return vaultsync.SyncResult{}, err
	}
	return engine.Sync(ctx)
}

func (b *Bridge) listReply(m Markup, title string, hits []store.Hit, err error) string {
	if err != nil {
		return "Error: " + m.Escape(err.Error())
	}
	if len(hits) == 0 {
		return title + "\nNothing found."
	}
	var sb strings.Builder
	sb.WriteString(title + "\n")
	for i, h := range hits {
		fmt.Fprintf(&sb, "\n%d. %s %s\n   %s · %s · %s\n", i+1, m.Bold("["+h.Agent+"]"),
			m.Escape(model.Truncate(h.Title, 70)), m.Escape(shortWS(h.Workspace)), Ago(h.UpdatedAt), m.Code(h.ShortID()))
		if h.Snippet != "" {
			sb.WriteString("   " + m.Escape(model.Truncate(h.Snippet, 120)) + "\n")
		}
	}
	return sb.String()
}

func (b *Bridge) show(ctx context.Context, m Markup, ref string) string {
	if ref == "" {
		return "Usage: /show <id>"
	}
	sess, err := b.resolve(ctx, ref)
	if err != nil {
		return m.Escape(err.Error())
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %s\n%s · %s · %d messages\n", m.Bold("["+sess.Agent+"]"), m.Escape(sess.Title),
		m.Escape(shortWS(sess.Workspace)), Ago(sess.UpdatedAt), sess.Messages)
	if sess.Preview != "" {
		sb.WriteString("\n" + m.Markdown(model.Truncate(sess.Preview, 600)) + "\n")
	}
	fmt.Fprintf(&sb, "\nResume: %s", m.Code("agyh resume "+sess.ShortID()))
	return sb.String()
}

func (b *Bridge) projects(ctx context.Context, m Markup) string {
	ps, err := b.store.Projects(ctx)
	if err != nil {
		return "Error: " + m.Escape(err.Error())
	}
	if len(ps) == 0 {
		return "No projects yet. Save a session with /save <id> <project>."
	}
	var sb strings.Builder
	sb.WriteString(m.Bold("Projects") + "\n")
	for _, p := range ps {
		fmt.Fprintf(&sb, "\n%s %s — %d sessions", colors.For(p.Name, p.Color).Emoji, m.Code(p.Name), p.Sessions)
		if !p.LastActive.IsZero() {
			sb.WriteString(" · " + Ago(p.LastActive))
		}
	}
	return sb.String()
}

func (b *Bridge) save(ctx context.Context, m Markup, rest string) string {
	f := strings.Fields(rest)
	if len(f) < 2 {
		return "Usage: /save <id> <project> [note]"
	}
	sess, err := b.resolve(ctx, f[0])
	if err != nil {
		return m.Escape(err.Error())
	}
	note := strings.Join(f[2:], " ")
	var sim *store.ErrSimilarProject
	if err := b.store.CheckNewProject(ctx, f[1]); errors.As(err, &sim) {
		return fmt.Sprintf("Project %s looks like the existing %s. Use /save %s %s, or create %s from the terminal (agyh project new --force).",
			m.Code(f[1]), m.Code(sim.Existing), sess.ShortID(), m.Escape(sim.Existing), m.Escape(f[1]))
	}
	if err := b.store.AddToProject(ctx, f[1], sess, note); err != nil {
		return "Error: " + m.Escape(err.Error())
	}
	return fmt.Sprintf("Saved %s into %s.", m.Code(sess.ShortID()), m.Bold(m.Escape(f[1])))
}

func (b *Bridge) workspaces(m Markup) string {
	if len(b.cfg.Workspaces) == 0 {
		return "No workspaces configured. Add absolute paths to \"workspaces\" in the config."
	}
	var sb strings.Builder
	sb.WriteString(m.Bold("Workspaces") + " (use with /new @name)\n")
	for _, w := range b.cfg.Workspaces {
		fmt.Fprintf(&sb, "\n• %s  %s", m.Code(filepath.Base(w)), m.Escape(shortWS(w)))
	}
	return sb.String()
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
	timeout, warnBefore := b.runLimits()
	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if warnBefore > 0 && timeout > warnBefore {
			warnTimer := time.AfterFunc(timeout-warnBefore, func() {
				b.Broadcast(context.Background(), func(m Markup) string {
					return fmt.Sprintf("⏳ %s em %s está perto do limite de %s e será encerrada em %s se não terminar.",
						m.Bold(agent), m.Code(shortWS(dir)), formatDurationShort(timeout), formatDurationShort(warnBefore))
				})
			})
			defer warnTimer.Stop()
		}
		start := time.Now()
		out, err := b.runner.Run(runCtx, dir, argv)
		took := time.Since(start).Round(time.Second)
		b.Broadcast(context.Background(), func(m Markup) string {
			status := "✅ " + m.Bold(agent) + " finished"
			if err != nil {
				if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
					status = fmt.Sprintf("⏱️ %s encerrada após limite de %s", m.Bold(agent), formatDurationShort(timeout))
				} else {
					status = "❌ " + m.Bold(agent) + " failed: " + m.Escape(err.Error())
				}
			}
			return fmt.Sprintf("%s in %s (%s)\n\n%s", status, m.Escape(shortWS(dir)), took, m.Markdown(tail(out, 3000)))
		})
	}()
	with := ""
	if len(attached) > 0 {
		with = fmt.Sprintf(" with %d file(s) from your phone", len(attached))
	}
	return fmt.Sprintf("🚀 Started %s in %s%s. I'll send the result here.", m.Bold(agent), m.Escape(shortWS(dir)), with)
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
	if openOnPC && live.Busy() {
		b.EnqueueFollowup(sess.Agent, sess.ID, fullPrompt)
		return fmt.Sprintf("📥 %s %s (%s) está trabalhando no PC (PID %d). Mensagem na fila — será entregue à sessão aberta assim que a tarefa atual terminar%s.",
			badge, m.Bold(sess.Agent), m.Code(shortID), live.PID, with)
	}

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
	timeout, warnBefore := b.runLimits()
	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if warnBefore > 0 && timeout > warnBefore {
			warnTimer := time.AfterFunc(timeout-warnBefore, func() {
				b.Broadcast(context.Background(), func(m Markup) string {
					return fmt.Sprintf("⏳ %s %s (%s) em %s está perto do limite de %s e será encerrada em %s se não terminar.",
						badge, m.Bold(sess.Agent), m.Code(shortID), m.Code(shortWS(dir)), formatDurationShort(timeout), formatDurationShort(warnBefore))
				})
			})
			defer warnTimer.Stop()
		}
		start := time.Now()
		out, err := b.runner.Run(runCtx, dir, argv)
		took := time.Since(start).Round(time.Second)
		b.kickSync()
		b.Broadcast(context.Background(), func(m Markup) string {
			header := fmt.Sprintf("✅ %s %s · %s · %s", badge, m.Bold(sess.Agent), m.Code(shortWS(dir)), took)
			if err != nil {
				if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
					header = fmt.Sprintf("⏱️ %s %s encerrada após limite de %s · %s · %s",
						badge, m.Bold(sess.Agent), formatDurationShort(timeout), m.Code(shortWS(dir)), took)
				} else {
					header = fmt.Sprintf("❌ %s %s falhou · %s · %s\n%s", badge, m.Bold(sess.Agent), m.Code(shortWS(dir)), took, m.Escape(err.Error()))
				}
			}
			var sb strings.Builder
			sb.WriteString(header)
			if sess.Title != "" {
				sb.WriteString("\n" + m.Escape(model.Truncate(sess.Title, 100)))
			}
			if body := tail(out, 3200); body != "" {
				sb.WriteString("\n\n" + m.Markdown(body))
			}
			sb.WriteString("\n\n────────────────────\n↩️ Responda para continuar · " + m.Code("agyh resume "+shortID))
			return sb.String()
		})
	}()
	msg := fmt.Sprintf("↩️ Enviado para %s %s (%s) em %s%s…",
		badge, m.Bold(sess.Agent), m.Code(shortID), m.Code(shortWS(dir)), with)
	if openOnPC {
		msg += fmt.Sprintf("\n⚠️ Sessão ainda está aberta no PC (parada, PID %d) — rodando em paralelo.", live.PID)
	}
	return msg
}

func (b *Bridge) runLimits() (timeout, warnBefore time.Duration) {
	timeout = b.runTimeout
	if timeout <= 0 {
		timeout = 3 * time.Hour
	}
	warnBefore = b.runWarnBefore
	if warnBefore < 0 {
		warnBefore = 0
	}
	return timeout, warnBefore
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

// workspace only accepts configured workspaces, so chat can't point a runner anywhere.
func (b *Bridge) workspace(name string) (string, error) {
	for _, w := range b.cfg.Workspaces {
		if filepath.Base(w) == name || w == name {
			return w, nil
		}
	}
	return "", fmt.Errorf("unknown workspace %q: see /ws", name)
}

func (b *Bridge) pending(m Markup) string {
	ps := b.approvals.Pending()
	if len(ps) == 0 {
		return "No pending approvals."
	}
	var sb strings.Builder
	sb.WriteString(m.Bold("Pending approvals") + "\n")
	for _, a := range ps {
		fmt.Fprintf(&sb, "\n%s [%s] %s", m.Code(a.ID), a.Req.Agent, m.Escape(model.Truncate(a.Req.Describe(), 120)))
	}
	return sb.String()
}

func (b *Bridge) auto(ctx context.Context, m Markup, rest string) string {
	f := strings.Fields(rest)
	if len(f) == 2 && f[0] == "off" {
		for _, k := range b.approvals.AutoSessions() {
			_, id, _ := strings.Cut(k, ":")
			if strings.HasPrefix(id, f[1]) {
				b.approvals.SetAuto(k, false)
				return "Autonomous mode off for " + m.Code(k) + "."
			}
		}
		return "No autonomous session matches " + m.Code(f[1]) + "."
	}
	keys := b.approvals.AutoSessions()
	if len(keys) == 0 {
		return "No session in autonomous mode. Use the ⚡ button (or a <id>) on an approval to enable it."
	}
	var sb strings.Builder
	sb.WriteString(m.Bold("Autonomous sessions") + " (fatal commands are still blocked)\n")
	for _, k := range keys {
		sb.WriteString("\n• " + m.Code(k))
	}
	sb.WriteString("\n\nDisable with /auto off <id>")
	return sb.String()
}

// textApproval handles "y <id>", "n <id>", "a <id>"; the id may be omitted
// when exactly one approval is pending.
func (b *Bridge) textApproval(ctx context.Context, origin, text string) (string, bool) {
	f := strings.Fields(strings.ToLower(text))
	if len(f) == 0 || len(f) > 2 {
		return "", false
	}
	var v policy.Verdict
	auto := false
	switch f[0] {
	case "y", "yes", "s", "sim", "ok", "permitir", "aprovar", "liberar", "allow":
		v = policy.Allow
	case "n", "no", "não", "nao", "negar", "rejeitar", "bloquear", "deny":
		v = policy.Deny
	case "a", "always", "sempre", "all", "todos", "auto", "autonomo", "autônomo":
		v, auto = policy.Allow, true
	default:
		return "", false
	}
	pending := b.approvals.Pending()
	var id string
	switch {
	case len(f) == 2:
		id = f[1]
	case len(pending) == 1:
		id = pending[0].ID
	case len(pending) == 0:
		return "No pending approvals.", true
	default:
		return "More than one approval is pending: reply with the id, e.g. y " + pending[0].ID, true
	}
	d := b.Decide(ctx, id, Decision{Verdict: v, Reason: "answered on " + origin, By: origin}, auto)
	if d.By == "bridge" {
		return "Approval " + id + " not found (already decided or expired).", true
	}
	return "", true // ApprovalResolved already notified every channel
}

func (b *Bridge) resolve(ctx context.Context, ref string) (model.Session, error) {
	sess, err := b.store.Resolve(ctx, ref)
	var amb *store.ErrAmbiguous
	switch {
	case errors.Is(err, store.ErrNotFound):
		return sess, fmt.Errorf("no session matches %q", ref)
	case errors.As(err, &amb):
		return sess, fmt.Errorf("%q matches %d sessions, use more characters", ref, len(amb.Matches))
	}
	return sess, err
}

func expandRunner(tmpl []string, prompt string) []string {
	argv := make([]string, len(tmpl))
	for i, a := range tmpl {
		argv[i] = strings.ReplaceAll(a, "{prompt}", prompt)
	}
	return argv
}

func shortWS(p string) string {
	if p == "" {
		return "no workspace"
	}
	return hook.ShortenHome(p)
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return "…" + s[i:]
}

// Ago renders a compact relative time ("3m ago", "2d ago").
func Ago(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("2006-01-02")
}
