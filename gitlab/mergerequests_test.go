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

var t0 = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func TestMergeRequestsForCommit(t *testing.T) {
	srv := gitlabtest.New(t).RequireToken(testToken)
	p := srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).AddCommit(gitlabtest.CommitSpec{SHA: "c2"})
	for i := 1; i <= 5; i++ { // 5 MRs with page size 2 -> 3 pages
		p.AddMergeRequest(gitlabtest.MergeRequestSpec{
			IID: int64(i), State: "merged", SourceBranch: fmt.Sprintf("f%d", i), TargetBranch: "dev",
			SHA: "head", MergeCommitSHA: fmt.Sprintf("m%d", i), MergedAt: t0.Add(time.Duration(i) * time.Hour),
		}, "c1")
	}
	p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 99, State: "merged", TargetBranch: "main"}, "c2")
	c := newClient(t, srv)

	t.Run("all pages", func(t *testing.T) {
		got, err := c.MergeRequestsForCommit(ctx, project, "c1")
		require.NoError(t, err)
		require.Len(t, got, 5)
		assert.GreaterOrEqual(t, requestsMatching(srv, "page=3"), 1)
		assert.Equal(t, int64(1), got[0].IID)
		assert.Equal(t, "merged", got[0].State)
		assert.Equal(t, "f1", got[0].SourceBranch)
		assert.Equal(t, "dev", got[0].TargetBranch)
		assert.Equal(t, "head", got[0].SHA)
		assert.Equal(t, "m1", got[0].MergeCommitSHA)
		assert.True(t, got[0].MergedAt.Equal(t0.Add(time.Hour)))
		assert.NotEmpty(t, got[0].WebURL)
	})
	t.Run("only MRs containing the commit", func(t *testing.T) {
		got, err := c.MergeRequestsForCommit(ctx, project, "c2")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, int64(99), got[0].IID)
	})
	t.Run("none", func(t *testing.T) {
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c3"})
		got, err := c.MergeRequestsForCommit(ctx, project, "c3")
		require.NoError(t, err)
		assert.Empty(t, got)
	})
	t.Run("empty args", func(t *testing.T) {
		_, err := c.MergeRequestsForCommit(ctx, project, "")
		assert.Error(t, err)
	})
}

