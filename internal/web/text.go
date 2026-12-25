package web

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	shownBytes  = 256 << 10
	shownHex    = 16 << 10
	shownDepth  = 100
	hidden      = "hidden"
	kibi        = 1024
	jsonIndent  = "  "
	shownHeader = 4 << 10
)

// span is a piece of text. A marked one stands for something that cannot be seen or that deceives the eye.
type span struct {
	Text   string
	Marked bool
}

// visible makes every character of a text visible. The templates escape the result for HTML.
func visible(text, plain string) []span {
	var (
		spans []span
		run   strings.Builder
	)

	flush := func() {
		if run.Len() > 0 {
			spans = append(spans, span{Text: run.String()})
			run.Reset()
		}
	}

	for index, letter := range text {
		switch {
		case letter == utf8.RuneError && !strings.HasPrefix(text[index:], string(utf8.RuneError)):
			flush()

			spans = append(spans, span{fmt.Sprintf(`\x%02x`, text[index]), true})
		case unicode.IsPrint(letter) && !blank(letter), strings.ContainsRune(plain, letter):
			run.WriteRune(letter)
		case letter < utf8.RuneSelf:
			flush()

			spans = append(spans, span{fmt.Sprintf(`\x%02x`, letter), true})
		default:
			flush()

			spans = append(spans, span{fmt.Sprintf(`\u{%x}`, letter), true})
		}
	}

	flush()

	return spans
}

// blank finds letters that print as nothing.
func blank(letter rune) bool {
	switch letter {
	case '\u115f', '\u1160', '\u3164', '\uffa0', '\u2800', '\u034f', '\u17b4', '\u17b5':
		return true
	default:
		return false
	}
}

func plainText(text string) string {
	var joined strings.Builder
	for _, span := range visible(text, "") {
		joined.WriteString(span.Text)
	}

	return joined.String()
}

// view is a body in the form a page shows it.
type view struct {
	Kind  string
	Kinds []string
	Text  []span
	// Cut is how many bytes are shown when that is not all.
	Cut int
}

const (
	viewJSON = "json"
	viewText = "text"
	viewHex  = "hex"
)

func viewOf(body []byte, wanted string) view {
	pretty := prettyJSON(body)
	shown := view{Kinds: []string{viewText, viewHex}, Kind: viewText}

	switch {
	case pretty != "":
		shown.Kinds = []string{viewJSON, viewText, viewHex}
		shown.Kind = viewJSON
	case !utf8.Valid(body):
		shown.Kind = viewHex
	}

	if slices.Contains(shown.Kinds, wanted) {
		shown.Kind = wanted
	}

	switch shown.Kind {
	case viewJSON:
		shown.Text = visible(pretty, "\n")
	case viewHex:
		body, shown.Cut = firstOf(body, shownHex)
		shown.Text = []span{{Text: hex.Dump(body)}}
	default:
		body, shown.Cut = firstOf(body, shownBytes)
		shown.Text = visible(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n\t")
	}

	return shown
}

func firstOf(body []byte, limit int) (part []byte, shown int) {
	if len(body) <= limit {
		return body, 0
	}

	return body[:limit], limit
}

// prettyJSON returns nothing for what is not JSON, or too large to show in this form.
func prettyJSON(body []byte) string {
	if len(body) == 0 || len(body) > shownBytes || depth(body) > shownDepth {
		return ""
	}

	var pretty bytes.Buffer

	if err := json.Indent(&pretty, bytes.TrimSpace(body), "", jsonIndent); err != nil {
		return ""
	}

	return pretty.String()
}

// depth returns how deep brackets are nested. Every level would add to the width of all lines in it.
func depth(body []byte) int {
	var deepest, now int

	for quoted := false; len(body) > 0; {
		letter := body[0]
		body = body[1:]

		switch {
		case letter == '"':
			quoted = !quoted
		case quoted && letter == '\\':
			body = body[min(1, len(body)):]
		case quoted:
		case letter == '{', letter == '[':
			now++
			deepest = max(deepest, now)
		case letter == '}', letter == ']':
			now--
		}
	}

	return deepest
}

// headerLine is one header as it came in.
type headerLine struct {
	Name   []span
	Value  []span
	Hidden bool
}

// headerLines splits a head into the request line and the headers, and hides values that give access.
func headerLines(head []byte, reveal reveal) (first []span, lines []headerLine) {
	rows := strings.Split(strings.TrimRight(string(head), "\r\n"), "\n")
	first = visible(requestLine(strings.TrimSuffix(rows[0], "\r"), reveal), "")

	secret := false

	for _, row := range rows[1:] {
		row = strings.TrimSuffix(row, "\r")

		if row != "" && (row[0] == ' ' || row[0] == '\t') {
			// A folded line belongs to the header before it.
			lines = append(lines, headerLine{Value: value(row, secret), Hidden: secret})

			continue
		}

		name, content, _ := strings.Cut(row, ":")
		secret = reveal == masked && givesAccess(name)
		lines = append(lines, headerLine{Name: visible(name, ""), Value: value(content, secret), Hidden: secret})
	}

	return first, lines
}

type reveal int

const (
	masked reveal = iota
	revealed
)

func value(content string, secret bool) []span { //nolint:revive // it is a property of the value
	if secret {
		return nil
	}

	if len(content) > shownHeader {
		return append(visible(strings.TrimSpace(content[:shownHeader]), ""), span{Text: "...", Marked: true})
	}

	return visible(strings.TrimSpace(content), "")
}

func requestLine(line string, reveal reveal) string {
	parts := strings.Split(line, " ")
	if len(parts) > 1 {
		parts[1] = maskQuery(parts[1], reveal)
	}

	return strings.Join(parts, " ")
}

// maskQuery hides the values in a query that give access.
func maskQuery(target string, reveal reveal) string {
	path, query, found := strings.Cut(target, "?")
	if !found || reveal == revealed {
		return target
	}

	fields := strings.Split(query, "&")
	for index, field := range fields {
		name, content, _ := strings.Cut(field, "=")
		plain, err := url.QueryUnescape(name)
		if content != "" && (err != nil || givesAccess(plain)) {
			fields[index] = name + "=" + hidden
		}
	}

	return path + "?" + strings.Join(fields, "&")
}

func givesAccess(name string) bool {
	name = strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(name))

	switch name {
	case "sig", "code", "pin", "otp", "pass", "pwd", "assertion":
		return true
	}

	for _, part := range []string{"auth", "token", "secret", "key", "passw", "cookie", "session", "credential", "jwt", "bearer"} {
		if strings.Contains(name, part) {
			return true
		}
	}

	return false
}

func size(count int64) string {
	switch {
	case count < kibi:
		return fmt.Sprintf("%d B", count)
	case count < kibi*kibi:
		return fmt.Sprintf("%.1f KiB", float64(count)/kibi)
	case count < kibi*kibi*kibi:
		return fmt.Sprintf("%.1f MiB", float64(count)/(kibi*kibi))
	default:
		return fmt.Sprintf("%.1f GiB", float64(count)/(kibi*kibi*kibi))
	}
}

func machineTime(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

func clockTime(at time.Time) string { return at.UTC().Format("2006-01-02 15:04:05") }

func lasting(duration time.Duration) string {
	if duration < time.Second {
		return fmt.Sprintf("%d ms", duration.Milliseconds())
	}

	return fmt.Sprintf("%.1f s", duration.Seconds())
}
