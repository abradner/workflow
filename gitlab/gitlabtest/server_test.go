package gitlabtest_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/gitlab/gitlabtest"
)

// The fake must answer merge_base the way GitLab does (lib/api/repositories.rb):
// 400 "Could not find ref(s)" when a ref is unknown, 404 only when both refs
// exist with no common history. Client code that tells the two apart is only
// tested honestly if the fake keeps them apart.
func TestMergeBase_StatusCodesMatchGitLab(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project("acme/app").
		AddCommit(gitlabtest.CommitSpec{SHA: "root1"}).
		AddCommit(gitlabtest.CommitSpec{SHA: "child1", Parents: []string{"root1"}}).
		AddCommit(gitlabtest.CommitSpec{SHA: "root2"})

	get := func(a, b string) (int, map[string]any) {
		t.Helper()
		q := url.Values{"refs[]": {a, b}}
		resp, err := http.Get(srv.URL() + "/api/v4/projects/" + url.PathEscape("acme/app") + "/repository/merge_base?" + q.Encode())
		require.NoError(t, err)
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}

	code, body := get("root1", "child1")
	assert.Equal(t, http.StatusOK, code, "related commits")
	assert.Equal(t, "root1", body["id"])

	code, _ = get("root1", "root2")
	assert.Equal(t, http.StatusNotFound, code, "both exist, no common history")

	code, body = get("gone1", "child1")
	assert.Equal(t, http.StatusBadRequest, code, "unknown ref")
	assert.Equal(t, "Could not find ref: gone1", body["message"])

	code, body = get("gone1", "gone2")
	assert.Equal(t, http.StatusBadRequest, code, "two unknown refs")
	assert.Equal(t, "Could not find refs: gone1, gone2", body["message"])
}

func call(t *testing.T, method, url string) (int, any) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var body any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

// Retry and play answer the way GitLab does (lib/api/ci/jobs.rb): a retry is a
// new job that replaces the old one in the pipeline's job list; a refused retry
// is 403 "Job is not retryable", a refused play 400 "Unplayable Job".
func TestJobRetryAndPlay(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project("group/demo").
		AddJob(7, gitlabtest.JobSpec{ID: 70, Name: "build", Stage: "build", Status: "failed"}).
		AddJob(7, gitlabtest.JobSpec{ID: 71, Name: "deploy", Stage: "deploy", Status: "manual"}).
		AddJob(7, gitlabtest.JobSpec{ID: 9000, Name: "lint", Stage: "test", Status: "running"})
	base := srv.URL() + "/api/v4/projects/" + url.PathEscape("group/demo")

	code, body := call(t, http.MethodPost, base+"/jobs/70/retry")
	require.Equal(t, http.StatusCreated, code)
	nj := body.(map[string]any)
	assert.Equal(t, float64(9001), nj["id"], "a new ID above every registered job")
	assert.Equal(t, "build", nj["name"])
	assert.Equal(t, "build", nj["stage"])
	assert.Equal(t, "pending", nj["status"])
	assert.Equal(t, float64(7), nj["pipeline"].(map[string]any)["id"])

	_, list := call(t, http.MethodGet, base+"/pipelines/7/jobs?per_page=100")
	var ids []float64
	for _, j := range list.([]any) {
		ids = append(ids, j.(map[string]any)["id"].(float64))
	}
	assert.Equal(t, []float64{71, 9000, 9001}, ids, "retried job hidden by default")
	_, list = call(t, http.MethodGet, base+"/pipelines/7/jobs?per_page=100&include_retried=true")
	assert.Len(t, list, 4)

	code, body = call(t, http.MethodPost, base+"/jobs/70/retry")
	assert.Equal(t, http.StatusForbidden, code, "already retried")
	assert.Equal(t, "403 Forbidden - Job is not retryable", body.(map[string]any)["message"])
	code, _ = call(t, http.MethodPost, base+"/jobs/9000/retry")
	assert.Equal(t, http.StatusForbidden, code, "still running")

	code, body = call(t, http.MethodPost, base+"/jobs/71/play")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "pending", body.(map[string]any)["status"])
	code, body = call(t, http.MethodPost, base+"/jobs/71/play")
	assert.Equal(t, http.StatusBadRequest, code, "no longer manual")
	assert.Equal(t, "400 Bad request - Unplayable Job", body.(map[string]any)["message"])

	code, _ = call(t, http.MethodPost, base+"/jobs/12345/play")
	assert.Equal(t, http.StatusNotFound, code)

	// A finished, non-action job is not playable; a running one neither.
	code, _ = call(t, http.MethodPost, base+"/jobs/9000/play")
	assert.Equal(t, http.StatusBadRequest, code)

	assert.Equal(t, []gitlabtest.JobAction{
		{Project: "group/demo", Action: "retry", JobID: 70, NewJobID: 9001},
		{Project: "group/demo", Action: "play", JobID: 71, NewJobID: 71},
	}, srv.JobActions(), "only successful actions are recorded")
}

