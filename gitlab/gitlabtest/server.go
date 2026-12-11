// Package gitlabtest is an in-memory fake of the slice of the GitLab REST API
// that package gitlab uses, served over httptest, for consumers' tests and for
// gitlab's own. Register projects, commits (with parents, touched paths and
// messages), pipelines, bridges, jobs and traces with the builder methods;
// point gitlab.New at URL().
//
// It is small on purpose and models just enough real behaviour to catch real
// bugs: offset pagination with X-Next-Page (and a deliberately small default
// page size so unpaginated clients fail), revision ranges ("a..b") and path
// filtering and an inclusive "until" bound on the commit list, merge requests
// by commit, job retry (a new job ID) and play (manual or scheduled to
// pending, or a replay of a finished manual job as a new job) with
// GitLab's refusal statuses, branch heads (tags registered with SetTag kept
// apart), 404 JSON bodies, and token checking.
//
// Names used in examples are synthetic (acme/app, gitlab.example.com).
package gitlabtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// DefaultPerPage is the page size used when a request names none. It is small
// so that tests with more than a couple of items exercise pagination.
const DefaultPerPage = 2

// Server is the fake. Create one with New.
type Server struct {
	srv *httptest.Server

	mu        sync.Mutex
	projects  map[string]*Project
	token     string
	faults    []fault
	requests  []string
	created   []CreatedPipeline
	nextPipID int64
	nextJobID int64
	jobActs   []JobAction
}

type fault struct {
	substr string
	status int
	delay  time.Duration
	once   bool
	body   string
}

// CreatedPipeline records a pipeline made through the fake's POST endpoint.
type CreatedPipeline struct {
	Project string
	Ref     string
	Vars    map[string]string
	ID      int64
}

// JobAction records a successful retry or play made through the fake's POST
// endpoints. Action is "retry" or "play". NewJobID is the job the call left
// pending: a new job for a retry or a replay, JobID itself for a play of a
// manual or scheduled job.
type JobAction struct {
	Project  string
	Action   string
	JobID    int64
	NewJobID int64
}

// New starts a fake GitLab and registers its shutdown with t.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{projects: map[string]*Project{}, nextPipID: 1000, nextJobID: 5000}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

// URL is the base URL to give gitlab.New.
func (s *Server) URL() string { return s.srv.URL }

// RequireToken makes the fake answer 401 unless requests carry this token in
// the Private-Token header.
func (s *Server) RequireToken(token string) *Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
	return s
}

// Fail makes every request whose path contains substr answer with status.
func (s *Server) Fail(substr string, status int) *Server {
	return s.addFault(fault{substr: substr, status: status})
}

// FailOnce is like Fail but only for the next matching request.
func (s *Server) FailOnce(substr string, status int) *Server {
	return s.addFault(fault{substr: substr, status: status, once: true})
}

// Delay makes every request whose path contains substr wait d before answering
// (to exercise client timeouts).
func (s *Server) Delay(substr string, d time.Duration) *Server {
	return s.addFault(fault{substr: substr, delay: d})
}

func (s *Server) addFault(f fault) *Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, f)
	return s
}

// Requests returns every request line seen so far ("GET /api/v4/...?query"),
// in order. Use it to assert on what the client sent, including that no secret
// travelled in a URL.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// CreatedPipelines returns the pipelines created via POST so far.
func (s *Server) CreatedPipelines() []CreatedPipeline {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]CreatedPipeline(nil), s.created...)
}

// JobActions returns the successful retries and plays so far, in order.
// Refused attempts are not recorded (Requests shows them).
func (s *Server) JobActions() []JobAction {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]JobAction(nil), s.jobActs...)
}

// Project returns the project registered at path (e.g. "acme/app"), creating
// it if needed.
func (s *Server) Project(path string) *Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.projects[path]; ok {
		return p
	}
	p := &Project{srv: s, path: path, refs: map[string]string{}, tags: map[string]string{}, traces: map[int64]string{}, retried: map[int64]bool{}}
	s.projects[path] = p
	return p
}

// CommitSpec describes a commit to register.
type CommitSpec struct {
	SHA     string
	Message string
	Author  string
	Parents []string
	Paths   []string // files the commit touched
	At      time.Time
}

// PipelineSpec describes a pipeline to register.
type PipelineSpec struct {
	ID        int64
	ProjectID int64
	SHA       string
	Ref       string
	Status    string
	Source    string
	CreatedAt time.Time
}

