package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// The forge's word on a release's candidate (07-review.md, "The CI wait"):
// the combined status of one commit, read whole, and what it means.

// The answers of a CI read (releases.ci_result, §11).
const (
	ciGreen   = "green"   // every status is a success, the required ones among them
	ciRed     = "red"     // a status is a failure or an error
	ciPending = "pending" // neither yet
	ciError   = "error"   // the forge could not be read
)

// ciAnswer is one CI read: its result, the page that shows it ("" when the
// forge could not be read) and its words ("" for green).
type ciAnswer struct {
	result, url, reason string
}

const (
	// giteaStatusPage is how many statuses a page asks for; a forge may
	// cap it lower.
	giteaStatusPage = 50
	// maxGiteaStatusPages bounds one read of a list that does not end.
	maxGiteaStatusPages = 20
	// maxCIURL bounds the URL a status names for itself.
	maxCIURL = 500
	// maxCIContexts is how many contexts a reason names.
	maxCIContexts = 10
)

// giteaCommitStatus is one status of a commit, and giteaCombinedStatus one
// page of GET /repos/{owner}/{repo}/commits/{ref}/status.
type giteaCommitStatus struct {
	ID        int64  `json:"id"`
	State     string `json:"status"`
	Context   string `json:"context"`
	TargetURL string `json:"target_url"`
}

type giteaCombinedStatus struct {
	State      string              `json:"state"`
	TotalCount int                 `json:"total_count"`
	Statuses   []giteaCommitStatus `json:"statuses"`
}

// giteaCommitCI reads the combined status of commit and judges it. It
// never fails: a forge that cannot be read is the answer ciError. The read
// is GET alone, each call bounded by giteaTimeout, and follows the pages
// until an empty one, for a forge may cap the page size and count only the
// page in total_count.
func (g giteaReader) giteaCommitCI(ctx context.Context, repoURL, commit string, required []string) ciAnswer {
	owner, repo, err := giteaParts(repoURL)
	if err != nil {
		return ciAnswer{result: ciError, reason: "the repository does not name an owner/repository on a forge"}
	}
	name := url.PathEscape(owner) + "/" + url.PathEscape(repo)
	var (
		latest = map[string]giteaCommitStatus{}
		seen   = map[int64]bool{}
		states []string
		count  int
		total  int
	)
	for page := 1; ; page++ {
		if page > maxGiteaStatusPages {
			return g.ciFault(fmt.Sprintf("the forge at %s listed more than %d pages of statuses", g.host, maxGiteaStatusPages))
		}
		got, bad := g.statusPage(ctx, fmt.Sprintf("/api/v1/repos/%s/commits/%s/status?page=%d&limit=%d", name, url.PathEscape(commit), page, giteaStatusPage))
		if bad != nil {
			return *bad
		}
		total = max(total, got.TotalCount)
		if len(got.Statuses) == 0 {
			break
		}
		states = append(states, got.State)
		for _, s := range got.Statuses {
			// The list is newest first. A status seen on an earlier page
			// means a newer one pushed it down since, and that one was not
			// read: nothing is judged on such a list.
			if s.ID != 0 && seen[s.ID] {
				return ciAnswer{result: ciPending, url: g.commitPage(name, commit), reason: "the statuses changed while they were read"}
			}
			seen[s.ID] = true
			count++
			if have, ok := latest[s.Context]; !ok || s.ID > have.ID {
				latest[s.Context] = s
			}
		}
	}
	if count < total {
		return g.ciFault(fmt.Sprintf("the forge at %s listed %d of %d statuses", g.host, count, total))
	}
	a := judgeCI(latest, states, required)
	a.url = g.statusURL(a.url, g.commitPage(name, commit))
	if a.result == ciRed {
		a.reason += " (" + a.url + ")"
	}
	a.reason = g.hide(a.reason)
	return a
}

