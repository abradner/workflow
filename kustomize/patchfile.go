package kustomize

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// PatchKind says which of the two supported patch shapes a PatchFile is.
type PatchKind int

const (
	// JSON6902 is a YAML sequence of {op, path, value} operations.
	JSON6902 PatchKind = iota + 1
	// StrategicMerge is a partial Deployment, merged by Kustomize.
	StrategicMerge
)

func (k PatchKind) String() string {
	switch k {
	case JSON6902:
		return "JSON6902"
	case StrategicMerge:
		return "StrategicMerge"
	}
	return "PatchKind(" + strconv.Itoa(int(k)) + ")"
}

var imagePathRE = regexp.MustCompile(`^/spec/template/spec/containers/(\d+)/image$`)

func imagePath(index int) string {
	return "/spec/template/spec/containers/" + strconv.Itoa(index) + "/image"
}

// patchOp is one parsed JSON6902 operation.
type patchOp struct {
	op    string
	path  string
	from  string     // move and copy only
	value *yaml.Node // nil if the op has no value
	node  *yaml.Node // the op's mapping node
}

// PatchFile is a JSON6902 patch list (a YAML sequence of {op, path, value}) or
// a strategic-merge Deployment patch, held as its original bytes plus a parsed
// index into them. Edits splice into the bytes; see the package comment.
type PatchFile struct {
	doc  *document
	kind PatchKind
	ops  []patchOp // JSON6902 only
}

// ParsePatchFile parses a patch file. A file with several YAML documents, or
// whose root is neither a sequence nor a mapping, is refused.
func ParsePatchFile(data []byte) (*PatchFile, error) {
	doc, err := parseDocument(data)
	if err != nil {
		return nil, err
	}
	p := &PatchFile{doc: doc}
	switch doc.root.Kind {
	case yaml.SequenceNode:
		p.kind = JSON6902
		for i, item := range doc.root.Content {
			if item.Kind != yaml.MappingNode {
				return nil, unsupported("patch operation %d is not a mapping", i)
			}
			if hasMergeKey(item) || hasAliasSelector(item) {
				doc.merged = true
			}
			op := patchOp{node: item, value: mapGet(item, "value")}
			if n := mapGet(item, "op"); n != nil {
				op.op = n.Value
			}
			if n := mapGet(item, "path"); n != nil {
				op.path = n.Value
			}
			if n := mapGet(item, "from"); n != nil {
				op.from = n.Value
			}
			p.ops = append(p.ops, op)
		}
	case yaml.MappingNode:
		p.kind = StrategicMerge
	default:
		return nil, unsupported("patch root must be a sequence or a mapping")
	}
	return p, nil
}

// Kind reports the patch shape.
func (p *PatchFile) Kind() PatchKind { return p.kind }

// Bytes returns the current content of the file.
func (p *PatchFile) Bytes() []byte { return append([]byte(nil), p.doc.data...) }

// ContainerImage returns the app container's image; see ContainerImageAt for
// JSON6902 files. The boolean is false if there is no (unambiguous) image.
func (p *PatchFile) ContainerImage() (string, bool) { return p.ContainerImageAt(0) }

// ContainerImageAt is ContainerImage with an explicit container index, which
// applies to JSON6902 patches (the op at /spec/template/spec/containers/<index>/image;
// the last such add or replace op wins, as Kustomize applies them in order).
// Strategic-merge patches select by name instead and ignore index: the
// container named after the Deployment (metadata.name), else the only
// container.
func (p *PatchFile) ContainerImageAt(index int) (string, bool) {
	n, err := p.imageNode(index)
	if err != nil || n == nil || n.Kind != yaml.ScalarNode {
		return "", false
	}
	return n.Value, true
}

// imageNode locates the image value node. It returns (nil, nil) when the
// patch simply has no image to edit, and ErrUnsupported when the image cannot
// be chosen or edited safely.
func (p *PatchFile) imageNode(index int) (*yaml.Node, error) {
	if err := p.doc.refuseIfMerged(); err != nil {
		return nil, err
	}
	if p.kind == JSON6902 {
		return p.jsonImageNode(index)
	}

	root := p.doc.root
	if err := noAliasAt(root, "metadata"); err != nil {
		return nil, err
	}
	if err := noAliasAt(mapGet(root, "metadata"), "name"); err != nil {
		return nil, err
	}
	spec := mapGet(root, "spec")
	tmpl := mapGet(spec, "template")
	tspec := mapGet(tmpl, "spec")
	for _, step := range []struct {
		parent *yaml.Node
		key    string
	}{{root, "spec"}, {spec, "template"}, {tmpl, "spec"}, {tspec, "containers"}} {
		if err := noAliasAt(step.parent, step.key); err != nil {
			return nil, err
		}
	}
	containers := mapGet(tspec, "containers")
	if containers == nil || containers.Kind != yaml.SequenceNode || len(containers.Content) == 0 {
		return nil, nil
	}
	for _, c := range containers.Content {
		if c.Kind == yaml.AliasNode {
			return nil, unsupported("line %d: container is an alias", c.Line)
		}
		if err := noAliasAt(c, "name"); err != nil {
			return nil, err
		}
	}
	var chosen *yaml.Node
	if name := mapGet(mapGet(root, "metadata"), "name"); name != nil {
		// Named Deployment: only the container of that name is ours. A lone
		// container with another name may be an injected sidecar.
		for _, c := range containers.Content {
			if cn := mapGet(c, "name"); cn != nil && cn.Value == name.Value {
				chosen = c
				break
			}
		}
		if chosen == nil {
			return nil, unsupported("no container is named after the Deployment %q", name.Value)
		}
	} else {
		if len(containers.Content) != 1 {
			return nil, unsupported("ambiguous container: %d containers and the patch has no metadata.name", len(containers.Content))
		}
		chosen = containers.Content[0]
	}
	for _, m := range []*yaml.Node{root, spec, tmpl, tspec, chosen} {
		if d := directiveKey(m); d != nil {
			return nil, unsupported("line %d: strategic-merge directive %q; Kustomize may discard or reorder the edited image", d.Line, d.Value)
		}
	}
	img := mapGet(chosen, "image")
	if img == nil {
		return nil, nil
	}
	if err := anchored(root, spec, tmpl, tspec, containers, chosen); err != nil {
		return nil, err
	}
	return img, nil
}

