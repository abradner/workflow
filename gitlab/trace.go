package gitlab

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	gl "gitlab.com/gitlab-org/api/client-go"
)

const (
	defaultMaxTraceBytes = 1 << 20
	// maxTraceBytesCap bounds the window a caller may ask for, so the buffer
	// arithmetic (twice the window) cannot overflow and a mistaken argument
	// cannot ask for gigabytes of memory.
	maxTraceBytesCap = 64 << 20
)

// ansi matches CSI sequences (colours, cursor movement, erase) and OSC
// sequences, which GitLab job logs are full of.
var ansi = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// sectionMarker matches GitLab's collapsible-section markers, which the runner
// writes as "section_start:<unix-ts>:<name>\r" followed by an erase escape.
var sectionMarker = regexp.MustCompile(`section_(?:start|end):\d+:[^\s\x1b]*\r?`)

// MatchInJobTrace fetches job jobID's log, normalises it (CRLF and lone CR
// become LF, ANSI escapes and GitLab section markers are removed), runs re over
// it and returns ONLY the first capture group of the first match (the whole
// match if re has no groups). ok is false when nothing matches, or when the
// first group did not participate.
//
// History-safety rule: the raw log never leaves this function. It is not
// returned, not included in any error, and not logged. Job logs routinely
// contain secrets, and everything a Temporal activity returns or fails with is
// stored in plaintext event history, so the only thing allowed out is the
// small value the caller's pattern extracts. Write re so its capture group is
// exactly the value you want (an image tag, a version), and nothing wider.
//
// Values of interest (an image tag, a version) are usually printed near the
// END of a log, so the whole body is streamed but only the LAST maxBytes
// (default 1 MiB when 0; negative is an error; values above 64 MiB are
// clamped to 64 MiB) are kept, in a buffer that never exceeds about
// twice that. If anything was discarded, the partial first line of the kept
// window is dropped too, so a match can never be a value cut at the boundary
// (this also discards an escape sequence split at the edge). Consequently a
// single line longer than maxBytes is discarded entirely as a partial line:
// a tag at the end of such a line is not found. Matches earlier
// than the window are not found. Note the whole log is still downloaded:
// memory is bounded, bandwidth is not.
func (c *Client) MatchInJobTrace(ctx context.Context, project string, jobID int64, re *regexp.Regexp, maxBytes int64) (string, bool, error) {
	if err := requireArgs("job trace", project); err != nil {
		return "", false, err
	}
	if re == nil {
		return "", false, fmt.Errorf("gitlab job trace: pattern is required")
	}
	switch {
	case maxBytes < 0:
		return "", false, fmt.Errorf("gitlab job trace: maxBytes must not be negative (got %d)", maxBytes)
	case maxBytes == 0:
		maxBytes = defaultMaxTraceBytes
	case maxBytes > maxTraceBytesCap:
		maxBytes = maxTraceBytesCap
	}
	// Built through client-go for the base URL and path escaping, but sent
	// directly so the body can be streamed into a bounded window.
	req, err := c.api.NewRequest(http.MethodGet, fmt.Sprintf("projects/%s/jobs/%d/trace", gl.PathEscape(project), jobID), nil, nil)
	if err != nil {
		return "", false, c.wrap("job trace", err)
	}
	httpReq := req.Request.WithContext(ctx)
	httpReq.Header.Set(gl.AccessTokenHeaderName, c.token)
	httpReq.Header.Set("Accept", "text/plain")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return "", false, c.wrap("job trace", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", false, c.statusError("job trace", resp.StatusCode, "")
	}
	window, err := tailWindow(resp.Body, maxBytes)
	if err != nil {
		return "", false, c.wrap("job trace", err)
	}
	text := normalise(window)
	m := re.FindStringSubmatch(text)
	if m == nil {
		return "", false, nil
	}
	if len(m) == 1 {
		return m[0], true, nil
	}
	if m[1] == "" && !groupParticipated(re, text) {
		return "", false, nil
	}
	return m[1], true, nil
}

// tailWindow reads r to the end keeping only the last max bytes. If bytes were
// discarded and the window does not begin at a line start, the partial first
// line is dropped.
func tailWindow(r io.Reader, max int64) ([]byte, error) {
	buf := make([]byte, 0, min(2*max, 64<<10))
	chunk := make([]byte, 32<<10)
	var lastDiscarded byte
	discarded := false
	trim := func(keep int64) {
		if int64(len(buf)) <= keep {
			return
		}
		cut := int64(len(buf)) - keep
		lastDiscarded = buf[cut-1]
		discarded = true
		n := copy(buf, buf[cut:])
		buf = buf[:n]
	}
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if int64(len(buf)) > 2*max {
			trim(max)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	trim(max)
	if discarded && lastDiscarded != '\n' && lastDiscarded != '\r' {
		if i := bytes.IndexAny(buf, "\r\n"); i >= 0 {
			buf = buf[i:]
		} else {
			buf = nil
		}
	}
	return buf, nil
}

// normalise strips ANSI escapes and section markers, then turns CRLF and lone
// CR into LF so that (?m)$ anchors behave.
func normalise(b []byte) string {
	s := ansi.ReplaceAllString(string(b), "")
	s = sectionMarker.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// groupParticipated distinguishes "group 1 matched the empty string" from
// "group 1 was not part of the match".
func groupParticipated(re *regexp.Regexp, text string) bool {
	idx := re.FindStringSubmatchIndex(text)
	return idx != nil && len(idx) >= 4 && idx[2] >= 0
}
