package bridge

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/EliasOlie/agyh/internal/config"
	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/source"
)

type fakeTranscriber struct {
	text string
	err  error
}

func (f fakeTranscriber) Transcribe(context.Context, string, string) (string, error) {
	return f.text, f.err
}

func TestVoiceTranscriptionRoutesToNewAndReply(t *testing.T) {
	b, st, _, cfg := newBridge(t, 5)
	b.inbox = t.TempDir()
	cfg.Runners = config.Default().Runners
	ch := newFake("telegram")
	b.AddChannel(ch)
	ctx := context.Background()

	ws := t.TempDir()
	sess := model.Session{ID: "claudev011223344", Agent: "claude", Workspace: ws, Title: "Voice test", UpdatedAt: time.Now()}
	if err := st.Upsert(ctx, sess, nil); err != nil {
		t.Fatal(err)
	}

	b.transcriber = fakeTranscriber{text: "roda os testes agora"}
	b.liveSession = func(string, string) (LiveSession, bool) { return LiveSession{}, false }

	// 1. Plain voice note starts /new with the transcribed text.
	r1 := &fakeRunner{done: make(chan struct{})}
	b.runner = r1
	b.HandleFile(ctx, ch, Incoming{
		Name: "voice.ogg",
		Mime: "audio/ogg",
		Size: 10,
		Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewBufferString("fake-ogg")), nil
		},
	})
	<-r1.done
	r1.mu.Lock()
	gotNew := strings.Join(r1.argv, "|")
	r1.mu.Unlock()
	if !strings.Contains(gotNew, "roda os testes agora") {
		t.Fatalf("voice /new argv = %q", gotNew)
	}
	ch.mu.Lock()
	sentAll := strings.Join(ch.sent, "\n---\n")
	ch.mu.Unlock()
	if !strings.Contains(sentAll, "🎙️ roda os testes agora") {
		t.Fatalf("voice /new reply missing transcription:\n%s", sentAll)
	}

	// 2. Voice note replying to a session routes to /reply.
	r2 := &fakeRunner{done: make(chan struct{})}
	b.runner = r2
	b.HandleFile(ctx, ch, Incoming{
		Name:    "voice2.ogg",
		Mime:    "audio/ogg",
		Size:    10,
		Caption: "/reply claudev0",
		Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewBufferString("fake-ogg")), nil
		},
	})
	<-r2.done
	r2.mu.Lock()
	gotReply := strings.Join(r2.argv, "|")
	r2.mu.Unlock()
	if !strings.Contains(gotReply, "--resume|claudev011223344") || !strings.Contains(gotReply, "roda os testes agora") {
		t.Fatalf("voice /reply argv = %q", gotReply)
	}
}

func TestCronMatchAndSchedulesCommand(t *testing.T) {
	// Wednesday 2026-12-23 08:30
	wed := time.Date(2026, 12, 23, 8, 30, 0, 0, time.Local)
	for _, tc := range []struct {
		expr string
		want bool
	}{
		{"30 8 * * *", true},
		{"*/15 8 * * 1-5", true},
		{"0 8 * * *", false},
		{"30 8 * * 0,6", false},
		{"30 8 23 12 3", true},
	} {
		got, err := CronMatch(tc.expr, wed)
		if err != nil || got != tc.want {
			t.Errorf("CronMatch(%q) = (%v, %v), want (%v, nil)", tc.expr, got, err, tc.want)
		}
	}
	if _, err := CronMatch("bad cron", wed); err == nil {
		t.Fatal("invalid cron must error")
	}

	b, _, _, cfg := newBridge(t, 5)
	cfg.Runners = config.Default().Runners
	cfg.Schedules = []config.Schedule{{
		Name: "morning", Cron: "0 8 * * 1-5", Agent: "claude", Workspace: "api", Prompt: "check status",
	}}
	r := &fakeRunner{done: make(chan struct{})}
	b.runner = r
	m := waMarkup{}
	ctx := context.Background()

	if out := b.Execute(ctx, m, "telegram", "/schedules"); !strings.Contains(out, "morning") || !strings.Contains(out, "0 8 * * 1-5") {
		t.Fatalf("/schedules = %s", out)
	}
	if out := b.Execute(ctx, m, "telegram", "/schedules run morning"); !strings.Contains(out, "disparado") {
		t.Fatalf("/schedules run = %s", out)
	}
	<-r.done
}

