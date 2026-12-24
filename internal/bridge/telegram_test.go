package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EliasOlie/agyh/internal/hook"
	"github.com/EliasOlie/agyh/internal/policy"
)

// fakeTelegram emulates the few Bot API methods agyh uses.
type fakeTelegram struct {
	mu     sync.Mutex
	calls  map[string][]map[string]any
	nextID int64
}

func (f *fakeTelegram) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/botTOKEN/") {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "description": "Unauthorized"})
			return
		}
		method := strings.TrimPrefix(r.URL.Path, "/botTOKEN/")
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.calls[method] = append(f.calls[method], body)
		f.nextID++
		id := f.nextID
		f.mu.Unlock()
		var result any = true
		switch method {
		case "sendMessage":
			result = map[string]any{"message_id": id, "chat": map[string]any{"id": body["chat_id"]}}
		case "getMe":
			result = map[string]any{"id": 1, "username": "agyh_test_bot"}
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	})
}

func (f *fakeTelegram) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls[method])
}

func newTelegramTest(t *testing.T, token string) (*Telegram, *fakeTelegram) {
	ft := &fakeTelegram{calls: map[string][]map[string]any{}}
	srv := httptest.NewServer(ft.handler(t))
	t.Cleanup(srv.Close)
	c := NewTelegramClient(token)
	c.BaseURL = srv.URL
	return NewTelegram(c, 42), ft
}

func TestTelegramErrorsNeverLeakToken(t *testing.T) {
	tg, _ := newTelegramTest(t, "SECRET-TOKEN-123")
	_, err := tg.client.GetMe(context.Background())
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN-123") {
		t.Fatalf("want an error without the token, got %v", err)
	}
	tg.client.BaseURL = "http://127.0.0.1:1" // connection refused
	_, err = tg.client.GetMe(context.Background())
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN-123") {
		t.Fatalf("network error leaked the token: %v", err)
	}
}

func TestTelegramApprovalButtons(t *testing.T) {
	b, _, _, _ := newBridge(t, 5)
	tg, ft := newTelegramTest(t, "TOKEN")
	b.AddChannel(tg)
	ctx := context.Background()

	ap := b.approvals.Create("a1b2c3", shellReq("make <deploy> & echo"))
	if err := tg.PromptApproval(ctx, ap); err != nil {
		t.Fatal(err)
	}
	sent := ft.calls["sendMessage"][0]
	text := sent["text"].(string)
	if !strings.Contains(text, "make &lt;deploy&gt; &amp; echo") {
		t.Fatalf("command must be HTML-escaped: %s", text)
	}
	if !strings.Contains(mustJSON(sent["reply_markup"]), "ap:a1b2c3:auto") {
		t.Fatalf("missing buttons: %v", sent["reply_markup"])
	}

	// A button press from another chat is ignored.
	tg.handle(ctx, b, TgUpdate{Callback: &tgCallback{ID: "x", Data: "ap:a1b2c3:allow",
		Message: &tgMessage{Chat: tgChat{ID: 999}}}})
	select {
	case <-ap.Done():
		t.Fatal("approval decided by a foreign chat")
	default:
	}

	// The owner's press decides it and the message gets edited.
	tg.handle(ctx, b, TgUpdate{Callback: &tgCallback{ID: "y", Data: "ap:a1b2c3:deny",
		Message: &tgMessage{Chat: tgChat{ID: 42}}}})
	if d := ap.Decision(); d.Verdict != policy.Deny || d.By != "telegram" {
		t.Fatalf("unexpected decision: %+v", d)
	}
	if ft.count("editMessageText") != 1 || ft.count("answerCallbackQuery") != 1 {
		t.Fatalf("calls: %v", ft.calls)
	}
}

func TestTelegramIgnoresStrangers(t *testing.T) {
	b, _, _, _ := newBridge(t, 5)
	tg, ft := newTelegramTest(t, "TOKEN")
	tg.handle(context.Background(), b, TgUpdate{Message: &tgMessage{Chat: tgChat{ID: 7}, Text: "/chats"}})
	if ft.count("sendMessage") != 0 {
		t.Fatal("replied to a stranger")
	}
	tg.handle(context.Background(), b, TgUpdate{Message: &tgMessage{Chat: tgChat{ID: 42}, Text: "/help"}})
	if ft.count("sendMessage") != 1 {
		t.Fatal("owner got no reply")
	}
}

