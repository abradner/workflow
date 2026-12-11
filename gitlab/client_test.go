package gitlab_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/gitlab"
	"github.com/abradner/workflow/gitlab/gitlabtest"
)

const (
	testToken = "glpat-SuperSecretTokenValue123"
	project   = "acme/app"
)

var ctx = context.Background()

func newClient(t *testing.T, srv *gitlabtest.Server, opts ...gitlab.Option) *gitlab.Client {
	t.Helper()
	c, err := gitlab.New(srv.URL(), testToken, append([]gitlab.Option{gitlab.WithPerPage(2)}, opts...)...)
	require.NoError(t, err)
	return c
}

func requestsMatching(srv *gitlabtest.Server, substr string) int {
	n := 0
	for _, r := range srv.Requests() {
		if strings.Contains(r, substr) {
			n++
		}
	}
	return n
}

func TestNew_Validation(t *testing.T) {
	_, err := gitlab.New("", testToken)
	assert.Error(t, err)
	_, err = gitlab.New("https://gitlab.example.com", "")
	assert.Error(t, err)
}

func TestCommit(t *testing.T) {
	srv := gitlabtest.New(t).RequireToken(testToken)
	srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "aaa111", Message: "Fix a thing\n\nlong body", Author: "Dana"})
	c := newClient(t, srv)

	got, err := c.Commit(ctx, project, "aaa111")
	require.NoError(t, err)
	assert.Equal(t, "aaa111", got.SHA)
	assert.Equal(t, "Fix a thing", got.Title)
	assert.Equal(t, "Dana", got.AuthorName)
	assert.Contains(t, got.Message, "long body")
	assert.False(t, got.CommittedAt.IsZero())
	assert.Empty(t, got.ParentIDs)

	_, err = c.Commit(ctx, project, "")
	assert.Error(t, err)
}

func TestLatestCommitForPaths(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "c1", Paths: []string{"svc/a/main.go"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "c2", Parents: []string{"c1"}, Paths: []string{"svc/b/main.go"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "c3", Parents: []string{"c2"}, Paths: []string{"docs/readme.md"}}).
		SetRef("main", "c3")
	c := newClient(t, srv)

	cases := []struct {
		name  string
		paths []string
		want  string
	}{
		{"no paths is the head", nil, "c3"},
		{"one path", []string{"svc/a"}, "c1"},
		{"newest across paths", []string{"svc/a", "svc/b"}, "c2"},
		{"path order does not matter", []string{"svc/b", "svc/a"}, "c2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.LatestCommitForPaths(ctx, project, "main", tc.paths)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.SHA)
		})
	}

	_, err := c.LatestCommitForPaths(ctx, project, "main", []string{"nothing/here"})
	assert.ErrorIs(t, err, gitlab.ErrNotFound)
	_, err = c.LatestCommitForPaths(ctx, project, "no-such-branch", nil)
	assert.ErrorIs(t, err, gitlab.ErrNotFound)
}

