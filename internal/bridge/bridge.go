// Package bridge is the long-running daemon that connects local agent hooks
// to your phone. Hooks call a loopback HTTP API; the bridge fans approval
// requests out to every connected chat channel (Telegram, WhatsApp) and the
// first answer wins. The same channels accept commands (/chats, /search,
// /new, …) so you can drive your agents from anywhere.
package bridge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EliasOlie/agyh/internal/agentkit"
	"github.com/EliasOlie/agyh/internal/config"
	"github.com/EliasOlie/agyh/internal/hook"
	"github.com/EliasOlie/agyh/internal/limits"
	"github.com/EliasOlie/agyh/internal/policy"
	"github.com/EliasOlie/agyh/internal/store"
	vaultsync "github.com/EliasOlie/agyh/internal/sync"
)

// Markup formats text for one chat platform.
type Markup interface {
	Bold(s string) string
	// Code is inline code (on Telegram, tapping it copies it).
	Code(s string) string
	// Pre is a code block (on Telegram, with a copy button).
	Pre(s, lang string) string
	Escape(s string) string
	// Markdown renders an agent's Markdown reply.
	Markdown(md string) string
}

// Channel is a chat platform the bridge talks through.
type Channel interface {
	Name() string
	Markup() Markup
	// Run receives messages until ctx is done, calling b.HandleText / b.Decide.
	Run(ctx context.Context, b *Bridge) error
	Send(ctx context.Context, text string) error
	PromptApproval(ctx context.Context, a *Approval) error
	ApprovalResolved(ctx context.Context, a *Approval, d Decision) error
}

type Bridge struct {
	cfg       *config.Config
	store     *store.Store
	policy    *policy.Policy
	approvals *Approvals
	log       *slog.Logger
	runner    Runner
	// vaultSync runs one cloud-vault sync (replaceable in tests); syncing
	// guards against overlapping /sync commands.
	vaultSync func(context.Context) (vaultsync.SyncResult, error)
	syncing   atomic.Bool
	// Automatic sync (autosync.go): kicks after sessions end, and whether
	// the last automatic sync failed (to tell the phone once, not every time).
	syncKick             chan struct{}
	syncFailing          atomic.Bool
	autoFirst, autoAfter time.Duration

	homes                       func() []agentkit.Home
	ledgerPath, propagationPath string
	propagating                 sync.Mutex

	// Files: received ones land in inbox; protected dirs are never sent from.
	inbox     string
	protected []string
	attached  attachments

	// Live session detection, active background runs, and follow-up queue.
	liveSession   func(agent, sessionID string) (LiveSession, bool)
	transcriber   Transcriber
	runTimeout    time.Duration
	runWarnBefore time.Duration
	runHeartbeat  time.Duration
	followMu      sync.Mutex
	followups     map[string][]string
	runsMu        sync.Mutex
	runs          map[string]*activeRun
	runSeq        atomic.Int64

	// Hub tasks (hubtask.go): who may start one without asking, and until when.
	hubMu    sync.Mutex
	hubAuto  map[string]hubAutoGrant
	hubTasks map[string]*hubTask

	// Plan limits of the installed agents (limits.go).
	limitsRead func(context.Context) []limits.Report
	limitsMu   sync.Mutex
	limitsLast []limits.Report
	limitsAt   time.Time

	mu       sync.RWMutex
	channels []Channel
}

type Options struct {
	Config    *config.Config
	Store     *store.Store
	Policy    *policy.Policy
	StatePath string
	Logger    *slog.Logger
	Runner    Runner
	// Skill propagation (see propagate.go): the agents to watch, agyh's
	// install ledger and the propagation state. Homes defaults to agentkit.All.
	Homes           func() []agentkit.Home
	LedgerPath      string
	PropagationPath string
	// Inbox receives files sent from the phone. Protected directories
	// (agyh's config and data) are never sent from, the inbox excepted.
	Inbox     string
	Protected []string
}

