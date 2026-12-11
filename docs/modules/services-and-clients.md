# Services and service clients

`internal/services/*`, `internal/serviceclients/*`, and the top-level `filesystem/`,
`gitlab/` and `gitlab/gitlabtest/` packages (exported for reuse by other tools built on this repo). Everything that
talks to the outside world.

Two layers, deliberately separated:

- **Service clients** — thin wrappers over an external CLI or API. Argument
  vectors, HTTP calls, response parsing. Minimal logic.
- **Services** — business logic per capability, depending on a small interface
  the *service* declares, so the real client can be swapped for a fake in tests.

## Service clients

### `serviceclients/op` — 1Password CLI

Shells out to `op`. The official Go SDK targets read-only Secrets Automation and
cannot create arbitrary multi-section Secure Notes, so the CLI stays.

**This package has caused the most production-affecting bugs in the codebase,
and the reason generalises.** Read [OP_CLI_NOTES.md](../OP_CLI_NOTES.md) before
changing it.

The `Runner` interface exists so tests need no real binary:

```go
type Runner interface {
    Run(ctx context.Context, name string, args []string, stdin []byte) (stdout, stderr string, err error)
}
```

Verified CLI behaviour that the code must respect:

- **stdin is read only when it is a pipe.** A shell redirect (`< file`) is
  ignored silently, exit 0. The trailing `-` is documented convention, not the
  trigger. Go's `exec.Cmd` with an `io.Reader` gives the child a pipe, which is
  the case that works — so reproducing an invocation by hand with a redirect
  does *not* reproduce what this code does.
- **The category comes from exactly one place** — the template's `category`
  field *or* `--category`, never both; supplying both is an error. Our templates
  always carry it, so `--category` must not be passed. Adding it looks like
  defensive tidying and breaks a working call.
- **Without `--vault`, items land in the account's personal vault.** We pass no
  `--vault` today, so `sync-1p` writes wherever the operator's default is.
- **Template edit is REPLACE, not merge.** A field omitted from the template is
  deleted. Preserving a field you are not modifying means sending it back
  verbatim; there is no passive option. Built-in fields like `notesPlain`
  survive omission.
- **Not-found is exit 1 with stderr**, not empty output on exit 0.
- **`--vault` is unnecessary when addressing by item ID** — IDs are globally
  unique — but matters for `create`, which has no ID yet.

Templates go over **stdin, not `--template=<file>`**, because they carry every
extracted secret value and a file would mean writing all of them to disk in
cleartext.

#### Why a stub fake is not enough

The original tests asserted only that `CreateItem` produced
`[]string{"item", "create", "-"}`, against a stub returning whatever the test
wanted. That checks output handling but cannot distinguish a working invocation
from a broken one — the stub would have said yes either way.

It cut both ways. An investigation once concluded from hand-testing that this
exact invocation was broken, and a "fix" was written adding `--category` — which
the CLI rejects when the template already carries one. Neither the stub nor the
proposed change would have caught it; only running the real binary the way Go
runs it did.

A fake that answers "yes" to any argument vector cannot catch an
argument-vector bug. `internal/serviceclients/op/optest` therefore models the
observed contract and **refuses what the real binary refuses**, so a wrong argv
fails an ordinary `go test ./...` with no network, no credentials, and nothing
mutated.

There is deliberately **no automated test against a real `op` binary or a live
account** — not in CI, not locally against a throwaway vault. The blast radius
is not worth the coverage. The cost of that choice is that `optest` is only as
good as the observations behind it, which is why `OP_CLI_NOTES.md` records a
version and a date: re-verify by hand when the CLI is upgraded.

### `serviceclients/keycloak` — Keycloak REST API

`net/http` against the admin API. Authenticates with `admin-cli`, caches the
bearer token. Provisioning calls treat **409 Conflict as success**, which is
what makes `setup-keycloak` re-runnable — creating a realm that already exists
is not an error for this tool's purposes.

`Ready()` probes the well-known OIDC configuration endpoint with short timeouts
and returns a bool rather than an error: "not up yet" is an expected state
during polling, not a failure.

### AWS

No hand-written client. `services/awssecrets` uses the AWS SDK v2 directly with
the ambient credential chain, rather than shelling out to the `aws` CLI as the
Ruby original did.

## Services

| Package | Responsibility |
|---|---|
| `awssecrets` | Lists and fetches AWS Secrets Manager secrets for an environment |
| `onepassword` | Builds the per-environment Secure Note payload |
| `keycloaksetup` | Provisions realm, OIDC/SAML clients, groups, seed users |
| `discoversamlcreds` | Fetches realm public key + SAML descriptor; nil on unreachable |
| `templaterendering` | Flattens YAML to dotted keys, substitutes `{{ key }}` placeholders |
| `filesystem` (top-level, exported) | **The only place raw disk I/O happens** |
| `workspaceextractor` | Loads base + source overlay into a `manifest.Workspace` |
| `endpointmapper` | Maps legacy external hostnames onto cluster-local service names |