// MergeRequestSpec describes a merge request to register with
// Project.AddMergeRequest. State is GitLab's ("merged", "opened", "closed");
// an empty State defaults to "merged". WebURL is derived from IID.
type MergeRequestSpec struct {
	IID             int64
	State           string
	SourceBranch    string
	TargetBranch    string
	SHA             string
	MergeCommitSHA  string
	SquashCommitSHA string
	MergedAt        time.Time
	// SourceProjectID and TargetProjectID are the project IDs of the MR's
	// source and target; both zero (unset) reads as a same-project MR. Set
	// them apart to model a merge request from a fork.
	SourceProjectID int64
	TargetProjectID int64
}

type mergeRequest struct {
	spec    MergeRequestSpec
	commits map[string]bool
}

// JobSpec describes a job to register.
type JobSpec struct {
	ID     int64
	Name   string
	Stage  string
	Status string
	// Action marks a manual or delayed job (when: manual / delayed) that has
	// already run: GitLab lets it be played again, as a replay that makes a
	// new job. A job whose Status is "manual" or "scheduled" is an action
	// whether or not this is set.
	Action bool
}

type bridge struct {
	name       string
	downstream *PipelineSpec
}

// Project is one fake project. Builder methods return the project to chain.
type Project struct {
	srv       *Server
	path      string
	commits   []CommitSpec
	refs      map[string]string // branch name -> head SHA
	tags      map[string]string // tag name -> SHA; a separate namespace
	pipelines []PipelineSpec
	mrs       []mergeRequest
	bridges   map[int64][]bridge
	jobs      map[int64][]JobSpec
	retried   map[int64]bool // job IDs superseded by a retry
	traces    map[int64]string
}

// AddCommit registers a commit. A zero At defaults to a time that increases
// with registration order, so later commits are newer.
func (p *Project) AddCommit(c CommitSpec) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	if c.At.IsZero() {
		c.At = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(len(p.commits)) * time.Minute)
	}
	if c.Author == "" {
		c.Author = "Test Author"
	}
	p.commits = append(p.commits, c)
	return p
}

// AddMergeRequest registers a merge request that contains the given commits (by
// SHA), so that GET /repository/commits/:sha/merge_requests lists it for each
// of them. Listing order is registration order, and the fake does not sort by
// merge time, so a client that needs "most recent" must sort for itself.
func (p *Project) AddMergeRequest(m MergeRequestSpec, commits ...string) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	if m.State == "" {
		m.State = "merged"
	}
	set := map[string]bool{}
	for _, c := range commits {
		set[c] = true
	}
	p.mrs = append(p.mrs, mergeRequest{spec: m, commits: set})
	return p
}

// SetRef points a branch name at a commit. Branches and tags (SetTag) are
// separate namespaces, so a branch and a tag may share a name.
func (p *Project) SetRef(name, sha string) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	p.refs[name] = sha
	return p
}

// SetTag points a tag name at a commit, in a namespace separate from
// branches. A tag resolves as a revision like a branch (when a branch and a
// tag share a name, the tag wins, as in git's ref lookup order), but GET
// /repository/branches/:name only ever serves the branch.
func (p *Project) SetTag(name, sha string) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	p.tags[name] = sha
	return p
}

// AddPipeline registers a pipeline.
func (p *Project) AddPipeline(ps PipelineSpec) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	if ps.Source == "" {
		ps.Source = "push"
	}
	p.pipelines = append(p.pipelines, ps)
	return p
}

// AddBridge registers a trigger job named name on pipelineID. downstream may be
// nil for a bridge that has not spawned a pipeline yet.
func (p *Project) AddBridge(pipelineID int64, name string, downstream *PipelineSpec) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	if p.bridges == nil {
		p.bridges = map[int64][]bridge{}
	}
	p.bridges[pipelineID] = append(p.bridges[pipelineID], bridge{name: name, downstream: downstream})
	return p
}

