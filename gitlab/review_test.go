package gitlab_test

import (
	"fmt"
	"io"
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

func traceClient(t *testing.T, log string) *gitlab.Client {
	srv := gitlabtest.New(t)
	srv.Project(project).SetTrace(5, log)
	return newClient(t, srv)
}

func TestMatchInJobTrace_TailWindow(t *testing.T) {
	t.Run("a tag near the end of a long log is found", func(t *testing.T) {
		log := strings.Repeat("noise line to push the tag past the head\n", 500) + "pushed: registry.example.com/demo:1.0.0-abc12345\n"
		got, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`pushed: (\S+)`), 1024)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "registry.example.com/demo:1.0.0-abc12345", got)
	})
	t.Run("a value straddling the window start is not returned truncated", func(t *testing.T) {
		rest := "ok\n"
		log := "version: 1.2.3-rc1\n" + rest
		// Window starts 5 bytes before the end of line one, inside "-rc1".
		_, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`(\d\S*)`), int64(len(rest)+5))
		require.NoError(t, err)
		assert.False(t, ok, "the partial first line must be dropped")
	})
	t.Run("a window that starts exactly on a line boundary keeps its first line", func(t *testing.T) {
		log := "skipped line\ntag=a1\n"
		got, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`tag=(\w+)`), int64(len("tag=a1\n")))
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "a1", got)
	})
	t.Run("an escape split at the window edge leaves no residue", func(t *testing.T) {
		line1 := "\x1b[32;1mbuilding\x1b[0m\n"
		rest := "value-1\n"
		// Window begins inside the first escape: "2;1mbuilding...".
		log := line1 + rest
		cut := int64(len(rest) + len(line1) - 3)
		got, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`(?m)^(\S+)$`), cut)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "value-1", got)
	})
	t.Run("a log larger than twice the window is still handled", func(t *testing.T) {
		log := strings.Repeat("0123456789abcdef", 1<<16) + "\nMARK: late\n"
		got, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`MARK: (\S+)`), 2048)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "late", got)
	})
}

func TestMatchInJobTrace_Normalisation(t *testing.T) {
	re := regexp.MustCompile(`(?m)^tag=(\w+)$`)
	cases := map[string]string{
		"CRLF":    "start\r\ntag=abc\r\nend\r\n",
		"lone CR": "progress 10%\rtag=abc\nend\n",
		"mixed":   "a\r\n\x1b[0Kprogress\rtag=abc\r\n",
	}
	for name, log := range cases {
		t.Run(name, func(t *testing.T) {
			got, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, re, 0)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, "abc", got)
		})
	}
	t.Run("section markers are stripped", func(t *testing.T) {
		log := "section_start:1700000000:step_script\r\x1b[0K\x1b[32;1mRunning\x1b[0m\nvalue-1\nsection_end:1700000001:step_script\r\x1b[0K\n"
		got, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`(?m)^(\S+)$`), 0)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "Running", got)
		got, ok, err = traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`(?m)^(section\S*)`), 0)
		require.NoError(t, err)
		assert.False(t, ok, "no marker text may survive, got %q", got)
	})
}

func TestRedirectsNeverCarryTheToken(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Private-Token"))
		mu.Unlock()
		w.Write([]byte("{}"))
	}))
	defer other.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()

	for name, opts := range map[string][]gitlab.Option{
		"default client":  nil,
		"caller's client": {gitlab.WithHTTPClient(&http.Client{Timeout: 5 * time.Second})},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := gitlab.New(redirector.URL, testToken, opts...)
			require.NoError(t, err)
			_, err = c.Commit(ctx, project, "aaa111")
			require.Error(t, err)
			_, _, err = c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`x`), 0)
			require.Error(t, err)
			assert.NotErrorIs(t, err, gitlab.ErrTransient, "a refused redirect must not retry forever")
			mu.Lock()
			defer mu.Unlock()
			assert.Empty(t, seen, "the second host must never be contacted with the token")
		})
	}

	t.Run("a caller's own CheckRedirect is respected and the original client is not mutated", func(t *testing.T) {
		mine := &http.Client{}
		_, err := gitlab.New(redirector.URL, testToken, gitlab.WithHTTPClient(mine))
		require.NoError(t, err)
		assert.Nil(t, mine.CheckRedirect)
	})
}

