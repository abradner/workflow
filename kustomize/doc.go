// Package kustomize edits Kustomize overlay files without reformatting them.
//
// The overlays this package touches live in Git and are reviewed as diffs. A
// tool that decodes a file into Go values and encodes it back re-indents it,
// reorders keys, drops comments and blank lines, and re-quotes scalars, so a
// one-line image bump turns into a whole-file diff that buries the change and
// conflicts with every concurrent edit. So this package never re-encodes a
// file.
//
// Instead it parses with gopkg.in/yaml.v3 into a yaml.Node tree purely to
// locate things - the line and column of the scalar to change - and then
// splices replacement text into the original bytes at that position. A file
// that is parsed and not edited is byte-identical by construction, and an
// edited file differs from the original only in the edited value (or in the
// lines inserted when a key had to be added).
//
// Positions are converted from yaml.v3's (line, rune column) to byte offsets,
// so non-ASCII text earlier on a line does not shift the splice. Anything the
// splicer cannot do safely - several YAML documents in one file, block or
// multi-line scalars, flow-style containers, anchors and tags on the value
// being replaced - is refused with ErrUnsupported rather than risked.
//
// The package is pure: no I/O and no Temporal dependency, so workflow code can
// call it inline.
package kustomize

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ErrUnsupported reports an input or an edit this package refuses to attempt
// because it could not be done without re-encoding or guessing. Errors wrap it
// with context; test with errors.Is.
var ErrUnsupported = errors.New("kustomize: unsupported")

func unsupported(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsupported, fmt.Sprintf(format, args...))
}

// document is the original bytes plus the parsed node tree used to locate
// edits in them. It is immutable: edits produce new bytes, which are then
// parsed afresh.
type document struct {
	data       []byte
	root       *yaml.Node // the document's top-level content node
	lineStarts []int      // byte offset of the start of each line
	// merged is also set for a patch op with an alias-valued op, path or from.
	// It is set when the root mapping (or, in a patch list, an operation
	// mapping) has a `<<` merge key: values may then be inherited from
	// elsewhere, and a spliced or appended block would replace them wholesale.
	// Edits are refused; parsing and reading are not.
	merged bool
}

func parseDocument(data []byte) (*document, error) {
	if bytes.HasPrefix(data, []byte("\xef\xbb\xbf")) {
		return nil, unsupported("byte order mark")
	}
	// yaml.v3 also counts lone CR, NEL, LS and PS as line breaks, which would
	// desynchronise its line numbers from our \n-based line table.
	if hasExoticLineBreak(data) {
		return nil, unsupported("line break other than LF or CRLF")
	}

	data = append([]byte(nil), data...)
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var n yaml.Node
	if err := dec.Decode(&n); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("kustomize: empty document")
		}
		return nil, fmt.Errorf("kustomize: parse yaml: %w", err)
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case err == nil:
		return nil, unsupported("multiple YAML documents in one file")
	case !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("kustomize: parse yaml: %w", err)
	}
	if n.Kind != yaml.DocumentNode || len(n.Content) != 1 {
		return nil, errors.New("kustomize: malformed document")
	}
	root := n.Content[0]
	if root.Kind == yaml.AliasNode {
		return nil, unsupported("document root is an alias")
	}

	if err := checkDuplicateKeys(root); err != nil {
		return nil, err
	}

	starts := []int{0}
	for i, b := range data {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return &document{data: data, root: root, lineStarts: starts, merged: hasMergeKey(root)}, nil
}

// checkDuplicateKeys refuses any mapping with a repeated key: Kustomize keeps
// the last occurrence, so editing the first would silently change nothing.
func checkDuplicateKeys(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind == yaml.ScalarNode {
				if seen[k.Value] {
					return unsupported("line %d: duplicate mapping key %q", k.Line, k.Value)
				}
				seen[k.Value] = true
			}
		}
	}
	for _, c := range n.Content {
		if err := checkDuplicateKeys(c); err != nil {
			return err
		}
	}
	return nil
}

// hasMergeKey reports whether mapping n has a `<<` merge key.
func hasMergeKey(n *yaml.Node) bool {
	if n == nil || n.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i]; k.Kind == yaml.ScalarNode && k.Value == "<<" && k.Tag == "!!merge" {
			return true
		}
	}
	return false
}

// refuseIfMerged is the guard every edit starts with.
func (d *document) refuseIfMerged() error {
	if d.merged {
		return unsupported("document uses a '<<' merge key or an aliased selector; edits could target the wrong value")
	}
	return nil
}

// anchored reports an error if any node carries an anchor: aliases elsewhere
// in the file would then change along with an edit to it.
func anchored(nodes ...*yaml.Node) error {
	for _, n := range nodes {
		if n != nil && n.Anchor != "" {
			return unsupported("line %d: node has anchor &%s", n.Line, n.Anchor)
		}
	}
	return nil
}

// eolAt returns the line terminator at off (the end of a line as returned by
// lineEnd); at the end of an unterminated file it falls back to lastEOL.
func (d *document) eolAt(off int) string {
	switch {
	case bytes.HasPrefix(d.data[off:], []byte("\r\n")):
		return "\r\n"
	case bytes.HasPrefix(d.data[off:], []byte("\n")):
		return "\n"
	}
	return d.lastEOL()
}

// lastEOL returns the terminator of the last terminated line, "\n" if none.
func (d *document) lastEOL() string {
	i := bytes.LastIndexByte(d.data, '\n')
	if i > 0 && d.data[i-1] == '\r' {
		return "\r\n"
	}
	return "\n"
}

func hasExoticLineBreak(data []byte) bool {
	for i := 0; i < len(data); i++ {
		if data[i] == '\r' && (i+1 >= len(data) || data[i+1] != '\n') {
			return true
		}
	}
	s := string(data)
	return strings.ContainsAny(s, "\u0085  ")
}

