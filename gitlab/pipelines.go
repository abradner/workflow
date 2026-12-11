package gitlab

import (
	"context"
	"sort"
	"time"

	gl "gitlab.com/gitlab-org/api/client-go"
)

// Pipeline is the subset of a GitLab pipeline this package exposes.
type Pipeline struct {
	ID        int64
	ProjectID int64
	SHA       string
	Ref       string
	Status    string
	Source    string
	WebURL    string
	CreatedAt time.Time
}

// Job is the subset of a GitLab job this package exposes.
type Job struct {
	ID     int64
	Name   string
	Stage  string
	Status string
}

func fromInfo(p *gl.PipelineInfo) Pipeline {
	if p == nil {
		return Pipeline{}
	}
	return Pipeline{ID: p.ID, ProjectID: p.ProjectID, SHA: p.SHA, Ref: p.Ref, Status: p.Status, Source: p.Source, WebURL: p.WebURL, CreatedAt: timeOf(p.CreatedAt)}
}

// PipelinesForCommit lists every pipeline GitLab recorded for sha, optionally
// restricted to ref (empty means any), across all pages.
func (c *Client) PipelinesForCommit(ctx context.Context, project, sha, ref string) ([]Pipeline, error) {
	if err := requireArgs("pipelines for commit", project, sha); err != nil {
		return nil, err
	}
	got, err := paginate(c, "pipelines for commit", 0, func(page int64) ([]*gl.PipelineInfo, *gl.Response, error) {
		opt := &gl.ListProjectPipelinesOptions{ListOptions: c.list(page), SHA: ptr(sha)}
		if ref != "" {
			opt.Ref = ptr(ref)
		}
		return c.api.Pipelines.ListProjectPipelines(project, opt, gl.WithContext(ctx))
	})
	if err != nil {
		return nil, err
	}
	out := make([]Pipeline, 0, len(got))
	for _, g := range got {
		out = append(out, fromInfo(g))
	}
	return out, nil
}

// BestPipeline picks the pipeline that best represents "the build of this
// commit". It ignores skipped, canceled, canceling, created and manual
// pipelines (none of them built anything). Of the rest it prefers success
// (newest), else in-flight - running, pending, preparing, waiting for a
// resource (newest), else failed (newest). Newest means latest CreatedAt, ties
// to the higher ID. ok is false when nothing qualifies.
//
// A newer failed retry does not displace an older success: the commit did
// build.
func BestPipeline(ps []Pipeline) (best Pipeline, ok bool) {
	rank := func(status string) int {
		switch status {
		case "success":
			return 3
		case "running", "pending", "preparing", "waiting_for_resource":
			return 2
		case "failed":
			return 1
		}
		return 0
	}
	newer := func(a, b Pipeline) bool { // a newer than b
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.ID > b.ID
	}
	bestRank := 0
	for _, p := range ps {
		r := rank(p.Status)
		if r == 0 {
			continue
		}
		if r > bestRank || (r == bestRank && newer(p, best)) {
			best, bestRank, ok = p, r, true
		}
	}
	return best, ok
}

// Downstream finds the downstream pipeline triggered by the bridge (trigger
// job) named bridgeName in pipelineID. An empty bridgeName matches any bridge
// that has spawned a downstream pipeline. ok is false when no such bridge
// exists or it has not yet created its downstream pipeline.
func (c *Client) Downstream(ctx context.Context, project string, pipelineID int64, bridgeName string) (Pipeline, bool, error) {
	if err := requireArgs("downstream", project); err != nil {
		return Pipeline{}, false, err
	}
	bridges, err := paginate(c, "downstream", 0, func(page int64) ([]*gl.Bridge, *gl.Response, error) {
		return c.api.Jobs.ListPipelineBridges(project, pipelineID, &gl.ListJobsOptions{ListOptions: c.list(page)}, gl.WithContext(ctx))
	})
	if err != nil {
		return Pipeline{}, false, err
	}
	for _, b := range bridges {
		if b.DownstreamPipeline == nil || (bridgeName != "" && b.Name != bridgeName) {
			continue
		}
		return fromInfo(b.DownstreamPipeline), true, nil
	}
	return Pipeline{}, false, nil
}

// Jobs lists the jobs of a pipeline across all pages, ordered by ID.
func (c *Client) Jobs(ctx context.Context, project string, pipelineID int64) ([]Job, error) {
	if err := requireArgs("jobs", project); err != nil {
		return nil, err
	}
	got, err := paginate(c, "jobs", 0, func(page int64) ([]*gl.Job, *gl.Response, error) {
		return c.api.Jobs.ListPipelineJobs(project, pipelineID, &gl.ListJobsOptions{ListOptions: c.list(page)}, gl.WithContext(ctx))
	})
	if err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(got))
	for _, j := range got {
		out = append(out, toJob(j))
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].ID < out[k].ID })
	return out, nil
}

// CreatePipeline starts a new pipeline on ref with the given variables
// (sorted by key, so the request is deterministic).
//
// It is NOT idempotent: every successful call creates another pipeline, and a
// call whose response is lost (timeout, dropped connection) may already have
// created one. Such a failure, and a 5xx, is ErrOutcomeUnknown, not
// ErrTransient (since v0.7.0). Callers wrapping it in an activity must use
// non-retrying activity options and reconcile with PipelinesForCommit instead
// of retrying.
func (c *Client) CreatePipeline(ctx context.Context, project, ref string, vars map[string]string) (Pipeline, error) {
	if err := requireArgs("create pipeline", project, ref); err != nil {
		return Pipeline{}, err
	}
	opt := &gl.CreatePipelineOptions{Ref: ptr(ref)}
	if len(vars) > 0 {
		keys := make([]string, 0, len(vars))
		for k := range vars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		vs := make([]*gl.PipelineVariableOptions, 0, len(keys))
		for _, k := range keys {
			vs = append(vs, &gl.PipelineVariableOptions{Key: ptr(k), Value: ptr(vars[k])})
		}
		opt.Variables = &vs
	}
	ctx, sent := sentTracker(ctx)
	p, resp, err := c.api.Pipelines.CreatePipeline(project, opt, gl.WithContext(ctx))
	if err != nil {
		return Pipeline{}, c.wrapWrite("create pipeline", err, resp, sent())
	}
	return Pipeline{ID: p.ID, ProjectID: p.ProjectID, SHA: p.SHA, Ref: p.Ref, Status: p.Status, Source: string(p.Source), WebURL: p.WebURL, CreatedAt: timeOf(p.CreatedAt)}, nil
}
