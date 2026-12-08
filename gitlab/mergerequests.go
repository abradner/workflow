package gitlab

import (
	"context"
	"errors"
	"fmt"
	"time"

	gl "gitlab.com/gitlab-org/api/client-go"
)

// maxMergeRequests bounds MergeRequestsForCommit and MergeRequestsBySourceBranch.
var maxMergeRequests = 10000

// ErrTooManyMergeRequests is returned by MergeRequestsForCommit and
// MergeRequestsBySourceBranch when a lookup matches more than 10,000 merge
// requests.
var ErrTooManyMergeRequests = errors.New("too many merge requests")

// MergeRequest is the subset of a GitLab merge request this package exposes.
type MergeRequest struct {
	IID             int64
	State           string // "merged", "opened", "closed", ...
	SourceBranch    string
	TargetBranch    string
	SHA             string // head commit of the source branch
	MergeCommitSHA  string
	SquashCommitSHA string
	MergedAt        time.Time // zero unless merged
	// SourceProjectID and TargetProjectID differ for a merge request from a
	// fork. GitLab reports both for every MR.
	SourceProjectID int64
	TargetProjectID int64
	WebURL          string
}

func toMergeRequest(m *gl.BasicMergeRequest) MergeRequest {
	return MergeRequest{
		IID:             m.IID,
		State:           m.State,
		SourceBranch:    m.SourceBranch,
		TargetBranch:    m.TargetBranch,
		SHA:             m.SHA,
		MergeCommitSHA:  m.MergeCommitSHA,
		SquashCommitSHA: m.SquashCommitSHA,
		MergedAt:        timeOf(m.MergedAt),
		SourceProjectID: m.SourceProjectID,
		TargetProjectID: m.TargetProjectID,
		WebURL:          m.WebURL,
	}
}

// MergeRequestsForCommit returns every merge request that contains sha, across
// all pages, in the order GitLab lists them (which is not a merge-time order).
// An unknown project or commit is ErrNotFound; a commit in no merge request is
// an empty slice.
func (c *Client) MergeRequestsForCommit(ctx context.Context, project, sha string) ([]MergeRequest, error) {
	if err := requireArgs("merge requests for commit", project, sha); err != nil {
		return nil, err
	}
	got, err := paginate(c, "merge requests for commit", maxMergeRequests, func(page int64) ([]*gl.BasicMergeRequest, *gl.Response, error) {
		// The client-go method takes no list options, so page and per_page
		// go in as request options (the "link" form sets both query params).
		return c.api.Commits.ListMergeRequestsByCommit(project, sha,
			gl.WithKeysetPaginationParameters(fmt.Sprintf("?page=%d&per_page=%d", page, c.perPage)),
			gl.WithContext(ctx))
	})
	if errors.Is(err, errBound) {
		return nil, fmt.Errorf("gitlab merge requests for commit: %w (more than %d)", ErrTooManyMergeRequests, maxMergeRequests)
	}
	if err != nil {
		return nil, err
	}
	out := make([]MergeRequest, 0, len(got))
	for _, m := range got {
		if m != nil {
			out = append(out, toMergeRequest(m))
		}
	}
	return out, nil
}

// How MergeCommit.SHA was found.
const (
	ViaMerge       = "merge"        // the MR's merge commit
	ViaSquash      = "squash"       // the MR's squash commit (no merge commit)
	ViaFastForward = "fast-forward" // neither recorded: the MR's own head commit
)

// MergeCommit is the commit that landed a change on a branch, and how it was
// found.
type MergeCommit struct {
	SHA string
	Via string // ViaMerge, ViaSquash or ViaFastForward
}