func TestMergeCommitForCommit(t *testing.T) {
	mr := func(iid int64, state, target, merge, squash string, at time.Time) gitlabtest.MergeRequestSpec {
		return gitlabtest.MergeRequestSpec{IID: iid, State: state, TargetBranch: target, MergeCommitSHA: merge, SquashCommitSHA: squash, MergedAt: at}
	}
	setup := func(t *testing.T, specs ...gitlabtest.MergeRequestSpec) *gitlab.Client {
		srv := gitlabtest.New(t)
		p := srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"})
		for _, s := range specs {
			p.AddMergeRequest(s, "c1")
		}
		return newClient(t, srv)
	}

	t.Run("MR into dev then later into main: main's merge commit", func(t *testing.T) {
		c := setup(t,
			mr(1, "merged", "dev", "m-dev", "", t0),
			mr(2, "merged", "main", "m-main", "", t0.Add(24*time.Hour)))
		got, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, gitlab.MergeCommit{SHA: "m-main", Via: gitlab.ViaMerge}, got)
		got, ok, err = c.MergeCommitForCommit(ctx, project, "c1", "dev")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "m-dev", got.SHA)
	})
	t.Run("empty target branch: most recently merged of any", func(t *testing.T) {
		c := setup(t,
			mr(2, "merged", "main", "m-main", "", t0.Add(24*time.Hour)),
			mr(1, "merged", "dev", "m-dev", "", t0))
		got, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "m-main", got.SHA, "deterministic regardless of listing order")
	})
	t.Run("squash commit fallback", func(t *testing.T) {
		c := setup(t, mr(1, "merged", "main", "", "sq1", t0))
		got, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, gitlab.MergeCommit{SHA: "sq1", Via: gitlab.ViaSquash}, got)
	})
	t.Run("merge commit preferred over squash", func(t *testing.T) {
		c := setup(t, mr(1, "merged", "main", "m1", "sq1", t0))
		got, _, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.Equal(t, gitlab.MergeCommit{SHA: "m1", Via: gitlab.ViaMerge}, got)
	})
	t.Run("unmerged MRs are ignored", func(t *testing.T) {
		c := setup(t,
			mr(1, "opened", "main", "x1", "", t0),
			mr(2, "closed", "main", "x2", "", t0))
		got, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Equal(t, gitlab.MergeCommit{}, got)
	})
	t.Run("no MR for the target branch", func(t *testing.T) {
		c := setup(t, mr(1, "merged", "dev", "m-dev", "", t0))
		_, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.False(t, ok)
	})
	ffSetup := func(t *testing.T, headOnBranch bool) *gitlab.Client {
		srv := gitlabtest.New(t)
		p := srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1", At: t0}).
			AddCommit(gitlabtest.CommitSpec{SHA: "head1", At: t0.Add(time.Minute), Parents: []string{"c1"}})
		if headOnBranch {
			p.AddCommit(gitlabtest.CommitSpec{SHA: "tip", At: t0.Add(2 * time.Minute), Parents: []string{"head1"}}).SetRef("main", "tip")
		} else {
			// The branch holds a rebased copy; the MR's own head is not on it.
			p.AddCommit(gitlabtest.CommitSpec{SHA: "rebased", At: t0.Add(2 * time.Minute), Parents: []string{"c1"}}).SetRef("main", "rebased")
		}
		p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 1, State: "merged", TargetBranch: "main", SHA: "head1", MergedAt: t0}, "c1")
		return newClient(t, srv)
	}
	t.Run("fast-forward MR whose head is on the target branch", func(t *testing.T) {
		got, ok, err := ffSetup(t, true).MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, gitlab.MergeCommit{SHA: "head1", Via: gitlab.ViaFastForward}, got)
	})
	t.Run("fast-forward MR whose head is the branch tip", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1", At: t0}).
			AddCommit(gitlabtest.CommitSpec{SHA: "head1", At: t0.Add(time.Minute), Parents: []string{"c1"}}).SetRef("main", "head1").
			AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 1, State: "merged", TargetBranch: "main", SHA: "head1"}, "c1")
		got, ok, err := newClient(t, srv).MergeCommitForCommit(ctx, project, "c1", "")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "head1", got.SHA)
	})
	t.Run("rebased fast-forward: head not on the branch is unresolved", func(t *testing.T) {
		got, ok, err := ffSetup(t, false).MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Equal(t, gitlab.MergeCommit{}, got)
	})
	t.Run("fast-forward MR whose target branch is gone is unresolved", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).
			AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 1, State: "merged", TargetBranch: "main", SHA: "c1"}, "c1")
		_, ok, err := newClient(t, srv).MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.False(t, ok)
	})
	t.Run("fast-forward MR whose head no longer resolves is unresolved, not an error", func(t *testing.T) {
		// A force-pushed or garbage-collected head: the MR still names it, the
		// repository no longer has it, the branch exists. main returned
		// (false, nil) here; it must not become ErrNotFound.
		srv := gitlabtest.New(t)
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1", At: t0}).SetRef("main", "c1").
			AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 1, State: "merged", TargetBranch: "main", SHA: "gone1", MergedAt: t0}, "c1")
		got, ok, err := newClient(t, srv).MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Equal(t, gitlab.MergeCommit{}, got)
	})
	t.Run("never falls back to a different MR", func(t *testing.T) {
		older := mr(1, "merged", "main", "m-old", "", t0)
		ff := mr(2, "merged", "main", "", "", t0.Add(time.Hour)) // newest, no SHAs at all
		c := setup(t, older, ff)
		_, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.False(t, ok)
	})
	t.Run("MergedAt tie: higher IID wins whatever the listing order", func(t *testing.T) {
		c := setup(t,
			mr(7, "merged", "main", "m7", "", time.Time{}),
			mr(3, "merged", "main", "m3", "", time.Time{}))
		got, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "m7", got.SHA)
	})
}

func TestMergeRequestLookups_ErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{401, gitlab.ErrUnauthorized},
		{404, gitlab.ErrNotFound},
		{503, gitlab.ErrTransient},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			srv := gitlabtest.New(t)
			srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"})
			srv.Fail("/merge_requests", tc.status)
			c := newClient(t, srv)

			_, err := c.MergeRequestsForCommit(ctx, project, "c1")
			require.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), testToken)
			_, _, err = c.MergeCommitForCommit(ctx, project, "c1", "main")
			require.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), testToken)
		})
	}
	t.Run("rejected token", func(t *testing.T) {
		srv := gitlabtest.New(t).RequireToken("another-token")
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"})
		_, err := newClient(t, srv).MergeRequestsForCommit(ctx, project, "c1")
		require.ErrorIs(t, err, gitlab.ErrUnauthorized)
		assert.NotContains(t, err.Error(), testToken)
	})
	t.Run("unknown commit", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project)
		_, err := newClient(t, srv).MergeRequestsForCommit(ctx, project, "nope")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
}

