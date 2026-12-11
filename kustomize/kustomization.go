package kustomize

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// Kustomization edits commonAnnotations in a kustomization.yaml, by the same
// splicing approach as PatchFile.
type Kustomization struct {
	doc         *document
	annotations *yaml.Node // the commonAnnotations mapping, nil if absent
}

// ParseKustomization parses a kustomization.yaml. The root must be a mapping;
// commonAnnotations, if present, must be a non-empty block mapping.
func ParseKustomization(data []byte) (*Kustomization, error) {
	doc, err := parseDocument(data)
	if err != nil {
		return nil, err
	}
	if doc.root.Kind != yaml.MappingNode {
		return nil, unsupported("kustomization root must be a mapping")
	}
	k := &Kustomization{doc: doc}
	if a := mapGet(doc.root, "commonAnnotations"); a != nil {
		if a.Kind != yaml.MappingNode || a.Style&yaml.FlowStyle != 0 || len(a.Content) == 0 {
			return nil, unsupported("line %d: commonAnnotations is not a non-empty block mapping", a.Line)
		}
		k.annotations = a
	}
	return k, nil
}

// Bytes returns the current content of the file.
func (k *Kustomization) Bytes() []byte { return append([]byte(nil), k.doc.data...) }

// Annotation returns the value of commonAnnotations[key].
func (k *Kustomization) Annotation(key string) (string, bool) {
	if k.doc.merged || k.keyReadAsOther(key) {
		return "", false
	}
	if v := k.entry(key); v != nil && v.Kind == yaml.ScalarNode {
		return v.Value, true
	}
	return "", false
}

// keyReadAsOther reports whether an existing plain key spelled key resolves,
// under YAML 1.1 (which Kustomize follows), to something other than that
// string: `no:` is the boolean false, `1:30` a number. Such a key names a
// different annotation than the one asked for, so it is neither found nor
// edited. A quoted key is always a string.
func (k *Kustomization) keyReadAsOther(key string) bool {
	if k.annotations == nil || !yaml11ResolvesToNonString(key) {
		return false
	}
	for i := 0; i+1 < len(k.annotations.Content); i += 2 {
		kn := k.annotations.Content[i]
		if kn.Value == key && kn.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.TaggedStyle) == 0 {
			return true
		}
	}
	return false
}

func (k *Kustomization) entry(key string) *yaml.Node {
	if k.annotations == nil {
		return nil
	}
	return mapGet(k.annotations, key)
}

// SetAnnotation sets commonAnnotations[key]. An existing key has its value
// spliced in place. If commonAnnotations exists without the key, a new line is
// inserted after its last entry at the same indentation. If there is no
// commonAnnotations, a block is appended at the end of the file with a
// two-space indent. Values follow the scalar writing rules.
func (k *Kustomization) SetAnnotation(key, value string) error {
	if key == "" {
		return errors.New("kustomize: empty annotation key")
	}
	if err := checkText(key); err != nil {
		return err
	}
	if err := checkText(value); err != nil {
		return err
	}
	var (
		out []byte
		err error
	)
	if err := k.doc.refuseIfMerged(); err != nil {
		return err
	}
	if k.keyReadAsOther(key) {
		return unsupported("annotation key %q is a plain YAML 1.1 non-string (Kustomize reads it as another key)", key)
	}
	if err := anchored(k.doc.root, k.annotations); err != nil {
		return err
	}
	switch v := k.entry(key); {
	case v != nil:
		out, err = k.doc.replaceScalar(v, value)
	case k.annotations != nil:
		out, err = k.insertEntry(key, value)
	default:
		out = k.doc.appendBlock(false, []string{
			"commonAnnotations:",
			"  " + writeKey(key) + ": " + writeScalar(value, 0),
		})
	}
	if err != nil {
		return err
	}

	nk, err := ParseKustomization(out)
	if err != nil {
		return fmt.Errorf("kustomize: edited kustomization no longer parses: %w", err)
	}
	if got, ok := nk.Annotation(key); !ok || got != value {
		return errors.New("kustomize: edited kustomization does not read back with the new annotation")
	}
	*k = *nk
	return nil
}

// insertEntry adds key after the last existing annotation, at its indentation.
func (k *Kustomization) insertEntry(key, value string) ([]byte, error) {
	lastKey := k.annotations.Content[len(k.annotations.Content)-2]
	lastVal := k.annotations.Content[len(k.annotations.Content)-1]

	keyOff, err := k.doc.offset(lastKey)
	if err != nil {
		return nil, err
	}
	indent := k.doc.linePrefix(keyOff)
	for _, c := range indent {
		if c != ' ' {
			return nil, unsupported("line %d: cannot determine annotation indentation", lastKey.Line)
		}
	}
	_, end, _, err := k.doc.scalarSpan(lastVal)
	if err != nil {
		return nil, err
	}
	at := k.doc.lineEnd(end)
	line := k.doc.eolAt(at) + string(indent) + writeKey(key) + ": " + writeScalar(value, 0)

	out := make([]byte, 0, len(k.doc.data)+len(line))
	out = append(out, k.doc.data[:at]...)
	out = append(out, line...)
	out = append(out, k.doc.data[at:]...)
	return out, nil
}
