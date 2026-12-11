package gitlab

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	gl "gitlab.com/gitlab-org/api/client-go"
)

// maxBranchHeadLookups bounds how many branches BranchesWithHead will fetch
// to compare heads: one request each.
var maxBranchHeadLookups = 20

// ErrTooManyBranches is returned by BranchesWithHead when more branches
// contain the commit than it will look up (20). An old commit is contained in
// nearly every branch; the answer would cost a request per branch, and a
// truncated answer would be silently wrong, so it refuses instead.
var ErrTooManyBranches = errors.New("too many branches contain the commit")

var fullSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// BranchesWithHead returns the names of the branches whose head commit is
// exactly sha, sorted, or an empty slice when there are none. sha may be a
// full SHA or anything else GitLab resolves to a commit (a short SHA, in any
// case); anything but a full lower-case SHA is resolved with Commit first, and
// one that does not resolve is ErrNotFound.
//
// It lists the branches containing the commit (GitLab's "refs a commit is
// pushed to", all pages) and then reads each one's head: one request per
// candidate, so more than 20 candidates is ErrTooManyBranches rather than a
// partial answer. A branch deleted between the two steps is left out.
func (c *Client) BranchesWithHead(ctx context.Context, project, sha string) ([]string, error) {
	const op = "branches with head"
	if err := requireArgs(op, project, sha); err != nil {
		return nil, err
	}
	full := sha
	if !fullSHA.MatchString(sha) {
		cm, err := c.Commit(ctx, project, sha)
		if err != nil {
			return nil, err
		}
		full = cm.SHA
	}
	refs, err := paginate(c, op, maxBranchHeadLookups, func(page int64) ([]*gl.CommitRef, *gl.Response, error) {
		opt := &gl.GetCommitRefsOptions{ListOptions: c.list(page), Type: ptr("branch")}
		return c.api.Commits.GetCommitRefs(project, full, opt, gl.WithContext(ctx))
	})
	if errors.Is(err, errBound) {
		return nil, fmt.Errorf("gitlab %s: %w (more than %d)", op, ErrTooManyBranches, maxBranchHeadLookups)
	}
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var names []string
	for _, r := range refs {
		if r == nil || r.Type != "branch" || seen[r.Name] {
			continue
		}
		seen[r.Name] = true
		names = append(names, r.Name)
	}
	sort.Strings(names)
	out := []string{}
	for _, name := range names {
		b, _, err := c.api.Branches.GetBranch(project, name, gl.WithContext(ctx))
		if err != nil {
			werr := c.wrap(op, err)
			if errors.Is(werr, ErrNotFound) {
				continue // deleted since it was listed
			}
			return nil, werr
		}
		if b != nil && b.Commit != nil && strings.EqualFold(b.Commit.ID, full) {
			out = append(out, name)
		}
	}
	return out, nil
}
