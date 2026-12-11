// Package gitlab is a plain Go adapter over the GitLab REST API, built on
// gitlab.com/gitlab-org/api/client-go, for the handful of read-mostly
// operations a CI/CD orchestrator needs: resolve commits (optionally scoped to
// paths in a monorepo), find the pipeline that built a commit, follow it to a
// downstream pipeline, list its jobs, and pull one value out of a job log.
//
// It deliberately imports nothing from Temporal. A consumer wraps these
// methods in its own activities. Three properties exist so that wrapping is
// safe:
//
//   - Errors are typed (ErrNotFound, ErrUnauthorized, ErrTransient, and for
//     writes ErrOutcomeUnknown), so an activity can decide what is retryable
//     with errors.Is, and never has to parse text.
//   - Errors never carry the token, request headers, or a log body. Temporal
//     records failures in durable, readable event history, so anything in an
//     error is stored in plaintext.
//   - The client does not retry. Retry policy belongs to the activity options;
//     two layers of retry multiply, and a retried non-idempotent POST
//     (CreatePipeline, RetryJob, PlayJob) would be wrong.
package gitlab

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	gl "gitlab.com/gitlab-org/api/client-go"
)

// Typed failure classes. Every Client method wraps one of these (check with
// errors.Is) for failures that map onto them; anything else is an ordinary
// error.
var (
	// ErrNotFound is a 404: the project, commit, pipeline or job does not
	// exist, or the token cannot see it (GitLab answers 404 for that too).
	ErrNotFound = errors.New("not found")
	// ErrUnauthorized is a 401 or 403: the token is missing, expired, or lacks
	// scope. Retrying will not help.
	ErrUnauthorized = errors.New("unauthorized")
	// ErrTransient is a 5xx, a 429, a timeout or a connection error: the same
	// request may succeed later. A write (CreatePipeline, RetryJob, PlayJob)
	// reports it only when the request cannot have taken effect: a 429, or a
	// connection that was never made.
	ErrTransient = errors.New("transient failure")
	// ErrOutcomeUnknown is a write (CreatePipeline, RetryJob, PlayJob) that
	// timed out, lost its connection after connecting, or got a 5xx: the
	// request may have taken effect. It deliberately does not match
	// ErrTransient, so a retry policy keyed on ErrTransient does not send it
	// again; check (for example with PipelinesForCommit or Jobs) before
	// sending again.
	ErrOutcomeUnknown = errors.New("outcome unknown: the request may have taken effect; check before sending again")
)

const (
	defaultPerPage    = 100
	defaultMaxCommits = 500
	defaultTimeout    = 30 * time.Second
)

// maxPages bounds a pagination loop so a misbehaving server cannot spin it
// forever. A call with an item limit raises it to reach that limit at the
// configured page size.
var maxPages = 1000

// Client talks to one GitLab instance with one token.
type Client struct {
	api        *gl.Client
	http       *http.Client
	token      string
	perPage    int64
	maxCommits int
}

// Option customises New.
type Option func(*config)

type config struct {
	httpClient *http.Client
	perPage    int64
	maxCommits int
}

// WithHTTPClient replaces the default http.Client (30s timeout). Use it to set
// a timeout, a proxy, or a custom transport. The client is shallow-copied; if
// its CheckRedirect is nil the copy gets the same-host-only guard described on
// New, and a CheckRedirect you set yourself decides for reads (and is then
// yours to keep safe, since Go forwards a Private-Token header across hosts).
// Either way, writes never follow a redirect: the copy's CheckRedirect refuses
// it for them before consulting yours.
//
// A custom transport also affects how a failed write (CreatePipeline,
// RetryJob, PlayJob) is classed. Without an HTTP status, a write is
// ErrTransient only when the error positively shows nothing was sent: a
// *net.OpError with Op "dial", a refused certificate, an unsupported scheme.
// Any other error the transport returns, including one it raises after
// sending, is ErrOutcomeUnknown. A transport that hides a dial failure behind
// its own error type therefore makes an unsent write ErrOutcomeUnknown (safe,
// but it costs a reconcile); one that reports a delivered request as a dial
// failure would make it look retryable, so do not do that.
func WithHTTPClient(h *http.Client) Option { return func(c *config) { c.httpClient = h } }

// WithPerPage sets the page size requested from list endpoints (default 100,
// GitLab's maximum). Mostly useful in tests to force pagination.
func WithPerPage(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.perPage = int64(n)
		}
	}
}

// WithMaxCommits bounds how many commits CommitsBetween may return (default 500).
func WithMaxCommits(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxCommits = n
		}
	}
}