// AddJob registers a job on pipelineID. Status drives the job endpoints:
// "failed", "canceled" and "success" jobs can be retried (POST
// /jobs/:id/retry makes a new pending job with the same name and stage on the
// same pipeline, hides the old one from the pipeline's job list as GitLab
// does, and answers anything else 403 "Job is not retryable"); a "manual" or
// "scheduled" job can be played (POST /jobs/:id/play moves it to pending,
// same ID), and so can a finished, not yet retried job with Action set (a
// replay: a new pending job, as a retry makes); anything else is 400
// "Unplayable Job". The new job of a retry or replay is always pending, a
// simplification: GitLab may create it in another status.
func (p *Project) AddJob(pipelineID int64, j JobSpec) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	if p.jobs == nil {
		p.jobs = map[int64][]JobSpec{}
	}
	p.jobs[pipelineID] = append(p.jobs[pipelineID], j)
	return p
}

// SetTrace sets the log served for jobID.
func (p *Project) SetTrace(jobID int64, log string) *Project {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	p.traces[jobID] = log
	return p
}

// ---- HTTP ----

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.Method+" "+r.URL.RequestURI())
	token := s.token
	var hit *fault
	for i := range s.faults {
		f := s.faults[i]
		if strings.Contains(r.URL.Path, f.substr) {
			hit = &f
			if f.once {
				s.faults = append(s.faults[:i], s.faults[i+1:]...)
			}
			break
		}
	}
	s.mu.Unlock()

	if hit != nil {
		if hit.delay > 0 {
			select {
			case <-time.After(hit.delay):
			case <-r.Context().Done():
				return
			}
		}
		if hit.status != 0 {
			writeJSON(w, hit.status, map[string]string{"message": fmt.Sprintf("%d injected failure", hit.status)})
			return
		}
	}
	if token != "" && r.Header.Get("Private-Token") != token {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "401 Unauthorized"})
		return
	}

	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v4/projects/")
	if !ok {
		notFound(w)
		return
	}
	parts := strings.Split(rest, "/")
	projPath, err := url.PathUnescape(parts[0])
	if err != nil {
		notFound(w)
		return
	}
	s.mu.Lock()
	p := s.projects[projPath]
	s.mu.Unlock()
	if p == nil {
		notFound(w)
		return
	}
	p.serve(w, r, parts[1:])
}

