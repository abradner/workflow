package converge_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/converge"
)

func confirmQ(subject string, def bool) converge.Question {
	return converge.Question{
		Kind: "confirm-trigger", Subject: subject,
		Prompt: "Trigger pipeline for " + subject + "?",
		Style:  converge.Confirm, Default: def,
	}
}

func valueQ(subject, reason string) converge.Question {
	return converge.Question{
		Kind: "manual-tag", Subject: subject,
		Prompt: "Enter image tag for " + subject,
		Reason: reason, Style: converge.Value,
		Hint: "press Enter to skip",
	}
}

// --- Prompter -------------------------------------------------------------

func TestPrompter_ConfirmHonorsInputAndDefaults(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{
		In:  strings.NewReader("y\n\nn\n"),
		Out: &out,
	}

	answers, err := p.Resolve([]converge.Question{
		confirmQ("app-one", false),  // "y"    -> confirmed
		confirmQ("app-two", false),  // ""     -> default false
		confirmQ("app-three", true), // "n"   -> declined despite default true
	})
	require.NoError(t, err)
	require.Len(t, answers, 3)

	assert.True(t, answers[0].Confirmed)
	assert.False(t, answers[1].Confirmed, "bare Enter takes the default")
	assert.False(t, answers[2].Confirmed)
	assert.Contains(t, out.String(), "[y/N]")
	assert.Contains(t, out.String(), "[Y/n]", "default-true renders the capital on yes")
}

func TestPrompter_ValueSkipsOnBareEnterAndShowsReason(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{
		In:  strings.NewReader("1.0.3-SNAPSHOT-abc\n\n"),
		Out: &out,
	}

	answers, err := p.Resolve([]converge.Question{
		valueQ("app-one", "Pipeline for app-one failed"),
		valueQ("app-two", "No pipeline found"),
	})
	require.NoError(t, err)
	require.Len(t, answers, 2)

	assert.Equal(t, "1.0.3-SNAPSHOT-abc", answers[0].Value)
	assert.False(t, answers[0].Skipped())
	assert.True(t, answers[1].Skipped(), "bare Enter skips a value question")

	assert.Contains(t, out.String(), "⚠ ISSUE: Pipeline for app-one failed")
	assert.Contains(t, out.String(), "press Enter to skip")
}

func TestPrompter_EOFReturnsTheRemainderAsUnresolved(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{In: strings.NewReader("y\n"), Out: &out} // input ends after one answer

	qs := []converge.Question{confirmQ("app-one", false), valueQ("app-two", "")}
	answers, err := p.Resolve(qs)

	require.Len(t, answers, 1, "the answered prefix is kept")
	var unresolved *converge.UnresolvedError
	require.ErrorAs(t, err, &unresolved)
	require.Len(t, unresolved.Questions, 1)
	assert.Equal(t, "app-two", unresolved.Questions[0].Subject,
		"EOF mid-session must not fabricate answers for what remains")
}

// --- Apply / non-interactive ----------------------------------------------

func TestApply_MatchesByKindAndSubject(t *testing.T) {
	qs := []converge.Question{confirmQ("app-one", false), valueQ("app-two", "")}

	answered, remaining, err := converge.Apply(qs, []converge.Answer{
		{Question: converge.Question{Kind: "manual-tag", Subject: "app-two", Style: converge.Value}, Value: "tag-123"},
		{Question: converge.Question{Kind: "manual-tag", Subject: "app-nine", Style: converge.Value}, Value: "ignored"}, // no such question
	})
	require.NoError(t, err)

	require.Len(t, answered, 1)
	assert.Equal(t, "tag-123", answered[0].Value)
	assert.Equal(t, "Enter image tag for app-two", answered[0].Question.Prompt,
		"the matched answer carries the full Question, not the supplied stub")

	require.Len(t, remaining, 1)
	assert.Equal(t, "app-one", remaining[0].Subject)
}