### `awssecrets`

`ExtractSecrets` filters on `env` and `dev/env`, mirroring the original's CLI
filter, then fetches each value.

**Pagination is explicit.** `ListSecrets` is paginated by the API, and unlike the
`aws` CLI — which paginates transparently — the SDK is not. `NewListSecretsPaginator`
walks every page. Without it an environment with more secrets than fit on one
page silently loses the rest, which looks like success.

Binary payloads are re-encoded to base64 so downstream consumers see the same
string form the CLI-based original produced.

### `onepassword`

Reads, amends and writes back one Secure Note per environment. `Load` returns
the existing item or a fresh one; `Commit` creates or edits accordingly.

**It is an upsert, not a create.** An earlier version built a fresh item and
created it on every run, which replaced the vault item wholesale — destroying
any field a human had added, and churning every field's identity so anything
referencing one by ID broke each time.

Three properties hold it together, and each is load-bearing:

- **`Load` distinguishes "no item" from "the lookup failed".** A miss is
  `(nil, nil)` from the client. Treating a failure as a miss would create a
  *second* item beside the first.
- **`Commit` sends every field back**, including ones this run did not write
  and keys the model does not understand. `op item edit` replaces rather than
  merges, so an omitted field is deleted from the vault.
- **Stale fields are counted, never removed.** A field this tool did not write
  is often deliberate. Only `prune-1p` deletes, via `CommitOptions{Prune: true}`.

`NewFieldID` lives here rather than in `internal/domain` because minting an ID
reads the OS entropy pool — I/O and nondeterminism, both of which `domain` is
documented to be free of. That matters beyond tidiness: transformers call into
the domain model and are documented as safe to call from workflow code, where a
nondeterministic call breaks Temporal replay.

The payload-shaping helpers (`ParseFlatJSONObject`, `Stringify`) moved down to
`internal/transformers` — the transformer pipeline needs them, and transformers
sit below services, so importing upward would invert the layering. Their two
regression-tested subtleties travelled with them: key order is preserved by
decoding token-by-token, and `nil` renders as `""` rather than the literal
`<nil>` that `fmt.Sprint` produces.

### `filesystem` (top-level package)

All disk I/O funnels through here: listing, reading, writing, YAML decode. Kept
in one place so everything else stays pure and testable.

Carries the multi-document YAML limitation described in
[manifest-and-transformers.md](manifest-and-transformers.md).

### `gitlab` and `gitlab/gitlabtest` (top-level packages)

A plain Go GitLab adapter over `gitlab.com/gitlab-org/api/client-go`, exported
for reuse; a consumer wraps its methods in activities. It imports no Temporal.
Operations: commits (single, newest-on-paths, range with path filter),
pipelines for a commit and `BestPipeline` selection, downstream pipeline via
bridges, jobs, `CreatePipeline`, `RetryJob`, `PlayJob`, and `MatchInJobTrace`. Merge-request lookups:
`MergeRequestsForCommit` (all MRs containing a commit, all pages),
`MergeRequestsBySourceBranch` (by branch and state) and `MergeRequestByIID`,
all returning `MergeRequest`; `IsAncestor`, `MergeCommitForCommit` and `CommitBefore` (newest commit on a ref at or before a
time, optionally scoped to paths); `BranchHead` (the commit at a branch's
head, one request; since v0.7.0).

Invariants worth knowing before you change it:

- **Typed errors, scrubbed.** Failures wrap `ErrNotFound` (404),
  `ErrUnauthorized` (401/403) or `ErrTransient` (5xx, 429, timeout, connection;
  for writes see `ErrOutcomeUnknown` below).
  The original client-go error is deliberately *not* wrapped: its
  `ErrorResponse` holds the whole `*http.Response` (and the `Private-Token`
  header), and `url.Error` holds the full URL. Error text carries only the
  operation, status and a scrubbed, truncated server message. Tests assert the
  token never appears.
- **No retries inside.** The client is built with `WithoutRetries`; retry
  policy belongs to the activity options. `CreatePipeline` is not idempotent,
  so its activity must use non-retrying options and reconcile through
  `PipelinesForCommit`. `RetryJob` and `PlayJob` (since v0.7.0) are the same:
  non-idempotent writes, never retried by the client, reconciled through `Jobs`.
