package bridge

import (
	"context"
	"strconv"
	"strings"
	"time"
)

type silentKey struct{}

// WithSilent marks a send context so Telegram delivers the message without
// sound/vibration (disable_notification=true).
func WithSilent(ctx context.Context) context.Context {
	return context.WithValue(ctx, silentKey{}, true)
}

func isSilent(ctx context.Context) bool {
	v, _ := ctx.Value(silentKey{}).(bool)
	return v
}

// InlineButton is one Telegram inline keyboard button.
type InlineButton struct {
	Text string
	Data string
}

// ButtonSender is an optional Channel extension for channels that support
// inline action buttons (Telegram).
type ButtonSender interface {
	SendButtons(ctx context.Context, text string, rows [][]InlineButton) error
}

// InQuietHours reports whether now (in its local timezone) falls inside spec
// ("HH:MM-HH:MM", e.g. "23:00-07:00" or "13:00-14:00").
func InQuietHours(spec string, now time.Time) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return false
	}
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return false
	}
	startMin, ok1 := parseHHMM(startStr)
	endMin, ok2 := parseHHMM(endStr)
	if !ok1 || !ok2 || startMin == endMin {
		return false
	}
	cur := now.Hour()*60 + now.Minute()
	if startMin < endMin {
		return cur >= startMin && cur < endMin
	}
	// Crosses midnight (e.g. 23:00-07:00).
	return cur >= startMin || cur < endMin
}

func parseHHMM(s string) (int, bool) {
	hStr, mStr, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, false
	}
	h, err1 := strconv.Atoi(hStr)
	m, err2 := strconv.Atoi(mStr)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}