// offset converts a node's (line, rune column) position to a byte offset.
func (d *document) offset(n *yaml.Node) (int, error) {
	if n.Line < 1 || n.Line > len(d.lineStarts) || n.Column < 1 {
		return 0, fmt.Errorf("kustomize: node position %d:%d out of range", n.Line, n.Column)
	}
	pos := d.lineStarts[n.Line-1]
	for c := 1; c < n.Column; c++ {
		if pos >= len(d.data) || d.data[pos] == '\n' {
			return 0, fmt.Errorf("kustomize: node column %d beyond end of line %d", n.Column, n.Line)
		}
		_, size := utf8.DecodeRune(d.data[pos:])
		pos += size
	}
	return pos, nil
}

// lineEnd returns the offset of the line terminator (excluding a CR of CRLF)
// of the line containing off, or len(data) for an unterminated last line.
func (d *document) lineEnd(off int) int {
	i := bytes.IndexByte(d.data[off:], '\n')
	if i < 0 {
		return len(d.data)
	}
	end := off + i
	if end > 0 && d.data[end-1] == '\r' {
		end--
	}
	return end
}

// linePrefix returns the bytes from the start of the line holding off up to off.
func (d *document) linePrefix(off int) []byte {
	i := bytes.LastIndexByte(d.data[:off], '\n')
	return d.data[i+1 : off]
}

// scalarSpan returns the byte range [start, end) of a single-line scalar's
// source text, including its quotes, and its style.
func (d *document) scalarSpan(n *yaml.Node) (start, end int, style yaml.Style, err error) {
	switch {
	case n.Kind != yaml.ScalarNode:
		return 0, 0, 0, unsupported("line %d: value is not a scalar", n.Line)
	case n.Anchor != "" || n.Style&yaml.TaggedStyle != 0:
		return 0, 0, 0, unsupported("line %d: scalar has an anchor or tag", n.Line)
	case n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		return 0, 0, 0, unsupported("line %d: block scalar", n.Line)
	}
	start, err = d.offset(n)
	if err != nil {
		return 0, 0, 0, err
	}
	lineEnd := d.lineEnd(start)

	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0:
		if start >= lineEnd || d.data[start] != '"' {
			return 0, 0, 0, unsupported("line %d: cannot locate double-quoted scalar", n.Line)
		}
		for i := start + 1; i < lineEnd; i++ {
			switch d.data[i] {
			case '\\':
				i++
			case '"':
				return start, i + 1, yaml.DoubleQuotedStyle, nil
			}
		}
		return 0, 0, 0, unsupported("line %d: multi-line quoted scalar", n.Line)

	case n.Style&yaml.SingleQuotedStyle != 0:
		if start >= lineEnd || d.data[start] != '\'' {
			return 0, 0, 0, unsupported("line %d: cannot locate single-quoted scalar", n.Line)
		}
		for i := start + 1; i < lineEnd; i++ {
			if d.data[i] != '\'' {
				continue
			}
			if i+1 < lineEnd && d.data[i+1] == '\'' {
				i++
				continue
			}
			return start, i + 1, yaml.SingleQuotedStyle, nil
		}
		return 0, 0, 0, unsupported("line %d: multi-line quoted scalar", n.Line)
	}

	// Plain scalar: runs to the end of the line less any trailing comment.
	text := d.data[start:lineEnd]
	if i := bytes.Index(text, []byte(" #")); i >= 0 {
		text = text[:i]
	}
	if i := bytes.Index(text, []byte("\t#")); i >= 0 {
		text = text[:i]
	}
	text = bytes.TrimRight(text, " \t")
	if len(text) == 0 || string(text) != n.Value {
		// Multi-line plain scalar, an empty value, or a flow context where
		// the scalar ends mid-line.
		return 0, 0, 0, unsupported("line %d: cannot delimit plain scalar %q", n.Line, n.Value)
	}
	return start, start + len(text), 0, nil
}

// replaceScalar returns the file's bytes with scalar n's source text replaced
// by value, written under the scalar rules in scalar.go.
func (d *document) replaceScalar(n *yaml.Node, value string) ([]byte, error) {
	start, end, style, err := d.scalarSpan(n)
	if err != nil {
		return nil, err
	}
	text := writeScalar(value, style)
	out := make([]byte, 0, len(d.data)-(end-start)+len(text))
	out = append(out, d.data[:start]...)
	out = append(out, text...)
	out = append(out, d.data[end:]...)
	return out, nil
}

// appendBlock returns data with lines appended at the end of the file. The
// original's final-newline state is preserved: if it ended with a newline so
// does the result, and if not, neither does the result. blankLine requests
// exactly one blank line between the old content and the block.
func (d *document) appendBlock(blankLine bool, lines []string) []byte {
	eol := d.lastEOL()
	out := append([]byte(nil), d.data...)
	hadFinalEOL := bytes.HasSuffix(out, []byte("\n"))
	if !hadFinalEOL {
		out = append(out, eol...)
	}
	if blankLine && !endsWithBlankLine(out) {
		out = append(out, eol...)
	}
	out = append(out, strings.Join(lines, eol)...)
	if hadFinalEOL {
		out = append(out, eol...)
	}
	return out
}

// endsWithBlankLine reports whether b (which ends with a newline) ends with
// an empty line.
func endsWithBlankLine(b []byte) bool {
	b = bytes.TrimSuffix(b, []byte("\n"))
	b = bytes.TrimSuffix(b, []byte("\r"))
	return bytes.HasSuffix(b, []byte("\n")) || len(b) == 0
}

// mapGet returns the value node for key in mapping m, or nil.
func mapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