// New builds a Client for the GitLab instance at baseURL (for example
// "https://gitlab.example.com"; the /api/v4 suffix is added for you) using a
// personal, project or group access token. The token is never logged and never
// appears in an error.
//
// Redirects to a different host are refused (the 3xx response surfaces as an
// ordinary error, not ErrTransient): Go forwards custom headers such as
// Private-Token on cross-host redirects, which would hand the token to
// whoever the redirect names. Same-host redirects are followed, except one
// that downgrades https to http.
func New(baseURL, token string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("gitlab: base URL is required")
	}
	if token == "" {
		return nil, errors.New("gitlab: token is required")
	}
	cfg := config{perPage: defaultPerPage, maxCommits: defaultMaxCommits}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.httpClient == nil {
		cfg.httpClient = &http.Client{Timeout: defaultTimeout}
	} else {
		cp := *cfg.httpClient // never mutate the caller's client
		cfg.httpClient = &cp
	}
	follow := cfg.httpClient.CheckRedirect
	if follow == nil {
		follow = sameHostRedirects
	}
	cfg.httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if isWrite(req.Context()) {
			return http.ErrUseLastResponse // see asWrite
		}
		return follow(req, via)
	}
	api, err := gl.NewClient(token,
		gl.WithBaseURL(baseURL),
		gl.WithHTTPClient(cfg.httpClient),
		gl.WithoutRetries(),
	)
	if err != nil {
		// client-go validates the URL; its message does not include the token.
		return nil, fmt.Errorf("gitlab: %s", scrub(err.Error(), token))
	}
	return &Client{api: api, http: cfg.httpClient, token: token, perPage: cfg.perPage, maxCommits: cfg.maxCommits}, nil
}

type writeKey struct{}

// asWrite marks ctx as carrying a non-idempotent write (CreatePipeline,
// RetryJob, PlayJob). The client never follows a redirect for one: the 3xx
// comes back as the answer and wrapWrite reports it as ErrOutcomeUnknown.
// Following would be worse either way: 301/302/303 turn the POST into a GET
// whose answer could decode as a success that never happened, 307/308 send
// the write again to a second URL, and a failure on a later hop (say, a dial
// error) would hide that the first hop was received. Refusing at the source
// needs no per-request bookkeeping and holds for a caller's own
// CheckRedirect, which still governs reads.
func asWrite(ctx context.Context) context.Context { return context.WithValue(ctx, writeKey{}, true) }

func isWrite(ctx context.Context) bool { v, _ := ctx.Value(writeKey{}).(bool); return v }

// sameHostRedirects is the default CheckRedirect: follow same-host redirects
// (up to 10), refuse any that change host, or that downgrade https to http
// (the token would travel in clear text), by returning the 3xx response itself.
func sameHostRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Host != via[0].URL.Host {
		return http.ErrUseLastResponse
	}
	if prev := via[len(via)-1]; prev.URL.Scheme == "https" && req.URL.Scheme != "https" {
		return http.ErrUseLastResponse
	}
	return nil
}

// Error is the concrete type behind the sentinel errors. It carries only the
// operation, the HTTP status and a scrubbed, truncated server message.
type Error struct {
	Op     string
	Status int // 0 for transport failures
	Msg    string
	kind   error
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "gitlab %s", e.Op)
	if e.kind != nil {
		fmt.Fprintf(&b, ": %v", e.kind)
	}
	if e.Status != 0 {
		fmt.Fprintf(&b, " (HTTP %d)", e.Status)
	}
	if e.Msg != "" {
		fmt.Fprintf(&b, ": %s", e.Msg)
	}
	return b.String()
}

// Unwrap exposes the sentinel, so errors.Is(err, ErrNotFound) works.
func (e *Error) Unwrap() error { return e.kind }

var (
	tokenParam = regexp.MustCompile(`(?i)((?:private_token|access_token|job_token|token)=)[^&\s"']*`)
	maxMsgLen  = 200
)

// scrub removes the token (verbatim) and any token-bearing query parameter from
// s, and bounds its length.
func scrub(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	s = tokenParam.ReplaceAllString(s, "${1}[REDACTED]")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxMsgLen {
		s = s[:maxMsgLen] + "..."
	}
	return s
}

// wrap maps a client-go or transport error onto the typed errors. The original
// error is deliberately not wrapped: client-go's ErrorResponse holds the whole
// *http.Response (and through it the request and its Private-Token header),
// and url.Error holds the full request URL including any query string.
func (c *Client) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("gitlab %s: %w", op, context.Canceled)
	}
	if errors.Is(err, gl.ErrNotFound) {
		return &Error{Op: op, Status: http.StatusNotFound, kind: ErrNotFound}
	}
	var er *gl.ErrorResponse
	if errors.As(err, &er) && er.Response != nil {
		return c.statusError(op, er.Response.StatusCode, scrub(er.Message, c.token))
	}
	var ne net.Error
	var ue *url.Error
	var certInvalid x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var tlsVerify *tls.CertificateVerificationError
	if errors.As(err, &certInvalid) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &tlsVerify) {
		// Retrying cannot fix a certificate the client does not trust.
		return &Error{Op: op, Msg: "TLS certificate verification failed"}
	}
	if errors.As(err, &ue) && strings.Contains(ue.Err.Error(), "unsupported protocol scheme") {
		return &Error{Op: op, Msg: "unsupported URL scheme"}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) || errors.As(err, &ue) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		kind := "connection error"
		if errors.Is(err, context.DeadlineExceeded) || (ne != nil && ne.Timeout()) {
			kind = "timeout"
		}
		return &Error{Op: op, kind: ErrTransient, Msg: kind}
	}
	return fmt.Errorf("gitlab %s: %s", op, scrub(err.Error(), c.token))
}