// A write that GitLab received and answered with a redirect must not look
// unsent. Codex's scenario: the server reads the POST, answers 307 to another
// path on the same host, then its listener closes, so following the redirect
// would fail to dial. Writes do not follow redirects; the 3xx itself is
// ErrOutcomeUnknown, with the default client and with a caller's own
// CheckRedirect (which still governs reads).
func TestWrites_RedirectIsOutcomeUnknown(t *testing.T) {
	for name, opt := range map[string]func() []gitlab.Option{
		"default client": func() []gitlab.Option { return nil },
		"caller's CheckRedirect": func() []gitlab.Option {
			follow := func(_ *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("stopped after %d redirects", len(via))
				}
				return nil
			}
			return []gitlab.Option{gitlab.WithHTTPClient(&http.Client{CheckRedirect: follow})}
		},
	} {
		t.Run(name, func(t *testing.T) {
			for method := range writes(nil) {
				t.Run(method, func(t *testing.T) {
					var posts atomic.Int32
					var srv *httptest.Server
					srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.ReadAll(r.Body)
						posts.Add(1)
						// Close this connection and the listener, so following
						// the redirect needs a new dial, and that dial fails.
						srv.Listener.Close()
						w.Header().Set("Connection", "close")
						w.Header().Set("Location", "/api/v4/moved")
						w.WriteHeader(http.StatusTemporaryRedirect)
					}))
					defer srv.Close()
					c, err := gitlab.New(srv.URL, testToken, opt()...)
					require.NoError(t, err)
					err = writes(c)[method]()
					assert.ErrorIs(t, err, gitlab.ErrOutcomeUnknown)
					assert.NotErrorIs(t, err, gitlab.ErrTransient)
					assert.Equal(t, int32(1), posts.Load())
				})
			}
		})
	}
}

func TestLatestCommitForPaths_TieBreaksByAncestry(t *testing.T) {
	same := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "older", At: same, Paths: []string{"a/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "newer", At: same, Parents: []string{"older"}, Paths: []string{"b/y"}}).
		SetRef("main", "newer")
	c := newClient(t, srv)
	for _, paths := range [][]string{{"a", "b"}, {"b", "a"}} {
		got, err := c.LatestCommitForPaths(ctx, project, "main", paths)
		require.NoError(t, err)
		assert.Equal(t, "newer", got.SHA, "paths=%v", paths)
	}
}

func TestDownstream_CarriesProjectID(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).AddBridge(7, "deploy", &gitlabtest.PipelineSpec{ID: 77, ProjectID: 4242, SHA: "abc", Status: "running"})
	got, ok, err := newClient(t, srv).Downstream(ctx, project, 7, "deploy")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(4242), got.ProjectID)
}

func TestCommitsBetween_Bound(t *testing.T) {
	srv := gitlabtest.New(t)
	p := srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "base"})
	prev := "base"
	for i := 1; i <= 10; i++ {
		sha := fmt.Sprintf("c%02d", i)
		p.AddCommit(gitlabtest.CommitSpec{SHA: sha, Parents: []string{prev}})
		prev = sha
	}
	p.SetRef("main", prev)

	c := newClient(t, srv, gitlab.WithMaxCommits(3))
	_, err := c.CommitsBetween(ctx, project, "base", "main", nil, false)
	require.ErrorIs(t, err, gitlab.ErrTooManyCommits)
	assert.Zero(t, requestsMatching(srv, "page=3"), "must stop paging once the bound is exceeded")

	c = newClient(t, srv, gitlab.WithMaxCommits(10))
	got, err := c.CommitsBetween(ctx, project, "base", "main", nil, false)
	require.NoError(t, err)
	assert.Len(t, got, 10)
}

