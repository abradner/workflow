package gitlab_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/gitlab"
	"github.com/abradner/workflow/gitlab/gitlabtest"
)

const demo = "group/demo"

func jobsFixture(t *testing.T) (*gitlabtest.Server, *gitlab.Client) {
	t.Helper()
	srv := gitlabtest.New(t).RequireToken(testToken)
	srv.Project(demo).
		AddJob(10, gitlabtest.JobSpec{ID: 101, Name: "build", Stage: "build", Status: "failed"}).
		AddJob(10, gitlabtest.JobSpec{ID: 102, Name: "test", Stage: "test", Status: "running"}).
		AddJob(10, gitlabtest.JobSpec{ID: 103, Name: "deploy", Stage: "deploy", Status: "manual"}).
		AddJob(11, gitlabtest.JobSpec{ID: 111, Name: "release", Stage: "deploy", Status: "success", Action: true}).
		AddJob(11, gitlabtest.JobSpec{ID: 112, Name: "nightly", Stage: "deploy", Status: "scheduled"})
	return srv, newClient(t, srv)
}

func TestRetryJob(t *testing.T) {
	srv, c := jobsFixture(t)

	got, err := c.RetryJob(ctx, demo, 101)
	require.NoError(t, err)
	assert.NotEqual(t, int64(101), got.ID, "a retry is a new job")
	assert.Equal(t, "build", got.Name)
	assert.Equal(t, "build", got.Stage)
	assert.Equal(t, "pending", got.Status)
	assert.Equal(t, []gitlabtest.JobAction{{Project: demo, Action: "retry", JobID: 101, NewJobID: got.ID}}, srv.JobActions())

	jobs, err := c.Jobs(ctx, demo, 10)
	require.NoError(t, err)
	var ids []int64
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	assert.Equal(t, []int64{102, 103, got.ID}, ids, "the retried job is replaced in the pipeline's list")

	_, err = c.RetryJob(ctx, "", 101)
	assert.Error(t, err)
}

func TestRetryJob_NotRetryable(t *testing.T) {
	srv, c := jobsFixture(t)

	_, err := c.RetryJob(ctx, demo, 102)
	require.ErrorIs(t, err, gitlab.ErrNotRetryable)
	assert.NotErrorIs(t, err, gitlab.ErrUnauthorized)
	assert.NotErrorIs(t, err, gitlab.ErrTransient)
	assert.Contains(t, err.Error(), "403")
	assert.Empty(t, srv.JobActions())

	// A job already retried cannot be retried again.
	_, err = c.RetryJob(ctx, demo, 101)
	require.NoError(t, err)
	_, err = c.RetryJob(ctx, demo, 101)
	assert.ErrorIs(t, err, gitlab.ErrNotRetryable)
}

func TestPlayJob(t *testing.T) {
	srv, c := jobsFixture(t)

	got, err := c.PlayJob(ctx, demo, 103)
	require.NoError(t, err)
	assert.Equal(t, gitlab.Job{ID: 103, Name: "deploy", Stage: "deploy", Status: "pending"}, got)
	assert.Equal(t, []gitlabtest.JobAction{{Project: demo, Action: "play", JobID: 103, NewJobID: 103}}, srv.JobActions())

	_, err = c.PlayJob(ctx, demo, 103)
	assert.ErrorIs(t, err, gitlab.ErrNotPlayable, "a job already played is no longer manual")

	_, err = c.PlayJob(ctx, "", 103)
	assert.Error(t, err)
}

func TestPlayJob_Scheduled(t *testing.T) {
	_, c := jobsFixture(t)
	got, err := c.PlayJob(ctx, demo, 112)
	require.NoError(t, err)
	assert.Equal(t, gitlab.Job{ID: 112, Name: "nightly", Stage: "deploy", Status: "pending"}, got)
}

// Playing a finished manual job is a replay: GitLab retries it, and the job
// that will run has a new ID.
func TestPlayJob_ReplayIsANewJob(t *testing.T) {
	srv, c := jobsFixture(t)

	got, err := c.PlayJob(ctx, demo, 111)
	require.NoError(t, err)
	assert.NotEqual(t, int64(111), got.ID, "a replay is a new job")
	assert.Equal(t, "release", got.Name)
	assert.Equal(t, "pending", got.Status)
	assert.Equal(t, []gitlabtest.JobAction{{Project: demo, Action: "play", JobID: 111, NewJobID: got.ID}}, srv.JobActions())

	jobs, err := c.Jobs(ctx, demo, 11)
	require.NoError(t, err)
	var ids []int64
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	assert.Equal(t, []int64{112, got.ID}, ids, "the replayed job is replaced in the pipeline's list")

	_, err = c.PlayJob(ctx, demo, 111)
	assert.ErrorIs(t, err, gitlab.ErrNotPlayable, "the old job has been retried and cannot be played again")
}

