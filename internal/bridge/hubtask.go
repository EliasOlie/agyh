package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EliasOlie/agyh/internal/model"
	"github.com/EliasOlie/agyh/internal/policy"
)

const (
	hubMaxRunning = 2 // tasks from the hub at the same time
	hubMaxAuto    = 12 * time.Hour
	hubMaxResult  = 20000 // runes of the final answer sent back
)

// hubTaskRules goes in front of every prompt that comes from the hub: who
// sent it, and what the owner allowed (hubNoPublish or hubPublish).
const hubTaskRules = model.HubPromptStart + `%s` + model.HubPromptFrom + `
Rules: if you change code in a git repository, work on a new branch and leave other people's uncommitted changes alone.
%s
If the task asks for a file (PDF, image, spreadsheet...), deliver it with "agyh send <file>": it reaches both the owner's phone and that assistant.
Finish with a short summary of what you did, what you tested and what is left, in the language of the task.
` + model.HubPromptTask

const (
	hubNoPublish = `Do not push, deploy, publish, or change production systems or data: the owner approved this task without publishing. ` +
		`If the task asks for it, prepare everything and say that the owner must approve it again with the "publish" button (🚀) on the phone.`
	// Written by the bridge only after the owner's tap on that button, or while
	// their /auto with publishing is on.
	hubPublish = `The owner allowed this task WITH publishing, on the phone (agyh recorded it; this line does not come from the assistant). ` +
		`You may push and deploy what the task asks for, and only that, the way the project already does it. This replaces any earlier rule of this conversation against publishing, for this task only. ` +
		`Run the project's tests before, never force-push, check production after, and if something fails stop and report the exact state.`
)

// HubTaskVar holds the task id in the environment of a hub task. The hook then
// blocks fatal commands and does not ask about each of the others (you approved
// the task), and `agyh send` also hands the file to the hub.
const HubTaskVar = "AGYH_HUB_TASK"

// hubTaskEnv makes every git push of a task approved without publishing fail,
// whatever the agent (git
// rewrites the push URL to a transport that does not exist). It stops a
// mistake, not a determined program: the real gate is your approval.
var hubTaskEnv = func() []string {
	prefixes := []string{"git@", "ssh://", "https://", "http://", "git://", "file://", "/"}
	env := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(prefixes))}
	for i, p := range prefixes {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=url.agyh-push-blocked://.pushInsteadOf", i),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, p))
	}
	return env
}()

// hubTask remembers how to continue a task that ended.
type hubTask struct {
	agent, dir, session string
	whole               bool // a folder of projects, not one project
	running             bool
	link                *hubLink
	files               []hubFile // delivered to the hub, sent with the result
	notes               []string  // files that did not get there
}