func TestCommitsBetween(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "base", Paths: []string{"README.md"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "a1", Parents: []string{"base"}, Paths: []string{"svc/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "a2", Parents: []string{"a1"}, Paths: []string{"lib/y"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "a3", Parents: []string{"a2"}, Paths: []string{"svc/x", "lib/z"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "f1", Parents: []string{"base"}, Paths: []string{"svc/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "merge", Parents: []string{"a3", "f1"}, Paths: []string{"svc/x"}}).
		SetRef("main", "merge")
	c := newClient(t, srv)

	shas := func(cs []gitlab.Commit) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.SHA)
		}
		return out
	}

	t.Run("all pages, merges excluded, newest first", func(t *testing.T) {
		got, err := c.CommitsBetween(ctx, project, "base", "main", nil, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"f1", "a3", "a2", "a1"}, shas(got))
		assert.GreaterOrEqual(t, requestsMatching(srv, "page=2"), 1, "client must have followed pagination")
	})
	t.Run("merges included on request", func(t *testing.T) {
		got, err := c.CommitsBetween(ctx, project, "base", "main", nil, true)
		require.NoError(t, err)
		assert.Equal(t, []string{"merge", "f1", "a3", "a2", "a1"}, shas(got))
	})
	t.Run("path filter", func(t *testing.T) {
		got, err := c.CommitsBetween(ctx, project, "base", "main", []string{"svc"}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"f1", "a3", "a1"}, shas(got))
	})
	t.Run("multiple paths are de-duplicated", func(t *testing.T) {
		// a3 touches both svc and lib and must appear once.
		got, err := c.CommitsBetween(ctx, project, "base", "main", []string{"svc", "lib"}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"f1", "a3", "a2", "a1"}, shas(got))
	})
	t.Run("empty range", func(t *testing.T) {
		got, err := c.CommitsBetween(ctx, project, "main", "main", nil, true)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
	t.Run("unknown revision", func(t *testing.T) {
		_, err := c.CommitsBetween(ctx, project, "base", "nope", nil, true)
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
}

func TestPipelinesForCommit_Pagination(t *testing.T) {
	srv := gitlabtest.New(t)
	p := srv.Project(project)
	for i := int64(1); i <= 5; i++ {
		p.AddPipeline(gitlabtest.PipelineSpec{ID: i, SHA: "abc", Ref: "main", Status: "failed"})
	}
	p.AddPipeline(gitlabtest.PipelineSpec{ID: 9, SHA: "abc", Ref: "feature", Status: "success"})
	p.AddPipeline(gitlabtest.PipelineSpec{ID: 10, SHA: "other", Ref: "main", Status: "success"})
	c := newClient(t, srv)

	all, err := c.PipelinesForCommit(ctx, project, "abc", "")
	require.NoError(t, err)
	assert.Len(t, all, 6)
	assert.GreaterOrEqual(t, requestsMatching(srv, "page=3"), 1)

	onMain, err := c.PipelinesForCommit(ctx, project, "abc", "main")
	require.NoError(t, err)
	assert.Len(t, onMain, 5)

	none, err := c.PipelinesForCommit(ctx, project, "zzz", "")
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestJobs_Pagination(t *testing.T) {
	srv := gitlabtest.New(t)
	p := srv.Project(project)
	for i := int64(1); i <= 5; i++ {
		p.AddJob(7, gitlabtest.JobSpec{ID: i, Name: fmt.Sprintf("job-%d", i), Stage: "build", Status: "success"})
	}
	c := newClient(t, srv)

	jobs, err := c.Jobs(ctx, project, 7)
	require.NoError(t, err)
	require.Len(t, jobs, 5)
	assert.Equal(t, gitlab.Job{ID: 1, Name: "job-1", Stage: "build", Status: "success"}, jobs[0])
	assert.GreaterOrEqual(t, requestsMatching(srv, "page=3"), 1)
}

func TestDownstream(t *testing.T) {
	srv := gitlabtest.New(t)
	p := srv.Project(project)
	for i := 1; i <= 4; i++ {
		p.AddBridge(7, fmt.Sprintf("noise-%d", i), nil)
	}
	// The wanted bridge is on the last page (index 5 of 6, 2 per page).
	p.AddBridge(7, "deploy", &gitlabtest.PipelineSpec{ID: 77, SHA: "abc", Ref: "main", Status: "running"})
	p.AddBridge(7, "other", &gitlabtest.PipelineSpec{ID: 78, SHA: "abc", Ref: "main", Status: "success"})
	c := newClient(t, srv)

	got, ok, err := c.Downstream(ctx, project, 7, "deploy")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(77), got.ID)
	assert.Equal(t, "running", got.Status)
	assert.GreaterOrEqual(t, requestsMatching(srv, "page=3"), 1)

	_, ok, err = c.Downstream(ctx, project, 7, "missing")
	require.NoError(t, err)
	assert.False(t, ok)

	_, ok, err = c.Downstream(ctx, project, 7, "noise-1")
	require.NoError(t, err)
	assert.False(t, ok, "a bridge with no downstream pipeline yet is not found")

	got, ok, err = c.Downstream(ctx, project, 7, "")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(77), got.ID, "empty name matches the first bridge that has a downstream")
}

func TestErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{401, gitlab.ErrUnauthorized},
		{403, gitlab.ErrUnauthorized},
		{404, gitlab.ErrNotFound},
		{500, gitlab.ErrTransient},
		{502, gitlab.ErrTransient},
		{429, gitlab.ErrTransient},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			srv := gitlabtest.New(t)
			srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"})
			srv.Fail("/repository/commits/", tc.status)
			c := newClient(t, srv)

			_, err := c.Commit(ctx, project, "aaa111")
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), testToken)
			assert.NotContains(t, strings.ToLower(err.Error()), "private-token")
		})
	}

	t.Run("401 from a token the server rejects", func(t *testing.T) {
		srv := gitlabtest.New(t).RequireToken("a-different-token")
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"})
		c := newClient(t, srv)
		_, err := c.Commit(ctx, project, "aaa111")
		assert.ErrorIs(t, err, gitlab.ErrUnauthorized)
		assert.NotContains(t, err.Error(), testToken)
	})

	t.Run("404 for an unknown project", func(t *testing.T) {
		srv := gitlabtest.New(t)
		c := newClient(t, srv)
		_, err := c.Commit(ctx, "acme/nope", "aaa111")
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
		assert.NotErrorIs(t, err, gitlab.ErrTransient)
	})

	t.Run("timeout", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"})
		srv.Delay("/repository/commits/", 2*time.Second)
		c := newClient(t, srv, gitlab.WithHTTPClient(&http.Client{Timeout: 100 * time.Millisecond}))
		_, err := c.Commit(ctx, project, "aaa111")
		require.Error(t, err)
		assert.ErrorIs(t, err, gitlab.ErrTransient)
		assert.NotContains(t, err.Error(), testToken)
	})

	t.Run("connection refused", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		url := dead.URL
		dead.Close()
		c, err := gitlab.New(url, testToken)
		require.NoError(t, err)
		_, err = c.Commit(ctx, project, "aaa111")
		require.Error(t, err)
		assert.ErrorIs(t, err, gitlab.ErrTransient)
		assert.NotContains(t, err.Error(), testToken)
	})

	t.Run("canceled context is not classed as transient", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"})
		c := newClient(t, srv)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := c.Commit(cctx, project, "aaa111")
		assert.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, gitlab.ErrTransient)
	})

	t.Run("every method maps a 500", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"}).SetRef("main", "aaa111")
		srv.Fail("/api/v4/", 500)
		c := newClient(t, srv)
		calls := map[string]func() error{
			"Commit":                func() error { _, err := c.Commit(ctx, project, "aaa111"); return err },
			"LatestCommitForPaths":  func() error { _, err := c.LatestCommitForPaths(ctx, project, "main", []string{"a"}); return err },
			"CommitsBetween":        func() error { _, err := c.CommitsBetween(ctx, project, "a", "b", nil, false); return err },
			"PipelinesForCommit":    func() error { _, err := c.PipelinesForCommit(ctx, project, "a", ""); return err },
			"NewestBuildableCommit": func() error { _, err := c.NewestBuildableCommit(ctx, project, "main", nil, 3); return err },
			"Downstream":            func() error { _, _, err := c.Downstream(ctx, project, 1, "x"); return err },
			"Jobs":                  func() error { _, err := c.Jobs(ctx, project, 1); return err },
			"MatchInJobTrace": func() error {
				_, _, err := c.MatchInJobTrace(ctx, project, 1, regexp.MustCompile(`x`), 100)
				return err
			},
			"BranchHead": func() error { _, err := c.BranchHead(ctx, project, "main"); return err },
		}
		for name, call := range calls {
			err := call()
			require.Error(t, err, name)
			assert.ErrorIs(t, err, gitlab.ErrTransient, name)
			assert.NotContains(t, err.Error(), testToken, name)
		}
	})
}

