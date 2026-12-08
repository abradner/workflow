package gitlab

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	gl "gitlab.com/gitlab-org/api/client-go"
)

var mergeRequestStates = map[string]bool{"": true, "all": true, "opened": true, "closed": true, "locked": true, "merged": true}

// MergeRequestsBySourceBranch lists the merge requests whose source branch is
// sourceBranch, across all pages. state is "opened", "closed", "locked",
// "merged" or "all"; empty means all. The result is bounded like
// MergeRequestsForCommit (10,000); a larger match fails with
// ErrTooManyMergeRequests. No match is an empty slice, not an error. Only
// same-project merge requests are returned: one from a fork whose branch
// merely shares the name (source_project_id differs from the target's) is
// excluded, since it says nothing about this project's branch; the bound
// counts everything GitLab lists, forks included. The result is ordered
// newest first by IID (IIDs only grow), independent of GitLab's listing order.
func (c *Client) MergeRequestsBySourceBranch(ctx context.Context, project, sourceBranch, state string) ([]MergeRequest, error) {
	if err := requireArgs("merge requests by source branch", project, sourceBranch); err != nil {
		return nil, err
	}
	if !mergeRequestStates[state] {
		return nil, fmt.Errorf("gitlab merge requests by source branch: unknown state %q (want opened, closed, locked, merged or all)", scrub(state, c.token))
	}
	got, err := paginate(c, "merge requests by source branch", maxMergeRequests, func(page int64) ([]*gl.BasicMergeRequest, *gl.Response, error) {
		opt := &gl.ListProjectMergeRequestsOptions{ListOptions: c.list(page), SourceBranch: ptr(sourceBranch)}
		if state != "" {
			opt.State = ptr(state)
		}
		return c.api.MergeRequests.ListProjectMergeRequests(project, opt, gl.WithContext(ctx))
	})
	if errors.Is(err, errBound) {
		return nil, fmt.Errorf("gitlab merge requests by source branch: %w (more than %d)", ErrTooManyMergeRequests, maxMergeRequests)
	}
	if err != nil {
		return nil, err
	}
	out := make([]MergeRequest, 0, len(got))
	for _, g := range got {
		if g == nil || g.SourceProjectID != g.TargetProjectID {
			continue // a fork's MR: its branch only shares a name
		}
		out = append(out, toMergeRequest(g))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].IID > out[j].IID })
	return out, nil
}

// MergeRequestByIID fetches one merge request by its project-scoped IID.
// ErrNotFound if there is none (or the token cannot see it).
func (c *Client) MergeRequestByIID(ctx context.Context, project string, iid int64) (MergeRequest, error) {
	if strings.TrimSpace(project) == "" || iid <= 0 {
		return MergeRequest{}, errors.New("gitlab merge request by IID: project must be non-empty and iid positive")
	}
	got, _, err := c.api.MergeRequests.GetMergeRequest(project, iid, nil, gl.WithContext(ctx))
	if err != nil {
		return MergeRequest{}, c.wrap("merge request by IID", err)
	}
	if got == nil {
		return MergeRequest{}, errors.New("gitlab merge request by IID: empty response")
	}
	return toMergeRequest(&got.BasicMergeRequest), nil
}
