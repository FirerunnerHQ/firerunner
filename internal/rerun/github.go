package rerun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/firerunnerhq/firerunner/internal/ghauth"
	"github.com/firerunnerhq/firerunner/internal/jobidentity"
)

// GitHub is the REST API a Watcher uses, with its own HTTP client. With a
// GitHub App it asks, per repository, for an installation token that can do
// no more than this needs: actions write (read the run, re-run its jobs) and
// metadata read. A PAT is used as it is.
type GitHub struct {
	base   string
	pat    string
	app    ghauth.App
	client *http.Client

	mu     sync.Mutex
	tokens map[string]token // by repository
}

type token struct {
	value  string
	expiry time.Time
}

// maxJobPages bounds the listing of one attempt's jobs, 100 a page.
const maxJobPages = 10

// NewGitHub returns a client for the GitHub at rawURL (the tenant's
// organization or repository URL).
func NewGitHub(rawURL, pat string, app ghauth.App) (*GitHub, error) {
	base, err := ghauth.APIBase(rawURL)
	if err != nil {
		return nil, err
	}
	if pat == "" && !app.Valid() {
		return nil, errors.New("re-running jobs needs a PAT or a GitHub App")
	}
	return &GitHub{base: base, pat: pat, app: app, client: &http.Client{Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Run implements API.
func (g *GitHub) Run(ctx context.Context, repo string, runID int64) (Run, error) {
	var r struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		Attempt    int    `json:"run_attempt"`
	}
	err := g.do(ctx, repo, http.MethodGet, fmt.Sprintf("/actions/runs/%d", runID), &r)
	var st statusError
	if errors.As(err, &st) && st.code == http.StatusNotFound {
		return Run{}, fmt.Errorf("%w: %w", ErrGone, err)
	}
	if err != nil {
		return Run{}, err
	}
	if r.Attempt <= 0 {
		return Run{}, errors.New("run has no attempt number")
	}
	return Run{Completed: r.Status == "completed", Conclusion: r.Conclusion, Attempt: r.Attempt}, nil
}

// AttemptJobs implements API. A run with more jobs than it lists is not
// re-run: without them all, it cannot tell whether the run failed on its own.
func (g *GitHub) AttemptJobs(ctx context.Context, repo string, runID int64, attempt int) ([]JobResult, error) {
	var all []JobResult
	for page := 1; page <= maxJobPages; page++ {
		var r struct {
			Total int `json:"total_count"`
			Jobs  []struct {
				ID         int64  `json:"id"`
				Runner     string `json:"runner_name"`
				Conclusion string `json:"conclusion"`
			} `json:"jobs"`
		}
		path := fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", runID, attempt, page)
		if err := g.do(ctx, repo, http.MethodGet, path, &r); err != nil {
			return nil, err
		}
		for _, j := range r.Jobs {
			all = append(all, JobResult{ID: j.ID, Runner: j.Runner, Conclusion: j.Conclusion})
		}
		if len(r.Jobs) == 0 || len(all) >= r.Total {
			return all, nil
		}
	}
	return nil, fmt.Errorf("%w: the run has more than %d jobs", ErrPermanent, maxJobPages*100)
}

// RerunFailedJobs implements API.
func (g *GitHub) RerunFailedJobs(ctx context.Context, repo string, runID int64) error {
	return g.do(ctx, repo, http.MethodPost, fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", runID), nil)
}

// Permitted implements Permitter. A PAT is taken as able: GitHub does not say
// what one may do. An App's installation must grant actions: write; a new
// permission on the App counts only once each installation has accepted it.
func (g *GitHub) Permitted(ctx context.Context) error {
	if g.pat != "" {
		return nil
	}
	signed, err := g.app.JWT.Token(ctx)
	if err != nil {
		return fmt.Errorf("App JWT: %w", err)
	}
	var inst struct {
		Permissions map[string]string `json:"permissions"`
	}
	id := g.app.InstallationID
	err = g.request(ctx, http.MethodGet, fmt.Sprintf("/app/installations/%d", id), signed, nil, &inst)
	var st statusError
	switch {
	case errors.As(err, &st) && st.code == http.StatusUnauthorized:
		g.app.JWT.Refused(signed)
		return err
	case errors.As(err, &st) && st.code == http.StatusNotFound:
		return fmt.Errorf("%w: the App has no installation %d: %w", ErrPermanent, id, err)
	case err != nil:
		return err
	}
	if level := inst.Permissions["actions"]; level != "write" {
		return fmt.Errorf("%w: the App's installation %d grants actions: %q, and a re-run needs write; accept the App's new permissions on the installation (its account's Settings, GitHub Apps)", ErrPermanent, id, level)
	}
	return nil
}

// statusError keeps an unexpected HTTP status, and GitHub's message for it.
type statusError struct {
	method, path string
	code         int
	limited      bool   // a rate limit, not a refusal
	message      string // the body's "message", if any
}

func (e statusError) Error() string {
	if e.message != "" {
		return fmt.Sprintf("GitHub %s %s: HTTP %d: %s", e.method, e.path, e.code, e.message)
	}
	return fmt.Sprintf("GitHub %s %s: HTTP %d", e.method, e.path, e.code)
}

// notPermitted is the start of GitHub's message for an App lacking a
// permission ("Resource not accessible by integration"), as opposed to a
// 403 about the run, such as one too old to re-run.
const notPermitted = "Resource not accessible"

// do calls path, relative to repo's API root, as repo's token. A refusal
// (401, 403 but a rate limit, or a 422 for the token) is ErrPermanent.
func (g *GitHub) do(ctx context.Context, repo, method, path string, out any) error {
	if !jobidentity.ValidRepository(repo) {
		return fmt.Errorf("%w: invalid repository %q", ErrPermanent, repo)
	}
	tok, err := g.token(ctx, repo)
	if err != nil {
		return err
	}
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	err = g.request(ctx, method, "/repos/"+repo+path, tok, body, out)
	var st statusError
	if errors.As(err, &st) && !st.limited && (st.code == http.StatusUnauthorized || st.code == http.StatusForbidden) {
		if st.code == http.StatusUnauthorized || strings.HasPrefix(st.message, notPermitted) {
			return fmt.Errorf("%w: %w; does the App have repository Actions: write, or the PAT the right to re-run?", ErrPermanent, err)
		}
		return fmt.Errorf("%w: %w", ErrPermanent, err)
	}
	return err
}

// token returns repo's credentials, minting and caching an installation
// token for an App.
func (g *GitHub) token(ctx context.Context, repo string) (string, error) {
	if g.pat != "" {
		return g.pat, nil
	}
	repo = strings.ToLower(repo)
	g.mu.Lock()
	defer g.mu.Unlock()
	if t := g.tokens[repo]; t.value != "" && time.Until(t.expiry) > time.Minute {
		return t.value, nil
	}
	signed, err := g.app.JWT.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("App JWT: %w", err)
	}
	_, name, _ := strings.Cut(repo, "/")
	req, _ := json.Marshal(map[string]any{
		"repositories": []string{name},
		"permissions":  map[string]string{"actions": "write", "metadata": "read"},
	})
	var res struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	err = g.request(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", g.app.InstallationID), signed, bytes.NewReader(req), &res)
	var st statusError
	switch {
	case errors.As(err, &st) && st.code == http.StatusUnauthorized:
		g.app.JWT.Refused(signed)
		return "", err
	case errors.As(err, &st) && st.code == http.StatusUnprocessableEntity:
		// GitHub's answer for a repository outside the installation, or a
		// permission the installation lacks.
		return "", fmt.Errorf("%w: GitHub refused a token with actions: write for %s; is the App installed on it, with repository Actions: write accepted? %w", ErrPermanent, repo, err)
	case err != nil:
		return "", err
	}
	if res.Token == "" || !res.ExpiresAt.After(time.Now().Add(time.Minute)) {
		return "", errors.New("invalid installation token response")
	}
	if g.tokens == nil {
		g.tokens = map[string]token{}
	}
	g.tokens[repo] = token{res.Token, res.ExpiresAt}
	return res.Token, nil
}

func (g *GitHub) request(ctx context.Context, method, path, tok string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && !(method == http.MethodPost && resp.StatusCode == http.StatusCreated) {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		limited := resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0"
		return statusError{method, strings.SplitN(path, "?", 2)[0], resp.StatusCode, limited, truncate(e.Message, 200)}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

// truncate bounds a message GitHub sent before it goes into a log line.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}