// MergeCommitForCommit finds the commit that landed sha on a branch: among the
// merged merge requests containing sha whose target branch is targetBranch, it
// takes the most recently merged (a tie on merge time, such as old MRs whose
// merged_at is null, goes to the higher IID) and returns its merge commit, else
// its squash commit, else, for a fast-forward merge where GitLab records
// neither, that same MR's head SHA provided that SHA is on the target branch
// (the branch head or an ancestor of it). It never falls back to a different
// MR. ok is false when no such merge request exists, the chosen one has no
// SHA, or it is unresolved: a rebased fast-forward, where the landed commit is
// a rebased copy that the MR does not identify.
//
// The caller decides whether to filter on the target branch. An empty
// targetBranch considers merged merge requests into any branch, which is the
// legacy "first merged MR" behaviour made deterministic: the most recently
// merged one wins, whatever order GitLab lists them in. A commit that went
// through dev and later main is ambiguous without a target branch.
func (c *Client) MergeCommitForCommit(ctx context.Context, project, sha, targetBranch string) (MergeCommit, bool, error) {
	mrs, err := c.MergeRequestsForCommit(ctx, project, sha)
	if err != nil {
		return MergeCommit{}, false, err
	}
	var best *MergeRequest
	for i := range mrs {
		m := &mrs[i]
		if m.State != "merged" || (targetBranch != "" && m.TargetBranch != targetBranch) {
			continue
		}
		if best == nil || m.MergedAt.After(best.MergedAt) || (m.MergedAt.Equal(best.MergedAt) && m.IID > best.IID) {
			best = m
		}
	}
	switch {
	case best == nil:
	case best.MergeCommitSHA != "":
		return MergeCommit{SHA: best.MergeCommitSHA, Via: ViaMerge}, true, nil
	case best.SquashCommitSHA != "":
		return MergeCommit{SHA: best.SquashCommitSHA, Via: ViaSquash}, true, nil
	case best.SHA != "":
		// With GitLab's automatic rebase the landed commit is a rebased copy
		// and the MR's sha stays the pre-rebase head, so accept it only when
		// it really is on the target branch.
		on, err := c.onBranch(ctx, project, best.SHA, best.TargetBranch)
		if err != nil {
			return MergeCommit{}, false, err
		}
		if on {
			return MergeCommit{SHA: best.SHA, Via: ViaFastForward}, true, nil
		}
	}
	return MergeCommit{}, false, nil
}

// onBranch reports whether sha is the head of branch or an ancestor of it. A
// branch that no longer exists, or a sha the project no longer has (an MR head
// force-pushed away), is "not on it", not an error. sha is resolved first
// because GitLab's merge-base answers an unknown ref with a 400, not a 404.
func (c *Client) onBranch(ctx context.Context, project, sha, branch string) (bool, error) {
	head, err := c.Commit(ctx, project, branch)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cm, err := c.Commit(ctx, project, sha)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if head.SHA == cm.SHA {
		return true, nil
	}
	return c.isAncestorSHA(ctx, project, cm.SHA, head.SHA)
}

// CommitBefore returns the newest commit on ref whose committed date is at or
// before until, restricted to commits touching any of paths (one query per
// path, newest wins; a tie on time is broken by ancestry like
// LatestCommitForPaths). With no paths it is unfiltered. ErrNotFound if no
// commit qualifies. GitLab takes until at one-second precision.
func (c *Client) CommitBefore(ctx context.Context, project, ref string, until time.Time, paths []string) (Commit, error) {
	if err := requireArgs("commit before", project, ref); err != nil {
		return Commit{}, err
	}
	if until.IsZero() {
		return Commit{}, fmt.Errorf("gitlab commit before: until must be set")
	}
	queries := paths
	if len(queries) == 0 {
		queries = []string{""}
	}
	var cands []Commit
	for _, p := range queries {
		opt := &gl.ListCommitsOptions{ListOptions: gl.ListOptions{Page: 1, PerPage: 1}, RefName: ptr(ref), Until: ptr(until.UTC())}
		if p != "" {
			opt.Path = ptr(p)
		}
		got, _, err := c.api.Commits.ListCommits(project, opt, gl.WithContext(ctx))
		if err != nil {
			return Commit{}, c.wrap("commit before", err)
		}
		if len(got) > 0 {
			cands = append(cands, toCommit(got[0]))
		}
	}
	if len(cands) == 0 {
		return Commit{}, &Error{Op: "commit before", Status: 404, Msg: "no commit on ref at or before the given time for the given paths", kind: ErrNotFound}
	}
	return c.newest(ctx, project, cands)
}
