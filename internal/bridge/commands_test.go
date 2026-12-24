package bridge

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/EliasOlie/agyh/internal/config"
	"github.com/EliasOlie/agyh/internal/model"
	vaultsync "github.com/EliasOlie/agyh/internal/sync"
)

func TestCommandRegistry(t *testing.T) {
	b, _, _, _ := newBridge(t, 5)
	m := waMarkup{}
	help := b.Execute(context.Background(), m, "test", "/help")

	telegramSafe := regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	advertised := 0
	for _, c := range registry {
		if c.run == nil {
			t.Fatalf("command %v has no handler", c.names)
		}
		for _, n := range c.names {
			advertised++
			if !telegramSafe.MatchString(n) {
				t.Errorf("/%s is not a valid Telegram command name", n)
			}
			if c.help == "" {
				t.Errorf("/%s has no help text", n)
			}
			if !strings.Contains(help, "/"+n+" ") { // every name is followed by " ·", " <args>" or " —"
				t.Errorf("/help does not list /%s:\n%s", n, help)
			}
		}
	}
	if len(Commands) != advertised {
		t.Fatalf("Telegram menu has %d entries, want %d", len(Commands), advertised)
	}
	if strings.Contains(help, "/start") || strings.Contains(help, "/sessões") {
		t.Fatalf("aliases must not be advertised:\n%s", help)
	}

	// Every spelling the old switch accepted still routes somewhere.
	for _, name := range []string{"start", "help", "ajuda", "chats", "history", "sessoes", "sessões", "historico", "histórico",
		"search", "buscar", "pesquisar", "busca", "show", "ver", "exibir", "projects", "projetos", "project", "projeto",
		"save", "salvar", "new", "novo", "run", "iniciar", "ws", "cd", "workspaces", "pending", "pendentes", "fila",
		"auto", "autonomo", "autônomo", "sync", "sincronizar"} {
		if out := b.Execute(context.Background(), m, "test", "/"+strings.ToUpper(name[:1])+name[1:]); strings.Contains(out, "Unknown command") {
			t.Errorf("/%s no longer routes: %s", name, out)
		}
	}
}

func TestSyncRunsInBackground(t *testing.T) {
	b, _, _, cfg := newBridge(t, 5)
	ch := newFake("telegram")
	b.AddChannel(ch)
	m := waMarkup{}
	ctx := context.Background()

	if out := b.Execute(ctx, m, "telegram", "/sync"); !strings.Contains(out, "not configured") {
		t.Fatalf("disabled vault: %s", out)
	}
	cfg.Sync.Enabled = true

	release := make(chan error)
	b.vaultSync = func(ctx context.Context) (vaultsync.SyncResult, error) {
		return vaultsync.SyncResult{Uploaded: 2, Downloaded: 1, Total: 9}, <-release
	}

	start := time.Now()
	if out := b.Execute(ctx, m, "telegram", "/sync"); !strings.Contains(out, "Sync started") {
		t.Fatalf("/sync: %s", out)
	}
	if time.Since(start) > time.Second {
		t.Fatal("/sync blocked the chat handler")
	}
	if out := b.Execute(ctx, m, "telegram", "/sincronizar"); !strings.Contains(out, "already running") {
		t.Fatalf("overlapping /sync: %s", out)
	}
	// The channel keeps answering while the sync runs.
	if out := b.Execute(ctx, m, "telegram", "/pending"); !strings.Contains(out, "No pending approvals") {
		t.Fatalf("/pending during sync: %s", out)
	}

	release <- nil
	waitFor(t, func() bool { return strings.Contains(ch.last(), "2 uploaded, 1 downloaded (9 total)") })
	waitFor(t, func() bool { return !b.syncing.Load() })

	// Failures are reported too, and a new sync can start afterwards.
	if out := b.Execute(ctx, m, "telegram", "/sync"); !strings.Contains(out, "Sync started") {
		t.Fatalf("second /sync: %s", out)
	}
	release <- errors.New("bucket <gone>")
	waitFor(t, func() bool { return strings.Contains(ch.last(), "Sync failed") })
	if !strings.Contains(ch.last(), "bucket <gone>") {
		t.Fatalf("error not reported: %q", ch.last())
	}
}

func TestDefaultRunnerIsStable(t *testing.T) {
	b, _, _, cfg := newBridge(t, 5)
	cfg.Runners = map[string][]string{"zeta": {"z"}, "codex": {"c"}, "aider": {"a"}}
	for range 20 {
		if got := b.defaultRunner(); got != "aider" {
			t.Fatalf("defaultRunner = %q, want the alphabetically first", got)
		}
	}
	cfg.Runners["claude"] = []string{"claude"}
	if got := b.defaultRunner(); got != "claude" {
		t.Fatalf("claude must win when configured, got %q", got)
	}
	cfg.Runners = nil
	if got := b.defaultRunner(); got != "" {
		t.Fatalf("no runners: %q", got)
	}
}