- **A write that may have landed is `ErrOutcomeUnknown`, never `ErrTransient`.**
  For `CreatePipeline`, `RetryJob` and `PlayJob`, only a failure that
  positively shows nothing took effect keeps its ordinary classification: a
  429, a context already done when the call starts, a failed dial, a refused
  certificate. Everything else that may have reached GitLab wraps
  `ErrOutcomeUnknown` ("check before sending again"), which deliberately does
  not match `ErrTransient`: a 5xx or 408, a timeout, a dropped connection, the
  caller's context cancelled or expired mid-request (still matching
  `context.Canceled` / `DeadlineExceeded`), a 2xx whose body cannot be
  decoded, and any other error a transport returns. A custom transport
  (`WithHTTPClient`) is classed the same way. **Behaviour change in
  v0.7.0:** `CreatePipeline` used to return `ErrTransient` for these; a caller
  that retried on `errors.Is(err, ErrTransient)` no longer retries them and
  should reconcile instead. **v0.7.1:** the v0.7.0 classification relied on an
  `httptrace` connection hook, so a custom transport that never fired it made a
  delivered write `ErrTransient`, and a 304 was `ErrTransient` too; both are now
  `ErrOutcomeUnknown`. Writes also no longer follow redirects (with the default
  client or a caller's own `CheckRedirect`, which still governs reads): a 3xx
  to a write is `ErrOutcomeUnknown`. In v0.7.0 a followed redirect whose next
  hop failed to dial made a received write look unsent. **Since v0.7.2:** a
  304 to a write is classed by the general 3xx rule (still
  `ErrOutcomeUnknown`), and the message of every 3xx error on a write changes
  from "redirect not followed for a write" to "3xx not followed for a write"
  (match on `errors.Is(err, ErrOutcomeUnknown)` and the `Status` field, never
  on the text). Also a connection reset after the request was read
  is pinned by a test as `ErrOutcomeUnknown`: only a failed *dial* counts as
  unsent.
- **Job refusals are their own kind.** `RetryJob` returns the *new* job GitLab
  creates (a different ID; the old one is hidden from the pipeline's job list).
  `PlayJob` returns the same job for a manual or scheduled job, but a finished
  manual job is replayed as a retry, so it too can return a new ID: always
  track the returned job.
  A job whose state refuses the operation is `ErrNotRetryable` (GitLab 403
  "Job is not retryable") or `ErrNotPlayable` (400 "Unplayable Job"), not
  `ErrUnauthorized`. GitLab uses 403 for both a refused retry and a
  missing permission, so the server message decides; a plain 403 stays
  `ErrUnauthorized`.
- **History-safety of `MatchInJobTrace`.** Job logs contain secrets and
  anything an activity returns or fails with lands in event history, so the
  raw log never leaves the function: only the first capture group (or whole
  match) comes out. Image tags are printed near the end of a log, so the body
  is streamed and only the *last* `maxBytes` are kept (bounded buffer; the
  partial first line is dropped so a match is never a boundary-cut value).
  The log is normalised before matching: ANSI escapes and `section_start/end`
  markers removed, CRLF and lone CR turned into LF. Memory is bounded, the
  download is not.
- **Redirects.** Go forwards `Private-Token` on cross-host redirects, so the
  default client (and a copy of any `WithHTTPClient` client without its own
  `CheckRedirect`) refuses a redirect to another host; the 3xx surfaces as a
  non-sentinel error. Certificate and unsupported-scheme failures are likewise
  non-sentinel, so they are never retried as `ErrTransient`.
- **Bounds and ties.** `CommitsBetween` fails with `ErrTooManyCommits` past
  `WithMaxCommits` (default 500), stopping paging early. `LatestCommitForPaths`
  breaks a committed-time tie by ancestry (one merge-base request on the full
  SHAs it already holds; a merge-base 404 means "not an ancestor"), and tied
  candidates are resolved as a set (drop any that is an ancestor of another,
  then the lexically greater SHA), so the result never depends on path order
  (`CommitBefore` does the same). The page ceiling scales so item bounds are
  reachable at small page sizes.
  `MergeRequestsForCommit` and `MergeRequestsBySourceBranch` share one bound of
  10,000 MRs (`ErrTooManyMergeRequests`). `MergeRequestsBySourceBranch` returns
  only same-project MRs: a fork's MR (differing `SourceProjectID` and
  `TargetProjectID`) is excluded, though it still counts toward the bound.
  Its result is newest first by IID, whatever order GitLab lists in.
- **`IsAncestor`** is the exported ancestry check for callers holding any
  revision (a full or short SHA in any case, a branch or tag name): it resolves
  both first (three requests), so a revision that does not resolve is
  `ErrNotFound`, and a merge-base 404 between two real commits is `false`. The
  package's tie-breaks hold full SHAs of existing commits and skip the resolve.
  GitLab's merge-base answers an unknown ref with 400 ("Could not find ref"),
  and 404 only for refs with no common history, so the fast-forward "on the
  branch" test in `MergeCommitForCommit` resolves the MR head first: a head
  that no longer exists is "not on the branch", not an error.
- **`CommitsBetween` uses the commit list with a `from..to` range**, not the
  compare endpoint, because compare is neither paginated nor path-filterable.
- **`MergeCommitForCommit` leaves branch filtering to the caller.** Among merged
  MRs containing the commit it keeps those targeting `targetBranch` and picks
  the most recently merged (ties, e.g. null `merged_at`, go to the higher IID) and
  returns a `MergeCommit{SHA, Via}`: its merge commit (`Via` "merge"), else its
  squash commit ("squash"), else, for a fast-forward merge where GitLab records
  neither, that same MR's head SHA ("fast-forward") but only if that SHA is on
  the target branch (head or ancestor); with GitLab's rebase-before-fast-forward
  the landed commit is a rebased copy the MR does not identify, which is
  unresolved (`ok=false`). Never a different MR. An empty
  `targetBranch` means any branch: the legacy "first merged MR" behaviour, made
  deterministic. A commit merged into `dev` and later `main` needs the branch.
  The commit-to-MRs endpoint takes no list options in client-go, so paging is
  passed as request options.
- **`CommitBefore`** is `LatestCommitForPaths` with GitLab's `until` bound
  (inclusive, one-second precision): one `per_page=1` query per path, newest
  wins, ties by ancestry, `ErrNotFound` when nothing qualifies.
- **`NewestBuildableCommit`** steps over `[skip ci]` commits via the first
  parent, re-resolving "newest on paths" at each step so a monorepo skips
  straight to the previous relevant commit. It refuses to step over a merge
  (`ErrMergeCommit`), and `ErrNoBuildable` means root reached or `limit`
  exceeded. On error the returned `Commit` is the newest candidate.

`gitlabtest` is an `httptest` fake of exactly the endpoints the client uses
(commits with parents/paths/messages, `from..to` ranges, `until`, merge requests
by commit, branch and IID via `AddMergeRequest`, merge base (400 for an
unknown ref, 404 for unrelated histories, as GitLab does), pipelines, bridges,
jobs, traces, `POST /pipeline`, and since v0.7.0 job retry and play: `failed`,
`canceled` and `success` jobs retry into a new pending job, `manual` and
`scheduled` jobs play to pending, a finished job with `JobSpec.Action` set
replays into a new pending job, anything else gets GitLab's refusal (the new
job is always pending, a simplification), and successes are recorded in
`JobActions`; branch heads, with `SetTag` registering a tag in a namespace
separate from branches, so a branch and a tag may share a name) with `X-Next-Page` pagination and a deliberately
small default page size, plus fault injection (`Fail`, `FailOnce`, `Delay`) and
`RequireToken`. Like git, it resolves a unique SHA prefix of four or more
characters in any case (since v0.5.0), so a consumer test that relied on a
short SHA being unknown must use one that matches no registered commit. Also
since v0.5.0, merge base answers an unknown ref with 400 rather than 404, so a
consumer test that expected a 404 there must now expect the 400 (or register
the commit). Use it for your own consumer's tests rather than writing a second
fake.