// directiveKey returns the first `$`-prefixed key of mapping m ($patch,
// $retainKeys, $setElementOrder/..., $deleteFromPrimitiveList/...), or nil.
func directiveKey(m *yaml.Node) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if k := m.Content[i]; k.Kind == yaml.ScalarNode && strings.HasPrefix(k.Value, "$") {
			return k
		}
	}
	return nil
}

// hasAliasSelector reports whether an operation mapping has an alias as a key
// or as the value of op, path or from: those are read by anchor name, not by
// the pointer they resolve to, so ordering and reshaping checks would be wrong.
func hasAliasSelector(m *yaml.Node) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		if k.Kind == yaml.AliasNode {
			return true
		}
		if v.Kind == yaml.AliasNode && (k.Value == "op" || k.Value == "path" || k.Value == "from") {
			return true
		}
	}
	return false
}

// noAliasAt refuses a mapping whose value for key is an alias: it points
// somewhere else in the file, and treating it as absent would skip the rules
// that depend on it.
func noAliasAt(m *yaml.Node, key string) error {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key && m.Content[i+1].Kind == yaml.AliasNode {
			return unsupported("line %d: %q is an alias", m.Content[i+1].Line, key)
		}
	}
	return nil
}

var containerElemRE = regexp.MustCompile(`^/spec/template/spec/containers/\d+$`)

func (p *PatchFile) jsonImageNode(index int) (*yaml.Node, error) {
	want := imagePath(index)
	var found *patchOp
	for i := range p.ops {
		op := &p.ops[i]
		// The source of a move or copy: moving the image, the container or
		// anything above them away reshapes the list just as a remove does.
		if (op.op == "move" || op.op == "copy") && (op.from == "" || op.from == want ||
			strings.HasPrefix(want, op.from+"/") || containerElemRE.MatchString(op.from)) {
			return nil, unsupported("line %d: %s op from %q may reshape the containers; refusing to pick an image", op.node.Line, op.op, op.from)
		}
		isImage := op.path == want
		if isImage && (op.op == "add" || op.op == "replace") {
			found = op
			continue
		}
		// Anything else that could reshape the container list or the image:
		// another op on the image path, an op on a prefix of it (the whole
		// container, the list, the pod spec...), or an add/remove/move of a
		// container element, which shifts indexes.
		if isImage || strings.HasPrefix(want, op.path+"/") || op.path == "" || containerElemRE.MatchString(op.path) {
			return nil, unsupported("line %d: %s op on %q may reshape the containers; refusing to pick an image", op.node.Line, op.op, op.path)
		}
	}
	if found == nil {
		return nil, nil
	}
	if found.value == nil {
		return nil, unsupported("image op at line %d has no value", found.node.Line)
	}
	if err := anchored(p.doc.root, found.node); err != nil {
		return nil, err
	}
	return found.value, nil
}

// SetContainerImage sets the app container's image, editing the file in
// place. A JSON6902 file without an image op gets a new `- op: add` block
// for containers/0 appended at the end, one blank line after the last
// content, indented like the existing ops. A strategic-merge patch with no
// container image to replace is refused with ErrUnsupported, as is one where
// the container cannot be chosen unambiguously.
func (p *PatchFile) SetContainerImage(image string) error {
	if err := checkText(image); err != nil {
		return err
	}
	n, err := p.imageNode(0)
	if err != nil {
		return err
	}

	var out []byte
	switch {
	case n != nil:
		out, err = p.doc.replaceScalar(n, image)
	case p.kind == StrategicMerge:
		return unsupported("strategic-merge patch has no container image to replace")
	default:
		out, err = p.appendImageOp(image)
	}
	if err != nil {
		return err
	}

	np, err := ParsePatchFile(out)
	if err != nil {
		return fmt.Errorf("kustomize: edited patch no longer parses: %w", err)
	}
	if got, ok := np.ContainerImage(); !ok || got != image {
		return errors.New("kustomize: edited patch does not read back with the new image")
	}
	*p = *np
	return nil
}

// appendImageOp appends an add op for the container image, using the
// indentation of the first existing op.
func (p *PatchFile) appendImageOp(image string) ([]byte, error) {
	if len(p.ops) == 0 {
		return nil, unsupported("cannot append to an empty patch list")
	}
	first := p.ops[0].node
	off, err := p.doc.offset(first)
	if err != nil {
		return nil, err
	}
	prefix := p.doc.linePrefix(off)
	// The mapping starts right after "<indent>- ": anything else (flow style,
	// a dash on its own line) is not a layout we can mimic.
	if len(prefix) < 2 || prefix[len(prefix)-2] != '-' || prefix[len(prefix)-1] != ' ' {
		return nil, unsupported("line %d: cannot determine op indentation", first.Line)
	}
	dash := string(prefix[:len(prefix)-2])
	for _, c := range dash {
		if c != ' ' {
			return nil, unsupported("line %d: cannot determine op indentation", first.Line)
		}
	}
	key := dash + "  "
	return p.doc.appendBlock(true, []string{
		dash + "- op: add",
		key + "path: " + imagePath(0),
		key + "value: " + writeScalar(image, 0),
	}), nil
}