func (p *Project) serve(w http.ResponseWriter, r *http.Request, parts []string) {
	p.srv.mu.Lock()
	defer p.srv.mu.Unlock()
	path := strings.Join(parts, "/")
	switch {
	case r.Method == http.MethodGet && path == "repository/commits":
		p.listCommits(w, r)
	case r.Method == http.MethodGet && len(parts) == 4 && parts[0] == "repository" && parts[1] == "commits" && parts[3] == "merge_requests":
		sha, _ := url.PathUnescape(parts[2])
		c, ok := p.resolve(sha)
		if !ok {
			notFound(w)
			return
		}
		out := make([]any, 0)
		for _, m := range p.mrs {
			if m.commits[c.SHA] {
				out = append(out, mergeRequestJSON(p, m.spec))
			}
		}
		paginate(w, r, out)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "repository" && parts[1] == "branches":
		name, _ := url.PathUnescape(parts[2])
		sha, ok := p.refs[name]
		c, found := p.find(sha)
		if !ok || !found {
			notFound(w)
			return
		}
		writeJSON(w, 200, map[string]any{"name": name, "commit": commitJSON(p, c)})
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "repository" && parts[1] == "commits":
		sha, _ := url.PathUnescape(parts[2])
		if c, ok := p.resolve(sha); ok {
			writeJSON(w, 200, commitJSON(p, c))
			return
		}
		notFound(w)
	case r.Method == http.MethodGet && path == "repository/merge_base":
		refs := r.URL.Query()["refs[]"]
		if len(refs) != 2 {
			writeJSON(w, 400, map[string]string{"message": "refs[] must name two revisions"})
			return
		}
		// Like GitLab (lib/api/repositories.rb): an unknown ref is 400 "Could
		// not find ref(s)"; 404 is reserved for refs with no common history.
		a, okA := p.resolve(refs[0])
		b, okB := p.resolve(refs[1])
		if !okA || !okB {
			var unknown []string
			if !okA {
				unknown = append(unknown, refs[0])
			}
			if !okB {
				unknown = append(unknown, refs[1])
			}
			noun := "ref"
			if len(unknown) > 1 {
				noun = "refs"
			}
			writeJSON(w, 400, map[string]string{"message": "Could not find " + noun + ": " + strings.Join(unknown, ", ")})
			return
		}
		ra, rb := p.reachable(a.SHA), p.reachable(b.SHA)
		for i := len(p.commits) - 1; i >= 0; i-- { // latest registered common ancestor
			if ra[p.commits[i].SHA] && rb[p.commits[i].SHA] {
				writeJSON(w, 200, commitJSON(p, p.commits[i]))
				return
			}
		}
		notFound(w)
	case r.Method == http.MethodGet && path == "merge_requests":
		q := r.URL.Query()
		var out []any
		for _, m := range p.mrs {
			if sb := q.Get("source_branch"); sb != "" && m.spec.SourceBranch != sb {
				continue
			}
			if st := q.Get("state"); st != "" && st != "all" && m.spec.State != st {
				continue
			}
			out = append(out, mergeRequestJSON(p, m.spec))
		}
		paginate(w, r, out)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "merge_requests":
		iid, _ := strconv.ParseInt(parts[1], 10, 64)
		for _, m := range p.mrs {
			if m.spec.IID == iid {
				writeJSON(w, 200, mergeRequestJSON(p, m.spec))
				return
			}
		}
		notFound(w)
	case r.Method == http.MethodGet && path == "pipelines":
		p.listPipelines(w, r)
	case r.Method == http.MethodPost && path == "pipeline":
		p.createPipeline(w, r)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "pipelines" && parts[2] == "bridges":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		var out []any
		for _, b := range p.bridges[id] {
			m := map[string]any{"name": b.name, "pipeline": map[string]any{"id": id}}
			if b.downstream != nil {
				m["downstream_pipeline"] = pipelineJSON(p, *b.downstream)
			}
			out = append(out, m)
		}
		paginate(w, r, out)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "pipelines" && parts[2] == "jobs":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		var out []any
		includeRetried := r.URL.Query().Get("include_retried") == "true"
		for _, j := range p.jobs[id] {
			if p.retried[j.ID] && !includeRetried {
				continue
			}
			out = append(out, jobJSON(id, j))
		}
		paginate(w, r, out)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "jobs" && parts[2] == "retry":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		p.retryJob(w, id)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "jobs" && parts[2] == "play":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		p.playJob(w, id)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "jobs" && parts[2] == "trace":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		t, ok := p.traces[id]
		if !ok {
			notFound(w)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, t)
	default:
		notFound(w)
	}
}

func (p *Project) find(sha string) (CommitSpec, bool) {
	for _, c := range p.commits {
		if c.SHA == sha {
			return c, true
		}
	}
	return CommitSpec{}, false
}

// resolve accepts a SHA, a registered ref, or a unique SHA prefix.
func (p *Project) resolve(rev string) (CommitSpec, bool) {
	if sha, ok := p.tags[rev]; ok { // git looks up refs/tags before refs/heads
		rev = sha
	} else if sha, ok := p.refs[rev]; ok {
		rev = sha
	}
	if c, ok := p.find(rev); ok {
		return c, true
	}
	// Like git, accept an abbreviation of a SHA, in any case, when unique.
	if len(rev) >= 4 {
		var hit CommitSpec
		n := 0
		for _, c := range p.commits {
			if strings.HasPrefix(strings.ToLower(c.SHA), strings.ToLower(rev)) {
				hit, n = c, n+1
			}
		}
		if n == 1 {
			return hit, true
		}
	}
	return CommitSpec{}, false
}

func (p *Project) reachable(rev string) map[string]bool {
	out := map[string]bool{}
	c, ok := p.resolve(rev)
	if !ok {
		return out
	}
	stack := []string{c.SHA}
	for len(stack) > 0 {
		sha := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if out[sha] {
			continue
		}
		cc, ok := p.find(sha)
		if !ok {
			continue
		}
		out[sha] = true
		stack = append(stack, cc.Parents...)
	}
	return out
}

