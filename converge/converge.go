// Package converge is the platform's human-in-the-loop machinery for
// two-pass workflows: a read-only planning pass surfaces Questions, the CLI
// resolves them - interactively, or from answers pre-supplied by flags or a
// saved plan file - and only the converged plan reaches the mutating pass.
//
// Workflows never prompt. This package is CLI-side only, which is what
// keeps stdin (and the non-determinism it carries) out of Temporal workflow
// code and its durable event history. A workflow that needs a decision
// returns a Question in its result; the next workflow run receives the
// Answer as ordinary input.
package converge

import (
	"fmt"
	"strings"
)

// Style says how a Question is answered. The zero value is deliberately
// invalid: an uninitialized Question or answer stub must fail loudly, not
// impersonate a Confirm.
type Style int

const (
	styleUnset Style = iota
	// Confirm is a yes/no question; bare Enter takes Question.Default.
	Confirm
	// Value asks for a text value; bare Enter skips (empty Value).
	Value
	// Choice is a multiple-choice question: the answer is the Key of one of
	// Question.Options. Appended after Value so existing serialized plans
	// keep their meaning.
	Choice
)

// Question is one unresolved decision a planning pass surfaced.
type Question struct {
	// Kind is the consumer-defined discriminator (e.g. "confirm-trigger",
	// "manual-tag"); with Subject it identifies the question for matching
	// against pre-supplied answers.
	Kind string
	// Subject is what the question is about (e.g. "dev3/app-a").
	Subject string
	// Prompt is the human-facing question text (e.g. "Trigger pipeline
	// for app-a?" or "Enter image tag for app-a").
	Prompt string
	// Reason, when set, is shown as a warning before the prompt - the
	// planning pass's explanation of why a human is needed.
	Reason string
	// Style selects yes/no vs. free-text answering.
	Style Style
	// Default is the Confirm answer a bare Enter takes.
	Default bool
	// Hint, when set, is shown for Value questions (e.g. "press Enter to
	// skip"). Value questions are always skippable; the hint just says so.
	Hint string
	// Options are the selectable answers of a Choice question (at least
	// two, with unique keys compared case-insensitively).
	Options []Option
	// DefaultKey is the Option.Key a bare Enter takes for a Choice
	// question. Empty means no default: the human must choose.
	DefaultKey string
}

// Option is one selectable answer of a Choice question.
type Option struct {
	// Key is what an Answer carries (e.g. "a", "retry"). It must be
	// non-empty and unique among the question's options, ignoring case.
	Key string
	// Label is the short human-facing name.
	Label string
	// Detail, when set, is a longer explanation shown after the label.
	Detail string
}

// validate reports a malformed Question: an unknown style, or, for Choice,
// a bad option set: fewer than two options is not a choice, and empty or duplicate keys
// (ignoring case, since the prompter matches case-insensitively) would make
// an answer ambiguous.
func (q Question) validate() error {
	switch q.Style {
	case Confirm, Value:
		return nil
	case Choice:
	default:
		return fmt.Errorf("converge: question %q has unknown style %d", q.Key(), q.Style)
	}
	if len(q.Options) < 2 {
		return fmt.Errorf("converge: choice question %q needs at least 2 options, has %d", q.Key(), len(q.Options))
	}
	for i, o := range q.Options {
		if strings.TrimSpace(o.Key) == "" {
			return fmt.Errorf("converge: choice question %q has an option with an empty key", q.Key())
		}
		if o.Key != strings.TrimSpace(o.Key) {
			return fmt.Errorf("converge: choice question %q has option key %q with surrounding whitespace", q.Key(), o.Key)
		}
		// Same folding as the prompter's match (strings.EqualFold), so two
		// keys it cannot tell apart are refused here.
		for _, prev := range q.Options[:i] {
			if strings.EqualFold(prev.Key, o.Key) {
				return fmt.Errorf("converge: choice question %q has duplicate option key %q", q.Key(), o.Key)
			}
		}
	}
	if q.DefaultKey != "" && !q.hasOption(q.DefaultKey) {
		return fmt.Errorf("converge: choice question %q has DefaultKey %q which is not among the options", q.Key(), q.DefaultKey)
	}
	return nil
}

// sameChoices reports whether two questions offer the same choices: the same
// ordered key and label pairs and the same DefaultKey. Detail is prose and may
// be reworded without changing what an answer means.
func (q Question) sameChoices(other Question) bool {
	if q.DefaultKey != other.DefaultKey || len(q.Options) != len(other.Options) {
		return false
	}
	for i, o := range q.Options {
		if o.Key != other.Options[i].Key || o.Label != other.Options[i].Label {
			return false
		}
	}
	return true
}

