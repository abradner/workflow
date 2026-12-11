package gitlab

import (
	"context"

	gl "gitlab.com/gitlab-org/api/client-go"
)

// BranchHead returns the commit at the head of branch, with one request. An
// unknown project or branch (a tag is not a branch) is ErrNotFound.
func (c *Client) BranchHead(ctx context.Context, project, branch string) (Commit, error) {
	if err := requireArgs("branch head", project, branch); err != nil {
		return Commit{}, err
	}
	b, _, err := c.api.Branches.GetBranch(project, branch, gl.WithContext(ctx))
	if err != nil {
		return Commit{}, c.wrap("branch head", err)
	}
	if b == nil || b.Commit == nil {
		return Commit{}, &Error{Op: "branch head", Msg: "branch has no head commit"}
	}
	return toCommit(b.Commit), nil
}