// GitLab's playable? is action && (manual || scheduled || retryable): a
// scheduled job plays in place; a finished manual job replays as a new job.
func TestJobPlay_ScheduledAndReplay(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project("group/demo").
		AddJob(8, gitlabtest.JobSpec{ID: 80, Name: "nightly", Status: "scheduled"}).
		AddJob(8, gitlabtest.JobSpec{ID: 81, Name: "release", Status: "failed", Action: true}).
		AddJob(8, gitlabtest.JobSpec{ID: 82, Name: "build", Status: "failed"})
	base := srv.URL() + "/api/v4/projects/" + url.PathEscape("group/demo")

	code, body := call(t, http.MethodPost, base+"/jobs/80/play")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, float64(80), body.(map[string]any)["id"])
	assert.Equal(t, "pending", body.(map[string]any)["status"])

	code, body = call(t, http.MethodPost, base+"/jobs/81/play")
	require.Equal(t, http.StatusOK, code)
	assert.Greater(t, body.(map[string]any)["id"], float64(82), "a replay is a new job")
	assert.Equal(t, "release", body.(map[string]any)["name"])
	code, _ = call(t, http.MethodPost, base+"/jobs/81/play")
	assert.Equal(t, http.StatusBadRequest, code, "already replayed")

	code, _ = call(t, http.MethodPost, base+"/jobs/82/play")
	assert.Equal(t, http.StatusBadRequest, code, "a finished job that is not an action")
}

// The branch endpoint serves a branch's head and answers 404 for a tag.
func TestBranches(t *testing.T) {
	srv := gitlabtest.New(t)
	srv.Project("group/demo").
		AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).
		AddCommit(gitlabtest.CommitSpec{SHA: "c2", Parents: []string{"c1"}}).
		SetRef("main", "c2").
		SetRef("feature/x", "c1").
		SetTag("v1", "c1")
	base := srv.URL() + "/api/v4/projects/" + url.PathEscape("group/demo")

	code, body := call(t, http.MethodGet, base+"/repository/branches/"+url.PathEscape("feature/x"))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "c1", body.(map[string]any)["commit"].(map[string]any)["id"])
	code, _ = call(t, http.MethodGet, base+"/repository/branches/v1")
	assert.Equal(t, http.StatusNotFound, code, "a tag is not a branch")
	code, _ = call(t, http.MethodGet, base+"/repository/branches/gone")
	assert.Equal(t, http.StatusNotFound, code)
}

// Branches and tags are separate namespaces: one of each may share a name, in
// either registration order. The branch endpoint serves the branch; revision
// lookup prefers the tag, as git does.
func TestBranchAndTagShareAName(t *testing.T) {
	for name, register := range map[string]func(p *gitlabtest.Project){
		"branch then tag": func(p *gitlabtest.Project) { p.SetRef("release", "c2").SetTag("release", "c1") },
		"tag then branch": func(p *gitlabtest.Project) { p.SetTag("release", "c1").SetRef("release", "c2") },
	} {
		t.Run(name, func(t *testing.T) {
			srv := gitlabtest.New(t)
			p := srv.Project("group/demo").
				AddCommit(gitlabtest.CommitSpec{SHA: "c1"}).
				AddCommit(gitlabtest.CommitSpec{SHA: "c2", Parents: []string{"c1"}})
			register(p)
			base := srv.URL() + "/api/v4/projects/" + url.PathEscape("group/demo")

			code, body := call(t, http.MethodGet, base+"/repository/branches/release")
			require.Equal(t, http.StatusOK, code)
			assert.Equal(t, "c2", body.(map[string]any)["commit"].(map[string]any)["id"])

			code, body = call(t, http.MethodGet, base+"/repository/commits/release")
			require.Equal(t, http.StatusOK, code)
			assert.Equal(t, "c1", body.(map[string]any)["id"])
		})
	}
}