func New(o Options) *Bridge {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Runner == nil {
		o.Runner = ExecRunner{}
	}
	if o.Policy == nil {
		o.Policy = policy.MustDefault()
	}
	b := &Bridge{cfg: o.Config, store: o.Store, policy: o.Policy, approvals: NewApprovals(o.StatePath),
		log: o.Logger, runner: o.Runner}
	b.vaultSync = b.runVaultSync
	b.syncKick = make(chan struct{}, 1)
	b.autoFirst, b.autoAfter = autoSyncFirst, autoSyncAfter
	b.homes, b.ledgerPath, b.propagationPath = o.Homes, o.LedgerPath, o.PropagationPath
	b.inbox, b.protected = o.Inbox, o.Protected
	if b.homes == nil {
		b.homes = agentkit.All
	}
	b.liveSession = findLiveSession
	b.limitsRead = limits.Read
	b.hubAuto, b.hubTasks = map[string]hubAutoGrant{}, map[string]*hubTask{}
	b.transcriber = newDefaultTranscriber(o.Config.Transcribe)
	b.runTimeout = 3 * time.Hour
	b.runWarnBefore = 10 * time.Minute
	b.runHeartbeat = 30 * time.Minute
	b.followups = make(map[string][]string)
	b.runs = make(map[string]*activeRun)
	return b
}

func (b *Bridge) AddChannel(c Channel) {
	if tg, ok := c.(*Telegram); ok {
		if b.store != nil {
			tg.setStore(b.store)
		}
		if b.cfg != nil {
			tg.setFileTTLs(b.cfg.Files.ExportTTLDuration(), b.cfg.Files.AutoDeleteDuration())
		}
	}
	b.mu.Lock()
	b.channels = append(b.channels, c)
	b.mu.Unlock()
}

func (b *Bridge) Channels() []Channel {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]Channel(nil), b.channels...)
}

func (b *Bridge) Approvals() *Approvals { return b.approvals }

// Serve starts the loopback API and every channel, and blocks until ctx is done.
func (b *Bridge) Serve(ctx context.Context) error {
	if err := checkLoopback(b.cfg.Bridge.Addr); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", b.cfg.Bridge.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w (is another bridge running?)", b.cfg.Bridge.Addr, err)
	}
	srv := &http.Server{Handler: b.Handler(), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1+len(b.Channels()))
	go func() { errc <- srv.Serve(ln) }()
	for _, c := range b.Channels() {
		go func(c Channel) {
			if err := c.Run(ctx, b); err != nil && !errors.Is(err, context.Canceled) {
				b.log.Error("channel stopped", "channel", c.Name(), "err", err)
			}
		}(c)
	}
	if b.cfg.Sync.AutoSyncEnabled() {
		go b.runAutoSync(ctx)
	}
	if len(b.cfg.Schedules) > 0 {
		go b.runScheduler(ctx)
	}
	if b.cfg.Hub.URL != "" {
		if link, err := newHubLink(b); err != nil {
			b.log.Error("hub link is off", "err", err)
		} else {
			go link.run(ctx)
		}
	}
	if b.cfg.Limits.Alerts || b.cfg.Hub.URL != "" {
		go b.watchLimits(ctx)
	}
	b.log.Info("bridge listening", "addr", b.cfg.Bridge.Addr, "channels", len(b.Channels()))
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

// The API can approve shell commands, so it must never leave the machine.
func checkLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("bridge.addr must be a loopback address, got %q", addr)
	}
	return nil
}

// Handler exposes the hook API. Every route needs the bearer secret.
func (b *Bridge) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		names := []string{}
		for _, c := range b.Channels() {
			names = append(names, c.Name())
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": names})
	})
	mux.HandleFunc("POST /v1/approvals", b.handleApproval)
	mux.HandleFunc("POST /v1/approvals/{id}/decision", b.handleExternalDecision)
	mux.HandleFunc("POST /v1/notify", b.handleNotify)
	mux.HandleFunc("POST /v1/files", b.handleFiles)
	mux.HandleFunc("POST /v1/followups/pop", b.handlePopFollowup)
	return b.auth(mux)
}