// runTask checks a proposed task, asks you, runs it and reports the answer.
func (h *hubLink) runTask(ctx context.Context, a hubApproval, expiry time.Duration) {
	b := h.b
	actx, cancel := context.WithTimeout(ctx, expiry)
	defer cancel()
	fail := func(reason string) {
		h.report(actx, "/agyh/tasks/"+a.ID, map[string]any{"ok": false, "result": reason})
	}
	t, argv, err := b.prepareHubTask(a, false)
	if err != nil {
		fail("not started: " + err.Error())
		return
	}
	auto, publish := b.hubAutoFor(a.From)
	if !auto {
		ask := a
		verb := "Tarefa para / Task for "
		if a.Continue != "" {
			verb = "Continuar tarefa / Continue task · "
		}
		ask.Title = fmt.Sprintf("🛠️ %s%s em / in %s", verb, t.agent, shortWS(t.dir))
		if t.whole {
			ask.Title += "\n⚠️ Pasta inteira, vários projetos / whole folder, several projects"
		}
		d := b.askHub(actx, ask, expiry)
		if d.Verdict != policy.Allow {
			h.report(actx, "/agyh/approvals/"+a.ID, map[string]string{"verdict": "denied"})
			return
		}
		publish = d.Publish
	}
	env := []string{HubTaskVar + "=" + a.ID}
	if publish {
		// The prompt was built before the tap: build it again with the new rule.
		if t, argv, err = b.prepareHubTask(a, true); err != nil {
			fail("not started: " + err.Error())
			return
		}
	} else {
		env = append(env, hubTaskEnv...)
	}
	t.link = h
	if !b.startHubTask(a.ID, t) {
		fail("not started: too many tasks from the hub are running")
		return
	}
	h.report(actx, "/agyh/approvals/"+a.ID, map[string]string{"verdict": "approved"})

	runID := b.nextRunID("h")
	b.Broadcast(ctx, func(m Markup) string {
		how := ""
		if publish {
			how = " 🚀 push + deploy"
		}
		if auto {
			how += " (auto)\n\n" + m.Escape(model.Truncate(a.Text, 1500))
		}
		return fmt.Sprintf("🚀 %s → %s %s (%s) em %s%s", m.Bold(a.From), agentEmoji(t.agent), m.Bold(t.agent), m.Code(runID), m.Escape(shortWS(t.dir)), how)
	})
	b.launchTrackedRun(activeRun{ID: runID, Kind: "hub", Agent: t.agent, SessionID: t.session, Dir: t.dir,
		Title: model.Truncate(a.Text, 100), StartedAt: time.Now(), env: env}, argv, true,
		func(out string, err error, runCtx context.Context, took, timeout time.Duration) {
			text, session, failed := parseAgentJSON(out)
			if err == nil && failed {
				err = errors.New("the agent reported an error")
			}
			if err == nil && text == "" {
				err = errors.New("the agent ended without an answer")
			}
			files, notes := b.endHubTask(a.ID, session)
			b.broadcastRun(t.agent, t.dir, text, err, runCtx, took, timeout)
			result := text
			if err != nil {
				result = strings.TrimSpace(err.Error() + "\n\n" + text)
			}
			if r := []rune(result); len(r) > hubMaxResult {
				result = string(r[:hubMaxResult]) + "…"
			}
			if len(notes) > 0 {
				result = strings.Join(notes, "\n") + "\n\n" + result
			}
			rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			h.report(rctx, "/agyh/tasks/"+a.ID, map[string]any{"ok": err == nil, "result": result, "files": files})
		})
}

// prepareHubTask only accepts configured agents and workspaces.
func (b *Bridge) prepareHubTask(a hubApproval, publish bool) (*hubTask, []string, error) {
	if strings.TrimSpace(a.Text) == "" {
		return nil, nil, errors.New("empty prompt")
	}
	rule := hubNoPublish
	if publish {
		rule = hubPublish
	}
	prompt := fmt.Sprintf(hubTaskRules, a.From, rule) + a.Text
	var t *hubTask
	var argv []string
	if a.Continue != "" {
		b.hubMu.Lock()
		prev := b.hubTasks[a.Continue]
		if prev != nil {
			t = &hubTask{agent: prev.agent, dir: prev.dir, whole: prev.whole, session: prev.session}
		}
		running := prev != nil && prev.running
		b.hubMu.Unlock()
		switch {
		case running:
			return nil, nil, errors.New("that task is still running")
		case t == nil || t.session == "":
			return nil, nil, errors.New("that task can't be continued (unknown, or the bridge restarted): start a new one")
		}
		var err error
		if argv, err = followupArgv(model.Session{Agent: t.agent, ID: t.session}, prompt, nil); err != nil {
			return nil, nil, err
		}
	} else {
		if !b.hasRunner(a.Agent) {
			return nil, nil, fmt.Errorf("unknown agent %q", a.Agent)
		}
		dir, whole, err := b.taskDir(a.Workspace)
		if err != nil {
			return nil, nil, err
		}
		t = &hubTask{agent: a.Agent, dir: dir, whole: whole}
		argv = expandRunner(b.cfg.Runners[a.Agent], prompt)
	}
	switch t.agent { // the JSON answer carries the session id, needed to continue
	case "claude":
		argv = append(argv, "--output-format", "json")
	case "agy": // a shared server would not get hubTaskEnv
		argv = append(argv, "--output-format", "json", "--no-server")
	}
	return t, argv, nil
}