func TestInQuietHours(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 23, h, m, 0, 0, time.Local) }
	if !InQuietHours("23:00-07:00", at(23, 30)) {
		t.Fatal("23:30 should be inside 23:00-07:00")
	}
	if !InQuietHours("23:00-07:00", at(6, 59)) {
		t.Fatal("06:59 should be inside 23:00-07:00")
	}
	if InQuietHours("23:00-07:00", at(7, 0)) {
		t.Fatal("07:00 should be outside 23:00-07:00")
	}
	if !InQuietHours("13:00-14:00", at(13, 15)) {
		t.Fatal("13:15 should be inside 13:00-14:00")
	}
	if InQuietHours("13:00-14:00", at(15, 0)) {
		t.Fatal("15:00 should be outside 13:00-14:00")
	}
}

func TestDigestMachinesAndExportMarkdown(t *testing.T) {
	b, st, _, cfg := newBridge(t, 5)
	cfg.Bridge.Machine = "arch-dev"
	m := waMarkup{}
	ctx := context.Background()

	now := time.Now()
	sess := model.Session{ID: "dig11223344", Agent: "claude", Title: "Build digest", Workspace: "/w/api", Messages: 4, UpdatedAt: now, ModTime: now}
	if err := st.Upsert(ctx, sess, []model.Message{{Role: "user", Text: "oi"}, {Role: "assistant", Text: "pronto"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddToProject(ctx, "agyh", sess, ""); err != nil {
		t.Fatal(err)
	}

	if out := b.Execute(ctx, m, "telegram", "/digest 7"); !strings.Contains(out, "agyh") || !strings.Contains(out, "Build digest") {
		t.Fatalf("/digest = %s", out)
	}
	if out := b.Execute(ctx, m, "telegram", "/machines"); !strings.Contains(out, "arch-dev") {
		t.Fatalf("/machines = %s", out)
	}

	md := source.RenderMarkdown(sess, []model.Message{
		{Role: "user", Text: "Hello", At: now},
		{Role: "assistant", Text: "World", At: now},
	})
	for _, want := range []string{"# Build digest", "**Agent:** `claude`", "## User", "Hello", "## Assistant", "World"} {
		if !strings.Contains(md, want) {
			t.Fatalf("RenderMarkdown missing %q:\n%s", want, md)
		}
	}
}

type fakeCleanerChannel struct {
	*fakeChannel
	deleted int
	failed  int
}

func (f *fakeCleanerChannel) CleanFiles(context.Context) (int, int) {
	return f.deleted, f.failed
}

func TestRenderNotificationCollapsibleAndCleanCommand(t *testing.T) {
	long := "✅ 🟣 **claude** · `agyh`\n\nResumo rápido.\n\n" +
		strings.Repeat("Detalhes técnicos longos de uma análise profunda.\n\n", 90) +
		"↩️ `agyh resume abcd1234`"
	html, trunc := renderNotificationMarkdown(tgMarkup{}, long)
	if !trunc {
		t.Fatal("expected long notification to be truncated")
	}
	if !strings.Contains(html, "<blockquote expandable>") || !strings.HasSuffix(html, "↩️ <code>agyh resume abcd1234</code>") {
		t.Fatalf("footer must stay outside collapsible blockquote:\n%s", html)
	}

	b, _, _, _ := newBridge(t, 5)
	b.AddChannel(&fakeCleanerChannel{fakeChannel: newFake("telegram"), deleted: 3})
	out := b.Execute(context.Background(), waMarkup{}, "telegram", "/clean")
	if !strings.Contains(out, "3 arquivo(s) apagado(s)") {
		t.Fatalf("/clean = %s", out)
	}
}
