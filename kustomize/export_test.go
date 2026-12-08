package kustomize

import "gopkg.in/yaml.v3"

// Exported for the external test package only.
func WriteScalar(s string, orig yaml.Style) string { return writeScalar(s, orig) }

const (
	SingleQuoted = yaml.SingleQuotedStyle
	DoubleQuoted = yaml.DoubleQuotedStyle
)