func TestNewWithEveryAgentAndProjectColors(t *testing.T) {
	b, st, _, cfg := newBridge(t, 5)
	ch := newFake("telegram")
	b.AddChannel(ch)
	cfg.Runners = config.Default().Runners
	r := &fakeRunner{done: make(chan struct{})}
	b.runner = r
	m := waMarkup{}
	ctx := context.Background()

	if out := b.Execute(ctx, m, "telegram", "/new agy @api fix the build"); !strings.Contains(out, "Started") {
		t.Fatalf("/new agy: %s", out)
	}
	<-r.done
	r.mu.Lock()
	if strings.Join(r.argv, "|") != "agy|-p|fix the build" || r.dir != "/w/api" {
		t.Fatalf("agy runner: %q in %s", r.argv, r.dir)
	}
	r.mu.Unlock()

	cfg.Runners["codex"] = nil // an empty runner disables the agent
	r2 := &fakeRunner{done: make(chan struct{})}
	b.runner = r2
	b.Execute(ctx, m, "telegram", "/new codex hello")
	<-r2.done
	r2.mu.Lock()
	if r2.argv[0] != "claude" || r2.argv[len(r2.argv)-1] != "codex hello" {
		t.Fatalf("a disabled runner is just a word of the prompt: %q", r2.argv)
	}
	r2.mu.Unlock()

	st.EnsureProject(ctx, "pix")
	st.SetProjectColor(ctx, "pix", "red")
	if out := b.Execute(ctx, m, "telegram", "/projects"); !strings.Contains(out, "🟥") {
		t.Fatalf("/projects should show the project's color: %s", out)
	}
}

