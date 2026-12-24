package model

import "strings"

const (
	OriginScript = "script"
	OriginHub    = "hub:"
)

// Every prompt of a hub task starts with HubPromptStart + assistant +
// HubPromptFrom, and the task itself follows HubPromptTask.
const (
	HubPromptStart = "This task was sent by a remote assistant ("
	HubPromptFrom  = ") on the owner's behalf."
	HubPromptTask  = "\nTask:\n"
)

// ParseHubPrompt splits the first message of a hub task into the assistant
// that sent it and the task text.
func ParseHubPrompt(text string) (from, task string, ok bool) {
	rest, ok := strings.CutPrefix(text, HubPromptStart)
	if !ok {
		return "", "", false
	}
	from, rest, ok = strings.Cut(rest, HubPromptFrom)
	if !ok {
		return "", "", false
	}
	_, task, _ = strings.Cut(rest, HubPromptTask)
	return from, strings.TrimSpace(task), true
}

// Label is the title for lists, marked when no person started the session.
func (s Session) Label() string {
	if s.Origin != "" {
		return "🤖 " + s.Title
	}
	return s.Title
}
