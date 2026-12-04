package workflow

import (
	"regexp"
	"strings"
	"unicode"
)

// Summon phrases and stop tags are matched ignoring case, with ? standing for at most one character (any) and
// * for any run of characters on one line. A phrase matches only as a whole: "#autobot" is not
// found in "#autobots".
func phraseRE(phrase string) *regexp.Regexp {
	phrase = strings.TrimSpace(phrase)
	var b strings.Builder
	b.WriteString(`(?i)`)
	runes := []rune(phrase)
	word := func(r rune) bool { return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') }
	if len(runes) > 0 && word(runes[0]) {
		b.WriteString(`\b`)
	}
	for _, r := range runes {
		switch r {
		case '?':
			b.WriteString(`[^\n]?`)
		case '*':
			b.WriteString(`[^\n]*?`)
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	if len(runes) > 0 && word(runes[len(runes)-1]) {
		b.WriteString(`\b`)
	}
	return regexp.MustCompile(b.String())
}

// Stops reports whether text contains the stop tag.
func Stops(text, stopTag string) bool {
	return strings.TrimSpace(stopTag) != "" && phraseRE(stopTag).MatchString(text)
}

// Summons reports whether text summons Autobot: it contains the summon phrase outside any stop tag,
// so "#autobot ignore" is a stop and not also a summons when the phrase is "#autobot". A text that
// stops the run never summons it.
func Summons(text, phrase, stopTag string) bool {
	if strings.TrimSpace(phrase) == "" || Stops(text, stopTag) {
		return false
	}
	return phraseRE(phrase).MatchString(text)
}

// SuperSummonHandle extracts the leading bot handle (e.g. "@flare-autobot") from a configured
// summon phrase, falling back to "@<botLogin>" when the phrase is empty.
func SuperSummonHandle(phrase, botLogin string) string {
	phrase = strings.TrimSpace(phrase)
	if phrase != "" {
		fields := strings.Fields(phrase)
		if len(fields) > 0 {
			h := strings.TrimRight(fields[0], "*?:,")
			if h != "" {
				return h
			}
		}
	}
	botLogin = strings.TrimSpace(strings.TrimPrefix(botLogin, "@"))
	if botLogin != "" {
		return "@" + botLogin
	}
	return ""
}

// stripQuotedAndFenced removes Markdown fenced code blocks (``` or ~~~) and blockquote lines
// (starting with ">") so quoting Autobot's review footer or pasting code examples never triggers
// a SuperAgent escalation by accident.
func stripQuotedAndFenced(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	var fence string
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if fence == "" {
			if strings.HasPrefix(trimmed, "```") {
				fence = "```"
				continue
			}
			if strings.HasPrefix(trimmed, "~~~") {
				fence = "~~~"
				continue
			}
			if strings.HasPrefix(trimmed, ">") {
				continue
			}
			out = append(out, ln)
		} else if strings.HasPrefix(trimmed, fence) {
			fence = ""
		}
	}
	return out
}

func superSummonRE(handle string) *regexp.Regexp {
	handle = strings.TrimSpace(handle)
	runes := []rune(handle)
	word := func(r rune) bool { return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') }

	var prefix string
	if len(runes) > 0 {
		if word(runes[0]) {
			prefix = `\b`
		} else {
			// Avoid matching handles embedded inside identifiers or email addresses (e.g. foo@flare-autobot).
			prefix = `(?:^|[^A-Za-z0-9_])`
		}
	}
	quoted := regexp.QuoteMeta(handle)

	const (
		compoundSuffix = `(?:[-_\s]?(?:agent(?:[-_\s]?review)?|review|model|mode))`
		bareFollow     = `(?:\s+(?:please|pls|plz|now|on|for|this|it)\b|\s*(?:$|[.,!?;:)\]` + "`" + `]))`
		fillerWord     = `(?:please|pls|plz|can|could|would|you|run|do|give|trigger|request|start|use|try|escalate|to|a|an|the|me|us|this|for|with)`
		actionWord     = `(?:please|pls|plz|run|do|give|trigger|request|start|use|try|escalate)`
	)

	// 1. Explicit command separator: "@bot:super", "@bot: super", "@bot/super", "@bot --super", "@bot-super", "@bot=super"
	directSep := `\s*(?:::|->|--|[:/=\-])\s*super` + compoundSuffix + `?\b`
	// 2. Compound super-review / superagent form, optionally preceded by short polite/command phrasing
	compoundCmd := `(?:\s*,\s*|\s+)(?:` + fillerWord + `\b[\s,]*){0,6}super` + compoundSuffix + `\b`
	// 3. Bare "super" immediately after handle ("@bot super", "@bot, super please") or after an explicit command verb ("@bot please run super")
	bareDirect := `(?:\s*,\s*|\s+)super` + bareFollow
	bareVerb := `(?:\s*,\s*|\s+)(?:(?:please|pls|plz|can|could|would|you)\b[\s,]*)*` + actionWord + `\b(?:[\s,]+(?:to|a|an|the|me|us|this|for|with)\b)*[\s,]+super` + bareFollow

	expr := `(?i)` + prefix + quoted + `(?:` + directSep + `|` + compoundCmd + `|` + bareDirect + `|` + bareVerb + `)`
	return regexp.MustCompile(expr)
}

// SuperSummons reports whether text requests a SuperAgent escalation using handle (e.g.
// "@flare-autobot"). It accepts syntactically flexible command forms ("@bot:super", "@bot super",
// "@bot: super", "@bot super-review", "@bot superagent", "@bot please run a super review", etc.)
// while ignoring Markdown blockquotes, fenced code blocks, casual praise ("super helpful"), and
// any comment containing stopTag.
func SuperSummons(text, handle, stopTag string) bool {
	handle = strings.TrimSpace(handle)
	if handle == "" || Stops(text, stopTag) {
		return false
	}
	re := superSummonRE(handle)
	for _, ln := range stripQuotedAndFenced(text) {
		if re.MatchString(ln) {
			return true
		}
	}
	return false
}