func TestCommitBefore(t *testing.T) {
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	srv := gitlabtest.New(t).RequireToken(testToken)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "c1", At: at(0), Paths: []string{"svc/a/x.go"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "c2", At: at(10), Parents: []string{"c1"}, Paths: []string{"svc/b/x.go"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "c3", At: at(20), Parents: []string{"c2"}, Paths: []string{"svc/a/y.go"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "c4", At: at(30), Parents: []string{"c3"}, Paths: []string{"docs/r.md"}}).
		SetRef("main", "c4")
	c := newClient(t, srv)

	t.Run("until is inclusive", func(t *testing.T) {
		got, err := c.CommitBefore(ctx, project, "main", at(20), nil)
		require.NoError(t, err)
		assert.Equal(t, "c3", got.SHA)
	})
	t.Run("just before a commit", func(t *testing.T) {
		got, err := c.CommitBefore(ctx, project, "main", at(20).Add(-time.Second), nil)
		require.NoError(t, err)
		assert.Equal(t, "c2", got.SHA)
	})
	t.Run("after the head", func(t *testing.T) {
		got, err := c.CommitBefore(ctx, project, "main", at(500), nil)
		require.NoError(t, err)
		assert.Equal(t, "c4", got.SHA)
	})
	t.Run("path filter", func(t *testing.T) {
		got, err := c.CommitBefore(ctx, project, "main", at(500), []string{"svc"})
		require.NoError(t, err)
		assert.Equal(t, "c3", got.SHA)
		got, err = c.CommitBefore(ctx, project, "main", at(15), []string{"svc/a"})
		require.NoError(t, err)
		assert.Equal(t, "c1", got.SHA)
	})
	t.Run("several paths: newest wins", func(t *testing.T) {
		got, err := c.CommitBefore(ctx, project, "main", at(15), []string{"svc/a", "svc/b"})
		require.NoError(t, err)
		assert.Equal(t, "c2", got.SHA)
	})
	t.Run("sends until, path and per_page=1", func(t *testing.T) {
		_, err := c.CommitBefore(ctx, project, "main", at(15), []string{"svc/a"})
		require.NoError(t, err)
		var line string
		for _, r := range srv.Requests() {
			if strings.Contains(r, "until=") && strings.Contains(r, "path=svc%2Fa") {
				line = r
			}
		}
		require.NotEmpty(t, line)
		assert.Contains(t, line, "per_page=1")
		assert.NotContains(t, line, testToken)
	})
	t.Run("nothing that old", func(t *testing.T) {
		_, err := c.CommitBefore(ctx, project, "main", at(-1), nil)
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("nothing touching the paths", func(t *testing.T) {
		_, err := c.CommitBefore(ctx, project, "main", at(500), []string{"nowhere"})
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("unknown ref", func(t *testing.T) {
		_, err := c.CommitBefore(ctx, project, "nope", at(500), nil)
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("empty args", func(t *testing.T) {
		_, err := c.CommitBefore(ctx, project, "", at(1), nil)
		assert.Error(t, err)
	})
}

func TestCommitBefore_TieBreaksByAncestry(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "t1", At: t0, Paths: []string{"a/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "t2", At: t0, Parents: []string{"t1"}, Paths: []string{"b/x"}}).
		SetRef("main", "t2")
	got, err := newClient(t, srv).CommitBefore(ctx, project, "main", t0, []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, "t2", got.SHA)
}

func TestCommitBefore_ErrorMapping(t *testing.T) {
	for status, want := range map[int]error{401: gitlab.ErrUnauthorized, 404: gitlab.ErrNotFound, 502: gitlab.ErrTransient} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := gitlabtest.New(t)
			srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).SetRef("main", "c1")
			srv.Fail("/repository/commits", status)
			_, err := newClient(t, srv).CommitBefore(ctx, project, "main", t0, nil)
			require.ErrorIs(t, err, want)
			assert.NotContains(t, err.Error(), testToken)
		})
	}
}

func TestLatestCommitForPaths_UnrelatedTieIsDeterministic(t *testing.T) {
	for _, order := range [][]string{{"a", "b"}, {"b", "a"}} {
		srv := gitlabtest.New(t)
		srv.Project(project).
			AddCommit(gitlabtest.CommitSpec{SHA: "aaa", At: t0, Paths: []string{"a/x"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "zzz", At: t0, Paths: []string{"b/x"}}).
			SetRef("main", "zzz").SetRef("other", "aaa")
		// Two roots with no shared history, both reachable from ref "both".
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "mrg", At: t0.Add(-time.Hour), Parents: []string{"aaa", "zzz"}}).SetRef("both", "mrg")
		c := newClient(t, srv)
		got, err := c.CommitBefore(ctx, project, "both", t0, order)
		require.NoError(t, err)
		assert.Equal(t, "zzz", got.SHA, "lexically greater SHA wins regardless of path order %v", order)
		got, err = c.LatestCommitForPaths(ctx, project, "both", order)
		require.NoError(t, err)
		assert.Equal(t, "zzz", got.SHA)
	}
}

func TestMergeRequests_SubSecondMergedAtSurvives(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).
		// The later merge has the lower IID, so only the sub-second time can pick it.
		AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 2, State: "merged", TargetBranch: "main", MergeCommitSHA: "early", MergedAt: t0}, "c1").
		AddMergeRequest(gitlabtest.MergeRequestSpec{IID: 1, State: "merged", TargetBranch: "main", MergeCommitSHA: "late", MergedAt: t0.Add(500 * time.Millisecond)}, "c1")
	c := newClient(t, srv)
	mrs, err := c.MergeRequestsForCommit(ctx, project, "c1")
	require.NoError(t, err)
	assert.True(t, mrs[1].MergedAt.Equal(t0.Add(500*time.Millisecond)))
	got, ok, err := c.MergeCommitForCommit(ctx, project, "c1", "main")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "late", got.SHA)
}