func writes(c *gitlab.Client) map[string]func() error { return writesCtx(ctx, c) }

func writesCtx(ctx context.Context, c *gitlab.Client) map[string]func() error {
	return map[string]func() error{
		"CreatePipeline": func() error { _, err := c.CreatePipeline(ctx, project, "main", nil); return err },
		"RetryJob":       func() error { _, err := c.RetryJob(ctx, project, 1); return err },
		"PlayJob":        func() error { _, err := c.PlayJob(ctx, project, 1); return err },
	}
}

// A write that may have reached GitLab must not look retryable: a 5xx or a
// timeout is ErrOutcomeUnknown and never ErrTransient. Only a write that
// cannot have taken effect (429, connection never made) is ErrTransient.
func TestWrites_OutcomeUnknown(t *testing.T) {
	fixture := func(t *testing.T) *gitlabtest.Server {
		srv := gitlabtest.New(t)
		srv.Project(project).
			AddCommit(gitlabtest.CommitSpec{SHA: "aaa111"}).SetRef("main", "aaa111").
			AddJob(1, gitlabtest.JobSpec{ID: 1, Status: "failed", Action: true})
		return srv
	}
	for _, status := range []int{500, 502, 503} {
		t.Run(fmt.Sprintf("%d is ErrOutcomeUnknown", status), func(t *testing.T) {
			srv := fixture(t)
			srv.Fail("/api/v4/", status)
			for name, call := range writes(newClient(t, srv)) {
				err := call()
				assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
				assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
				assert.Contains(t, err.Error(), fmt.Sprint(status), name)
				assert.NotContains(t, err.Error(), testToken, name)
			}
			assert.Equal(t, 3, requestsMatching(srv, "POST "), "each write is sent exactly once")
		})
	}
	t.Run("timeout is ErrOutcomeUnknown", func(t *testing.T) {
		srv := fixture(t)
		srv.Delay("/api/v4/", 2*time.Second)
		c := newClient(t, srv, gitlab.WithHTTPClient(&http.Client{Timeout: 100 * time.Millisecond}))
		for name, call := range writes(c) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
		}
		assert.Equal(t, 3, requestsMatching(srv, "POST "), "each write was sent exactly once")
	})
	t.Run("408 is ErrOutcomeUnknown", func(t *testing.T) {
		srv := fixture(t)
		srv.Fail("/api/v4/", 408)
		for name, call := range writes(newClient(t, srv)) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
		}
		assert.Equal(t, 3, requestsMatching(srv, "POST "), "each write was sent exactly once")
	})
	t.Run("304 is ErrOutcomeUnknown", func(t *testing.T) {
		// Not an answer GitLab gives to a POST: the request arrived, and
		// what happened is not known.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotModified)
		}))
		defer srv.Close()
		c, err := gitlab.New(srv.URL, testToken)
		require.NoError(t, err)
		for name, call := range writes(c) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
			var e *gitlab.Error
			require.ErrorAs(t, err, &e, name)
			assert.Equal(t, http.StatusNotModified, e.Status, name)
		}
	})
	t.Run("connection dropped after the request was read is ErrOutcomeUnknown", func(t *testing.T) {
		var posts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			posts.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		}))
		defer srv.Close()
		c, err := gitlab.New(srv.URL, testToken)
		require.NoError(t, err)
		for name, call := range writes(c) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
		}
		assert.Equal(t, int32(3), posts.Load(), "each write was read by the server exactly once")
	})
	t.Run("connection reset after the request was read is ErrOutcomeUnknown", func(t *testing.T) {
		// The server reads the whole POST, then aborts with RST: the client
		// gets a *net.OpError (a read, not a dial) after the write was sent.
		// An OpError is pre-send only when its Op is "dial".
		var posts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			posts.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			conn.Close()
		}))
		defer srv.Close()

		var seen []error
		var mu sync.Mutex
		base := &http.Transport{DisableKeepAlives: true}
		recording := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := base.RoundTrip(r)
			mu.Lock()
			seen = append(seen, err)
			mu.Unlock()
			return resp, err
		})
		clients := map[string][]gitlab.Option{
			"default client":      nil,
			"recording transport": {gitlab.WithHTTPClient(&http.Client{Transport: recording})},
		}
		for cname, opts := range clients {
			posts.Store(0)
			c, err := gitlab.New(srv.URL, testToken, opts...)
			require.NoError(t, err)
			for name, call := range writes(c) {
				err := call()
				assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, cname+" "+name)
				assert.NotErrorIs(t, err, gitlab.ErrTransient, cname+" "+name)
			}
			assert.Equal(t, int32(3), posts.Load(), "%s: each write was read by the server exactly once", cname)
		}
		// The scenario is the one under test: a post-send OpError, not a dial.
		require.Len(t, seen, 3)
		for _, err := range seen {
			var oe *net.OpError
			require.ErrorAs(t, err, &oe)
			assert.NotEqual(t, "dial", oe.Op, "%v", err)
		}
	})
	t.Run("a custom transport that sends, then fails, is ErrOutcomeUnknown", func(t *testing.T) {
		// A transport that does not fire httptrace hooks (it sends on a
		// context of its own) must not make a delivered write look unsent.
		srv := fixture(t)
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := http.DefaultTransport.RoundTrip(r.Clone(context.Background()))
			if err == nil {
				resp.Body.Close()
			}
			return nil, errors.New("proxy lost the response")
		})
		c := newClient(t, srv, gitlab.WithHTTPClient(&http.Client{Transport: rt}))
		for name, call := range writes(c) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
		}
		assert.Equal(t, 3, requestsMatching(srv, "POST "), "each write reached the server exactly once")
	})
	t.Run("429 is still ErrTransient", func(t *testing.T) {
		srv := fixture(t)
		srv.Fail("/api/v4/", 429)
		for name, call := range writes(newClient(t, srv)) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrTransient, name)
			assert.NotErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
		}
	})
	t.Run("connection refused is still ErrTransient", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		url := dead.URL
		dead.Close()
		c, err := gitlab.New(url, testToken)
		require.NoError(t, err)
		for name, call := range writes(c) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrTransient, name)
			assert.NotErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
		}
	})
	t.Run("context cancelled after sending is ErrOutcomeUnknown and Canceled", func(t *testing.T) {
		srv := fixture(t)
		srv.Delay("/api/v4/", 2*time.Second)
		c := newClient(t, srv)
		for name := range writes(c) {
			cctx, cancel := context.WithCancel(ctx)
			timer := time.AfterFunc(100*time.Millisecond, cancel)
			err := writesCtx(cctx, c)[name]()
			timer.Stop()
			cancel()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.ErrorIs(t, err, context.Canceled, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
		}
		assert.Equal(t, 3, requestsMatching(srv, "POST "), "each write reached the server")
	})
	t.Run("context deadline after sending is ErrOutcomeUnknown", func(t *testing.T) {
		srv := fixture(t)
		srv.Delay("/api/v4/", 2*time.Second)
		c := newClient(t, srv)
		for name := range writes(c) {
			dctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			err := writesCtx(dctx, c)[name]()
			cancel()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.ErrorIs(t, err, context.DeadlineExceeded, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
		}
		assert.Equal(t, 3, requestsMatching(srv, "POST "), "each write was sent exactly once")
	})
	t.Run("context cancelled before sending is plain Canceled", func(t *testing.T) {
		srv := fixture(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		for name, call := range writesCtx(cctx, newClient(t, srv)) {
			err := call()
			assert.ErrorIs(t, err, context.Canceled, name)
			assert.NotErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
		}
		assert.Zero(t, requestsMatching(srv, "POST "), "nothing was sent")
	})
	t.Run("a 2xx whose body cannot be decoded is ErrOutcomeUnknown", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": not json`)
		}))
		defer srv.Close()
		c, err := gitlab.New(srv.URL, testToken)
		require.NoError(t, err)
		for name, call := range writes(c) {
			err := call()
			assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown, name)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, name)
		}
	})
}