func TestReplySessionAndTelegramSwipeReply(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	ch := newFake("telegram")
	b.AddChannel(ch)
	m := waMarkup{}
	ctx := context.Background()

	ws := t.TempDir()
	claudeSess := model.Session{ID: "claudef0011223344", Agent: "claude", Workspace: ws, Title: "Fix login", UpdatedAt: time.Now()}
	agySess := model.Session{ID: "agyf0055667788", Agent: "agy", Workspace: ws, Title: "Hyprland setup", UpdatedAt: time.Now()}
	if err := st.Upsert(ctx, claudeSess, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(ctx, agySess, nil); err != nil {
		t.Fatal(err)
	}

	r := &fakeRunner{done: make(chan struct{})}
	b.runner = r
	out := b.Execute(ctx, m, "telegram", "/reply claudef0 run the tests")
	if !strings.Contains(out, "Enviado para") {
		t.Fatalf("/reply claude: %s", out)
	}
	<-r.done
	r.mu.Lock()
	gotArgv := strings.Join(r.argv, "|")
	gotDir := r.dir
	r.mu.Unlock()
	if gotArgv != "claude|--resume|claudef0011223344|--dangerously-skip-permissions|-p|run the tests" || gotDir != ws {
		t.Fatalf("claude follow-up: argv=%q dir=%q", gotArgv, gotDir)
	}
	waitFor(t, func() bool { return strings.Contains(ch.last(), "agyh resume claudef0") })

	// Swipe-reply on an agy notification extracts the session id (including via message_id map).
	r2 := &fakeRunner{done: make(chan struct{})}
	b.runner = r2
	tg := NewTelegram(nil, 1)
	tg.rememberSession(42, "agyf0055")
	ref := tg.sessionRefForReply(&tgMessage{MessageID: 42, Text: "part 1 without resume footer"})
	if ref != "agyf0055" {
		t.Fatalf("sessionRefForReply = %q, want agyf0055", ref)
	}
	out = b.Execute(ctx, m, "telegram", "/reply "+ref+" agora faz o build")
	if !strings.Contains(out, "Enviado para") {
		t.Fatalf("/reply agy: %s", out)
	}
	<-r2.done
	r2.mu.Lock()
	gotArgv = strings.Join(r2.argv, "|")
	r2.mu.Unlock()
	if gotArgv != "agy|--conversation|agyf0055667788|--dangerously-skip-permissions|-p|agora faz o build" {
		t.Fatalf("agy follow-up: argv=%q", gotArgv)
	}

	if out := b.Execute(ctx, m, "telegram", "/reply"); !strings.Contains(out, "Usage") {
		t.Fatalf("missing args should return usage: %s", out)
	}
}

func TestReplyQueuesWhenPCBusyAndWarnsWhenIdle(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	ch := newFake("telegram")
	b.AddChannel(ch)
	m := waMarkup{}
	ctx := context.Background()

	ws := t.TempDir()
	sess := model.Session{ID: "claudebusy112233", Agent: "claude", Workspace: ws, Title: "Avalon ep1", UpdatedAt: time.Now()}
	if err := st.Upsert(ctx, sess, nil); err != nil {
		t.Fatal(err)
	}

	called := false
	b.runner = runnerFunc(func(ctx context.Context, dir string, argv []string) (string, error) {
		called = true
		return "ok", nil
	})

	// 1. Busy session on PC: must queue instead of spawning a second claude process.
	b.liveSession = func(agent, sessionID string) (LiveSession, bool) {
		return LiveSession{PID: 3408, SessionID: sessionID, Status: "shell", Entrypoint: "cli"}, true
	}
	out := b.Execute(ctx, m, "telegram", "/reply claudebu Voz 1 ok")
	if !strings.Contains(out, "trabalhando no PC") || !strings.Contains(out, "3408") {
		t.Fatalf("busy reply = %s", out)
	}
	if called {
		t.Fatal("runner must not be called when PC session is busy")
	}
	queued, ok := b.PopFollowup("claude", sess.ID)
	if !ok || queued != "Voz 1 ok" {
		t.Fatalf("queued followup = (%q, %v), want Voz 1 ok", queued, ok)
	}

	// 2. Open on PC but idle: runs in background and warns the user.
	done := make(chan struct{})
	b.runner = runnerFunc(func(ctx context.Context, dir string, argv []string) (string, error) {
		defer close(done)
		return "pronto", nil
	})
	b.liveSession = func(agent, sessionID string) (LiveSession, bool) {
		return LiveSession{PID: 3408, SessionID: sessionID, Status: "idle", Entrypoint: "cli"}, true
	}
	out = b.Execute(ctx, m, "telegram", "/reply claudebu pode continuar")
	if !strings.Contains(out, "ainda está aberta no PC (parada, PID 3408)") {
		t.Fatalf("idle reply must warn: %s", out)
	}
	<-done
	waitFor(t, func() bool { return strings.Contains(ch.last(), "pronto") })
}

func TestReplyWarnsBeforeTimeoutAndReportsDeadline(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	ch := newFake("telegram")
	b.AddChannel(ch)
	m := waMarkup{}
	ctx := context.Background()

	ws := t.TempDir()
	sess := model.Session{ID: "claudetimeout123", Agent: "claude", Workspace: ws, Title: "Long render", UpdatedAt: time.Now()}
	if err := st.Upsert(ctx, sess, nil); err != nil {
		t.Fatal(err)
	}

	b.liveSession = func(string, string) (LiveSession, bool) { return LiveSession{}, false }
	b.runTimeout = 90 * time.Millisecond
	b.runWarnBefore = 50 * time.Millisecond
	b.runner = runnerFunc(func(ctx context.Context, dir string, argv []string) (string, error) {
		<-ctx.Done()
		return "partial output", ctx.Err()
	})

	_ = b.Execute(ctx, m, "telegram", "/reply claudeti renderiza")
	waitFor(t, func() bool { return strings.Contains(ch.last(), "encerrada após limite") })

	ch.mu.Lock()
	all := strings.Join(ch.sent, "\n---\n")
	ch.mu.Unlock()
	if !strings.Contains(all, "perto do limite") {
		t.Fatalf("expected pre-timeout warning in sent messages:\n%s", all)
	}
}

type runnerFunc func(ctx context.Context, dir string, argv []string) (string, error)

func (f runnerFunc) Run(ctx context.Context, dir string, argv []string) (string, error) {
	return f(ctx, dir, argv)
}

type streamRunnerFunc func(ctx context.Context, dir string, argv []string, w io.Writer) (string, error)

func (f streamRunnerFunc) Run(ctx context.Context, dir string, argv []string) (string, error) {
	return f(ctx, dir, argv, nil)
}

func (f streamRunnerFunc) RunStream(ctx context.Context, dir string, argv []string, w io.Writer) (string, error) {
	return f(ctx, dir, argv, w)
}

func TestRunningTailCancelAndHeartbeat(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	ch := newFake("telegram")
	b.AddChannel(ch)
	m := waMarkup{}
	ctx := context.Background()

	ws := t.TempDir()
	sess := model.Session{ID: "clauderun112233", Agent: "claude", Workspace: ws, Title: "Render ep2", UpdatedAt: time.Now()}
	if err := st.Upsert(ctx, sess, nil); err != nil {
		t.Fatal(err)
	}

	b.liveSession = func(string, string) (LiveSession, bool) { return LiveSession{}, false }
	b.runTimeout = 5 * time.Second
	b.runWarnBefore = 0
	b.runHeartbeat = 30 * time.Millisecond

	started := make(chan struct{})
	b.runner = streamRunnerFunc(func(ctx context.Context, dir string, argv []string, w io.Writer) (string, error) {
		if w != nil {
			_, _ = w.Write([]byte("frame 12/30 rendering\n"))
		}
		close(started)
		<-ctx.Done()
		return "frame 12/30 rendering\n", ctx.Err()
	})

	_ = b.Execute(ctx, m, "telegram", "/reply clauderu renderiza")
	<-started

	// /running lists the active task.
	if out := b.Execute(ctx, m, "telegram", "/running"); !strings.Contains(out, "clauderu") || !strings.Contains(out, "Render ep2") {
		t.Fatalf("/running = %s", out)
	}
	// /tail returns live output.
	if out := b.Execute(ctx, m, "telegram", "/tail clauderu"); !strings.Contains(out, "frame 12/30 rendering") {
		t.Fatalf("/tail = %s", out)
	}
	// Heartbeat fires while running.
	waitFor(t, func() bool {
		ch.mu.Lock()
		defer ch.mu.Unlock()
		return strings.Contains(strings.Join(ch.sent, "\n"), "ainda rodando")
	})
	// /cancel stops the task and broadcasts cancellation.
	if out := b.Execute(ctx, m, "telegram", "/cancel clauderu"); !strings.Contains(out, "Cancelando") {
		t.Fatalf("/cancel = %s", out)
	}
	waitFor(t, func() bool { return strings.Contains(ch.last(), "cancelada") })
	waitFor(t, func() bool { return strings.Contains(b.Execute(ctx, m, "telegram", "/running"), "Nenhuma tarefa") })
}

func TestPendingShowsQueuedFollowupsAndCancelDropsThem(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	m := waMarkup{}
	ctx := context.Background()

	ws := t.TempDir()
	sess := model.Session{ID: "claudeq11223344", Agent: "claude", Workspace: ws, Title: "Avalon", UpdatedAt: time.Now()}
	if err := st.Upsert(ctx, sess, nil); err != nil {
		t.Fatal(err)
	}
	b.liveSession = func(agent, sessionID string) (LiveSession, bool) {
		return LiveSession{PID: 9999, SessionID: sessionID, Status: "busy", Entrypoint: "cli"}, true
	}

	_ = b.Execute(ctx, m, "telegram", "/reply claudeq1 ajusta o volume")
	if out := b.Execute(ctx, m, "telegram", "/pending"); !strings.Contains(out, "Queued follow-ups") || !strings.Contains(out, "ajusta o volume") {
		t.Fatalf("/pending should show queued follow-up: %s", out)
	}
	if out := b.Execute(ctx, m, "telegram", "/cancel claudeq1"); !strings.Contains(out, "removido da fila") {
		t.Fatalf("/cancel queued = %s", out)
	}
	if out := b.Execute(ctx, m, "telegram", "/pending"); !strings.Contains(out, "No pending approvals") {
		t.Fatalf("/pending after cancel = %s", out)
	}
}

func TestTelegramSessionMapPersistsViaStore(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	tg1 := NewTelegram(nil, 1)
	b.AddChannel(tg1)
	tg1.rememberSession(777, "abcd1234")

	// Simulate a brand new Telegram channel after bridge restart sharing the same SQLite store.
	tg2 := NewTelegram(nil, 1)
	tg2.setStore(st)
	if got := tg2.sessionRefForReply(&tgMessage{MessageID: 777, Text: "part 1"}); got != "abcd1234" {
		t.Fatalf("persisted sessionRefForReply = %q, want abcd1234", got)
	}
}

func TestSaveSteersAwayFromDuplicates(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	ctx := context.Background()
	now := time.Now()
	st.Upsert(ctx, model.Session{Agent: "claude", ID: "aaaa1111bbbb", Title: "x", Path: "/p", UpdatedAt: now, ModTime: now}, nil)
	st.CreateProject(ctx, "conecta-me", "")
	out := b.Execute(ctx, waMarkup{}, "telegram", "/save aaaa1111 conectame")
	if !strings.Contains(out, "looks like the existing") || !strings.Contains(out, "conecta-me") {
		t.Fatalf("/save similar: %s", out)
	}
	if ps, _ := st.Projects(ctx); len(ps) != 1 {
		t.Fatalf("no duplicate may be created: %+v", ps)
	}
}
