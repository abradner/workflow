package gitlab

import (
	"context"
	"errors"
	"net/http"
	"strings"

	gl "gitlab.com/gitlab-org/api/client-go"
)

var (
	// ErrNotRetryable is returned by RetryJob when GitLab refuses because the
	// job is in a state that cannot be retried (still running, already
	// retried, archived, ...). GitLab answers that with 403 "Job is not
	// retryable", the same status it uses for a missing permission, so the
	// server message decides: a 403 without that message stays
	// ErrUnauthorized. Retrying the call will not help; look at the job.
	ErrNotRetryable = errors.New("job is not retryable")
	// ErrNotPlayable is returned by PlayJob when GitLab refuses because the
	// job is not playable: GitLab answers 400 "Unplayable Job". Other 400s
	// stay ordinary errors, and a 403 is still ErrUnauthorized (for example a
	// protected environment the token may not deploy to).
	ErrNotPlayable = errors.New("job is not playable")
)

func toJob(j *gl.Job) Job {
	if j == nil {
		return Job{}
	}
	return Job{ID: j.ID, Name: j.Name, Stage: j.Stage, Status: j.Status}
}

// RetryJob asks GitLab to retry jobID and returns the job GitLab created for
// the retry: a NEW job with its own ID (the old job is kept, marked retried),
// typically pending. Track the returned ID, not jobID.
//
// It is NOT idempotent: every successful call creates another job, and a call
// whose response is lost (timeout, dropped connection) may already have
// created one. The client never retries it; callers must not blindly retry
// either once the request may have been sent. Wrap it in an activity with
// non-retrying options and reconcile through Jobs (look for a newer job of
// the same name) before trying again.
//
// A job that cannot be retried is ErrNotRetryable; an unknown project or job
// is ErrNotFound; a missing permission is ErrUnauthorized.
func (c *Client) RetryJob(ctx context.Context, project string, jobID int64) (Job, error) {
	if err := requireArgs("retry job", project); err != nil {
		return Job{}, err
	}
	ctx, sent := sentTracker(ctx)
	j, resp, err := c.api.Jobs.RetryJob(project, jobID, gl.WithContext(ctx))
	if err != nil {
		return Job{}, c.wrapRefusal("retry job", err, resp, sent(), ErrNotRetryable, func(status int, msg string) bool {
			return status == http.StatusForbidden && strings.Contains(msg, "not retryable")
		})
	}
	return toJob(j), nil
}

// PlayJob starts the manual (or scheduled) job jobID and returns the job that
// will run. For a manual or scheduled job that is the same job, now pending;
// for a manual job that has already finished, GitLab replays it, which is a
// retry: the result is a NEW job with its own ID. Track the returned ID, not
// jobID.
//
// It is NOT idempotent: a call whose response is lost may already have
// started the job, and playing a finished manual job again creates another.
// The client never retries it; callers must not blindly retry either once the
// request may have been sent. Wrap it in an activity with non-retrying
// options and reconcile through Jobs (check the job's status, or look for a
// newer job of the same name) before trying again.
//
// A job that is not playable is ErrNotPlayable; an unknown project or job is
// ErrNotFound; a missing permission is ErrUnauthorized.
func (c *Client) PlayJob(ctx context.Context, project string, jobID int64) (Job, error) {
	if err := requireArgs("play job", project); err != nil {
		return Job{}, err
	}
	ctx, sent := sentTracker(ctx)
	j, resp, err := c.api.Jobs.PlayJob(project, jobID, nil, gl.WithContext(ctx))
	if err != nil {
		return Job{}, c.wrapRefusal("play job", err, resp, sent(), ErrNotPlayable, func(status int, msg string) bool {
			return status == http.StatusBadRequest && strings.Contains(msg, "unplayable")
		})
	}
	return toJob(j), nil
}

// wrapRefusal is wrap, except that an API error for which refused(status,
// lower-cased server message) is true is reported as kind, and anything else goes to wrapWrite. It exists because
// GitLab signals "this job's state refuses the operation" with statuses (403,
// 400) that otherwise mean something else.
func (c *Client) wrapRefusal(op string, err error, resp *gl.Response, sent bool, kind error, refused func(status int, msg string) bool) error {
	var er *gl.ErrorResponse
	if errors.As(err, &er) && er.Response != nil && refused(er.Response.StatusCode, strings.ToLower(er.Message)) {
		return &Error{Op: op, Status: er.Response.StatusCode, Msg: scrub(er.Message, c.token), kind: kind}
	}
	return c.wrapWrite(op, err, resp, sent)
}
