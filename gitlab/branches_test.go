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
	shaC = strings.Repeat("c", 40)
)

// a <- b <- c; main and release/1.0 at b, feature/x at c, v1 tag at b, old at a.
func branchesFixture(t *testing.T) (*gitlabtest.Server, *gitlab.Client) {
	t.Helper()
	srv := gitlabtest.New(t).RequireToken(testToken)
	srv.Project(demo).
		AddCommit(gitlabtest.CommitSpec{SHA: shaA}).
		AddCommit(gitlabtest.CommitSpec{SHA: shaB, Parents: []string{shaA}}).
		AddCommit(gitlabtest.CommitSpec{SHA: shaC, Parents: []string{shaB}}).
		SetRef("release/1.0", shaB).
		SetRef("main", shaB).
		SetRef("feature/x", shaC).
		SetRef("old", shaA).
		SetTag("v1", shaB)
	return srv, newClient(t, srv)
}

func TestBranchesWithHead(t *testing.T) {
	srv, c := branchesFixture(t)

	cases := []struct {
		name, sha string
		want      []string
	}{
		{"several branches, sorted, tag excluded, descendants excluded", shaB, []string{"main", "release/1.0"}},
		{"one branch", shaC, []string{"feature/x"}},
		{"contained everywhere, head of one", shaA, []string{"old"}},
		{"short sha is resolved", "bbbbbbb", []string{"main", "release/1.0"}},
		{"upper-case full sha is resolved", strings.ToUpper(shaB), []string{"main", "release/1.0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.BranchesWithHead(ctx, demo, tc.sha)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("full sha skips the resolve; refs are paginated", func(t *testing.T) {
		commitLookups := func() int {
			n := 0
			for _, r := range srv.Requests() {
				if strings.Contains(r, "/repository/commits/") && !strings.Contains(r, "/refs") {
					n++
				}
			}
			return n
		}
		lookups, refs := commitLookups(), requestsMatching(srv, "/refs")
		got, err := c.BranchesWithHead(ctx, demo, shaA)
		require.NoError(t, err)
		assert.Equal(t, []string{"old"}, got)
		assert.Equal(t, lookups, commitLookups(), "no Commit lookup for a full SHA")
		assert.GreaterOrEqual(t, requestsMatching(srv, "/refs")-refs, 2, "four candidate branches at page size 2: the client must follow pagination")
	})

	t.Run("no branch heads is an empty, non-nil slice", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(demo).
			AddCommit(gitlabtest.CommitSpec{SHA: shaA}).
			AddCommit(gitlabtest.CommitSpec{SHA: shaB, Parents: []string{shaA}}).
			SetRef("main", shaB)
		got, err := newClient(t, srv).BranchesWithHead(ctx, demo, shaA)
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("argument validation", func(t *testing.T) {
		_, err := c.BranchesWithHead(ctx, demo, "")
		assert.Error(t, err)
		_, err = c.BranchesWithHead(ctx, "", shaA)
		assert.Error(t, err)
	})
}

func TestBranchesWithHead_Bound(t *testing.T) {
	build := func(n int) *gitlab.Client {
		srv := gitlabtest.New(t)
		p := srv.Project(demo).AddCommit(gitlabtest.CommitSpec{SHA: shaA})
		for i := range n {
			p.SetRef(fmt.Sprintf("b%02d", i), shaA)
		}
		return newClient(t, srv)
	}

	got, err := build(20).BranchesWithHead(ctx, demo, shaA)
	require.NoError(t, err, "20 candidates is within the bound")
	assert.Len(t, got, 20)

	_, err = build(21).BranchesWithHead(ctx, demo, shaA)
	assert.ErrorIs(t, err, gitlab.ErrTooManyBranches)
}

func TestBranchesWithHead_Errors(t *testing.T) {
	t.Run("unknown short sha is ErrNotFound", func(t *testing.T) {
		_, c := branchesFixture(t)
		_, err := c.BranchesWithHead(ctx, demo, "deadbeef")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("unknown full sha is ErrNotFound", func(t *testing.T) {
		_, c := branchesFixture(t)
		_, err := c.BranchesWithHead(ctx, demo, strings.Repeat("d", 40))
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("unknown project is ErrNotFound", func(t *testing.T) {
		_, c := branchesFixture(t)
		_, err := c.BranchesWithHead(ctx, "group/nope", shaA)
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("rejected token is ErrUnauthorized", func(t *testing.T) {
		srv, _ := branchesFixture(t)
		c, err := gitlab.New(srv.URL(), "a-different-token")
		require.NoError(t, err)
		_, err = c.BranchesWithHead(ctx, demo, shaA)
		assert.ErrorIs(t, err, gitlab.ErrUnauthorized)
	})
	cases := []struct {
		path   string
		status int
		want   error
	}{
		{"/refs", 403, gitlab.ErrUnauthorized},
		{"/refs", 500, gitlab.ErrTransient},
		{"/repository/branches/", 401, gitlab.ErrUnauthorized},
		{"/repository/branches/", 503, gitlab.ErrTransient},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d on %s", tc.status, tc.path), func(t *testing.T) {
			srv, c := branchesFixture(t)
			srv.Fail(tc.path, tc.status)
			_, err := c.BranchesWithHead(ctx, demo, shaB)
			assert.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), testToken)
		})
	}
	t.Run("a branch deleted between listing and lookup is left out", func(t *testing.T) {
		srv, c := branchesFixture(t)
		srv.Fail("/repository/branches/main", 404)
		got, err := c.BranchesWithHead(ctx, demo, shaB)
		require.NoError(t, err)
		assert.Equal(t, []string{"release/1.0"}, got)
	})
}
