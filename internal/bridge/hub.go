package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/EliasOlie/agyh/internal/hook"
	"github.com/EliasOlie/agyh/internal/limits"
	"github.com/EliasOlie/agyh/internal/policy"
	"github.com/EliasOlie/agyh/internal/store"
)

// The hub link is an optional outbound connection to a server you run, so a
// remote assistant can see which agents are working and how much of their
// limits is left, and ask you to approve a text. The bridge calls the hub; the
// hub can never reach the bridge, start a task or run a command. Conversations,
// titles, prompts, commands and full paths are never sent.
//
//	POST <url>/agyh/poll            hubPoll -> {"approvals": [hubApproval]} (long poll)
//	POST <url>/agyh/approvals/<id>  {"verdict": "approved" | "denied"}
const (
	hubWait       = 25 * time.Second
	hubStatusAge  = time.Minute
	hubMaxExpiry  = time.Hour
	hubMaxText    = 3500 // UTF-16 units: must fit in one Telegram message (4096), never cut
	hubMaxPending = 5
	hubTool       = "hub approval"
)

type hubApproval struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	ExpiresIn int    `json:"expires_in"` // seconds
}

type hubSession struct {
	Agent     string    `json:"agent"`
	Project   string    `json:"project"`
	UpdatedAt time.Time `json:"updated_at"`
}

type hubStatus struct {
	Machine          string          `json:"machine"`
	Running          []hubSession    `json:"running"`
	Recent           []hubSession    `json:"recent"` // last 24h, not running now
	WaitingApprovals int             `json:"waiting_approvals"`
	Limits           []limits.Report `json:"limits"`
}

type hubPoll struct {
	Status hubStatus `json:"status"`
	Known  []string  `json:"known"` // approvals already on the phone
	Wait   int       `json:"wait"`  // seconds
}

type hubLink struct {
	b          *Bridge
	url, token string
	client     *http.Client

	mu    sync.Mutex
	known map[string]time.Time // approval id -> when it can be forgotten

	status   hubStatus
	statusAt time.Time
}

// checkHubURL requires https, so the token and the texts never travel in clear
// (plain http is accepted on this machine only).
func checkHubURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("hub.url is not a valid URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("hub.url must use https")
}

func newHubLink(b *Bridge) (*hubLink, error) {
	if err := checkHubURL(b.cfg.Hub.URL); err != nil {
		return nil, err
	}
	if b.cfg.Hub.Token == "" {
		return nil, errors.New("hub.token is empty")
	}
	return &hubLink{b: b, url: strings.TrimRight(b.cfg.Hub.URL, "/"), token: b.cfg.Hub.Token,
		client: &http.Client{Timeout: hubWait + 15*time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		known: map[string]time.Time{}}, nil
}

func (h *hubLink) run(ctx context.Context) {
	backoff, failing := 5*time.Second, false
	for ctx.Err() == nil {
		err := h.pollOnce(ctx)
		if err == nil {
			if failing {
				h.b.log.Info("hub connected again")
			}
			backoff, failing = 5*time.Second, false
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if !failing {
			h.b.log.Warn("hub unreachable, retrying", "err", err)
			failing = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Minute)
	}
}

func (h *hubLink) pollOnce(ctx context.Context) error {
	// Limits take a few seconds to read at startup: send them on the next poll.
	if h.status.Limits == nil || time.Since(h.statusAt) > hubStatusAge {
		h.status, h.statusAt = h.b.hubStatus(ctx), time.Now()
	}
	var out struct {
		Approvals []hubApproval `json:"approvals"`
	}
	if err := h.post(ctx, "/agyh/poll", hubPoll{Status: h.status, Known: h.knownIDs(), Wait: int(hubWait.Seconds())}, &out); err != nil {
		return err
	}
	for _, a := range out.Approvals {
		expiry := min(time.Duration(a.ExpiresIn)*time.Second, hubMaxExpiry)
		if !validID.MatchString(a.ID) || expiry <= 0 {
			continue
		}
		h.mu.Lock()
		_, seen := h.known[a.ID]
		busy := len(h.known) >= 4*hubMaxPending
		if !seen && !busy {
			h.known[a.ID] = time.Now().Add(expiry + time.Minute)
		}
		h.mu.Unlock()
		if busy {
			return errors.New("too many approval requests from the hub")
		}
		if !seen {
			go h.answer(ctx, a, expiry)
		}
	}
	return nil
}

func (h *hubLink) knownIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := []string{}
	for id, until := range h.known {
		if time.Now().After(until) {
			delete(h.known, id)
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

// answer asks you and reports the verdict. Only an explicit tap approves:
// silence, no chat channel or a text too long to show in full are a denial.
func (h *hubLink) answer(ctx context.Context, a hubApproval, expiry time.Duration) {
	actx, cancel := context.WithTimeout(ctx, expiry)
	defer cancel()
	verdict := "denied"
	if d := h.b.askHub(actx, a, expiry); d.Verdict == policy.Allow {
		verdict = "approved"
	}
	// Retry while the request is still valid at the hub (it expires there too).
	for {
		err := h.post(actx, "/agyh/approvals/"+a.ID, map[string]string{"verdict": verdict}, nil)
		if err == nil || actx.Err() != nil {
			return
		}
		h.b.log.Warn("hub did not get the answer, retrying", "id", a.ID, "err", err)
		select {
		case <-actx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (b *Bridge) askHub(ctx context.Context, a hubApproval, expiry time.Duration) Decision {
	text := strings.TrimSpace(a.Title + "\n\n" + a.Text)
	if len(utf16.Encode([]rune(text+a.From))) > hubMaxText {
		return Decision{Verdict: policy.Deny, Reason: "text too long to show in full", By: "bridge"}
	}
	// No SessionID: autonomous mode never applies to hub requests.
	d, _ := b.ask(ctx, a.ID, hook.Request{Agent: a.From, Tool: hubTool, Summary: text}, expiry)
	return d
}

func (h *hubLink) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hub answered %s", resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// hubStatus is everything the hub learns about this machine.
func (b *Bridge) hubStatus(ctx context.Context) hubStatus {
	st := hubStatus{Machine: b.cfg.MachineName(), Running: []hubSession{}, Recent: []hubSession{},
		WaitingApprovals: len(b.approvals.Pending())}
	b.limitsMu.Lock()
	st.Limits = b.limitsLast
	b.limitsMu.Unlock()

	seen := map[string]bool{}
	for _, r := range b.snapshotRuns() {
		seen[r.Agent+":"+r.SessionID] = r.SessionID != ""
		st.Running = append(st.Running, hubSession{r.Agent, shortFolder(r.Dir), r.StartedAt})
	}
	hits, err := b.store.List(ctx, store.Filter{Limit: 15})
	if err != nil {
		b.log.Warn("hub status: list sessions", "err", err)
	}
	for _, s := range hits {
		if seen[s.Key()] || time.Since(s.UpdatedAt) > 24*time.Hour {
			continue
		}
		item := hubSession{s.Agent, shortFolder(s.Workspace), s.UpdatedAt}
		if len(s.Projects) > 0 {
			item.Project = s.Projects[0]
		}
		if live, ok := b.liveSession(s.Agent, s.ID); ok && live.Busy() {
			st.Running = append(st.Running, item)
		} else {
			st.Recent = append(st.Recent, item)
		}
	}
	return st
}
