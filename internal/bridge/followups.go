package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/store"
)

// A phone message for a session that is busy on this machine waits in the
// index (it survives a restart) until the session's Stop hook takes it, or
// until watchFollowups sees that no Stop is coming. Either way you are told.
const (
	followupEvery = 15 * time.Second
	followupSlow  = 10 * time.Minute
	// Older orders are given back instead of run: things changed meanwhile.
	followupMaxAge = 12 * time.Hour
)

// EnqueueFollowup stores a phone message to be delivered to a live PC session
// on its next Stop hook instead of spawning a duplicate concurrent process.
func (b *Bridge) EnqueueFollowup(agent, sessionID, prompt string) error {
	if agent == "" || sessionID == "" || strings.TrimSpace(prompt) == "" {
		return errors.New("nothing to queue")
	}
	return b.store.AddFollowup(context.Background(),
		store.Followup{Agent: agent, SessionID: sessionID, Prompt: prompt, CreatedAt: time.Now()})
}

// PopFollowup drains all queued phone messages for a session.
func (b *Bridge) PopFollowup(agent, sessionID string) (string, bool) {
	fs, err := b.store.TakeFollowups(context.Background(), agent, sessionID)
	if err != nil {
		b.log.Warn("take queued messages", "err", err)
	}
	if len(fs) == 0 {
		return "", false
	}
	msgs := make([]string, len(fs))
	for i, f := range fs {
		msgs[i] = f.Prompt
	}
	return strings.Join(msgs, "\n\n"), true
}

// QueuedFollowup summarizes phone messages waiting for a busy PC session.
type QueuedFollowup struct {
	Agent     string
	SessionID string
	Messages  []string
	Since     time.Time // the oldest one
}

// QueuedFollowups returns a snapshot of all queued follow-ups, oldest first.
func (b *Bridge) QueuedFollowups() []QueuedFollowup {
	fs, err := b.store.Followups(context.Background())
	if err != nil {
		b.log.Warn("read queued messages", "err", err)
	}
	var out []QueuedFollowup
	for _, f := range fs {
		i := slices.IndexFunc(out, func(q QueuedFollowup) bool { return q.Agent == f.Agent && q.SessionID == f.SessionID })
		if i < 0 {
			i = len(out)
			out = append(out, QueuedFollowup{Agent: f.Agent, SessionID: f.SessionID, Since: f.CreatedAt})
		}
		out[i].Messages = append(out[i].Messages, f.Prompt)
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
	for _, q := range b.QueuedFollowups() {
		if strings.HasPrefix(q.SessionID, ref) || q.Agent+":"+q.SessionID == ref {
			_, ok := b.PopFollowup(q.Agent, q.SessionID)
			return q, ok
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
	prompt, ok := b.PopFollowup(in.Agent, in.SessionID)
	writeJSON(w, http.StatusOK, map[string]string{"prompt": prompt})
	if ok { // after answering: the hook only waits two seconds
		go b.tellFollowup(in.Agent, in.SessionID, "📬 %s: mensagem entregue à sessão aberta no PC. / Delivered to the session open on the PC.")
	}
}

func (b *Bridge) tellFollowup(agent, sessionID, format string) {
	b.Broadcast(context.Background(), func(m Markup) string {
		return fmt.Sprintf(format, agentEmoji(agent)+" "+m.Bold(agent)+" ("+m.Code(model.Session{ID: sessionID}.ShortID())+")")
	})
}

func (b *Bridge) watchFollowups(ctx context.Context) {
	tick := time.NewTicker(followupEvery)
	defer tick.Stop()
	for {
		b.deliverFollowups(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// deliverFollowups runs the queued messages whose session stopped or closed
// without taking them.
func (b *Bridge) deliverFollowups(ctx context.Context, now time.Time) {
	for _, q := range b.QueuedFollowups() {
		key := q.Agent + ":" + q.SessionID
		if now.Sub(q.Since) > followupMaxAge {
			if text, ok := b.PopFollowup(q.Agent, q.SessionID); ok {
				b.giveBack(q, text, "esperou demais e não foi executada / waited too long, not run")
			}
			continue
		}
		if live, open := b.liveSession(q.Agent, q.SessionID); open && live.Busy() {
			if now.Sub(q.Since) > followupSlow && !b.followSlow[key] {
				b.followSlow[key] = true
				b.tellFollowup(q.Agent, q.SessionID, "⏳ %s ainda está ocupado: sua mensagem continua na fila. / Still busy, your message is queued.")
			}
			continue
		}
		if run, _ := b.findRun(q.SessionID); run != nil {
			continue // already answering you: next in line
		}
		sess, err := b.store.Resolve(ctx, key)
		if ctx.Err() != nil {
			return
		}
		text, ok := b.PopFollowup(q.Agent, q.SessionID)
		if !ok {
			continue
		}
		delete(b.followSlow, key)
		var argv []string
		if err == nil {
			argv, err = followupArgv(sess, text, nil)
		}
		if err != nil {
			b.giveBack(q, text, err.Error())
			continue
		}
		b.tellFollowup(q.Agent, q.SessionID, "📬 %s: mensagem saiu da fila, a resposta chega aqui. / Out of the queue, the answer comes here.")
		b.continueSession(sess, argv)
	}
}

// giveBack returns a message that can't be delivered, so it is never lost silently.
func (b *Bridge) giveBack(q QueuedFollowup, text, why string) {
	delete(b.followSlow, q.Agent+":"+q.SessionID)
	b.Broadcast(context.Background(), func(m Markup) string {
		return fmt.Sprintf("⚠️ Mensagem para / message for %s (%s): %s\n\n%s", m.Bold(q.Agent),
			m.Code(model.Session{ID: q.SessionID}.ShortID()), m.Escape(why), m.Escape(model.Truncate(text, 1500)))
	})
}
