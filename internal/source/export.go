package source

import (
	"fmt"
	"strings"

	"github.com/EliasOlie/agyh/internal/model"
)

// RenderMarkdown formats a session and its messages as clean, readable Markdown.
func RenderMarkdown(sess model.Session, msgs []model.Message) string {
	var sb strings.Builder
	title := strings.TrimSpace(sess.Title)
	if title == "" {
		title = sess.ShortID()
	}
	fmt.Fprintf(&sb, "# %s\n\n", title)
	fmt.Fprintf(&sb, "- **Agent:** `%s`\n", sess.Agent)
	fmt.Fprintf(&sb, "- **Session ID:** `%s`\n", sess.ID)
	if sess.Workspace != "" {
		fmt.Fprintf(&sb, "- **Workspace:** `%s`\n", sess.Workspace)
	}
	if !sess.StartedAt.IsZero() {
		fmt.Fprintf(&sb, "- **Started:** %s\n", sess.StartedAt.Format("2006-01-02 15:04:05"))
	}
	if !sess.UpdatedAt.IsZero() {
		fmt.Fprintf(&sb, "- **Updated:** %s\n", sess.UpdatedAt.Format("2006-01-02 15:04:05"))
	}
	fmt.Fprintf(&sb, "- **Messages:** %d\n\n---\n\n", len(msgs))
	for _, m := range msgs {
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		role := "User"
		if strings.EqualFold(m.Role, "assistant") {
			role = "Assistant"
		} else if m.Role != "" && !strings.EqualFold(m.Role, "user") {
			role = m.Role
		}
		if !m.At.IsZero() {
			fmt.Fprintf(&sb, "## %s _(%s)_\n\n", role, m.At.Format("15:04:05"))
		} else {
			fmt.Fprintf(&sb, "## %s\n\n", role)
		}
		sb.WriteString(text)
		sb.WriteString("\n\n")
	}
	return sb.String()
}