// A server that echoes secrets back in its error message must not get them
// into our errors.
func TestErrorMapping_ScrubsEchoedSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"message":"bad request for %s via https://gitlab.example.com/x?private_token=hunter2&a=b"}`, testToken)
	}))
	defer srv.Close()
	c, err := gitlab.New(srv.URL, testToken)
	require.NoError(t, err)

	_, err = c.Commit(ctx, project, "aaa111")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), testToken)
	assert.NotContains(t, err.Error(), "hunter2")
	assert.Contains(t, err.Error(), "400")
}

func TestTokenNeverInRequestURLs(t *testing.T) {
	srv := gitlabtest.New(t).RequireToken(testToken)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "aaa111", Paths: []string{"a"}}).
		SetRef("main", "aaa111").
		SetTrace(5, "hello")
	c := newClient(t, srv)
	_, _ = c.Commit(ctx, project, "aaa111")
	_, _ = c.LatestCommitForPaths(ctx, project, "main", nil)
	_, _ = c.PipelinesForCommit(ctx, project, "aaa111", "")
	_, _, _ = c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`hello`), 100)
	require.NotEmpty(t, srv.Requests())
	for _, r := range srv.Requests() {
		assert.NotContains(t, r, testToken)
		assert.NotContains(t, strings.ToLower(r), "private_token")
	}
}

func TestBestPipeline(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 1, 1, 0, m, 0, 0, time.UTC) }
	p := func(id int64, status string, minute int) gitlab.Pipeline {
		return gitlab.Pipeline{ID: id, Status: status, CreatedAt: at(minute)}
	}
	cases := []struct {
		name   string
		in     []gitlab.Pipeline
		wantID int64
		wantOK bool
	}{
		{"empty", nil, 0, false},
		{"skipped only", []gitlab.Pipeline{p(1, "skipped", 1)}, 0, false},
		{"only ignorable statuses", []gitlab.Pipeline{p(1, "skipped", 1), p(2, "canceled", 2), p(3, "created", 3), p(4, "manual", 4), p(5, "canceling", 5)}, 0, false},
		{"older success beats newer failed retry", []gitlab.Pipeline{p(1, "success", 1), p(2, "failed", 5)}, 1, true},
		{"newest success of several", []gitlab.Pipeline{p(1, "success", 1), p(2, "success", 3), p(3, "success", 2)}, 2, true},
		{"success beats newer running", []gitlab.Pipeline{p(1, "success", 1), p(2, "running", 9)}, 1, true},
		{"running beats newer failed", []gitlab.Pipeline{p(1, "running", 1), p(2, "failed", 9)}, 1, true},
		{"pending counts as in flight", []gitlab.Pipeline{p(1, "pending", 1), p(2, "failed", 9)}, 1, true},
		{"newest in-flight", []gitlab.Pipeline{p(1, "running", 1), p(2, "pending", 4)}, 2, true},
		{"newest failed when only failures", []gitlab.Pipeline{p(1, "failed", 1), p(2, "failed", 4), p(3, "skipped", 9)}, 2, true},
		{"ignorables never win", []gitlab.Pipeline{p(1, "canceled", 9), p(2, "failed", 1)}, 2, true},
		{"tie on time goes to the higher id", []gitlab.Pipeline{p(1, "success", 1), p(2, "success", 1)}, 2, true},
		{"input order is irrelevant", []gitlab.Pipeline{p(2, "success", 3), p(1, "success", 1)}, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := gitlab.BestPipeline(tc.in)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantID, got.ID)
		})
	}
}

func TestSkipCI(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"", false},
		{"Fix the thing", false},
		{"Fix the thing [skip ci]", true},
		{"Fix the thing [ci skip]", true},
		{"Fix the thing [SKIP CI]", true},
		{"Fix the thing [Ci Skip]", true},
		{"Subject\n\nbody text\n\n[skip ci]", true},
		{"[ci skip] at the start", true},
		{"skip ci without brackets", false},
		{"[skip-ci]", false},
		{"[skipci]", false},
		{"[skip  ci]", false},
		{"(skip ci)", false},
		{"deploy: bump image\n\nrelease notes mention skip ci handling", false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q", tc.msg), func(t *testing.T) {
			assert.Equal(t, tc.want, gitlab.SkipCI(tc.msg))
		})
	}
}

func TestNewestBuildableCommit(t *testing.T) {
	// Linear monorepo history, oldest first. Odd commits touch app/, even ones
	// touch other/. c3 and c5 are skip-ci commits on app/; c4 is an ordinary
	// commit on other/ that must be stepped past when resolving for app/.
	monorepo := func(t *testing.T) *gitlab.Client {
		srv := gitlabtest.New(t)
		srv.Project(project).
			AddCommit(gitlabtest.CommitSpec{SHA: "c1", Message: "app: first", Paths: []string{"app/a.go"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "c2", Message: "other: tweak", Parents: []string{"c1"}, Paths: []string{"other/o.go"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "c3", Message: "app: bump [skip ci]", Parents: []string{"c2"}, Paths: []string{"app/a.go"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "c4", Message: "other: tweak again", Parents: []string{"c3"}, Paths: []string{"other/o.go"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "c5", Message: "app: bump\n\nbody\n\n[CI SKIP]", Parents: []string{"c4"}, Paths: []string{"app/a.go"}}).
			SetRef("main", "c5")
		return newClient(t, srv)
	}

	t.Run("steps over a skip chain, re-resolving on the paths", func(t *testing.T) {
		got, err := monorepo(t).NewestBuildableCommit(ctx, project, "main", []string{"app"}, 10)
		require.NoError(t, err)
		assert.Equal(t, "c1", got.SHA, "c5 and c3 are skipped; c4 and c2 are not app/ commits and must not be returned")
	})
	t.Run("no paths walks the plain first-parent chain", func(t *testing.T) {
		got, err := monorepo(t).NewestBuildableCommit(ctx, project, "main", nil, 10)
		require.NoError(t, err)
		assert.Equal(t, "c4", got.SHA)
	})
	t.Run("head that is not a skip commit is returned as is", func(t *testing.T) {
		got, err := monorepo(t).NewestBuildableCommit(ctx, project, "main", []string{"other"}, 10)
		require.NoError(t, err)
		assert.Equal(t, "c4", got.SHA)
	})
	t.Run("limit bounds the walk", func(t *testing.T) {
		c := monorepo(t)
		got, err := c.NewestBuildableCommit(ctx, project, "main", []string{"app"}, 1)
		require.ErrorIs(t, err, gitlab.ErrNoBuildable)
		assert.Equal(t, "c5", got.SHA, "on error the newest candidate is returned")
		got, err = c.NewestBuildableCommit(ctx, project, "main", []string{"app"}, 2)
		require.NoError(t, err)
		assert.Equal(t, "c1", got.SHA)
	})
	t.Run("history that is all skip commits ends at the root", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).
			AddCommit(gitlabtest.CommitSpec{SHA: "r1", Message: "init [skip ci]", Paths: []string{"app/a"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "r2", Message: "more [ci skip]", Parents: []string{"r1"}, Paths: []string{"app/a"}}).
			SetRef("main", "r2")
		got, err := newClient(t, srv).NewestBuildableCommit(ctx, project, "main", []string{"app"}, 10)
		require.ErrorIs(t, err, gitlab.ErrNoBuildable)
		assert.Equal(t, "r2", got.SHA)
	})
	t.Run("refuses to step over a merge commit", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).
			AddCommit(gitlabtest.CommitSpec{SHA: "p1", Message: "side one", Paths: []string{"app/a"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "p2", Message: "side two", Paths: []string{"app/a"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "m1", Message: "Merge branch x [skip ci]", Parents: []string{"p1", "p2"}, Paths: []string{"app/a"}}).
			SetRef("main", "m1")
		got, err := newClient(t, srv).NewestBuildableCommit(ctx, project, "main", []string{"app"}, 10)
		require.ErrorIs(t, err, gitlab.ErrMergeCommit)
		assert.Equal(t, "m1", got.SHA)
	})
	t.Run("a merge commit that is not skipped is fine", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).
			AddCommit(gitlabtest.CommitSpec{SHA: "p1", Message: "side one", Paths: []string{"app/a"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "p2", Message: "side two", Paths: []string{"app/a"}}).
			AddCommit(gitlabtest.CommitSpec{SHA: "m1", Message: "Merge branch x", Parents: []string{"p1", "p2"}, Paths: []string{"app/a"}}).
			SetRef("main", "m1")
		got, err := newClient(t, srv).NewestBuildableCommit(ctx, project, "main", []string{"app"}, 10)
		require.NoError(t, err)
		assert.Equal(t, "m1", got.SHA)
	})
	t.Run("an unreadable parent surfaces its error", func(t *testing.T) {
		srv := gitlabtest.New(t)
		srv.Project(project).
			AddCommit(gitlabtest.CommitSpec{SHA: "s1", Message: "orphaned [skip ci]", Parents: []string{"deadbeef"}, Paths: []string{"app/a"}}).
			SetRef("main", "s1")
		c := newClient(t, srv)
		for _, paths := range [][]string{nil, {"app"}} {
			got, err := c.NewestBuildableCommit(ctx, project, "main", paths, 10)
			require.ErrorIs(t, err, gitlab.ErrNotFound, "paths=%v", paths)
			assert.Equal(t, "s1", got.SHA)
		}
	})
	t.Run("unknown ref", func(t *testing.T) {
		_, err := monorepo(t).NewestBuildableCommit(ctx, project, "nope", []string{"app"}, 10)
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
}

func TestMatchInJobTrace(t *testing.T) {
	const ref = "registry.example.com/demo:1.0.0-abc12345"
	setup := func(t *testing.T, log string) (*gitlab.Client, *gitlabtest.Server) {
		srv := gitlabtest.New(t).RequireToken(testToken)
		srv.Project(project).SetTrace(5, log)
		return newClient(t, srv), srv
	}

	t.Run("strips ANSI before matching and returns only the capture group", func(t *testing.T) {
		log := "\x1b[0KRunning step\r\n\x1b[32;1mpushed:\x1b[0;m " + ref + "\r\n\x1b[0mdone\n"
		c, _ := setup(t, log)
		got, ok, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`pushed: (\S+)`), 0)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, ref, got)
	})
	t.Run("whole match when there is no group", func(t *testing.T) {
		c, _ := setup(t, "version=1.2.3\n")
		got, ok, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`\d+\.\d+\.\d+`), 0)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "1.2.3", got)
	})
	t.Run("first match wins", func(t *testing.T) {
		c, _ := setup(t, "tag=a1\ntag=b2\n")
		got, _, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`tag=(\w+)`), 0)
		require.NoError(t, err)
		assert.Equal(t, "a1", got)
	})
	t.Run("no match", func(t *testing.T) {
		c, _ := setup(t, "nothing interesting\n")
		got, ok, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`tag=(\w+)`), 0)
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Empty(t, got)
	})
	t.Run("a group that did not participate is not found", func(t *testing.T) {
		c, _ := setup(t, "plain\n")
		_, ok, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`plain|(tag=\w+)`), 0)
		require.NoError(t, err)
		assert.False(t, ok)
	})
	t.Run("maxBytes keeps only the tail", func(t *testing.T) {
		log := "MARK: early-value\n" + strings.Repeat("x", 100) + "\n"
		c, _ := setup(t, log)
		re := regexp.MustCompile(`MARK: (\S+)`)

		_, ok, err := c.MatchInJobTrace(ctx, project, 5, re, 50)
		require.NoError(t, err)
		assert.False(t, ok, "a marker before the retained window must not be found")

		got, ok, err := c.MatchInJobTrace(ctx, project, 5, re, 4096)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "early-value", got)
	})
	t.Run("an enormous log is cut off, not buffered", func(t *testing.T) {
		log := "MARK: early\n" + strings.Repeat("0123456789abcdef", 1<<18) + "\n" // 4 MiB
		c, _ := setup(t, log)
		_, ok, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`MARK: (\S+)`), 1024)
		require.NoError(t, err)
		assert.False(t, ok)
	})
	t.Run("log content never appears in errors", func(t *testing.T) {
		const secret = "AKIA-NOT-A-REAL-KEY-s3cr3t"
		srv := gitlabtest.New(t)
		srv.Project(project).SetTrace(5, "export KEY="+secret+"\n")
		srv.Fail("/jobs/5/trace", 500)
		c := newClient(t, srv)
		_, _, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`KEY=(\S+)`), 0)
		require.ErrorIs(t, err, gitlab.ErrTransient)
		assert.NotContains(t, err.Error(), secret)
		assert.NotContains(t, err.Error(), "KEY=")
	})
	t.Run("log content never appears in a pattern-less failure either", func(t *testing.T) {
		c, _ := setup(t, "secret stuff\n")
		_, _, err := c.MatchInJobTrace(ctx, project, 5, nil, 0)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret stuff")
	})
	t.Run("unknown job", func(t *testing.T) {
		c, _ := setup(t, "x")
		_, _, err := c.MatchInJobTrace(ctx, project, 404, regexp.MustCompile(`x`), 0)
		assert.ErrorIs(t, err, gitlab.ErrNotFound)
	})
	t.Run("sends the token as a header, not in the URL", func(t *testing.T) {
		c, srv := setup(t, "hello\n")
		_, ok, err := c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`hello`), 0)
		require.NoError(t, err)
		require.True(t, ok, "RequireToken is on, so a missing header would have been a 401")
		for _, r := range srv.Requests() {
			assert.NotContains(t, r, testToken)
		}
	})
}

func TestCreatePipeline(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).
		SetRef("main", "c1")
	c := newClient(t, srv)

	got, err := c.CreatePipeline(ctx, project, "main", map[string]string{"IMAGE": "registry.example.com/demo:1.0.0-abc12345", "ENV": "dev"})
	require.NoError(t, err)
	assert.Equal(t, "c1", got.SHA)
	assert.Equal(t, "main", got.Ref)
	assert.NotZero(t, got.ID)

	created := srv.CreatedPipelines()
	require.Len(t, created, 1)
	assert.Equal(t, map[string]string{"IMAGE": "registry.example.com/demo:1.0.0-abc12345", "ENV": "dev"}, created[0].Vars)

	_, err = c.CreatePipeline(ctx, project, "no-such-ref", nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, gitlab.ErrTransient, "a 400 is the caller's fault and must not look retryable")
	assert.Len(t, srv.CreatedPipelines(), 1)
}
