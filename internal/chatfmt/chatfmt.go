// Package chatfmt turns the Markdown agents write into what each chat app
// renders: Telegram's HTML subset (code blocks get a copy button, inline
// code copies on tap) and WhatsApp's own markup. It also splits long
// messages without breaking a code block or leaving a tag open.
//
// It covers what agents actually produce, not all of CommonMark: fenced code,
// headings, lists (with task boxes), quotes, rules, pipe tables (shown as a
// monospace block), and inline code, bold, italic, strikethrough and links.
// Anything it does not recognise is shown as plain text, never dropped.
package chatfmt

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type kind int

const (
	para kind = iota
	heading
	item
	quote
	code
	table
	rule
)

type block struct {
	kind   kind
	text   string     // inline Markdown (code: raw text)
	lang   string     // code
	rows   [][]string // table raw cells (row 0 = header)
	indent int        // item nesting level
	marker string     // item: "•", "1.", "☐", "☑"
	gap    bool       // preceded by a blank line
}

var (
	reHeading  = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.*?)[ \t]*#*[ \t]*$`)
	reRule     = regexp.MustCompile(`^ {0,3}(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	reItem     = regexp.MustCompile(`^([ \t]*)([-*+]|\d{1,9}[.)])[ \t]+(.*)$`)
	reTask     = regexp.MustCompile(`^\[([ xX])\][ \t]+`)
	reQuote    = regexp.MustCompile(`^ {0,3}>[ \t]?(.*)$`)
	reFence    = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})[ \t]*([^`\\s]*)")
	reTableSep = regexp.MustCompile(`^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$`)
	reLang     = regexp.MustCompile(`^[A-Za-z0-9_+#.-]{1,20}$`)
)

func parse(md string) []block {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var out []block
	gap := false
	add := func(b block) {
		b.gap = gap && len(out) > 0
		gap = false
		out = append(out, b)
	}
	last := func() *block {
		if len(out) == 0 {
			return nil
		}
		return &out[len(out)-1]
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			gap = true
			continue
		}
		if m := reFence.FindStringSubmatch(line); m != nil {
			fence := m[1]
			var body []string
			for i++; i < len(lines); i++ {
				t := strings.TrimSpace(lines[i])
				if strings.HasPrefix(t, fence[:3]) && strings.Trim(t, fence[:1]) == "" && len(t) >= len(fence) {
					break
				}
				body = append(body, lines[i])
			}
			lang := m[2]
			if !reLang.MatchString(lang) {
				lang = ""
			}
			add(block{kind: code, text: strings.Join(body, "\n"), lang: lang})
			continue
		}
		if m := reHeading.FindStringSubmatch(line); m != nil {
			add(block{kind: heading, text: m[2]})
			continue
		}
		if reRule.MatchString(line) {
			add(block{kind: rule})
			continue
		}
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "|") {
			var rows []string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|"); i++ {
				if !reTableSep.MatchString(lines[i]) {
					rows = append(rows, strings.TrimSpace(lines[i]))
				}
			}
			i--
			aligned, cells := alignTable(rows)
			add(block{kind: table, text: aligned, rows: cells})
			continue
		}
		if m := reItem.FindStringSubmatch(line); m != nil {
			marker, text := "•", m[3]
			if c := m[2][0]; c >= '0' && c <= '9' {
				marker = strings.TrimRight(m[2], ".)") + "."
			}
			if t := reTask.FindStringSubmatch(text); t != nil {
				marker, text = "☐", text[len(t[0]):]
				if t[1] != " " {
					marker = "☑"
				}
			}
			indent := len(strings.ReplaceAll(m[1], "\t", "    ")) / 2
			add(block{kind: item, text: text, marker: marker, indent: min(indent, 4)})
			continue
		}
		if m := reQuote.FindStringSubmatch(line); m != nil {
			if l := last(); l != nil && l.kind == quote && !gap {
				l.text += "\n" + m[1]
			} else {
				add(block{kind: quote, text: m[1]})
			}
			continue
		}
		// A plain line continues the paragraph or list item right above it.
		if l := last(); l != nil && !gap && (l.kind == para || l.kind == item) {
			l.text += "\n" + strings.TrimSpace(line)
			continue
		}
		add(block{kind: para, text: strings.TrimSpace(line)})
	}
	return out
}

