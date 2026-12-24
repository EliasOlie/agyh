// Package limits reads how much of each coding agent's plan is used, by asking
// the agent's own CLI (`claude -p /usage`, `agy usage`). agyh never reads,
// copies or stores the agents' credentials. An output it does not recognize is
// reported as an error, never as a number.
package limits

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Window is one usage limit (e.g. Claude's 5-hour session or its week).
type Window struct {
	Name        string    `json:"name"`
	UsedPercent int       `json:"used_percent"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`
	// ResetText is the agent's own wording, when its time could not be parsed.
	ResetText string `json:"reset_text,omitempty"`
}

// Report is what one agent answered. Err is set when it could not be read.
type Report struct {
	Agent   string    `json:"agent"`
	Windows []Window  `json:"windows,omitempty"`
	Err     string    `json:"error,omitempty"`
	ReadAt  time.Time `json:"read_at"`
}

var errFormat = errors.New("could not read the limits (unknown output format)")

type reader struct {
	agent string
	argv  []string
	parse func(out []byte, now time.Time) ([]Window, error)
}

var readers = []reader{
	// No session is saved and no MCP server starts; /usage makes no model call.
	{"claude", []string{"claude", "-p", "/usage", "--no-session-persistence", "--strict-mcp-config", "--output-format", "json"}, parseClaude},
	{"agy", []string{"agy", "usage"}, parseAgy},
}

// Read asks every installed agent, in parallel. Agents that are not installed
// are left out.
func Read(ctx context.Context) []Report {
	out := make([]*Report, len(readers))
	var wg sync.WaitGroup
	for i, r := range readers {
		if _, err := exec.LookPath(r.argv[0]); err != nil {
			continue
		}
		wg.Go(func() {
			rep := &Report{Agent: r.agent}
			raw, err := run(ctx, r.argv)
			rep.ReadAt = time.Now()
			if err == nil {
				rep.Windows, err = r.parse(raw, rep.ReadAt)
			}
			if err != nil {
				rep.Err = err.Error()
			}
			out[i] = rep
		})
	}
	wg.Wait()
	reports := []Report{}
	for _, r := range out {
		if r != nil {
			reports = append(reports, *r)
		}
	}
	return reports
}

func run(ctx context.Context, argv []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "AGYH_HEADLESS=1", "AGYH_BRIDGE_RUN=1")
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, errors.New("the agent took too long to answer")
	}
	if err != nil {
		// stderr may name accounts or paths: keep it out of the report.
		return nil, errors.New("the agent's usage command failed (signed out, or an old version?)")
	}
	return out, nil
}

// "Current week (all models): 69% used · day 4 of 7 · resets Dec 27, 11pm (America/Recife)"
var claudeLine = regexp.MustCompile(`(?m)^Current ([^:\n]+): (\d{1,3})% used\b([^\n]*)$`)
var claudeReset = regexp.MustCompile(`resets (.+?)(?: \(([^)]+)\))?\s*$`)

func parseClaude(raw []byte, now time.Time) ([]Window, error) {
	var res struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.IsError {
		return nil, errFormat
	}
	var out []Window
	for _, m := range claudeLine.FindAllStringSubmatch(res.Result, -1) {
		used, ok := percent(m[2])
		if !ok {
			return nil, errFormat
		}
		w := Window{Name: m[1], UsedPercent: used}
		if r := claudeReset.FindStringSubmatch(m[3]); r != nil {
			if at, ok := parseReset(r[1], r[2], now); ok {
				w.ResetsAt = at
			} else {
				w.ResetText = strings.TrimSpace(strings.TrimPrefix(r[0], "resets "))
			}
		}
		out = append(out, w)
	}
	if len(out) == 0 {
		return nil, errFormat
	}
	return out, nil
}

// parseReset reads "Dec 27, 11pm", "Dec 27, 11:30pm", "3pm" or "3:45pm".
func parseReset(s, zone string, now time.Time) (time.Time, bool) {
	loc := now.Location()
	if zone != "" {
		l, err := time.LoadLocation(zone)
		if err != nil {
			return time.Time{}, false
		}
		loc = l
	}
	n := now.In(loc)
	for _, layout := range []string{"Jan 2, 3pm", "Jan 2, 3:04pm"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			at := time.Date(n.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, loc)
			if at.Before(n.AddDate(0, -6, 0)) { // read in December, resets in January
				at = at.AddDate(1, 0, 0)
			}
			return at, true
		}
	}
	for _, layout := range []string{"3pm", "3:04pm"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			at := time.Date(n.Year(), n.Month(), n.Day(), t.Hour(), t.Minute(), 0, 0, loc)
			if at.Before(n) {
				at = at.AddDate(0, 0, 1)
			}
			return at, true
		}
	}
	return time.Time{}, false
}

// parseAgy reads tab-separated rows: group, "... Limit Remaining", "75%", reset (RFC 3339 or empty).
func parseAgy(raw []byte, _ time.Time) ([]Window, error) {
	var out []Window
	for line := range strings.Lines(string(raw)) {
		f := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
		if len(f) < 3 || !strings.HasSuffix(f[1], " Remaining") {
			continue
		}
		left, ok := percent(strings.TrimSuffix(f[2], "%"))
		if !ok || !strings.HasSuffix(f[2], "%") {
			return nil, errFormat
		}
		w := Window{Name: f[0] + ", " + strings.ToLower(strings.TrimSuffix(f[1], " Limit Remaining")), UsedPercent: 100 - left}
		if len(f) > 3 && f[3] != "" {
			if at, err := time.Parse(time.RFC3339, f[3]); err == nil {
				w.ResetsAt = at
			} else {
				w.ResetText = f[3]
			}
		}
		out = append(out, w)
	}
	if len(out) == 0 {
		return nil, errFormat
	}
	return out, nil
}

func percent(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0 && n <= 100
}