func (p *Project) listCommits(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	refName := q.Get("ref_name")
	var set map[string]bool
	if from, to, isRange := strings.Cut(refName, ".."); isRange {
		if _, ok := p.resolve(to); !ok {
			notFound(w)
			return
		}
		if _, ok := p.resolve(from); !ok {
			notFound(w)
			return
		}
		set = p.reachable(to)
		for sha := range p.reachable(from) {
			delete(set, sha)
		}
	} else {
		if _, ok := p.resolve(refName); !ok {
			notFound(w)
			return
		}
		set = p.reachable(refName)
	}
	filter := q.Get("path")
	var until time.Time
	if u := q.Get("until"); u != "" {
		t, err := time.Parse(time.RFC3339, u)
		if err != nil {
			writeJSON(w, 400, map[string]string{"message": "until is invalid"})
			return
		}
		until = t
	}
	var matched []CommitSpec
	for _, c := range p.commits {
		if !set[c.SHA] || (filter != "" && !touches(c, filter)) || (!until.IsZero() && c.At.After(until)) {
			continue
		}
		matched = append(matched, c)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].At.After(matched[j].At) })
	out := make([]any, 0, len(matched))
	for _, c := range matched {
		out = append(out, commitJSON(p, c))
	}
	paginate(w, r, out)
}

func touches(c CommitSpec, filter string) bool {
	filter = strings.TrimSuffix(filter, "/")
	for _, f := range c.Paths {
		if f == filter || strings.HasPrefix(f, filter+"/") {
			return true
		}
	}
	return false
}

func (p *Project) listPipelines(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var matched []PipelineSpec
	for _, ps := range p.pipelines {
		if (q.Get("sha") != "" && ps.SHA != q.Get("sha")) || (q.Get("ref") != "" && ps.Ref != q.Get("ref")) {
			continue
		}
		matched = append(matched, ps)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].ID > matched[j].ID })
	out := make([]any, 0, len(matched))
	for _, ps := range matched {
		out = append(out, pipelineJSON(p, ps))
	}
	paginate(w, r, out)
}

func (p *Project) createPipeline(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref       string `json:"ref"`
		Variables []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"message": "bad body"})
		return
	}
	head, ok := p.resolve(body.Ref)
	if !ok {
		writeJSON(w, 400, map[string]string{"message": "Reference not found"})
		return
	}
	p.srv.nextPipID++
	ps := PipelineSpec{ID: p.srv.nextPipID, SHA: head.SHA, Ref: body.Ref, Status: "pending", Source: "api", CreatedAt: time.Now().UTC()}
	p.pipelines = append(p.pipelines, ps)
	vars := map[string]string{}
	for _, v := range body.Variables {
		vars[v.Key] = v.Value
	}
	p.srv.created = append(p.srv.created, CreatedPipeline{Project: p.path, Ref: body.Ref, Vars: vars, ID: ps.ID})
	writeJSON(w, 201, pipelineJSON(p, ps))
}

// findJob returns the pipeline and index of job id.
func (p *Project) findJob(id int64) (pipelineID int64, idx int, ok bool) {
	for pid, js := range p.jobs {
		for i, j := range js {
			if j.ID == id {
				return pid, i, true
			}
		}
	}
	return 0, 0, false
}

// retryable mirrors GitLab's Ci::Build#retryable? closely enough: a finished
// job that has not already been retried.
func (p *Project) retryable(j JobSpec) bool {
	switch j.Status {
	case "failed", "canceled", "success":
		return !p.retried[j.ID]
	}
	return false
}

// replace creates the new job a retry (or a replay) makes: a fresh,
// instance-wide ID, same name, stage and pipeline, status pending; the old job
// is marked retried. Real GitLab may create it in another status (a retried
// manual job comes back as manual, for instance); the fake always uses pending.
func (p *Project) replace(pid int64, i int) JobSpec {
	old := p.jobs[pid][i]
	// Job IDs are instance-wide in GitLab: never reuse one registered anywhere.
	for _, proj := range p.srv.projects {
		for _, js := range proj.jobs {
			for _, j := range js {
				p.srv.nextJobID = max(p.srv.nextJobID, j.ID)
			}
		}
	}
	p.srv.nextJobID++
	nj := JobSpec{ID: p.srv.nextJobID, Name: old.Name, Stage: old.Stage, Status: "pending", Action: old.Action}
	p.jobs[pid] = append(p.jobs[pid], nj)
	p.retried[old.ID] = true
	return nj
}

func (p *Project) retryJob(w http.ResponseWriter, id int64) {
	pid, i, ok := p.findJob(id)
	if !ok {
		notFound(w)
		return
	}
	if !p.retryable(p.jobs[pid][i]) {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "403 Forbidden - Job is not retryable"})
		return
	}
	nj := p.replace(pid, i)
	p.srv.jobActs = append(p.srv.jobActs, JobAction{Project: p.path, Action: "retry", JobID: id, NewJobID: nj.ID})
	writeJSON(w, http.StatusCreated, jobJSON(pid, nj))
}

