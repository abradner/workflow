package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"time"

	gl "gitlab.com/gitlab-org/api/client-go"
)

// Commit is the subset of a GitLab commit this package exposes.
type Commit struct {
	SHA         string
	Title       string
	Message     string
	AuthorName  string
	CommittedAt time.Time
	ParentIDs   []string
	WebURL      string
}

// IsMerge reports whether the commit has more than one parent.
func (c Commit) IsMerge() bool { return len(c.ParentIDs) > 1 }

func toCommit(c *gl.Commit) Commit {
	if c == nil {
		return Commit{}
	}
	return Commit{
		SHA:         c.ID,
		Title:       c.Title,
		Message:     c.Message,
		AuthorName:  c.AuthorName,
		CommittedAt: timeOf(c.CommittedDate),
		ParentIDs:   append([]string(nil), c.ParentIDs...),
		WebURL:      c.WebURL,
	}
}

// Commit fetches one commit by SHA (or any revision GitLab resolves).
func (c *Client) Commit(ctx context.Context, project, sha string) (Commit, error) {
	if err := requireArgs("commit", project, sha); err != nil {
		return Commit{}, err
	}
	got, _, err := c.api.Commits.GetCommit(project, sha, nil, gl.WithContext(ctx))
	if err != nil {
		return Commit{}, c.wrap("commit", err)
	}
	return toCommit(got), nil
}

// LatestCommitForPaths returns the newest commit on ref that touched any of
// paths (newest by committed time across the paths). Candidates tied on the
// newest time are resolved as a set: any that is an ancestor of another is
// dropped (merge-base API), then the lexically greatest SHA wins, so the answer
// does not depend on path order. With no paths it returns ref's head. ErrNotFound if no commit
// qualifies.
func (c *Client) LatestCommitForPaths(ctx context.Context, project, ref string, paths []string) (Commit, error) {
	if err := requireArgs("latest commit", project, ref); err != nil {
		return Commit{}, err
	}
	queries := paths
	if len(queries) == 0 {
		queries = []string{""}
	}
	var cands []Commit
	for _, p := range queries {
		opt := &gl.ListCommitsOptions{ListOptions: gl.ListOptions{Page: 1, PerPage: 1}, RefName: ptr(ref)}
		if p != "" {
			opt.Path = ptr(p)
		}
		got, _, err := c.api.Commits.ListCommits(project, opt, gl.WithContext(ctx))
		if err != nil {
			return Commit{}, c.wrap("latest commit", err)
		}
		if len(got) > 0 {
			cands = append(cands, toCommit(got[0]))
		}
	}
	if len(cands) == 0 {
		return Commit{}, &Error{Op: "latest commit", Status: 404, Msg: "no commits on ref for the given paths", kind: ErrNotFound}
	}
	return c.newest(ctx, project, cands)
}

// newest picks the newest of cands (non-empty): those sharing the latest
// committed time form the tied set; any member that is an ancestor of another
// member is dropped (per the merge-base API), and the lexically greatest SHA
// of the rest wins. Working on the whole set, not pairwise, makes the result
// independent of candidate (path) order.
func (c *Client) newest(ctx context.Context, project string, cands []Commit) (Commit, error) {
	latest := cands[0].CommittedAt
	for _, cm := range cands {
		if cm.CommittedAt.After(latest) {
			latest = cm.CommittedAt
		}
	}
	var tied []Commit
	seen := map[string]bool{}
	for _, cm := range cands {
		if cm.CommittedAt.Equal(latest) && !seen[cm.SHA] {
			seen[cm.SHA] = true
			tied = append(tied, cm)
		}
	}
	best := tied[0]
	if len(tied) > 1 {
		var tips []Commit
		for i, a := range tied {
			covered := false
			for j, b := range tied {
				if i == j {
					continue
				}
				anc, err := c.isAncestorSHA(ctx, project, a.SHA, b.SHA)
				if err != nil {
					return Commit{}, err
				}
				if anc {
					covered = true
					break
				}
			}
			if !covered {
				tips = append(tips, a)
			}
		}
		if len(tips) == 0 { // cannot happen in a DAG; stay deterministic anyway
			tips = tied
		}
		best = tips[0]
		for _, cm := range tips[1:] {
			if cm.SHA > best.SHA {
				best = cm
			}
		}
	}
	return best, nil
}

// CommitsBetween returns the commits reachable from to but not from, newest
// first, across all pages. With paths it keeps only commits touching any of
// them (one query per path, merged and de-duplicated by SHA). Merge commits
// are dropped unless includeMerges.
//
// It queries the commit list with the revision range "from..to" rather than
// the compare endpoint: compare is neither paginated nor path-filterable and
// truncates large ranges silently. The result is bounded by the client's
// WithMaxCommits (default 500): a larger range fails with ErrTooManyCommits,
// because the result crosses activity boundaries and must stay small.
func (c *Client) CommitsBetween(ctx context.Context, project, from, to string, paths []string, includeMerges bool) ([]Commit, error) {
	if err := requireArgs("commits between", project, from, to); err != nil {
		return nil, err
	}
	rng := from + ".." + to
	queries := paths
	if len(queries) == 0 {
		queries = []string{""}
	}
	seen := map[string]bool{}
	var out []Commit
	for _, p := range queries {
		got, err := paginate(c, "commits between", c.maxCommits, func(page int64) ([]*gl.Commit, *gl.Response, error) {
			opt := &gl.ListCommitsOptions{ListOptions: c.list(page), RefName: ptr(rng)}
			if p != "" {
				opt.Path = ptr(p)
			}
			return c.api.Commits.ListCommits(project, opt, gl.WithContext(ctx))
		})
		if errors.Is(err, errBound) {
			return nil, fmt.Errorf("gitlab commits between: %w (more than %d; raise it with WithMaxCommits)", ErrTooManyCommits, c.maxCommits)
		}
		if err != nil {
			return nil, err
		}
		for _, g := range got {
			cm := toCommit(g)
			if seen[cm.SHA] || (!includeMerges && cm.IsMerge()) {
				continue
			}
			seen[cm.SHA] = true
			out = append(out, cm)
			if len(out) > c.maxCommits {
				return nil, fmt.Errorf("gitlab commits between: %w (more than %d; raise it with WithMaxCommits)", ErrTooManyCommits, c.maxCommits)
			}
		}
	}
	if len(queries) > 1 {
		sort.SliceStable(out, func(i, j int) bool { return out[i].CommittedAt.After(out[j].CommittedAt) })
	}
	return out, nil
}

