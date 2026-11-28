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
		Status  string `json:"status"`
		Attempt int    `json:"run_attempt"`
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
	return Run{Completed: r.Status == "completed", Attempt: r.Attempt}, nil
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
				Conclusion string `json:"conclusion"`
			} `json:"jobs"`
		}
		path := fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", runID, attempt, page)
		if err := g.do(ctx, repo, http.MethodGet, path, &r); err != nil {
			return nil, err
		}
		for _, j := range r.Jobs {
			all = append(all, JobResult{ID: j.ID, Failed: j.Conclusion == "failure"})
		}
		if len(r.Jobs) == 0 || len(all) >= r.Total {
			return all, nil
		}
	}
	return nil, fmt.Errorf("%w: the run has more than %d jobs", ErrPermanent, maxJobPages*100)
}

// RerunJob implements API.
func (g *GitHub) RerunJob(ctx context.Context, repo string, jobID int64) error {
	return g.do(ctx, repo, http.MethodPost, fmt.Sprintf("/actions/jobs/%d/rerun", jobID), nil)
}

// RerunFailedJobs implements API.
func (g *GitHub) RerunFailedJobs(ctx context.Context, repo string, runID int64) error {
	return g.do(ctx, repo, http.MethodPost, fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", runID), nil)
}

// statusError keeps an unexpected HTTP status.
type statusError struct {
	method, path string
	code         int
	limited      bool // a rate limit, not a refusal
}

func (e statusError) Error() string {
	return fmt.Sprintf("GitHub %s %s: HTTP %d", e.method, e.path, e.code)
}

// do calls path, relative to repo's API root, as repo's token. A refusal of
// the credentials (401, 403, or a 422 for the token) is ErrPermanent.
func (g *GitHub) do(ctx context.Context, repo, method, path string, out any) error {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.ContainsAny(name, "/?#") {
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
		return fmt.Errorf("%w: %w; does the App have repository Actions: write, or the PAT the right to re-run?", ErrPermanent, err)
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
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		limited := resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0"
		return statusError{method, strings.SplitN(path, "?", 2)[0], resp.StatusCode, limited}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}
