package discordhttp

import (
	"fmt"
	"unicode/utf8"
)

// Slash-command replies are cards for the same reason notifications are: a
// colored, titled block is scannable in a busy channel and tells the user at
// a glance whether something worked. The palette is Discord's own, matching
// the DM cards built in internal/discordrest.
type cardStyle struct {
	Title string
	Color int
}

type embedField struct {
	Name   string
	Value  string
	Inline bool
}

var (
	cardInfo    = cardStyle{Title: "UADE Bot", Color: 0x5865f2}
	cardSuccess = cardStyle{Title: "Listo", Color: 0x57f287}
	cardWarning = cardStyle{Title: "Atención", Color: 0xfee75c}
	cardDanger  = cardStyle{Title: "No pude hacerlo", Color: 0xed4245}
)

// card renders an ephemeral embed reply. The body is NOT blockquoted (unlike
// the notification cards): command replies include lists of searches and
// multi-line tables where quoting every line only adds noise.
func card(style cardStyle, content string) InteractionResponse {
	return InteractionResponse{Type: 4, Data: map[string]any{
		"embeds": []any{map[string]any{
			"title":       style.Title,
			"description": content,
			"color":       style.Color,
		}},
		"flags":            ephemeral,
		"allowed_mentions": map[string]any{"parse": []string{}},
	}}
}

const (
	embedMaxFields      = 25
	embedMaxFieldName   = 256
	embedMaxFieldValue  = 1024
	embedMaxTotalChars  = 5800
)

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}

// cardWithFields renders an ephemeral embed with structured fields while
// staying safely inside Discord's per-field and total-embed character limits.
func cardWithFields(title string, color int, description string, fields []embedField, footer string, components ...any) InteractionResponse {
	title = truncateRunes(title, embedMaxFieldName)
	total := utf8.RuneCountInString(title) + utf8.RuneCountInString(description) + utf8.RuneCountInString(footer)
	rendered := make([]any, 0, len(fields))
	omitted := 0
	for i, f := range fields {
		if len(rendered) >= embedMaxFields {
			omitted = len(fields) - i
			break
		}
		name := truncateRunes(f.Name, embedMaxFieldName)
		value := truncateRunes(f.Value, embedMaxFieldValue)
		if name == "" {
			name = "—"
		}
		if value == "" {
			value = "—"
		}
		cost := utf8.RuneCountInString(name) + utf8.RuneCountInString(value)
		if total+cost > embedMaxTotalChars {
			omitted = len(fields) - i
			break
		}
		total += cost
		rendered = append(rendered, map[string]any{
			"name":   name,
			"value":  value,
			"inline": f.Inline,
		})
	}
	if omitted > 0 {
		note := fmt.Sprintf("…y %d más (no entran en una sola tarjeta).", omitted)
		if footer != "" {
			footer = footer + " · " + note
		} else {
			footer = note
		}
	}
	embed := map[string]any{
		"title": title,
		"color": color,
	}
	if description != "" {
		embed["description"] = description
	}
	if len(rendered) > 0 {
		embed["fields"] = rendered
	}
	if footer != "" {
		embed["footer"] = map[string]any{"text": footer}
	}
	data := map[string]any{
		"embeds":           []any{embed},
		"flags":            ephemeral,
		"allowed_mentions": map[string]any{"parse": []string{}},
	}
	if len(components) > 0 {
		data["components"] = components
	}
	return InteractionResponse{Type: 4, Data: data}
}