func TestApply_RefusesACrossStyleAnswer(t *testing.T) {
	// A Value-style stub matched against a Confirm question must error, not
	// read its zero Confirmed as an explicit decline - a malformed or stale
	// plan must never silently change a deployment decision.
	qs := []converge.Question{confirmQ("app-one", false)}

	_, _, err := converge.Apply(qs, []converge.Answer{
		{Question: converge.Question{Kind: "confirm-trigger", Subject: "app-one", Style: converge.Value}, Value: "tag-123"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to reinterpret")
}

func TestApply_RefusesAStubWithoutAStyle(t *testing.T) {
	// The zero Style is deliberately invalid: without this, an
	// uninitialized stub would impersonate whichever style sits at zero.
	qs := []converge.Question{confirmQ("app-one", false)}

	_, _, err := converge.Apply(qs, []converge.Answer{
		{Question: converge.Question{Kind: "confirm-trigger", Subject: "app-one"}, Confirmed: true},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must set Style")
}

func TestUnresolvedError_ListsEveryQuestion(t *testing.T) {
	err := &converge.UnresolvedError{Questions: []converge.Question{
		confirmQ("app-one", false),
		valueQ("app-two", "No pipeline found"),
	}}

	msg := err.Error()
	assert.Contains(t, msg, "2 unresolved")
	assert.Contains(t, msg, "[confirm-trigger] app-one")
	assert.Contains(t, msg, "[manual-tag] app-two")
	assert.Contains(t, msg, "(No pipeline found)")
}

// --- Plan files -------------------------------------------------------------

type fakePlan struct {
	Envs []string `json:"envs"`
	Apps int      `json:"apps"`
}

func TestPlanFile_RoundTripsWithGeneratedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	before := time.Now().UTC().Add(-time.Second)

	require.NoError(t, converge.SavePlan(path, fakePlan{Envs: []string{"dev3"}, Apps: 11}))

	got, generatedAt, err := converge.LoadPlan[fakePlan](path)
	require.NoError(t, err)
	assert.Equal(t, fakePlan{Envs: []string{"dev3"}, Apps: 11}, got)
	assert.True(t, generatedAt.After(before), "GeneratedAt is stamped at save time")

	assert.False(t, converge.Stale(generatedAt, time.Hour))
	assert.True(t, converge.Stale(generatedAt.Add(-2*time.Hour), time.Hour))
	assert.False(t, converge.Stale(generatedAt.Add(-2*time.Hour), 0), "zero maxAge means no limit")
}

func TestLoadPlan_RejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	require.NoError(t, converge.SavePlan(path, fakePlan{}))

	_, _, err := converge.LoadPlan[[]string](path) // wrong shape for the saved plan
	assert.Error(t, err)

	_, _, err = converge.LoadPlan[fakePlan](filepath.Join(t.TempDir(), "missing.json"))
	assert.Error(t, err)
}

// --- Followup regression coverage -------------------------------------------

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errPipe }

var errPipe = errors.New("pipe burst")

func TestPrompter_AReadErrorIsNotTreatedAsTheHumanStopping(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{In: failingReader{}, Out: &out}

	_, err := p.Resolve([]converge.Question{confirmQ("app-one", false)})

	require.Error(t, err)
	var unresolved *converge.UnresolvedError
	assert.False(t, errors.As(err, &unresolved), "a real read failure must not masquerade as unresolved questions")
	assert.Contains(t, err.Error(), "pipe burst")
}

func TestPrompter_HintShowsWithoutAReason(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{In: strings.NewReader("\n"), Out: &out}

	q := valueQ("app-one", "") // no Reason
	_, err := p.Resolve([]converge.Question{q})
	require.NoError(t, err)

	assert.Contains(t, out.String(), "press Enter to skip",
		"the Hint contract is per Value question, not per Reason")
}

func TestPrompter_UnknownStyleFailsFast(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{In: strings.NewReader("y\n"), Out: &out}

	_, err := p.Resolve([]converge.Question{{Kind: "k", Subject: "s", Style: converge.Style(99)}})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown style",
		"silently skipping would return fewer answers than questions")
}

func TestQuestionKey_ColonsInPartsCannotCollide(t *testing.T) {
	a := converge.Question{Kind: "confirm", Subject: "trigger:app"}
	b := converge.Question{Kind: "confirm:trigger", Subject: "app"}
	assert.NotEqual(t, a.Key(), b.Key())
}

// --- Choice ---------------------------------------------------------------

func choiceQ(subject, defaultKey string) converge.Question {
	return converge.Question{
		Kind: "on-failure", Subject: subject,
		Prompt: "What now for " + subject + "?",
		Style:  converge.Choice,
		Options: []converge.Option{
			{Key: "retry", Label: "Retry", Detail: "run the pipeline again"},
			{Key: "skip", Label: "Skip"},
			{Key: "abort", Label: "Abort", Detail: "stop the whole run"},
		},
		DefaultKey: defaultKey,
	}
}

func TestPrompter_ChoiceRendersOptionsAndAcceptsKeyNumberAndBareEnter(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{
		In:  strings.NewReader("SKIP\n3\n\n"),
		Out: &out,
	}
	answers, err := p.Resolve([]converge.Question{
		choiceQ("app-one", ""),        // "SKIP" -> case-insensitive key
		choiceQ("app-two", ""),        // "3"    -> 1-based number
		choiceQ("app-three", "retry"), // ""     -> default
	})
	require.NoError(t, err)
	require.Len(t, answers, 3)
	assert.Equal(t, "skip", answers[0].Choice)
	assert.Equal(t, "abort", answers[1].Choice)
	assert.Equal(t, "retry", answers[2].Choice)

	assert.Contains(t, out.String(), "  retry) Retry — run the pipeline again")
	assert.Contains(t, out.String(), "  skip) Skip\n", "no dash when there is no detail")
	assert.Contains(t, out.String(), "default: retry")
}

func TestPrompter_ChoiceRepromptsOnInvalidInputAndWithoutDefaultBareEnter(t *testing.T) {
	var out strings.Builder
	p := &converge.Prompter{In: strings.NewReader("nope\n9\n0\n\nabort\n"), Out: &out}

	answers, err := p.Resolve([]converge.Question{choiceQ("app-one", "")})
	require.NoError(t, err)
	require.Len(t, answers, 1)
	assert.Equal(t, "abort", answers[0].Choice)
	assert.Equal(t, 4, strings.Count(out.String(), "Invalid choice"),
		"each of the four bad lines (including a bare Enter with no default) is rejected")
}

func TestPrompter_ChoiceEOFIsUnresolvedEvenWithADefault(t *testing.T) {
	// A closed stdin must never silently pick an answer, default or not;
	// this matches Confirm. Bare Enter (a line) still takes the default.
	for _, def := range []string{"", "skip"} {
		p := &converge.Prompter{In: strings.NewReader(""), Out: &strings.Builder{}}
		answers, err := p.Resolve([]converge.Question{choiceQ("app-one", def)})
		assert.Empty(t, answers)
		var unresolved *converge.UnresolvedError
		require.ErrorAs(t, err, &unresolved, "default %q", def)
		require.Len(t, unresolved.Questions, 1)
	}
}

func TestChoiceQuestion_InvalidShapesAreRefused(t *testing.T) {
	one := choiceQ("app-one", "")
	one.Options = one.Options[:1]
	dup := choiceQ("app-one", "")
	dup.Options[1].Key = "RETRY" // duplicates "retry" ignoring case
	empty := choiceQ("app-one", "")
	empty.Options[0].Key = ""
	badDefault := choiceQ("app-one", "nonesuch")
	foldDup := choiceQ("app-one", "")
	foldDup.Options[0].Key = "s"
	foldDup.Options[1].Key = "\u017f" // LATIN SMALL LETTER LONG S: EqualFold to "s", ToLower is not

	for name, q := range map[string]converge.Question{"too few": one, "duplicate": dup, "empty key": empty, "bad default": badDefault, "case-fold duplicate": foldDup} {
		t.Run(name, func(t *testing.T) {
			_, _, err := converge.Apply([]converge.Question{q}, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "converge:")

			_, err = (&converge.Prompter{In: strings.NewReader("retry\n"), Out: &strings.Builder{}}).Resolve([]converge.Question{q})
			require.Error(t, err)
		})
	}
}

func choiceStub(subject, choice string) converge.Answer {
	return converge.Answer{
		Question: converge.Question{Kind: "on-failure", Subject: subject, Style: converge.Choice},
		Choice:   choice,
	}
}

func TestApply_ChoiceMatchesAndRefusesUnknownKeys(t *testing.T) {
	qs := []converge.Question{choiceQ("app-one", "")}

	answered, remaining, err := converge.Apply(qs, []converge.Answer{choiceStub("app-one", "skip")})
	require.NoError(t, err)
	require.Len(t, answered, 1)
	assert.Empty(t, remaining)
	assert.Equal(t, "skip", answered[0].Choice)
	assert.Len(t, answered[0].Question.Options, 3, "the matched answer carries the full Question")

	for _, bad := range []string{"", "SKIP", "bogus"} {
		_, _, err := converge.Apply(qs, []converge.Answer{choiceStub("app-one", bad)})
		require.Error(t, err, "key %q", bad)
		assert.Contains(t, err.Error(), "not among the options")
	}
}

func TestApply_ChoiceStyleMismatchIsRefusedBothWays(t *testing.T) {
	_, _, err := converge.Apply([]converge.Question{choiceQ("app-one", "")}, []converge.Answer{
		{Question: converge.Question{Kind: "on-failure", Subject: "app-one", Style: converge.Value}, Value: "skip"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to reinterpret")

	q := confirmQ("app-one", false)
	_, _, err = converge.Apply([]converge.Question{q}, []converge.Answer{
		{Question: converge.Question{Kind: q.Kind, Subject: q.Subject, Style: converge.Choice}, Choice: "yes"},
	})
	require.Error(t, err)
}

func TestPlanFile_RoundTripsChoiceQuestionsAndAnswers(t *testing.T) {
	type plan struct {
		Questions []converge.Question
		Answers   []converge.Answer
	}
	q := choiceQ("app-one", "retry")
	in := plan{Questions: []converge.Question{q}, Answers: []converge.Answer{{Question: q, Choice: "abort"}}}

	path := filepath.Join(t.TempDir(), "plan.json")
	require.NoError(t, converge.SavePlan(path, in))
	got, _, err := converge.LoadPlan[plan](path)
	require.NoError(t, err)
	assert.Equal(t, in, got)

	// And the loaded answers still apply against the loaded questions.
	answered, _, err := converge.Apply(got.Questions, got.Answers)
	require.NoError(t, err)
	assert.Equal(t, "abort", answered[0].Choice)
}

func TestApply_ChoiceRefusesAnAnswerWhoseSavedOptionsDiffer(t *testing.T) {
	// An old plan where "retry" meant "retry build"; the current question
	// reuses the key for something else. Replaying it must fail, not deploy.
	saved := choiceQ("app-one", "")
	saved.Options[0].Label = "Retry build"
	current := choiceQ("app-one", "")
	current.Options[0].Label = "Force deploy"

	_, _, err := converge.Apply([]converge.Question{current}, []converge.Answer{{Question: saved, Choice: "retry"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "options changed")

	t.Run("a changed default is refused", func(t *testing.T) {
		_, _, err := converge.Apply([]converge.Question{choiceQ("app-one", "skip")},
			[]converge.Answer{{Question: choiceQ("app-one", "retry"), Choice: "retry"}})
		require.Error(t, err)
	})
	t.Run("a reordered set is refused", func(t *testing.T) {
		re := choiceQ("app-one", "")
		re.Options[0], re.Options[1] = re.Options[1], re.Options[0]
		_, _, err := converge.Apply([]converge.Question{choiceQ("app-one", "")}, []converge.Answer{{Question: re, Choice: "retry"}})
		require.Error(t, err)
	})
	t.Run("a changed Detail is fine", func(t *testing.T) {
		d := choiceQ("app-one", "")
		d.Options[0].Detail = "reworded"
		_, _, err := converge.Apply([]converge.Question{choiceQ("app-one", "")}, []converge.Answer{{Question: d, Choice: "retry"}})
		require.NoError(t, err)
	})
	t.Run("a bare stub with no saved options is accepted", func(t *testing.T) {
		_, _, err := converge.Apply([]converge.Question{choiceQ("app-one", "skip")}, []converge.Answer{choiceStub("app-one", "retry")})
		require.NoError(t, err)
	})
}

func TestChoiceQuestion_KeysWithSurroundingWhitespaceAreRefused(t *testing.T) {
	q := choiceQ("app-one", "")
	q.Options[0].Key = " retry"
	_, _, err := converge.Apply([]converge.Question{q}, nil)
	require.Error(t, err)
}

func TestApply_RefusesAnUnknownQuestionStyle(t *testing.T) {
	q := confirmQ("app-one", false)
	q.Style = converge.Style(99)
	_, _, err := converge.Apply([]converge.Question{q}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown style")

	q.Style = 0
	_, _, err = converge.Apply([]converge.Question{q}, nil)
	require.Error(t, err)
}

func TestPrompter_ChoiceNumbersAreExactlyOneToN(t *testing.T) {
	// Only the plain decimal spelling of an option number picks it: the menu
	// never shows "+2", "02", "-1", "2.0" or "0x2".
	for _, bad := range []string{"+2", "02", "-1", "2.0", "0x2"} {
		var out strings.Builder
		p := &converge.Prompter{In: strings.NewReader(bad + "\nabort\n"), Out: &out}
		answers, err := p.Resolve([]converge.Question{choiceQ("app-one", "")})
		require.NoError(t, err, bad)
		require.Len(t, answers, 1)
		assert.Equal(t, "abort", answers[0].Choice, "%q must be rejected, not read as a number", bad)
		assert.Equal(t, 1, strings.Count(out.String(), "Invalid choice"), bad)
	}
}

func TestUnresolvedError_ListsChoiceOptionKeys(t *testing.T) {
	// A CI log reader must be able to write the answer without the source:
	// the error names each choice question's keys and its default.
	err := &converge.UnresolvedError{Questions: []converge.Question{
		choiceQ("app-one", "retry"),
		choiceQ("app-two", ""),
	}}
	msg := err.Error()
	assert.Contains(t, msg, "[on-failure] app-one: What now for app-one? [options: retry, skip, abort; default retry]")
	assert.Contains(t, msg, "[on-failure] app-two: What now for app-two? [options: retry, skip, abort]")
}