func TestPlayJob_NotPlayable(t *testing.T) {
	srv, c := jobsFixture(t)

	_, err := c.PlayJob(ctx, demo, 101)
	require.ErrorIs(t, err, gitlab.ErrNotPlayable)
	assert.NotErrorIs(t, err, gitlab.ErrUnauthorized)
	assert.NotErrorIs(t, err, gitlab.ErrTransient)
	assert.Contains(t, err.Error(), "400")
	assert.Empty(t, srv.JobActions())
}

func TestRetryAndPlay_ErrorMapping(t *testing.T) {
	ops := map[string]func(c *gitlab.Client, id int64) error{
		"retry": func(c *gitlab.Client, id int64) error { _, err := c.RetryJob(ctx, demo, id); return err },
		"play":  func(c *gitlab.Client, id int64) error { _, err := c.PlayJob(ctx, demo, id); return err },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			t.Run("unknown job is ErrNotFound", func(t *testing.T) {
				_, c := jobsFixture(t)
				assert.ErrorIs(t, op(c, 999), gitlab.ErrNotFound)
			})
			t.Run("unknown project is ErrNotFound", func(t *testing.T) {
				srv, _ := jobsFixture(t)
				c := newClient(t, srv)
				var err error
				if name == "retry" {
					_, err = c.RetryJob(ctx, "group/nope", 101)
				} else {
					_, err = c.PlayJob(ctx, "group/nope", 103)
				}
				assert.ErrorIs(t, err, gitlab.ErrNotFound)
			})
			t.Run("rejected token is ErrUnauthorized", func(t *testing.T) {
				srv := gitlabtest.New(t).RequireToken("a-different-token")
				srv.Project(demo).AddJob(10, gitlabtest.JobSpec{ID: 101, Status: "failed"})
				err := op(newClient(t, srv), 101)
				assert.ErrorIs(t, err, gitlab.ErrUnauthorized)
				assert.NotContains(t, err.Error(), testToken)
			})
			for _, status := range []int{401, 403} {
				t.Run(fmt.Sprintf("plain %d is ErrUnauthorized, not a refusal", status), func(t *testing.T) {
					srv, c := jobsFixture(t)
					srv.Fail("/jobs/", status)
					err := op(c, 101)
					assert.ErrorIs(t, err, gitlab.ErrUnauthorized)
					assert.NotErrorIs(t, err, gitlab.ErrNotRetryable)
					assert.NotErrorIs(t, err, gitlab.ErrNotPlayable)
				})
			}
			for status, want := range map[int]error{500: gitlab.ErrOutcomeUnknown, 502: gitlab.ErrOutcomeUnknown, 429: gitlab.ErrTransient} {
				t.Run(fmt.Sprintf("%d is %v and is sent once", status, want), func(t *testing.T) {
					srv, c := jobsFixture(t)
					srv.Fail("/jobs/", status)
					err := op(c, 101)
					assert.ErrorIs(t, err, want)
					if want == gitlab.ErrOutcomeUnknown {
						assert.NotErrorIs(t, err, gitlab.ErrTransient, "a write that may have taken effect must not look retryable")
					}
					assert.NotContains(t, err.Error(), testToken)
					assert.Equal(t, 1, requestsMatching(srv, "POST "), "a non-idempotent write must never be retried by the client")
				})
			}
		})
	}
}

// Only GitLab's own refusals (403 "Job is not retryable", 400 "Unplayable
// Job") are the refusal kinds; a 422, a plain 403 or an unrelated 400 is not.
func TestRetryAndPlay_RefusalStatuses(t *testing.T) {
	serve := func(status int, msg string) *gitlab.Client {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"message":%q}`, msg)
		}))
		t.Cleanup(srv.Close)
		c, err := gitlab.New(srv.URL, testToken)
		require.NoError(t, err)
		return c
	}

	_, err := serve(422, "422 Unprocessable Entity").RetryJob(ctx, demo, 1)
	assert.NotErrorIs(t, err, gitlab.ErrNotRetryable)
	_, err = serve(422, "422 Unprocessable Entity").PlayJob(ctx, demo, 1)
	assert.NotErrorIs(t, err, gitlab.ErrNotPlayable)

	_, err = serve(403, "403 Forbidden").RetryJob(ctx, demo, 1)
	assert.ErrorIs(t, err, gitlab.ErrUnauthorized)
	assert.NotErrorIs(t, err, gitlab.ErrNotRetryable)

	_, err = serve(400, "400 Bad request - job_variables_attributes is invalid").PlayJob(ctx, demo, 1)
	assert.NotErrorIs(t, err, gitlab.ErrNotPlayable)
	assert.NotErrorIs(t, err, gitlab.ErrTransient)

	_, err = serve(403, "403 Forbidden - Job is not retryable "+testToken).RetryJob(ctx, demo, 1)
	assert.ErrorIs(t, err, gitlab.ErrNotRetryable)
	assert.NotContains(t, err.Error(), testToken, "the server message is scrubbed")
}