// alignTable pads pipe-table cells into columns, for a monospace block, and
// returns the parsed cells for mobile-friendly rendering of wide tables.
func alignTable(rows []string) (string, [][]string) {
	var cells [][]string
	var widths []int
	for _, r := range rows {
		r = strings.TrimSuffix(strings.TrimPrefix(r, "|"), "|")
		var row []string
		for j, c := range strings.Split(r, "|") {
			c = strings.TrimSpace(stripInline(c))
			row = append(row, c)
			if j >= len(widths) {
				widths = append(widths, 0)
			}
			widths[j] = max(widths[j], utf8.RuneCountInString(c))
		}
		cells = append(cells, row)
	}
	var sb strings.Builder
	for i, row := range cells {
		if i > 0 {
			sb.WriteByte('\n')
		}
		for j, c := range row {
			if j > 0 {
				sb.WriteString("  ")
			}
			sb.WriteString(c)
			if j < len(row)-1 {
				sb.WriteString(strings.Repeat(" ", widths[j]-utf8.RuneCountInString(c)))
			}
		}
	}
	return sb.String(), cells
}

// --- inline

type span struct {
	kind     byte // 't' text, 'c' code, 'b' bold, 'i' italic, 's' strike, 'a' link
	text     string
	url      string
	children []span
}