func (c *Client) statusError(op string, status int, msg string) error {
	e := &Error{Op: op, Status: status, Msg: msg}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.kind = ErrUnauthorized
	case status == http.StatusNotFound:
		e.kind = ErrNotFound
	case status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500:
		e.kind = ErrTransient
	}
	return e
}

// wrapWrite is wrap for a non-idempotent write. It reports ErrTransient only
// when the failure positively shows the request did not take effect, and
// ErrOutcomeUnknown for anything else that may have reached the server. It
// does not rely on httptrace hooks, which a custom transport (WithHTTPClient)
// need not fire.
//
//   - a 2xx or 304 whose body could not be read or decoded: ErrOutcomeUnknown
//     (it probably succeeded, but the result is lost; 304 is no answer to a
//     POST at all);
//   - a 429: wrap's ErrTransient (refused before processing);
//   - a 5xx or 408: ErrOutcomeUnknown;
//   - any other 3xx: ErrOutcomeUnknown (writes never follow redirects; see
//     asWrite);
//   - any other status: wrap's answer (GitLab decided; nothing ambiguous);
//   - no status, failed before sending (not a transport error at all, a
//     failed dial, a refused certificate, an unsupported scheme): wrap's
//     answer;
//   - no status otherwise (timeout, cancellation, a dropped connection, any
//     error a custom transport returns): ErrOutcomeUnknown, still matching
//     context.Canceled or context.DeadlineExceeded when that was the cause.
func (c *Client) wrapWrite(op string, err error, resp *gl.Response) error {
	w := c.wrap(op, err)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	var e *Error
	if errors.As(w, &e) && e.Status != 0 {
		status = e.Status
	}
	switch {
	case (status >= 200 && status < 300) || status == http.StatusNotModified:
		return &Error{Op: op, Status: status, Msg: "response could not be read", kind: ErrOutcomeUnknown}
	case status == http.StatusTooManyRequests:
		return w
	case status >= 500 || status == http.StatusRequestTimeout:
		msg := ""
		if e != nil {
			msg = e.Msg
		}
		return &Error{Op: op, Status: status, Msg: msg, kind: ErrOutcomeUnknown}
	case status >= 300 && status < 400:
		return &Error{Op: op, Status: status, Msg: "redirect not followed for a write", kind: ErrOutcomeUnknown}
	case status != 0, failedBeforeSending(err):
		return w
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return fmt.Errorf("gitlab %s: %w (%w)", op, ErrOutcomeUnknown, cause)
		}
	}
	msg := "request failed after it may have been sent"
	if e != nil && e.Msg != "" {
		msg = e.Msg
	}
	return &Error{Op: op, Msg: msg, kind: ErrOutcomeUnknown}
}

// failedBeforeSending reports whether err positively shows that no part of
// the request reached the server: an error from before the HTTP client ran
// (every http.Client error is a *url.Error; a context already done when the
// call starts is refused by client-go before that), a failed dial, a
// certificate the client refused during the handshake, or an unsupported URL
// scheme.
func failedBeforeSending(err error) bool {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return true
	}
	var oe *net.OpError
	var certInvalid x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var tlsVerify *tls.CertificateVerificationError
	return (errors.As(err, &oe) && oe.Op == "dial") ||
		errors.As(err, &certInvalid) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &tlsVerify) ||
		strings.Contains(ue.Err.Error(), "unsupported protocol scheme")
}

// paginate drains an offset-paginated endpoint by following X-Next-Page. A
// limit > 0 stops as soon as more than limit items have been fetched, with
// errBound.
// errBound is returned by paginate when more than limit items were fetched.
var errBound = errors.New("bound exceeded")

func paginate[T any](c *Client, op string, limit int, fetch func(page int64) ([]T, *gl.Response, error)) ([]T, error) {
	var all []T
	page := int64(1)
	pages := maxPages
	if limit > 0 && c.perPage > 0 {
		if need := int((int64(limit)+c.perPage-1)/c.perPage) + 1; need > pages {
			pages = need
		}
	}
	for i := 0; i < pages; i++ {
		items, resp, err := fetch(page)
		if err != nil {
			return nil, c.wrap(op, err)
		}
		all = append(all, items...)
		if limit > 0 && len(all) > limit {
			return nil, errBound
		}
		if resp == nil || resp.NextPage == 0 || resp.NextPage <= page {
			return all, nil
		}
		page = resp.NextPage
	}
	return nil, fmt.Errorf("gitlab %s: more than %d pages", op, pages)
}

func (c *Client) list(page int64) gl.ListOptions {
	return gl.ListOptions{Page: page, PerPage: c.perPage}
}

func requireArgs(op string, args ...string) error {
	for _, a := range args {
		if strings.TrimSpace(a) == "" {
			return fmt.Errorf("gitlab %s: project and revision arguments must be non-empty", op)
		}
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

func timeOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