func TestCommitBefore_WhitespacePathIsNotEmpty(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1", At: t0, Paths: []string{"a/x"}}).SetRef("main", "c1")
	_, err := newClient(t, srv).CommitBefore(ctx, project, "main", t0, []string{" "})
	assert.ErrorIs(t, err, gitlab.ErrNotFound, "a blank path is a path, not 'unfiltered'")
}

func TestMergeRequestsForCommit_BoundReachableWithSmallPages(t *testing.T) {
	defer gitlab.SetBoundsForTest(3, 5)()
	srv := gitlabtest.New(t)
	p := srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"})
	for i := 1; i <= 8; i++ {
		p.AddMergeRequest(gitlabtest.MergeRequestSpec{IID: int64(i), State: "merged"}, "c1")
	}
	// per_page=1 would need 6 pages to pass the bound of 5, above the page ceiling of 3.
	_, err := newClient(t, srv, gitlab.WithPerPage(1)).MergeRequestsForCommit(ctx, project, "c1")
	assert.ErrorIs(t, err, gitlab.ErrTooManyMergeRequests)
}

func TestNewestTie_ThreeCandidatesAnyPathOrder(t *testing.T) {
	// zzz is an ancestor of bbb; ccc is unrelated to both. All share one time.
	// Pairwise tie-breaking picks a different winner per path order; the set
	// rule drops zzz (an ancestor) and takes the greater of bbb and ccc.
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "zzz", At: t0, Paths: []string{"a/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "bbb", At: t0, Parents: []string{"zzz"}, Paths: []string{"b/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "ccc", At: t0, Paths: []string{"c/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "mrg", At: t0.Add(-time.Hour), Parents: []string{"bbb", "ccc"}}).
		SetRef("both", "mrg")
	c := newClient(t, srv)
	perms := [][]string{{"a", "b", "c"}, {"a", "c", "b"}, {"b", "a", "c"}, {"b", "c", "a"}, {"c", "a", "b"}, {"c", "b", "a"}}
	for _, order := range perms {
		got, err := c.CommitBefore(ctx, project, "both", t0, order)
		require.NoError(t, err)
		assert.Equal(t, "ccc", got.SHA, "CommitBefore, order %v", order)
		got, err = c.LatestCommitForPaths(ctx, project, "both", order)
		require.NoError(t, err)
		assert.Equal(t, "ccc", got.SHA, "LatestCommitForPaths, order %v", order)
	}
}

func TestNewestTie_UsesMergeBaseOnly(t *testing.T) {
	// The candidates are full SHAs from GitLab already: the tie-break must not
	// re-resolve them (that tripled its requests), only ask merge_base.
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "zzz", At: t0, Paths: []string{"a/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "bbb", At: t0, Parents: []string{"zzz"}, Paths: []string{"b/x"}}).
		SetRef("main", "bbb")
	got, err := newClient(t, srv).CommitBefore(ctx, project, "main", t0, []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, "bbb", got.SHA)
	assert.Zero(t, requestsMatching(srv, "/repository/commits/"), "no single-commit lookups in the tie-break")
	assert.NotZero(t, requestsMatching(srv, "/repository/merge_base"))
}
