package gitlab_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/gitlab"
	"github.com/abradner/workflow/gitlab/gitlabtest"
)

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
)

// a <- b; main at b, release/1.0 at a, tag v1 at b.
func branchesFixture(t *testing.T) (*gitlabtest.Server, *gitlab.Client) {
	t.Helper()
	srv := gitlabtest.New(t).RequireToken(testToken)
	srv.Project(demo).
		AddCommit(gitlabtest.CommitSpec{SHA: shaA, Message: "first"}).
		AddCommit(gitlabtest.CommitSpec{SHA: shaB, Parents: []string{shaA}, Message: "second\n\nbody"}).
		SetRef("main", shaB).
		SetRef("release/1.0", shaA).
		SetTag("v1", shaB)
	return srv, newClient(t, srv)
}

func TestBranchHead(t *testing.T) {
	srv, c := branchesFixture(t)

	got, err := c.BranchHead(ctx, demo, "main")
	require.NoError(t, err)
	assert.Equal(t, shaB, got.SHA)
	assert.Equal(t, "second", got.Title)
	assert.Equal(t, []string{shaA}, got.ParentIDs)

	got, err = c.BranchHead(ctx, demo, "release/1.0")
	require.NoError(t, err, "a branch name with a slash is escaped as one path segment")
	assert.Equal(t, shaA, got.SHA)

	assert.Equal(t, 1, requestsMatching(srv, "/repository/branches/main"), "one request per call")

	_, err = c.BranchHead(ctx, demo, "")
	assert.Error(t, err)
	_, err = c.BranchHead(ctx, "", "main")
	assert.Error(t, err)
}

// A branch and a tag may share a name; BranchHead reads the branch whichever
// was registered last.
func TestBranchHead_TagWithTheSameName(t *testing.T) {
	for name, register := range map[string]func(p *gitlabtest.Project){
		"branch then tag": func(p *gitlabtest.Project) { p.SetRef("release", shaA).SetTag("release", shaB) },
		"tag then branch": func(p *gitlabtest.Project) { p.SetTag("release", shaB).SetRef("release", shaA) },
	} {
		t.Run(name, func(t *testing.T) {
			srv := gitlabtest.New(t)
			p := srv.Project(demo).
				AddCommit(gitlabtest.CommitSpec{SHA: shaA}).
				AddCommit(gitlabtest.CommitSpec{SHA: shaB, Parents: []string{shaA}})
			register(p)
			got, err := newClient(t, srv).BranchHead(ctx, demo, "release")
			require.NoError(t, err)
			assert.Equal(t, shaA, got.SHA)
		})
	}
}

func TestBranchHead_Errors(t *testing.T) {
	t.Run("unknown branch is ErrNotFound", func(t *testing.T) {
		_, c := branchesFixture(t)
		_, err := c.BranchHead(ctx, demo, "gone")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("a tag is not a branch", func(t *testing.T) {
		_, c := branchesFixture(t)
		_, err := c.BranchHead(ctx, demo, "v1")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("unknown project is ErrNotFound", func(t *testing.T) {
		_, c := branchesFixture(t)
		_, err := c.BranchHead(ctx, "group/nope", "main")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("rejected token is ErrUnauthorized", func(t *testing.T) {
		srv, _ := branchesFixture(t)
		c, err := gitlab.New(srv.URL(), "a-different-token")
		require.NoError(t, err)
		_, err = c.BranchHead(ctx, demo, "main")
		assert.ErrorIs(t, err, gitlab.ErrUnauthorized)
	})
	for status, want := range map[int]error{401: gitlab.ErrUnauthorized, 403: gitlab.ErrUnauthorized, 500: gitlab.ErrTransient, 503: gitlab.ErrTransient} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv, c := branchesFixture(t)
			srv.Fail("/repository/branches/", status)
			_, err := c.BranchHead(ctx, demo, "main")
			assert.ErrorIs(t, err, want)
			assert.NotContains(t, err.Error(), testToken)
		})
	}
}
