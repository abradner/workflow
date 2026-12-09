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
