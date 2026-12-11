package kustomize

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// writeScalar renders s as YAML scalar text, keeping the quote style of the
// scalar being replaced where it can. orig is that scalar's style (0 for plain
// or for a new scalar):
//
//   - single-quoted stays single-quoted whenever single quotes can carry s
//     (anything without a line break or control character; a quote is doubled),
//     so a quoted timestamp or version stays as the author wrote it;
//   - double-quoted stays double-quoted;
//   - plain stays plain when YAML reads that text back as exactly the string
//     s, and is otherwise double-quoted.
//
// Whatever cannot be written in the original's style is double-quoted, which
// can carry any string.
func writeScalar(s string, orig yaml.Style) string {
	switch {
	case orig&yaml.DoubleQuotedStyle != 0:
		return doubleQuote(s)
	case orig&yaml.SingleQuotedStyle != 0 && canSingle(s):
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	case orig&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) == 0 && canPlain(s):
		return s
	}
	return doubleQuote(s)
}

// canSingle reports whether s can be written as a one-line single-quoted
// scalar and read back as exactly s. Single quotes have no escape but a doubled
// quote, so a line break would be folded and a control character (tab
// included, for safety) or one of the characters doubleQuote escapes cannot be
// written at all.
func canSingle(s string) bool {
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 || r == 0xfeff {
			return false
		}
	}
	return true
}

// writeKey renders a mapping key: as writeScalar, but plain only if it also
// reads back as a key.
func writeKey(s string) string {
	if canPlain(s) {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(s+": v"), &m); err == nil && len(m) == 1 && m[s] == "v" {
			return s
		}
	}
	return doubleQuote(s)
}

// canPlain reports whether s can be written unquoted as a block-context value
// and read back as exactly s.
func canPlain(s string) bool {
	if s == "" || strings.ContainsAny(s, "\r\n\u0085  ") {
		return false
	}
	runes := []rune(s)
	first, last := runes[0], runes[len(runes)-1]
	if unicode.IsSpace(first) || unicode.IsSpace(last) {
		return false
	}
	if yaml11NonString(s) {
		return false
	}
	var m map[string]any
	if err := yaml.Unmarshal([]byte("v: "+s), &m); err != nil {
		return false
	}
	got, ok := m["v"].(string)
	return ok && got == s && len(m) == 1
}

// yaml11NonString reports whether s would resolve to a non-string under YAML
// 1.1, which is what Kustomize's sigs.k8s.io/yaml follows (yaml.v3 is 1.2 and
// already rejects the 1.2 forms): booleans such as yes/no/on/off/y/n, null,
// and the 1.1 integer and float forms (octal 017, binary 0b101, sexagesimal
// 1:30, underscores, .inf/.nan).
func yaml11NonString(s string) bool {
	l := strings.ToLower(s)
	switch l {
	case "y", "yes", "n", "no", "on", "off", "true", "false", "null", "~":
		return true
	}
	return yaml11Number.MatchString(l)
}

// yaml11ResolvesToNonString is yaml11NonString with YAML 1.1's exact,
// case-sensitive spellings for booleans, null, .inf and .nan (`nO` is a plain
// string; `No` is false). yaml11NonString lowercases first, which is the safe
// direction for deciding whether to quote text being written, but wrongly
// rejects valid existing strings; use this one to read existing nodes.
func yaml11ResolvesToNonString(s string) bool {
	switch s {
	case "y", "Y", "yes", "Yes", "YES", "n", "N", "no", "No", "NO",
		"true", "True", "TRUE", "false", "False", "FALSE",
		"on", "On", "ON", "off", "Off", "OFF",
		"~", "null", "Null", "NULL":
		return true
	}
	switch bare := strings.TrimLeft(s, "+-"); bare {
	case ".inf", ".Inf", ".INF":
		return true
	case ".nan", ".NaN", ".NAN":
		return s == bare
	}
	l := strings.ToLower(s)
	if strings.TrimLeft(l, "+-") == ".inf" || l == ".nan" {
		return false // another capitalisation is a plain string
	}
	switch l {
	case "y", "yes", "n", "no", "on", "off", "true", "false", "null":
		return false // only the exact spellings above resolve
	}
	return yaml11Number.MatchString(l)
}

var yaml11Number = regexp.MustCompile(`^[-+]?(` +
	`0b[01_]+|` + // binary
	`0[0-7_]*|` + // octal and zero
	`0x[0-9a-f_]+|` + // hex
	`[0-9][0-9_]*|` + // decimal with underscores
	`[0-9][0-9_]*(:[0-5]?[0-9])+(\.[0-9_]*)?|` + // sexagesimal
	`([0-9][0-9_]*)?\.[0-9_]*(e[-+]?[0-9]+)?|` + // float
	`[0-9][0-9_]*e[-+]?[0-9]+|` +
	`\.(inf)` +
	`)$|^\.nan$`)

// doubleQuote renders s as a YAML double-quoted scalar. Printable characters,
// including non-ASCII, pass through; control characters, the C1 controls, the
// Unicode line and paragraph separators and the BOM are escaped, which JSON
// string syntax does not do for U+0085.
func doubleQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 || r == 0xfeff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