func isPunct(r byte) bool { return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", r) >= 0 }

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func runeBefore(s string, i int) rune {
	if i <= 0 {
		return ' '
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

func runeAt(s string, i int) rune {
	if i >= len(s) {
		return ' '
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

// closing finds the closing delimiter for an emphasis opened at i.
func closing(s string, from int, delim string) int {
	for j := from; j < len(s); {
		k := strings.Index(s[j:], delim)
		if k < 0 {
			return -1
		}
		k += j
		if k > from && !unicode.IsSpace(runeBefore(s, k)) && (k == 0 || s[k-1] != '\\') {
			if delim[0] != '_' || !isWord(runeAt(s, k+len(delim))) {
				return k
			}
		}
		j = k + len(delim)
	}
	return -1
}

func inline(s string) []span {
	var out []span
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			out = append(out, span{kind: 't', text: text.String()})
			text.Reset()
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && isPunct(s[i+1]):
			text.WriteByte(s[i+1])
			i += 2
			continue
		case c == '`':
			n := 0
			for i+n < len(s) && s[i+n] == '`' {
				n++
			}
			fence := s[i : i+n]
			if k := strings.Index(s[i+n:], fence); k >= 0 {
				body := s[i+n : i+n+k]
				if len(body) > 1 && body[0] == ' ' && body[len(body)-1] == ' ' && strings.TrimSpace(body) != "" {
					body = body[1 : len(body)-1]
				}
				flush()
				out = append(out, span{kind: 'c', text: body})
				i += n + k + n
				continue
			}
			text.WriteString(fence)
			i += n
			continue
		case c == '*' || c == '_' || c == '~':
			delim := string(c)
			if i+1 < len(s) && s[i+1] == c {
				delim += string(c)
			}
			if c == '~' && len(delim) == 1 {
				break
			}
			start := i + len(delim)
			opens := start < len(s) && !unicode.IsSpace(runeAt(s, start)) &&
				!(c == '_' && isWord(runeBefore(s, i)))
			if opens {
				if k := closing(s, start, delim); k > start {
					flush()
					kind := byte('i')
					switch {
					case c == '~':
						kind = 's'
					case len(delim) == 2:
						kind = 'b'
					}
					out = append(out, span{kind: kind, children: inline(s[start:k])})
					i = k + len(delim)
					continue
				}
			}
			text.WriteString(delim)
			i += len(delim)
			continue
		case c == '[':
			if end := strings.Index(s[i:], "]("); end > 0 {
				label := s[i+1 : i+end]
				rest := s[i+end+2:]
				if close := strings.IndexByte(rest, ')'); close > 0 && !strings.ContainsAny(label, "\n") {
					url := strings.TrimSpace(rest[:close])
					flush()
					out = append(out, span{kind: 'a', url: url, children: inline(label)})
					i += end + 2 + close + 1
					continue
				}
			}
		case c == '<':
			if end := strings.IndexByte(s[i:], '>'); end > 0 {
				u := s[i+1 : i+end]
				if safeURL(u) && !strings.ContainsAny(u, " \n") {
					flush()
					out = append(out, span{kind: 'a', url: u, children: []span{{kind: 't', text: u}}})
					i += end + 1
					continue
				}
			}
		}
		text.WriteByte(c)
		i++
	}
	flush()
	return out
}

func safeURL(u string) bool {
	l := strings.ToLower(u)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "mailto:") || strings.HasPrefix(l, "tg://")
}

// stripInline removes inline markers, for monospace table cells.
func stripInline(s string) string { return plain(inline(s)) }

func plain(spans []span) string {
	var sb strings.Builder
	for _, sp := range spans {
		switch sp.kind {
		case 't', 'c':
			sb.WriteString(sp.text)
		default:
			sb.WriteString(plain(sp.children))
		}
	}
	return sb.String()
}

// EscapeMD makes plain text (a title, a path) safe to embed in Markdown.
func EscapeMD(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '`', '*', '_', '~', '[', ']', '<', '#', '|', '>':
			sb.WriteByte('\\')
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// --- renderers

type renderer interface {
	span(sb *strings.Builder, sp span)
	text(s string) string
	heading(s string) string
	quote(s string) string
	code(body, lang string) string
}

func renderBlock(b block, r renderer) string {
	switch b.kind {
	case para:
		return spans(r, b.text)
	case heading:
		return r.heading(spans(r, b.text))
	case item:
		return strings.Repeat("    ", b.indent) + b.marker + " " + spans(r, b.text)
	case quote:
		return r.quote(spans(r, b.text))
	case table:
		if tgr, ok := r.(tg); ok && isWideTable(b.text, b.rows) {
			return tgr.mobileTable(b.rows)
		}
		return r.code(b.text, b.lang)
	case code:
		return r.code(b.text, b.lang)
	case rule:
		return r.text("──────────")
	}
	return ""
}

func isWideTable(aligned string, rows [][]string) bool {
	if len(rows) < 2 {
		return false
	}
	if len(rows[0]) > 2 {
		return true
	}
	for _, line := range strings.Split(aligned, "\n") {
		if utf8.RuneCountInString(line) > 36 {
			return true
		}
	}
	return false
}

func blockSep(prev, cur block) string {
	needBlank := cur.gap ||
		cur.kind == code || cur.kind == table || cur.kind == heading || cur.kind == quote || cur.kind == rule ||
		prev.kind == code || prev.kind == table || prev.kind == heading || prev.kind == quote || prev.kind == rule ||
		(cur.kind == item && prev.kind != item) ||
		(cur.kind != item && prev.kind == item)
	if needBlank {
		return "\n\n"
	}
	return "\n"
}

func render(md string, r renderer) string {
	var sb strings.Builder
	blocks := parse(md)
	for i, b := range blocks {
		if i > 0 {
			sb.WriteString(blockSep(blocks[i-1], b))
		}
		sb.WriteString(renderBlock(b, r))
	}
	return strings.TrimSpace(sb.String())
}

// TelegramCollapsible renders Markdown as Telegram HTML, keeping the opening
// ~visibleLimit bytes open and placing the remainder inside a native
// <blockquote expandable> block (capped at maxTotal bytes so the whole reply
// fits in a single message). truncated is true when content was omitted beyond
// maxTotal.
func TelegramCollapsible(md string, visibleLimit, maxTotal int) (string, bool) {
	blocks := parse(md)
	if len(blocks) == 0 {
		return "", false
	}
	r := tg{}
	rendered := make([]string, len(blocks))
	for i, b := range blocks {
		rendered[i] = renderBlock(b, r)
	}
	full := joinBlocks(blocks, rendered)
	if visibleLimit <= 0 || len(full) <= visibleLimit {
		if maxTotal > 0 && len(full) > maxTotal {
			return truncateHTMLSafe(full, maxTotal), true
		}
		return full, false
	}
	// Pick a clean block boundary near visibleLimit (at least 1 visible block).
	split := 1
	visLen := len(rendered[0])
	for i := 1; i < len(blocks); i++ {
		addLen := len(blockSep(blocks[i-1], blocks[i])) + len(rendered[i])
		if visLen+addLen > visibleLimit {
			break
		}
		visLen += addLen
		split = i + 1
	}
	if split >= len(blocks) {
		// Single giant first block: keep it whole if it fits maxTotal, else truncate.
		if maxTotal > 0 && len(full) > maxTotal {
			return truncateHTMLSafe(full, maxTotal), true
		}
		return full, false
	}
	visible := joinBlocks(blocks[:split], rendered[:split])
	rest := joinBlocks(blocks[split:], rendered[split:])
	// Nested blockquotes are invalid in Telegram HTML: unwrap inner blockquotes.
	rest = strings.ReplaceAll(rest, "<blockquote expandable>", "")
	rest = strings.ReplaceAll(rest, "<blockquote>", "")
	rest = strings.ReplaceAll(rest, "</blockquote>", "")

	truncated := false
	const wrapperOverhead = len("\n\n<blockquote expandable></blockquote>") + 32
	if maxTotal > 0 && len(visible)+len(rest)+wrapperOverhead > maxTotal {
		budget := maxTotal - len(visible) - wrapperOverhead
		if budget < 200 {
			budget = 200
		}
		rest = truncateHTMLSafe(rest, budget)
		truncated = true
	}
	return visible + "\n\n<blockquote expandable>" + rest + "</blockquote>", truncated
}

func joinBlocks(blocks []block, rendered []string) string {
	var sb strings.Builder
	for i, s := range rendered {
		if i > 0 {
			sb.WriteString(blockSep(blocks[i-1], blocks[i]))
		}
		sb.WriteString(s)
	}
	return strings.TrimSpace(sb.String())
}

func truncateHTMLSafe(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := cutPoint(s, maxBytes-8)
	part := strings.TrimSpace(s[:cut])
	open := tagsOpenAfter(nil, part)
	return part + "…" + closeTags(open)
}

func spans(r renderer, s string) string {
	var sb strings.Builder
	for _, sp := range inline(s) {
		r.span(&sb, sp)
	}
	return sb.String()
}

// Telegram renders Markdown as Telegram's HTML parse mode.
func Telegram(md string) string { return render(md, tg{}) }

type tg struct{}

func (tg) text(s string) string    { return html.EscapeString(s) }
func (tg) heading(s string) string { return "<b>" + s + "</b>" }
func (tg) quote(s string) string   { return "<blockquote>" + s + "</blockquote>" }
func (tg) code(body, lang string) string {
	if lang != "" {
		return `<pre><code class="language-` + lang + `">` + html.EscapeString(body) + "</code></pre>"
	}
	return "<pre>" + html.EscapeString(body) + "</pre>"
}

// mobileTable renders wide Markdown tables as compact bullets so phone screens
// never wrap monospace columns into unreadable soup.
func (tg) mobileTable(rows [][]string) string {
	headers := rows[0]
	var sb strings.Builder
	for i, row := range rows[1:] {
		if i > 0 {
			sb.WriteByte('\n')
		}
		var parts []string
		for j, cell := range row {
			if strings.TrimSpace(cell) == "" {
				continue
			}
			label := ""
			if j < len(headers) {
				label = strings.TrimSpace(headers[j])
			}
			if label != "" {
				parts = append(parts, "<b>"+html.EscapeString(label)+":</b> "+html.EscapeString(cell))
			} else {
				parts = append(parts, html.EscapeString(cell))
			}
		}
		if len(parts) > 0 {
			sb.WriteString("• " + strings.Join(parts, " · "))
		}
	}
	return sb.String()
}

func (r tg) span(sb *strings.Builder, sp span) {
	inner := func() {
		for _, c := range sp.children {
			r.span(sb, c)
		}
	}
	switch sp.kind {
	case 't':
		sb.WriteString(html.EscapeString(sp.text))
	case 'c':
		sb.WriteString("<code>" + html.EscapeString(sp.text) + "</code>")
	case 'b', 'i', 's':
		tag := string(sp.kind)
		sb.WriteString("<" + tag + ">")
		inner()
		sb.WriteString("</" + tag + ">")
	case 'a':
		if !safeURL(sp.url) {
			inner()
			sb.WriteString(" (" + html.EscapeString(sp.url) + ")")
			return
		}
		sb.WriteString(`<a href="` + html.EscapeString(sp.url) + `">`)
		inner()
		sb.WriteString("</a>")
	}
}

// TelegramPre is a code block with a copy button.
func TelegramPre(body, lang string) string {
	if !reLang.MatchString(lang) {
		lang = ""
	}
	return tg{}.code(body, lang)
}

// WhatsAppPre is a monospace block.
func WhatsAppPre(body string) string { return wa{}.code(body, "") }

// WhatsApp renders Markdown with WhatsApp's markup (*bold*, _italic_,
// ~strike~, `code`, ``` blocks ```, > quotes).
func WhatsApp(md string) string { return render(md, wa{}) }

type wa struct{}

func (wa) text(s string) string    { return s }
func (wa) heading(s string) string { return wrapWA("*", s) }
func (wa) quote(s string) string   { return "> " + strings.ReplaceAll(s, "\n", "\n> ") }
func (wa) code(body, _ string) string {
	return "```\n" + strings.ReplaceAll(body, "```", "'''") + "\n```"
}

// wrapWA applies a WhatsApp marker; it only renders when it hugs the text.
func wrapWA(m, s string) string {
	t := strings.TrimSpace(s)
	if t == "" {
		return s
	}
	return m + t + m
}

func (r wa) span(sb *strings.Builder, sp span) {
	var inner strings.Builder
	for _, c := range sp.children {
		r.span(&inner, c)
	}
	switch sp.kind {
	case 't':
		sb.WriteString(sp.text)
	case 'c':
		if strings.Contains(sp.text, "`") {
			sb.WriteString("```" + sp.text + "```")
		} else {
			sb.WriteString("`" + sp.text + "`")
		}
	case 'b':
		sb.WriteString(wrapWA("*", inner.String()))
	case 'i':
		sb.WriteString(wrapWA("_", inner.String()))
	case 's':
		sb.WriteString(wrapWA("~", inner.String()))
	case 'a':
		label := inner.String()
		if label == sp.url || label == "" {
			sb.WriteString(sp.url)
		} else {
			sb.WriteString(label + " (" + sp.url + ")")
		}
	}
}