func TestTransportErrorsThatWillNeverSucceedAreNotTransient(t *testing.T) {
	t.Run("untrusted TLS certificate", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{}")) }))
		defer srv.Close()
		c, err := gitlab.New(srv.URL, testToken)
		require.NoError(t, err)
		_, err = c.Commit(ctx, project, "aaa111")
		require.Error(t, err)
		assert.NotErrorIs(t, err, gitlab.ErrTransient)
		assert.NotContains(t, err.Error(), testToken)
		assert.Contains(t, err.Error(), "certificate")
	})
	t.Run("unsupported scheme", func(t *testing.T) {
		c, err := gitlab.New("ftp://gitlab.example.com", testToken)
		if err != nil {
			t.Skipf("client-go rejects the URL up front: %v", err)
		}
		_, err = c.Commit(ctx, project, "aaa111")
		require.Error(t, err)
		assert.NotErrorIs(t, err, gitlab.ErrTransient)
	})
}

func TestFake_UnknownFromIs404(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project(project).AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).SetRef("main", "c1")
	_, err := newClient(t, srv).CommitsBetween(ctx, project, "nope", "main", nil, true)
	assert.ErrorIs(t, err, gitlab.ErrNotFound)
}

func TestMatchInJobTrace_MaxBytesIsClamped(t *testing.T) {
	log := "noise\npushed: registry.example.com/demo:1.0.0-abc12345\n"
	re := regexp.MustCompile(`pushed: (\S+)`)
	t.Run("a huge bound neither overflows nor allocates it", func(t *testing.T) {
		got, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, re, 1<<62)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "registry.example.com/demo:1.0.0-abc12345", got)
	})
	t.Run("a negative bound is an error", func(t *testing.T) {
		_, _, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, re, -1)
		require.Error(t, err)
	})
}

// A single line longer than the window is discarded as a partial line, so a
// tag at its end is not found. Pinned so the behaviour is deliberate.
func TestMatchInJobTrace_OverlongLineIsDiscarded(t *testing.T) {
	log := strings.Repeat("x", 500) + " tag=abc"
	_, ok, err := traceClient(t, log).MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`tag=(\w+)`), 64)
	require.NoError(t, err)
	assert.False(t, ok)
}

// Unrelated histories make merge_base answer 404: "not an ancestor", not a
// failure of the whole call.
func TestLatestCommitForPaths_UnrelatedHistoriesTieIsNotAnError(t *testing.T) {
	same := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	srv := gitlabtest.New(t)
	srv.Project(project).
		AddCommit(gitlabtest.CommitSpec{SHA: "rootA", At: same, Paths: []string{"a/x"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "rootB", At: same, Paths: []string{"b/y"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "merge", At: same.Add(time.Hour), Parents: []string{"rootA", "rootB"}, Paths: []string{"c/z"}}).
		SetRef("main", "merge")
	got, err := newClient(t, srv).LatestCommitForPaths(ctx, project, "main", []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, "rootB", got.SHA, "no ancestry: the lexically greater SHA")
}

// roundTripFunc lets a test stand in for the network, so a redirect can name
// the same host over plain http without needing two listeners on one port.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRedirectRefusesSchemeDowngradeOnSameHost(t *testing.T) {
	var mu sync.Mutex
	var plain []string // Private-Token of every plain-http request
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme == "http" {
			mu.Lock()
			plain = append(plain, r.Header.Get("Private-Token"))
			mu.Unlock()
			return &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
		}
		h := http.Header{}
		h.Set("Location", "http://gitlab.example.com"+r.URL.Path)
		return &http.Response{StatusCode: http.StatusFound, Body: http.NoBody, Header: h, Request: r}, nil
	})
	c, err := gitlab.New("https://gitlab.example.com", testToken, gitlab.WithHTTPClient(&http.Client{Transport: rt}))
	require.NoError(t, err)
	_, err = c.Commit(ctx, project, "aaa111")
	require.Error(t, err)
	_, _, err = c.MatchInJobTrace(ctx, project, 5, regexp.MustCompile(`x`), 0)
	require.Error(t, err)
	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, plain, "an https to http redirect must never be followed")
}