// statusPage reads one page; the second result is the answer of a read
// that failed. The words of a failure hold nothing that differs between
// two like failures but digits (sameCIFault), so the forge's own message
// is left out.
func (g giteaReader) statusPage(ctx context.Context, path string) (giteaCombinedStatus, *ciAnswer) {
	ctx, cancel := context.WithTimeout(ctx, giteaTimeout)
	defer cancel()
	var page giteaCombinedStatus
	fail := func(what string) (giteaCombinedStatus, *ciAnswer) {
		a := g.ciFault(what)
		return giteaCombinedStatus{}, &a
	}
	status, data, fault := g.do(ctx, path)
	switch {
	case fault != nil && fault.cause == nil:
		return fail(fault.what)
	case fault != nil:
		return fail(fault.what + ": " + faultCause(fault.cause))
	case status == http.StatusUnauthorized, status == http.StatusForbidden, status == http.StatusNotFound:
		return giteaCombinedStatus{}, &ciAnswer{result: ciError, reason: fmt.Sprintf(
			"the forge at %s answered HTTP %d %s; check the machine config's tracker.%s.token: its token may lack the scope read:repository, which a private repository needs",
			g.host, status, http.StatusText(status), g.host)}
	case status != http.StatusOK:
		return fail(strings.TrimSpace(fmt.Sprintf("the forge at %s answered HTTP %d %s", g.host, status, http.StatusText(status))))
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return fail("the forge at " + g.host + " answered with no readable status list")
	}
	return page, nil
}

// ciFault is the answer of a read that failed, naming the key it reads
// with.
func (g giteaReader) ciFault(what string) ciAnswer {
	return ciAnswer{result: ciError, reason: g.hide(what) + fmt.Sprintf("; the read uses the machine config's tracker.%s.token", g.host)}
}

// faultCause words why a request got no answer: the innermost error, for
// the outer ones name addresses and ports that differ each time.
func faultCause(err error) string {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "the request timed out"
	}
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	return oneLine(err.Error(), 200)
}

// hide drops the token from text that is to be stored.
func (g giteaReader) hide(s string) string {
	if g.token == "" {
		return s
	}
	return strings.ReplaceAll(s, g.token, "[token]")
}

// commitPage is the forge's own page of a commit, which shows its statuses.
func (g giteaReader) commitPage(name, commit string) string {
	return g.base + "/" + name + "/commit/" + url.PathEscape(commit)
}

// statusURL is the URL a status names, made absolute (a forge's own runs
// name a path), or page when it names none that can be shown: no http
// address, one with credentials or the token in it, or one too long.
func (g giteaReader) statusURL(target, page string) string {
	base, err := url.Parse(g.base + "/")
	if err != nil || strings.TrimSpace(target) == "" {
		return page
	}
	u, err := base.Parse(strings.TrimSpace(target))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return page
	}
	s := u.String()
	if len(s) > maxCIURL || g.hide(s) != s {
		return page
	}
	return s
}

// judgeCI says what the latest status of each context means, with the
// states the pages gave for the whole. A failure or an error is red,
// whatever else is pending, and its url is the one the status names. Green
// needs a status, every page's state success, no status that is neither a
// success nor skipped, and every required context present as a success.
func judgeCI(latest map[string]giteaCommitStatus, states, required []string) ciAnswer {
	var contexts []string
	for c := range latest {
		contexts = append(contexts, c)
	}
	slices.Sort(contexts)
	var waiting, missing []string
	for _, c := range contexts {
		switch s := latest[c]; s.State {
		case "failure", "error":
			return ciAnswer{result: ciRed, url: s.TargetURL, reason: repoLine(c, maxReleaseSubject) + ": " + s.State}
		case "success", "skipped":
		default:
			waiting = append(waiting, c)
		}
	}
	for _, c := range required {
		if s, ok := latest[c]; !ok {
			missing = append(missing, c)
		} else if s.State != "success" && !slices.Contains(waiting, c) {
			waiting = append(waiting, c)
		}
	}
	var why []string
	if len(latest) == 0 {
		why = append(why, "the forge lists no status for the commit")
	}
	if len(waiting) > 0 {
		why = append(why, "not successful yet: "+contextList(waiting))
	}
	if len(missing) > 0 {
		why = append(why, "required and missing: "+contextList(missing))
	}
	if len(why) == 0 {
		for _, s := range states {
			if s != "success" {
				why = append(why, fmt.Sprintf("the forge's combined state is %q", repoLine(s, 40)))
				break
			}
		}
	}
	if len(why) > 0 {
		return ciAnswer{result: ciPending, reason: strings.Join(why, "; ")}
	}
	return ciAnswer{result: ciGreen}
}

// contextList names the first contexts and counts the rest.
func contextList(contexts []string) string {
	var out []string
	for i, c := range contexts {
		if i == maxCIContexts {
			return strings.Join(out, ", ") + fmt.Sprintf(" and %d more", len(contexts)-i)
		}
		out = append(out, repoLine(c, maxReleaseSubject))
	}
	return strings.Join(out, ", ")
}
