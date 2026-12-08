package converge

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Prompter answers Questions interactively - the Go equivalent of the
// original Ruby tool's Utils::InteractivePrompt, with the same contract:
// confirm questions take a default on bare Enter, value questions are
// skippable, choice questions take a key or number, and a Reason renders as
// a warning before the prompt.
//
// In and Out are injectable so tests never touch the process's stdin.
type Prompter struct {
	In  io.Reader
	Out io.Writer
}

// NewPrompter builds a Prompter on the process's stdin/stdout.
func NewPrompter() *Prompter {
	return &Prompter{In: os.Stdin, Out: os.Stdout}
}

// Resolve asks every question in order and returns one Answer per Question.
// EOF (Ctrl+D, closed pipe) aborts with what remains unresolved as an
// *UnresolvedError - mid-session it behaves like non-interactive mode
// rather than fabricating answers. A genuine read error (as opposed to
// end-of-input) is returned as itself. A Question with an unknown Style is
// an error: silently skipping one would return fewer answers than
// questions with nothing signalling why.
func (p *Prompter) Resolve(questions []Question) ([]Answer, error) {
	scanner := bufio.NewScanner(p.In)
	answers := make([]Answer, 0, len(questions))

	for i, q := range questions {
		if q.Style != Confirm && q.Style != Value && q.Style != Choice {
			return answers, fmt.Errorf("converge: question %q has unknown style %d", q.Key(), q.Style)
		}
		if err := q.validate(); err != nil {
			return answers, err
		}

		if q.Reason != "" {
			fmt.Fprintf(p.Out, "\n  ⚠ ISSUE: %s\n", q.Reason)
		}
		if q.Hint != "" && q.Style == Value {
			fmt.Fprintf(p.Out, "  You can answer below, or %s.\n", q.Hint)
		}

		switch q.Style {
		case Confirm:
			suffix := "[y/N]"
			if q.Default {
				suffix = "[Y/n]"
			}
			fmt.Fprintf(p.Out, "  ? %s %s > ", q.Prompt, suffix)

			line, ok, err := readLine(scanner)
			if err != nil {
				return answers, fmt.Errorf("converge: reading answer: %w", err)
			}
			if !ok {
				return answers, &UnresolvedError{Questions: questions[i:]}
			}
			confirmed := q.Default
			if line != "" {
				confirmed = strings.HasPrefix(strings.ToLower(line), "y")
			}
			answers = append(answers, Answer{Question: q, Confirmed: confirmed})

		case Value:
			fmt.Fprintf(p.Out, "  %s > ", q.Prompt)

			line, ok, err := readLine(scanner)
			if err != nil {
				return answers, fmt.Errorf("converge: reading answer: %w", err)
			}
			if !ok {
				return answers, &UnresolvedError{Questions: questions[i:]}
			}
			answers = append(answers, Answer{Question: q, Value: line})

		case Choice:
			fmt.Fprintf(p.Out, "  %s\n", q.Prompt)
			for _, o := range q.Options {
				if o.Detail != "" {
					fmt.Fprintf(p.Out, "  %s) %s — %s\n", o.Key, o.Label, o.Detail)
				} else {
					fmt.Fprintf(p.Out, "  %s) %s\n", o.Key, o.Label)
				}
			}
			prompt := "  choose by key or number"
			if q.DefaultKey != "" {
				prompt += " (Enter for default: " + q.DefaultKey + ")"
			}
			prompt += " > "

			for {
				fmt.Fprint(p.Out, prompt)
				line, ok, err := readLine(scanner)
				if err != nil {
					return answers, fmt.Errorf("converge: reading answer: %w", err)
				}
				if !ok {
					// End of input is unresolved even with a default: a closed
					// stdin must not silently pick an answer (as for Confirm).
					return answers, &UnresolvedError{Questions: questions[i:]}
				}
				if line == "" && q.DefaultKey != "" {
					answers = append(answers, Answer{Question: q, Choice: q.DefaultKey})
					break
				}
				if key, found := q.pick(line); found {
					answers = append(answers, Answer{Question: q, Choice: key})
					break
				}
				fmt.Fprintf(p.Out, "  Invalid choice %q: enter an option key or a number from 1 to %d.\n", line, len(q.Options))
			}
		}
	}

	return answers, nil
}

// pick resolves typed input to an option key: a key matches ignoring case
// (and wins over a number, so a key "2" is never shadowed), otherwise a
// 1-based option number in its plain decimal spelling.
func (q Question) pick(input string) (string, bool) {
	for _, o := range q.Options {
		if strings.EqualFold(o.Key, input) {
			return o.Key, true
		}
	}
	// Only the number as the menu would print it: "2", never "+2" or "02".
	for i, o := range q.Options {
		if input == strconv.Itoa(i+1) {
			return o.Key, true
		}
	}
	return "", false
}

// readLine returns the next trimmed line. ok=false with a nil error is
// end-of-input; a non-nil error is a real read failure (including a line
// beyond the scanner's limit), which must not masquerade as "the human
// stopped answering".
func readLine(scanner *bufio.Scanner) (line string, ok bool, err error) {
	if !scanner.Scan() {
		return "", false, scanner.Err()
	}
	return strings.TrimSpace(scanner.Text()), true, nil
}
