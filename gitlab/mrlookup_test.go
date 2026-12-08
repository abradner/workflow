package gitlab_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/gitlab"
	"github.com/abradner/workflow/gitlab/gitlabtest"
)

func TestIsAncestor(t *testing.T) {
	srv := gitlabtest.New(t)
	p := srv.Project(project)
	p.AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"})
	p.AddCommit(gitlabtest.CommitSpec{SHA: "bbb222", Parents: []string{"aaa111"}})
	p.AddCommit(gitlabtest.CommitSpec{SHA: "ccc333", Parents: []string{"bbb222"}})
	p.AddCommit(gitlabtest.CommitSpec{SHA: "side444", Parents: []string{"aaa111"}})
	p.AddCommit(gitlabtest.CommitSpec{SHA: "orphan9"}) // unrelated history
	c := newClient(t, srv)

	cases := []struct {
		name, anc, desc string
		want            bool
	}{
		{"direct parent", "bbb222", "ccc333", true},
		{"distant ancestor", "aaa111", "ccc333", true},
		{"same commit", "bbb222", "bbb222", true},
		{"descendant is not an ancestor", "ccc333", "aaa111", false},
		{"diverged branches", "side444", "ccc333", false},
		{"unrelated histories (404) is false, not an error", "orphan9", "ccc333", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.IsAncestor(ctx, project, tc.anc, tc.desc)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("short SHA, branch name and uppercase resolve first", func(t *testing.T) {
		srv := gitlabtest.New(t)
		p := srv.Project(project)
		p.AddCommit(gitlabtest.CommitSpec{SHA: "aabbcc112233"})
		p.AddCommit(gitlabtest.CommitSpec{SHA: "ddeeff445566", Parents: []string{"aabbcc112233"}})
		p.SetRef("main", "ddeeff445566")
		c := newClient(t, srv)
		for name, args := range map[string][2]string{
			"short":     {"aabbcc1", "ddeeff4"},
			"branch":    {"aabbcc112233", "main"},
			"uppercase": {"AABBCC112233", "DDEEFF445566"},
			"mixed":     {"aabbcc1", "main"},
		} {
			got, err := c.IsAncestor(ctx, project, args[0], args[1])
			require.NoError(t, err, name)
			assert.True(t, got, name)
		}
		got, err := c.IsAncestor(ctx, project, "main", "aabbcc1")
		require.NoError(t, err)
		assert.False(t, got)
	})

	t.Run("a missing commit is ErrNotFound; unrelated histories are false", func(t *testing.T) {
		_, err := c.IsAncestor(ctx, project, "deadbeef", "ccc333")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
		_, err = c.IsAncestor(ctx, project, "aaa111", "deadbeef")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
		_, err = c.IsAncestor(ctx, "acme/nonesuch", "aaa111", "ccc333")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
		got, err := c.IsAncestor(ctx, project, "orphan9", "ccc333")
		require.NoError(t, err)
		assert.False(t, got)
	})

	t.Run("a server failure is an error, not false", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"})
		srv.Fail("/repository/merge_base", 500)
		_, err := newClient(t, srv).IsAncestor(ctx, project, "aaa111", "aaa111")
		require.ErrorIs(t, err, gitlab.ErrTransient)
		assert.NotContains(t, err.Error(), testToken)
	})

	t.Run("empty arguments are refused", func(t *testing.T) {
		_, err := c.IsAncestor(ctx, project, "", "ccc333")
		assert.Error(t, err)
		_, err = c.IsAncestor(ctx, "", "aaa111", "ccc333")
		assert.Error(t, err)
	})
}

func TestMergeRequestByIID_CarriesProjectIDs(t *testing.T) {
	srv := gitlabtest.New(t)
	seedMRs(srv.Project(project))
	got, err := newClient(t, srv).MergeRequestByIID(ctx, project, 5)
	require.NoError(t, err)
	assert.Equal(t, int64(99), got.SourceProjectID)
	assert.Equal(t, int64(7), got.TargetProjectID)
}

func seedMRs(p *gitlabtest.Project) {
	merged := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 1, State: "merged", SourceBranch: "feat/x", TargetBranch: "main",
		SHA: "sha1", MergeCommitSHA: "mc1", SquashCommitSHA: "sq1", MergedAt: merged, SourceProjectID: 7, TargetProjectID: 7})
	p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 2, State: "closed", SourceBranch: "feat/x", TargetBranch: "main", SHA: "sha2"})
	p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 3, State: "opened", SourceBranch: "feat/x", TargetBranch: "dev", SHA: "sha3"})
	p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 4, State: "opened", SourceBranch: "feat/y", TargetBranch: "main", SHA: "sha4"})
	// A fork's MR from its own branch that happens to share the name.
	p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 5, State: "opened", SourceBranch: "feat/x", TargetBranch: "main", SHA: "sha5",
		SourceProjectID: 99, TargetProjectID: 7})
}

