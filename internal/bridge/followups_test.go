package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/store"
)

func TestQueuedMessageIsDeliveredWithoutAStop(t *testing.T) {
	b, st, _, _ := newBridge(t, 5)
	ch := newFake("telegram")
	b.AddChannel(ch)
	ctx := context.Background()
	s := model.Session{ID: "claudeq11223344", Agent: "claude", Workspace: t.TempDir(), UpdatedAt: time.Now()}
	if err := st.Upsert(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	ran := make(chan string, 4)
	b.runner = runnerFunc(func(_ context.Context, _ string, argv []string) (string, error) {
		ran <- strings.Join(argv, " ")
		return "feito", nil
	})
	status := "busy"
	b.liveSession = func(_, id string) (LiveSession, bool) {
		return LiveSession{PID: 1, SessionID: id, Status: status}, true
	}
	b.Execute(ctx, waMarkup{}, "telegram", "/reply claudeq1 ajusta o volume")
	b.deliverFollowups(ctx, time.Now())
	if len(ran) != 0 || len(b.QueuedFollowups()) != 1 {
		t.Fatal("a busy session keeps the message queued")
	}
	for range 2 {
		b.deliverFollowups(ctx, time.Now().Add(11*time.Minute))
	}
	ch.mu.Lock()
	slow := strings.Count(strings.Join(ch.sent, "\n"), "continua na fila")
	ch.mu.Unlock()
	if slow != 1 {
		t.Fatalf("told %d times that it is slow", slow)
	}

	// The queue is on disk: a bridge started later finds it.
	if fs, _ := st.Followups(ctx); len(fs) != 1 || fs[0].Prompt != "ajusta o volume" {
		t.Fatalf("stored = %+v", fs)
	}
	status = "idle" // no Stop hook ever came
	b.deliverFollowups(ctx, time.Now())
	if got := <-ran; !strings.Contains(got, "--resume claudeq11223344") || !strings.HasSuffix(got, "ajusta o volume") {
		t.Fatalf("ran %s", got)
	}
	waitFor(t, func() bool { return strings.Contains(ch.last(), "feito") })
	b.deliverFollowups(ctx, time.Now())
	if len(ran) != 0 || len(b.QueuedFollowups()) != 0 {
		t.Fatal("delivered twice")
	}

	// Too old: given back, never run.
	if err := st.AddFollowup(ctx, store.Followup{Agent: "claude", SessionID: s.ID, Prompt: "deploy now", CreatedAt: time.Now().Add(-13 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	b.deliverFollowups(ctx, time.Now())
	if len(ran) != 0 || !strings.Contains(ch.last(), "deploy now") || len(b.QueuedFollowups()) != 0 {
		t.Fatalf("old message: %s", ch.last())
	}
}

func TestClaudeTurnEnded(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "proj", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	user := `{"type":"user","message":{"content":"hi"}}` + "\n"
	tool := `{"type":"assistant","message":{"stop_reason":"tool_use"}}` + "\n"
	end := `{"type":"assistant","message":{"stop_reason":"end_turn"}}` + "\n"
	later := time.Now().Add(time.Minute)
	for name, c := range map[string]struct {
		text string
		now  time.Time
		want bool
	}{
		"answered":           {user + end + `{"type":"system"}` + "\n", later, true},
		"answered just now":  {user + end, time.Now(), false},
		"running a tool":     {user + end + user + tool, later, false},
		"thinking of a turn": {user + end + user, later, false},
	} {
		if err := os.WriteFile(p, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := claudeTurnEnded(dir, "s1", c.now); got != c.want {
			t.Errorf("%s = %v", name, got)
		}
	}
}

func TestHubTaskMustNameAProject(t *testing.T) {
	b, _, _, _ := newBridge(t, 5)
	w := filepath.Join(t.TempDir(), "all")
	for _, d := range []string{"api/.git", "web/.git"} {
		if err := os.MkdirAll(filepath.Join(w, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b.cfg.Workspaces = []string{w}
	if _, _, err := b.taskDir("all"); err == nil || !strings.Contains(err.Error(), "all/*") {
		t.Fatalf("a folder of projects was accepted: %v", err)
	}
	if dir, whole, err := b.taskDir("web"); err != nil || whole || dir != filepath.Join(w, "web") {
		t.Fatalf("web = %s %v %v", dir, whole, err)
	}
	if dir, whole, err := b.taskDir("all/*"); err != nil || !whole || dir != w {
		t.Fatalf("all/* = %s %v %v", dir, whole, err)
	}
	if _, _, err := b.taskDir("../../etc"); err == nil {
		t.Fatal("outside accepted")
	}
	// What the index recognizes is what the prompt says.
	_, argv, err := b.prepareHubTask(hubApproval{From: "mumu", Agent: "claude", Workspace: "web", Text: "fix it"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range argv {
		if from, task, ok := model.ParseHubPrompt(a); ok && from == "mumu" && task == "fix it" {
			return
		}
	}
	t.Fatalf("hub prompt not recognized: %q", argv)
}