// playJob follows GitLab's playable? (action and manual, scheduled or
// retryable): a manual or scheduled job is enqueued in place; a finished
// action job is replayed, which is a retry and makes a new job.
func (p *Project) playJob(w http.ResponseWriter, id int64) {
	pid, i, ok := p.findJob(id)
	if !ok {
		notFound(w)
		return
	}
	j := p.jobs[pid][i]
	switch {
	case j.Status == "manual" || j.Status == "scheduled":
		p.jobs[pid][i].Status = "pending"
		p.srv.jobActs = append(p.srv.jobActs, JobAction{Project: p.path, Action: "play", JobID: id, NewJobID: id})
		writeJSON(w, http.StatusOK, jobJSON(pid, p.jobs[pid][i]))
	case j.Action && p.retryable(j):
		nj := p.replace(pid, i)
		p.srv.jobActs = append(p.srv.jobActs, JobAction{Project: p.path, Action: "play", JobID: id, NewJobID: nj.ID})
		writeJSON(w, http.StatusOK, jobJSON(pid, nj))
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "400 Bad request - Unplayable Job"})
	}
}

func jobJSON(pipelineID int64, j JobSpec) map[string]any {
	return map[string]any{"id": j.ID, "name": j.Name, "stage": j.Stage, "status": j.Status, "pipeline": map[string]any{"id": pipelineID}}
}

func commitJSON(p *Project, c CommitSpec) map[string]any {
	title, _, _ := strings.Cut(c.Message, "\n")
	parents := c.Parents
	if parents == nil {
		parents = []string{}
	}
	return map[string]any{
		"id": c.SHA, "short_id": c.SHA[:min(8, len(c.SHA))], "title": title, "message": c.Message,
		"author_name": c.Author, "committed_date": c.At.Format(time.RFC3339), "parent_ids": parents,
		"web_url": fmt.Sprintf("https://gitlab.example.com/%s/-/commit/%s", p.path, c.SHA),
	}
}

func mergeRequestJSON(p *Project, m MergeRequestSpec) map[string]any {
	out := map[string]any{
		"iid": m.IID, "state": m.State, "source_branch": m.SourceBranch, "target_branch": m.TargetBranch,
		"sha": m.SHA, "merge_commit_sha": m.MergeCommitSHA, "squash_commit_sha": m.SquashCommitSHA,
		"source_project_id": m.SourceProjectID, "target_project_id": m.TargetProjectID,
		"merged_at": nil,
		"web_url":   fmt.Sprintf("https://gitlab.example.com/%s/-/merge_requests/%d", p.path, m.IID),
	}
	if !m.MergedAt.IsZero() {
		out["merged_at"] = m.MergedAt.Format(time.RFC3339Nano)
	}
	return out
}

func pipelineJSON(p *Project, ps PipelineSpec) map[string]any {
	return map[string]any{
		"id": ps.ID, "project_id": ps.ProjectID, "sha": ps.SHA, "ref": ps.Ref, "status": ps.Status, "source": ps.Source,
		"created_at": ps.CreatedAt.Format(time.RFC3339),
		"web_url":    fmt.Sprintf("https://gitlab.example.com/%s/-/pipelines/%d", p.path, ps.ID),
	}
}

func paginate(w http.ResponseWriter, r *http.Request, items []any) {
	q := r.URL.Query()
	per, _ := strconv.Atoi(q.Get("per_page"))
	if per <= 0 {
		per = DefaultPerPage
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page <= 0 {
		page = 1
	}
	start := min((page-1)*per, len(items))
	end := min(start+per, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(page + 1)
	}
	w.Header().Set("X-Page", strconv.Itoa(page))
	w.Header().Set("X-Per-Page", strconv.Itoa(per))
	w.Header().Set("X-Next-Page", next)
	w.Header().Set("X-Total", strconv.Itoa(len(items)))
	w.Header().Set("X-Total-Pages", strconv.Itoa((len(items)+per-1)/per))
	page1 := items[start:end]
	if page1 == nil {
		page1 = []any{}
	}
	writeJSON(w, 200, page1)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, 404, map[string]string{"message": "404 Not Found"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
