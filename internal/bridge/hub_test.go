package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EliasOlie/agyh/internal/config"
	"github.com/EliasOlie/agyh/internal/limits"
	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/policy"
)

type fakeHub struct {
	mu       sync.Mutex
	offer    []hubApproval
	polls    []string
	verdicts map[string]string
	results  map[string]string
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer hub-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/agyh/approvals/"); ok {
		var in struct{ Verdict string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.verdicts[id] = in.Verdict
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/agyh/tasks/"); ok {
		var in struct{ Result string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.results[id] = in.Result
		return
	}
	var raw json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	f.polls = append(f.polls, string(raw))
	writeJSON(w, http.StatusOK, map[string]any{"approvals": f.offer})
}

func (f *fakeHub) verdict(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.verdicts[id]
}

func (f *fakeHub) result(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.results[id]
}

func newHub(t *testing.T) (*Bridge, *fakeChannel, *fakeHub, *hubLink) {
	t.Helper()
	b, _, _, cfg := newBridge(t, 1)
	b.limitsRead = func(context.Context) []limits.Report { return nil }
	ch := newFake("telegram")
	b.AddChannel(ch)
	f := &fakeHub{verdicts: map[string]string{}, results: map[string]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg.Hub = config.Hub{URL: srv.URL, Token: "hub-token"}
	link, err := newHubLink(b)
	if err != nil {
		t.Fatal(err)
	}
	return b, ch, f, link
}

func TestHubApprovalAskedOnceAndAnswered(t *testing.T) {
	b, ch, f, link := newHub(t)
	f.offer = []hubApproval{{ID: "abc123", From: "mumu", Title: "Proposal", Text: "R$ 497", ExpiresIn: 60}}
	for range 2 { // the hub offers it again until it is answered
		if err := link.pollOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	ap := <-ch.prompted
	if got := approvalText(ch.Markup(), ap); !strings.Contains(got, "Proposal") || !strings.Contains(got, "R$ 497") {
		t.Fatalf("prompt does not show the text: %q", got)
	}
	// "Whole session" must not open autonomous mode for the hub.
	b.Decide(t.Context(), ap.ID, Decision{Verdict: policy.Allow, By: "telegram"}, true)
	waitFor(t, func() bool { return f.verdict("abc123") == "approved" })
	if auto := b.approvals.AutoSessions(); len(auto) != 0 {
		t.Fatalf("autonomous mode was turned on: %v", auto)
	}
	if len(ch.prompted) != 0 {
		t.Fatal("asked twice")
	}
	if ids := link.knownIDs(); !slices.Contains(ids, "abc123") {
		t.Fatalf("known = %v", ids)
	}
}

func TestHubApprovalFailsClosed(t *testing.T) {
	_, ch, f, link := newHub(t)
	f.offer = []hubApproval{
		{ID: "aaaaaa", From: "mumu", Text: "no answer", ExpiresIn: 1},
		{ID: "bbbbbb", From: "mumu", Text: strings.Repeat("😀", hubMaxText/2+1), ExpiresIn: 60},
		{ID: "../../x", From: "mumu", Text: "bad id", ExpiresIn: 60},
		{ID: "cccccc", From: "mumu", Text: "expired", ExpiresIn: 0},
	}
	if err := link.pollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return f.verdict("bbbbbb") == "denied" })
	if ap := <-ch.prompted; ap.ID != "aaaaaa" {
		t.Fatalf("prompted %s", ap.ID)
	}
	time.Sleep(1200 * time.Millisecond)
	if v := f.verdict("aaaaaa"); v == "approved" {
		t.Fatal("silence was taken as approval")
	}
	if len(ch.prompted) != 0 {
		t.Fatal("an invalid request reached the phone")
	}
}

func TestHubStatusKeepsConversationsPrivate(t *testing.T) {
	b, _, f, link := newHub(t)
	now := time.Now()
	for _, id := range []string{"s-running", "s-idle"} {
		if err := b.store.Upsert(t.Context(), model.Session{Agent: "claude", ID: id, Title: "SECRET-title", Preview: "SECRET-preview",
			Workspace: "/home/SECRET-user/api", StartedAt: now, UpdatedAt: now, ModTime: now, Messages: 1},
			[]model.Message{{Role: "user", Text: "SECRET-message"}}); err != nil {
			t.Fatal(err)
		}
	}
	b.liveSession = func(_, id string) (LiveSession, bool) {
		return LiveSession{Status: "busy"}, id == "s-running"
	}
	if err := link.pollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.polls[0], "SECRET") {
		t.Fatalf("private data sent: %s", f.polls[0])
	}
	var p hubPoll
	if err := json.Unmarshal([]byte(f.polls[0]), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Status.Running) != 1 || len(p.Status.Recent) != 1 || p.Status.Running[0].Project != "api" {
		t.Fatalf("status = %+v", p.Status)
	}
}

func TestCheckHubURL(t *testing.T) {
	for u, ok := range map[string]bool{"https://hub.example.com": true, "http://127.0.0.1:8082": true, "http://localhost:1": true,
		"http://hub.example.com": false, "http://127.0.0.1.evil.com": false, "ftp://x": false, "": false} {
		if err := checkHubURL(u); (err == nil) != ok {
			t.Errorf("checkHubURL(%q) = %v", u, err)
		}
	}
}

func TestLimitAlerts(t *testing.T) {
	level := map[string]int{}
	step := func(used int) []string {
		return limitAlerts(level, []limits.Report{{Agent: "claude", Windows: []limits.Window{{Name: "session", UsedPercent: used}}}}, 80)
	}
	for i, s := range []struct {
		used int
		want string
	}{{50, ""}, {81, "81%"}, {85, ""}, {96, "96%"}, {97, ""}, {2, "renovado"}, {3, ""}, {99, "99%"}} {
		got := strings.Join(step(s.used), "\n")
		if (s.want == "") != (got == "") || !strings.Contains(got, s.want) {
			t.Errorf("step %d (%d%%): %q, want %q", i, s.used, got, s.want)
		}
	}
	if got := limitAlerts(level, []limits.Report{{Agent: "claude", Err: "x"}}, 80); got != nil {
		t.Errorf("a failed reading alerted: %v", got)
	}
}

func TestLimitsCommand(t *testing.T) {
	b, _, _, _ := newBridge(t, 1)
	reads := 0
	b.limitsRead = func(context.Context) []limits.Report {
		reads++
		return []limits.Report{{Agent: "claude", Windows: []limits.Window{{Name: "session", UsedPercent: 9, ResetsAt: time.Now().Add(2 * time.Hour)}}},
			{Agent: "agy", Err: "unknown output"}}
	}
	for _, cmd := range []string{"/limites", "/limits"} {
		got := b.Execute(t.Context(), waMarkup{}, "telegram", cmd)
		if !strings.Contains(got, "91% livre") || !strings.Contains(got, "2h00") || !strings.Contains(got, "não consegui ler") {
			t.Fatalf("%s = %q", cmd, got)
		}
	}
	if reads != 1 {
		t.Fatalf("read %d times, want 1 (cached)", reads)
	}
}