// hasOption reports whether key is exactly one of the question's option keys.
func (q Question) hasOption(key string) bool {
	for _, o := range q.Options {
		if o.Key == key {
			return true
		}
	}
	return false
}

// Key identifies a Question for answer matching: Kind plus Subject. The
// separator is NUL so a ":" (or anything printable) in either part cannot
// make two different questions collide.
func (q Question) Key() string { return q.Kind + "\x00" + q.Subject }

// Answer records the resolution of one Question.
type Answer struct {
	Question  Question
	Confirmed bool   // Confirm style
	Value     string // Value style; empty means skipped
	Choice    string // Choice style; the chosen Option.Key
}

// Skipped reports whether a Value question was declined.
func (a Answer) Skipped() bool { return a.Question.Style == Value && a.Value == "" }

// Apply matches pre-supplied answers (from flags or a saved plan) against
// questions by Key, returning the answers that matched and the questions
// nothing answered. A supplied answer must set Question.Kind,
// Question.Subject AND Question.Style; the matched answer carries the full
// Question.
//
// Style is load-bearing, not ceremony: an answer whose style differs from
// the question it matches is an error, never a silent zero-value. Without
// that check, Answer{Value: "tag"} matched against a Confirm question
// would read its zero Confirmed as an explicit decline, and
// Answer{Confirmed: true} against a Value question would read its zero
// Value as a skip - a malformed or stale plan changing a deployment
// decision instead of failing. Duplicate supplied answers for one key
// resolve last-wins; that is a property of the supply, so it is the
// supplier's to avoid.
//
// Every question is validated, answered or not: a malformed question (an
// unset or unknown Style, or a Choice with a bad option set) is an error
// here rather than a member of remaining, since no Prompter could answer it.
// Before v0.5.0 an unanswered malformed question came back in remaining.
func Apply(questions []Question, supplied []Answer) (answered []Answer, remaining []Question, err error) {
	byKey := make(map[string]Answer, len(supplied))
	for _, a := range supplied {
		if a.Question.Style == styleUnset {
			return nil, nil, fmt.Errorf("converge: supplied answer %q must set Style", a.Question.Key())
		}
		byKey[a.Question.Key()] = a
	}

	for _, q := range questions {
		if err := q.validate(); err != nil {
			return nil, nil, err
		}
		a, ok := byKey[q.Key()]
		if !ok {
			remaining = append(remaining, q)
			continue
		}
		if a.Question.Style != q.Style {
			return nil, nil, fmt.Errorf(
				"converge: supplied answer %q has style %d but the question has style %d - refusing to reinterpret its fields",
				q.Key(), a.Question.Style, q.Style)
		}
		if q.Style == Choice && len(a.Question.Options) > 0 && !q.sameChoices(a.Question) {
			return nil, nil, fmt.Errorf(
				"converge: supplied answer %q was saved against different options (options changed since it was recorded) - refusing to replay it",
				q.Key())
		}
		if q.Style == Choice && !q.hasOption(a.Choice) {
			return nil, nil, fmt.Errorf(
				"converge: supplied answer %q chose %q, which is not among the options",
				q.Key(), a.Choice)
		}
		a.Question = q
		answered = append(answered, a)
	}
	return answered, remaining, nil
}

// UnresolvedError is returned in non-interactive mode when questions remain
// unanswered: the caller should exit non-zero, and the message lists every
// question so the invoker (a human reading CI logs) can supply answers.
type UnresolvedError struct {
	Questions []Question
}

func (e *UnresolvedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d unresolved question(s) in non-interactive mode:", len(e.Questions))
	for _, q := range e.Questions {
		fmt.Fprintf(&b, "\n  - [%s] %s: %s", q.Kind, q.Subject, q.Prompt)
		if q.Style == Choice && len(q.Options) > 0 {
			keys := make([]string, len(q.Options))
			for i, o := range q.Options {
				keys[i] = o.Key
			}
			fmt.Fprintf(&b, " [options: %s", strings.Join(keys, ", "))
			if q.DefaultKey != "" {
				fmt.Fprintf(&b, "; default %s", q.DefaultKey)
			}
			b.WriteString("]")
		}
		if q.Reason != "" {
			fmt.Fprintf(&b, " (%s)", q.Reason)
		}
	}
	return b.String()
}