// IsAncestor reports whether ancestor is an ancestor of (or the same commit
// as) descendant. Both arguments may be anything GitLab resolves to a commit (a
// full or short SHA in any case, a branch or tag name); they are resolved to
// full SHAs first, and the answer is whether the merge base of the two is the
// resolved ancestor. A revision that does not resolve is ErrNotFound. Once
// both exist, a 404 from the merge-base API means unrelated histories, which
// is false, not a failure (GitLab answers an unknown ref there with a 400,
// which is why both are resolved first). It costs three requests; the
// package's tie-breaks hold existing full SHAs and use isAncestorSHA (one).
func (c *Client) IsAncestor(ctx context.Context, project, ancestor, descendant string) (bool, error) {
	if err := requireArgs("is ancestor", project, ancestor, descendant); err != nil {
		return false, err
	}
	a, err := c.Commit(ctx, project, ancestor)
	if err != nil {
		return false, err
	}
	d, err := c.Commit(ctx, project, descendant)
	if err != nil {
		return false, err
	}
	return c.isAncestorSHA(ctx, project, a.SHA, d.SHA)
}

// isAncestorSHA reports whether a is an ancestor of (or equal to) b, where both
// are full SHAs of commits that exist, as GitLab returns them, via the
// merge-base API alone. A 404 means the two share no history: "not an
// ancestor", not a failure. An unknown ref is GitLab's 400 ("Could not find
// ref"), an error here, so callers holding a SHA that may be gone resolve it
// first (see onBranch).
func (c *Client) isAncestorSHA(ctx context.Context, project, a, b string) (bool, error) {
	mb, resp, err := c.api.Repositories.MergeBase(project, &gl.MergeBaseOptions{Ref: &[]string{a, b}}, gl.WithContext(ctx))
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, c.wrap("merge base", err)
	}
	return mb != nil && mb.ID == a, nil
}

var skipCIPattern = regexp.MustCompile(`(?i)\[(?:skip ci|ci skip)\]`)

// SkipCI reports whether a commit message carries a [skip ci] or [ci skip]
// marker, case-insensitively, anywhere in the message (subject or body), which
// is GitLab's own rule for not creating a pipeline.
func SkipCI(message string) bool { return skipCIPattern.MatchString(message) }

var (
	// ErrTooManyCommits is returned by CommitsBetween when the range holds more
	// than the configured bound (WithMaxCommits).
	ErrTooManyCommits = errors.New("too many commits in range")
	// ErrMergeCommit is returned by NewestBuildableCommit when the walk would
	// have to step over a merge commit. A merge has no single "previous
	// commit", so guessing a side would hide history; the caller decides.
	ErrMergeCommit = errors.New("refusing to step over a merge commit")
	// ErrNoBuildable is returned by NewestBuildableCommit when the walk runs
	// out of history or exceeds its limit without finding a non-skip commit.
	ErrNoBuildable = errors.New("no buildable commit found")
)

const defaultWalkLimit = 50

// NewestBuildableCommit finds the commit a pipeline would actually have been
// created for. It starts at the newest commit on ref touching paths (ref's
// head when paths is empty); if that commit is SkipCI it steps to its first
// parent and re-resolves "newest commit touching paths" from there, so in a
// monorepo it hops straight to the previous commit that mattered to these
// paths rather than to an unrelated parent. It stops at the first commit that
// is not SkipCI. limit bounds how many skip commits are stepped over (<= 0
// means 50).
//
// On any error the returned Commit is the starting (newest) candidate, so a
// caller can fall back to it. A merge commit among the skipped ones is refused
// with ErrMergeCommit; running out of history or hitting limit is
// ErrNoBuildable; a parent that cannot be read surfaces its own error
// (typically ErrNotFound).
func (c *Client) NewestBuildableCommit(ctx context.Context, project, ref string, paths []string, limit int) (Commit, error) {
	if limit <= 0 {
		limit = defaultWalkLimit
	}
	head, err := c.LatestCommitForPaths(ctx, project, ref, paths)
	if err != nil {
		return Commit{}, err
	}
	cur := head
	for stepped := 0; SkipCI(cur.Message); stepped++ {
		if cur.IsMerge() {
			return head, fmt.Errorf("gitlab newest buildable commit: %w at %s", ErrMergeCommit, short(cur.SHA))
		}
		if len(cur.ParentIDs) == 0 {
			return head, fmt.Errorf("gitlab newest buildable commit: %w: reached the root commit", ErrNoBuildable)
		}
		if stepped >= limit {
			return head, fmt.Errorf("gitlab newest buildable commit: %w: more than %d skipped commits", ErrNoBuildable, limit)
		}
		parent := cur.ParentIDs[0]
		if len(paths) == 0 {
			cur, err = c.Commit(ctx, project, parent)
		} else {
			cur, err = c.LatestCommitForPaths(ctx, project, parent, paths)
		}
		if err != nil {
			return head, err
		}
	}
	return cur, nil
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