func TestMergeRequestsBySourceBranch(t *testing.T) {
	srv := gitlabtest.New(t)
	seedMRs(srv.Project(project))
	c := newClient(t, srv)

	t.Run("all states, paginated", func(t *testing.T) {
		got, err := c.MergeRequestsBySourceBranch(ctx, project, "feat/x", "")
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.GreaterOrEqual(t, requestsMatching(srv, "page=2"), 1)
		iids := []int64{got[0].IID, got[1].IID, got[2].IID}
		assert.Equal(t, []int64{3, 2, 1}, iids, "newest (highest IID) first, whatever the listing order")
	})

	t.Run("fork merge requests are excluded", func(t *testing.T) {
		got, err := c.MergeRequestsBySourceBranch(ctx, project, "feat/x", "opened")
		require.NoError(t, err)
		require.Len(t, got, 1, "MR 5 comes from another project's feat/x")
		assert.Equal(t, int64(3), got[0].IID)
	})

	t.Run("state filter", func(t *testing.T) {
		got, err := c.MergeRequestsBySourceBranch(ctx, project, "feat/x", "merged")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, gitlab.MergeRequest{
			IID: 1, State: "merged", SourceBranch: "feat/x", TargetBranch: "main",
			SHA: "sha1", MergeCommitSHA: "mc1", SquashCommitSHA: "sq1",
			MergedAt:        time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC),
			SourceProjectID: 7, TargetProjectID: 7,
			WebURL: "https://gitlab.example.com/acme/app/-/merge_requests/1",
		}, got[0])
	})

	t.Run("no match is empty, not an error", func(t *testing.T) {
		got, err := c.MergeRequestsBySourceBranch(ctx, project, "nope", "all")
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("bad arguments", func(t *testing.T) {
		_, err := c.MergeRequestsBySourceBranch(ctx, project, "", "")
		assert.Error(t, err)
		_, err = c.MergeRequestsBySourceBranch(ctx, project, "feat/x", "bogus")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "state")
		_, err = c.MergeRequestsBySourceBranch(ctx, project, "feat/x", testToken)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testToken, "a mis-wired token is never echoed")
	})

	t.Run("bounded", func(t *testing.T) {
		srv := gitlabtest.New(t)
		seedMRs(srv.Project(project))
		defer gitlab.SetBoundsForTest(1000, 2)()
		c := newClient(t, srv)
		_, err := c.MergeRequestsBySourceBranch(ctx, project, "feat/x", "")
		require.ErrorIs(t, err, gitlab.ErrTooManyMergeRequests)
		_, err = c.MergeRequestsBySourceBranch(ctx, project, "feat/x", "merged")
		require.NoError(t, err)
	})

	t.Run("typed errors without the token", func(t *testing.T) {
		for status, want := range map[int]error{401: gitlab.ErrUnauthorized, 404: gitlab.ErrNotFound, 503: gitlab.ErrTransient} {
			t.Run(fmt.Sprint(status), func(t *testing.T) {
				srv := gitlabtest.New(t)
				seedMRs(srv.Project(project))
				srv.Fail("/merge_requests", status)
				_, err := newClient(t, srv).MergeRequestsBySourceBranch(ctx, project, "feat/x", "")
				require.ErrorIs(t, err, want)
				assert.NotContains(t, err.Error(), testToken)
				assert.False(t, strings.Contains(strings.ToLower(err.Error()), "private-token"))
			})
		}
	})
}

func TestMergeRequestByIID(t *testing.T) {
	srv := gitlabtest.New(t)
	seedMRs(srv.Project(project))
	c := newClient(t, srv)

	got, err := c.MergeRequestByIID(ctx, project, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), got.IID)
	assert.Equal(t, "closed", got.State)
	assert.Equal(t, "sha2", got.SHA)
	assert.True(t, got.MergedAt.IsZero())

	_, err = c.MergeRequestByIID(ctx, project, 99)
	assert.ErrorIs(t, err, gitlab.ErrNotFound)

	_, err = c.MergeRequestByIID(ctx, project, 0)
	assert.Error(t, err)

	t.Run("typed errors without the token", func(t *testing.T) {
		srv := gitlabtest.New(t)
		seedMRs(srv.Project(project))
		srv.Fail("/merge_requests/2", 502)
		_, err := newClient(t, srv).MergeRequestByIID(ctx, project, 2)
		require.ErrorIs(t, err, gitlab.ErrTransient)
		assert.NotContains(t, err.Error(), testToken)
	})
}