func TestParseCallback(t *testing.T) {
	if id, a, ok := parseCallback("ap:abc123:auto"); !ok || id != "abc123" || a != "auto" {
		t.Fatal("valid callback rejected")
	}
	for _, bad := range []string{"ap:abc:rm", "x:abc:allow", "ap:abc", ""} {
		if _, _, ok := parseCallback(bad); ok {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestSendRetriesWhenTelegramFlakes(t *testing.T) {
	old := sendRetryDelays
	sendRetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { sendRetryDelays = old })
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
	}))
	defer srv.Close()
	c := NewTelegramClient("TOKEN")
	c.BaseURL = srv.URL
	if err := NewTelegram(c, 42).Send(context.Background(), "✅ claude finished"); err != nil || calls.Load() != 2 {
		t.Fatalf("send after one failure: %v (calls %d)", err, calls.Load())
	}
}

// An agent reply with a long code block arrives formatted, split into
// messages that each parse on their own.
func TestTelegramSendsMarkdownInValidParts(t *testing.T) {
	tg, ft := newTelegramTest(t, "TOKEN")
	md := "**Pronto.** Rode:\n\n```go\n" + strings.Repeat("fmt.Println(\"a < b && c\")\n", 300) + "```\n\nfim `ok`"
	if err := tg.Send(context.Background(), tg.Markup().Markdown(md)); err != nil {
		t.Fatal(err)
	}
	calls := ft.calls["sendMessage"]
	if len(calls) < 2 {
		t.Fatalf("expected several messages, got %d", len(calls))
	}
	for i, c := range calls {
		text := c["text"].(string)
		if c["parse_mode"] != "HTML" || strings.Count(text, "<pre") != strings.Count(text, "</pre>") ||
			strings.Count(text, "<code") != strings.Count(text, "</code>") {
			t.Fatalf("message %d is not balanced HTML:\n%.200s\n…%s", i, text, text[max(0, len(text)-120):])
		}
	}
	first, last := calls[0]["text"].(string), calls[len(calls)-1]["text"].(string)
	if !strings.HasPrefix(first, "<b>Pronto.</b>") || !strings.Contains(first, `<pre><code class="language-go">`) ||
		!strings.HasSuffix(last, "fim <code>ok</code>") {
		t.Fatalf("first: %.120s\nlast: %s", first, last)
	}
}

// If Telegram refuses the markup anyway, the text still gets through.
func TestTelegramFallsBackToPlainText(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		if body["parse_mode"] == "HTML" {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "description": "Bad Request: can't parse entities: unsupported start tag"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
	}))
	defer srv.Close()
	old := sendRetryDelays
	sendRetryDelays = nil
	t.Cleanup(func() { sendRetryDelays = old })
	c := NewTelegramClient("TOKEN")
	c.BaseURL = srv.URL
	if err := NewTelegram(c, 42).Send(context.Background(), "<b>feito</b> &amp; pronto"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1]["text"] != "feito & pronto" {
		t.Fatalf("fallback: %v", got)
	}
}

func TestTelegramPublishButtonOnlyOnHubTasks(t *testing.T) {
	b, _, _, _ := newBridge(t, 5)
	tg, ft := newTelegramTest(t, "TOKEN")
	b.AddChannel(tg)
	ctx := context.Background()
	task := b.approvals.Create("aaaaaa", hook.Request{Agent: "mumu", Tool: hubTaskTool, Summary: "deploy the site"})
	text := b.approvals.Create("bbbbbb", hook.Request{Agent: "mumu", Tool: hubTool, Summary: "send a price"})
	for _, ap := range []*Approval{task, text} {
		if err := tg.PromptApproval(ctx, ap); err != nil {
			t.Fatal(err)
		}
	}
	first, second := mustJSON(ft.calls["sendMessage"][0]["reply_markup"]), mustJSON(ft.calls["sendMessage"][1]["reply_markup"])
	if !strings.Contains(first, "ap:aaaaaa:publish") || strings.Contains(first, ":auto") || strings.Contains(second, "publish") || strings.Contains(second, ":auto") {
		t.Fatalf("buttons: %s / %s", first, second)
	}
	tg.handle(ctx, b, TgUpdate{Callback: &tgCallback{ID: "x", Data: "ap:aaaaaa:publish", Message: &tgMessage{Chat: tgChat{ID: tg.chatID}}}})
	if d := task.Decision(); d.Verdict != policy.Allow || !d.Publish {
		t.Fatalf("decision = %+v", d)
	}
}