### `keycloaksetup`

Provisions the configured realm (`KEYCLOAK_REALM`): an OIDC client and a SAML client, three groups,
three seed users assigned to them. Exports the SAML descriptor as raw XML and
base64.

The realm, client ID, client secret, group names and seed-user email domain
arrive as a `Settings` value built from config (`KEYCLOAK_*`, see
[OPERATIONS.md](../OPERATIONS.md)); nothing deployment-specific is hard-coded.
The three groups map positionally onto the admin, operator and read-only
seed users.

Loads its admin credentials **itself**, inside the activity, rather than
receiving them — see [workflows-and-activities.md](workflows-and-activities.md)
for why that placement is load-bearing rather than incidental.

## Testing pattern

Every service declares the narrow interface it needs and takes it via a
constructor, so tests inject a hand-written fake:

```go
type Client interface {
    CreateItem(ctx context.Context, item map[string]any) (string, error)
}

func New(projectName string, client Client) *Service
func NewWithClient(client Client) *Service   // tests
```

No mocking framework. Go interfaces are structural, so a five-line fake struct
satisfies them with nothing to declare.

The `op` case above is the caveat worth carrying into any new client: a fake
that accepts every input tests only that your code ran, not that it was correct.
Where an external contract is strict, the fake should be strict too.