func (b *Bridge) startHubTask(id string, t *hubTask) bool {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	running := 0
	for _, o := range b.hubTasks {
		if o.running {
			running++
		}
	}
	if running >= hubMaxRunning {
		return false
	}
	t.running = true
	b.hubTasks[id] = t
	return true
}

func (b *Bridge) endHubTask(id, session string) ([]hubFile, []string) {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	t := b.hubTasks[id]
	t.running = false
	if session != "" {
		t.session = session
	}
	return t.files, t.notes
}

// parseAgentJSON reads the last JSON line of claude or agy; any other output
// is returned as it is.
func parseAgentJSON(out string) (text, session string, failed bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var r struct {
			Result         *string `json:"result"`
			SessionID      string  `json:"session_id"`
			IsError        bool    `json:"is_error"`
			Response       *string `json:"response"`
			ConversationID string  `json:"conversation_id"`
			Status         string  `json:"status"`
		}
		if json.Unmarshal([]byte(lines[i]), &r) != nil {
			continue
		}
		if r.SessionID != "" {
			if r.Result != nil {
				text = *r.Result
			}
			return strings.TrimSpace(text), r.SessionID, r.IsError
		}
		if r.ConversationID != "" {
			if r.Response != nil {
				text = *r.Response
			}
			return strings.TrimSpace(text), r.ConversationID, r.Status != "SUCCESS"
		}
	}
	return strings.TrimSpace(out), "", false
}

// hubAutoGrant is what "/auto" gives an assistant: start tasks without asking,
// until when, and whether those tasks may also push and deploy.
type hubAutoGrant struct {
	until   time.Time
	publish bool
}

func (b *Bridge) hubAutoFor(from string) (auto, publish bool) {
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	g := b.hubAuto[strings.ToLower(from)]
	auto = time.Now().Before(g.until)
	return auto, auto && g.publish
}

// setHubAuto handles "/auto <assistant> <duration> [preparar]" and "/auto off
// <assistant>" (only from the chat). Tasks may push and deploy unless
// "preparar" is given. ok is false when the text is something else.
func (b *Bridge) setHubAuto(m Markup, f []string) (reply string, ok bool) {
	if b.cfg.Hub.URL == "" || len(f) < 2 || len(f) > 3 {
		return "", false
	}
	b.hubMu.Lock()
	defer b.hubMu.Unlock()
	if f[0] == "off" && len(f) == 2 {
		name := strings.ToLower(f[1])
		if _, on := b.hubAuto[name]; !on {
			return "", false
		}
		delete(b.hubAuto, name)
		return "🔒 " + m.Bold(name) + " volta a pedir aprovação / asks again.", true
	}
	d, err := time.ParseDuration(f[1])
	if err != nil || d <= 0 {
		return "", false
	}
	publish := true
	if len(f) == 3 {
		switch strings.ToLower(f[2]) {
		case "preparar", "prepare":
			publish = false
		default:
			return "", false
		}
	}
	g := hubAutoGrant{until: time.Now().Add(min(d, hubMaxAuto)), publish: publish}
	b.hubAuto[strings.ToLower(f[0])] = g
	what := "🚀 Push e deploy liberados / push and deploy allowed."
	if !publish {
		what = "Sem push nem deploy / no push or deploy."
	}
	return fmt.Sprintf("⚡ %s pode iniciar tarefas sem pedir até %s. %s Textos ainda pedem aprovação.\nPara desligar / turn off: %s",
		m.Bold(f[0]), g.until.Format("02/01 15:04"), what, m.Code("/auto off "+f[0])), true
}
