package limits

import (
	"encoding/json"
	"testing"
	"time"
)

func claudeJSON(t *testing.T, text string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"result": text, "is_error": false})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseClaude(t *testing.T) {
	loc, err := time.LoadLocation("America/Recife")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, loc)
	got, err := parseClaude(claudeJSON(t, "You are using your subscription\n\n"+
		"Current session: 9% used · 2h 16m of 5h · resets Dec 30, 3pm (America/Recife)\n"+
		"Current week (all models): 69% used · day 4 of 7 · resets Jan 2, 11:30pm (America/Recife)\n"+
		"Current week (Opus): 0% used\n\n  100%  Check your subagents\n"), now)
	if err != nil {
		t.Fatal(err)
	}
	want := []Window{
		{Name: "session", UsedPercent: 9, ResetsAt: time.Date(2026, 12, 30, 15, 0, 0, 0, loc)},
		{Name: "week (all models)", UsedPercent: 69, ResetsAt: time.Date(2027, 1, 2, 23, 30, 0, 0, loc)},
		{Name: "week (Opus)"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i].Name != want[i].Name || got[i].UsedPercent != want[i].UsedPercent || !got[i].ResetsAt.Equal(want[i].ResetsAt) {
			t.Errorf("window %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestParseClaudeKeepsUnknownResetWording(t *testing.T) {
	got, err := parseClaude(claudeJSON(t, "Current session: 9% used · resets soon"), time.Now())
	if err != nil || got[0].ResetText != "soon" || !got[0].ResetsAt.IsZero() {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestParseAgy(t *testing.T) {
	got, err := parseAgy([]byte("Gemini Models\tWeekly Limit Remaining\t75%\t2026-12-28T12:36:38Z\n"+
		"Claude and GPT models\tFive Hour Limit Remaining\t0%\t\n"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "Gemini Models, weekly" || got[0].UsedPercent != 25 || got[0].ResetsAt.IsZero() ||
		got[1].Name != "Claude and GPT models, five hour" || got[1].UsedPercent != 100 {
		t.Fatalf("got %+v", got)
	}
}

// A changed output must be an error, never a wrong number.
func TestUnknownFormats(t *testing.T) {
	for _, in := range []string{"", "not json", `{"result":"Not signed in"}`, `{"is_error":true,"result":"Current session: 9% used"}`,
		`{"result":"Current session: 900% used"}`, `{"result":"Current session: 9% left"}`} {
		if w, err := parseClaude([]byte(in), time.Now()); err == nil {
			t.Errorf("parseClaude(%q) = %+v, want an error", in, w)
		}
	}
	for _, in := range []string{"", "Sign in first", "Gemini\tWeekly Limit Used\t75%\t", "Gemini\tWeekly Limit Remaining\t0.75\t"} {
		if w, err := parseAgy([]byte(in), time.Now()); err == nil {
			t.Errorf("parseAgy(%q) = %+v, want an error", in, w)
		}
	}
}