func (b *Bridge) auth(next http.Handler) http.Handler {
	want := []byte("Bearer " + b.cfg.Bridge.Secret)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if b.cfg.Bridge.Secret == "" || subtle.ConstantTimeCompare(got, want) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ApprovalRequest is the body hooks send.
type ApprovalRequest struct {
	ID      string       `json:"id"`
	Request hook.Request `json:"request"`
}

// ApprovalResponse is what hooks get back.
type ApprovalResponse struct {
	ID      string `json:"id"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	By      string `json:"by"`
}

func (b *Bridge) handleApproval(w http.ResponseWriter, r *http.Request) {
	var in ApprovalRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	// Defense in depth: the hook already checked, but the bridge never approves a fatal command.
	if in.Request.IsShell() {
		if v, reason := b.policy.Classify(in.Request.Command); v == policy.Deny {
			writeJSON(w, http.StatusOK, ApprovalResponse{ID: in.ID, Verdict: "deny", Reason: reason, By: "policy"})
			return
		}
	}
	d, id := b.AskHuman(r.Context(), in.ID, in.Request)
	writeJSON(w, http.StatusOK, ApprovalResponse{ID: id, Verdict: d.Verdict.String(), Reason: d.Reason, By: d.By})
}

// AskHuman sends a request to every chat channel and waits for the first
// answer, the approval timeout, or ctx. Sessions in autonomous mode are
// allowed at once; with no channel connected the answer is Ask. It also
// returns the approval id actually used (a duplicate or invalid id is replaced).
func (b *Bridge) AskHuman(ctx context.Context, id string, req hook.Request) (Decision, string) {
	if req.SessionID != "" && b.approvals.IsAuto(req.Agent+":"+req.SessionID) {
		return Decision{Verdict: policy.Allow, Reason: "autonomous mode", By: "auto"}, id
	}
	return b.ask(ctx, id, req, b.cfg.ApprovalTimeout())
}

// ask prompts every channel and waits for a person, up to timeout.
func (b *Bridge) ask(ctx context.Context, id string, req hook.Request, timeout time.Duration) (Decision, string) {
	channels := b.Channels()
	if len(channels) == 0 {
		return Decision{Verdict: policy.Ask, Reason: "no chat channel connected", By: "bridge"}, id
	}
	ap := b.approvals.Create(id, req)
	for _, c := range channels {
		if err := c.PromptApproval(ctx, ap); err != nil {
			b.log.Warn("prompt approval failed", "channel", c.Name(), "err", err)
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ap.Done():
		return ap.Decision(), ap.ID
	case <-timer.C:
		return b.Decide(context.Background(), ap.ID, Decision{Verdict: policy.Ask, Reason: "no answer in time", By: "timeout"}, false), ap.ID
	case <-ctx.Done(): // the hook gave up (agent cancelled, or answered in the terminal)
		return b.Decide(context.Background(), ap.ID, Decision{Verdict: policy.Ask, Reason: "request cancelled", By: "cancelled"}, false), ap.ID
	}
}

func (b *Bridge) handleExternalDecision(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Verdict string `json:"verdict"`
		By      string `json:"by"`
		Auto    bool   `json:"auto"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	v := map[string]policy.Verdict{"allow": policy.Allow, "deny": policy.Deny, "ask": policy.Ask}[in.Verdict]
	if in.By == "" {
		in.By = "terminal"
	}
	d := b.Decide(r.Context(), r.PathValue("id"), Decision{Verdict: v, Reason: "answered in " + in.By, By: in.By}, in.Auto)
	writeJSON(w, http.StatusOK, ApprovalResponse{ID: r.PathValue("id"), Verdict: d.Verdict.String(), Reason: d.Reason, By: d.By})
}

func (b *Bridge) handleNotify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text     string `json:"text"`
		Markdown bool   `json:"markdown"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil || strings.TrimSpace(in.Text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "text required"})
		return
	}
	b.kickSync() // only the Stop hook notifies: a session just ended
	// Deliver in the background: hooks wait only a few seconds, and a slow
	// network to Telegram (and its retries) must not cancel the message.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if InQuietHours(b.cfg.Bridge.QuietHours, time.Now()) {
			ctx = WithSilent(ctx)
		}
		b.BroadcastButtons(ctx, func(m Markup) (string, [][]InlineButton) {
			text := in.Text
			if tag := b.machineTag(); tag != "" {
				text = tag + " · " + text
			}
			if !in.Markdown {
				return m.Escape(text), nil
			}
			rendered, truncated := renderNotificationMarkdown(m, text)
			var rows [][]InlineButton
			if truncated {
				if ref := extractSessionRefText(text); ref != "" {
					rows = [][]InlineButton{{
						{Text: "📝 Baixar .md", Data: "cmd:/export " + ref},
					}}
				}
			}
			return rendered, rows
		})
	}()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// EnqueueFollowup stores a phone message to be delivered to a live PC session
// on its next Stop hook instead of spawning a duplicate concurrent process.
func (b *Bridge) EnqueueFollowup(agent, sessionID, prompt string) {
	if agent == "" || sessionID == "" || strings.TrimSpace(prompt) == "" {
		return
	}
	key := agent + ":" + sessionID
	b.followMu.Lock()
	if b.followups == nil {
		b.followups = make(map[string][]string)
	}
	b.followups[key] = append(b.followups[key], prompt)
	b.followMu.Unlock()
}

// PopFollowup drains all queued phone messages for a session.
func (b *Bridge) PopFollowup(agent, sessionID string) (string, bool) {
	if agent == "" || sessionID == "" {
		return "", false
	}
	key := agent + ":" + sessionID
	b.followMu.Lock()
	msgs := b.followups[key]
	delete(b.followups, key)
	b.followMu.Unlock()
	if len(msgs) == 0 {
		return "", false
	}
	return strings.Join(msgs, "\n\n"), true
}

// QueuedFollowup summarizes phone messages waiting for a busy PC session.
type QueuedFollowup struct {
	Agent     string
	SessionID string
	Messages  []string
}

// QueuedFollowups returns a snapshot of all queued follow-ups.
func (b *Bridge) QueuedFollowups() []QueuedFollowup {
	b.followMu.Lock()
	defer b.followMu.Unlock()
	out := make([]QueuedFollowup, 0, len(b.followups))
	for k, msgs := range b.followups {
		if len(msgs) == 0 {
			continue
		}
		agent, sid, _ := strings.Cut(k, ":")
		out = append(out, QueuedFollowup{
			Agent:     agent,
			SessionID: sid,
			Messages:  append([]string(nil), msgs...),
		})
	}
	return out
}

// CancelFollowup removes queued follow-ups whose session id matches ref (exact
// or prefix).
func (b *Bridge) CancelFollowup(ref string) (QueuedFollowup, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return QueuedFollowup{}, false
	}
	b.followMu.Lock()
	defer b.followMu.Unlock()
	for k, msgs := range b.followups {
		agent, sid, _ := strings.Cut(k, ":")
		if sid == ref || strings.HasPrefix(sid, ref) || k == ref {
			delete(b.followups, k)
			return QueuedFollowup{Agent: agent, SessionID: sid, Messages: msgs}, true
		}
	}
	return QueuedFollowup{}, false
}

func (b *Bridge) handlePopFollowup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Agent     string `json:"agent"`
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	prompt, _ := b.PopFollowup(in.Agent, in.SessionID)
	writeJSON(w, http.StatusOK, map[string]string{"prompt": prompt})
}

// Decide resolves an approval (first answer wins) and updates every channel.
// With auto=true the whole session switches to autonomous mode.
// It returns the effective decision, which may be an earlier one.
func (b *Bridge) Decide(ctx context.Context, id string, d Decision, auto bool) Decision {
	if d.Publish && !b.approvals.isHubTask(id) {
		d.Publish = false // means nothing for any other request
	}
	ap, won := b.approvals.Resolve(id, d)
	if ap == nil {
		return Decision{Verdict: policy.Ask, Reason: "approval not found or already decided", By: "bridge"}
	}
	if !won {
		return ap.Decision()
	}
	if auto && d.Verdict == policy.Allow && ap.Req.SessionID != "" {
		b.approvals.SetAuto(ap.SessionKey(), true)
	}
	for _, c := range b.Channels() {
		if err := c.ApprovalResolved(ctx, ap, d); err != nil {
			b.log.Warn("update approval message failed", "channel", c.Name(), "err", err)
		}
	}
	b.log.Info("approval decided", "id", id, "verdict", d.Verdict.String(), "by", d.By)
	return d
}

// Broadcast sends a message to every channel, rendered with each channel's markup.
func (b *Bridge) Broadcast(ctx context.Context, render func(Markup) string) {
	for _, c := range b.Channels() {
		if err := c.Send(ctx, render(c.Markup())); err != nil {
			b.log.Warn("send failed", "channel", c.Name(), "err", err)
		}
	}
}

// BroadcastButtons sends a message with optional inline action buttons to
// channels that support them (falling back to plain Send on other channels).
func (b *Bridge) BroadcastButtons(ctx context.Context, render func(Markup) (string, [][]InlineButton)) {
	for _, c := range b.Channels() {
		text, rows := render(c.Markup())
		var err error
		if bs, ok := c.(ButtonSender); ok && len(rows) > 0 {
			err = bs.SendButtons(ctx, text, rows)
		} else {
			err = c.Send(ctx, text)
		}
		if err != nil {
			b.log.Warn("send failed", "channel", c.Name(), "err", err)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
