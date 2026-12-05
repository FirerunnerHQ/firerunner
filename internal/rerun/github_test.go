package rerun

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/firerunnerhq/firerunner/internal/ghauth"
)

// fakeGitHub serves the endpoints GitHub uses, recording each request.
type fakeGitHub struct {
	mu       sync.Mutex
	requests []string // "METHOD path?query"
	tokenReq []map[string]any
	status   map[string]int    // path → status to answer instead
	headers  map[string]string // set on a non-2xx answer
	message  string            // the body's message on a non-2xx answer
	jobs     int               // the attempt's job count
	actions  string            // the installation's actions permission
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	code := f.status[r.URL.Path]
	headers, jobs, message, actions := f.headers, f.jobs, f.message, f.actions
	if r.URL.Path == "/app/installations/42/access_tokens" {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.tokenReq = append(f.tokenReq, body)
	}
	f.mu.Unlock()
	if code != 0 {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		if message != "" {
			_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
		}
		return
	}
	switch {
	case r.URL.Path == "/app/installations/42" && r.Method == http.MethodGet:
		perms := map[string]string{"metadata": "read"}
		if actions != "" {
			perms["actions"] = actions
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "permissions": perms})
	case r.URL.Path == "/app/installations/42/access_tokens":
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"ghs_t","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
	case r.URL.Path == "/repos/acme/app/actions/runs/100":
		fmt.Fprint(w, `{"status":"completed","conclusion":"failure","run_attempt":2}`)
	case r.URL.Path == "/repos/acme/app/actions/runs/100/attempts/2/jobs":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var out []map[string]any
		for i := (page - 1) * 100; i < min(page*100, jobs); i++ {
			c := "success"
			if i%2 == 0 {
				c = "failure"
			}
			out = append(out, map[string]any{"id": i + 1, "conclusion": c, "runner_name": fmt.Sprintf("r%d", i+1)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": jobs, "jobs": out})
	case r.Method == http.MethodPost:
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeGitHub) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func testClient(t *testing.T, pat string) (*GitHub, *fakeGitHub) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGitHub{jobs: 3}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	g, err := NewGitHub("https://github.com/acme", pat, ghauth.App{InstallationID: 42, JWT: ghauth.NewJWT("Iv1.x", ghauth.KeySigner{Key: key})})
	if err != nil {
		t.Fatal(err)
	}
	g.base, g.client = srv.URL, srv.Client()
	return g, f
}

// Permitted reads the installation's permissions as the App: only actions
// write passes. A permission the installation has not accepted, or no
// installation, is permanent; a server error is not; a PAT asks nothing.
func TestGitHubPermitted(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		actions   string
		status    int
		permanent bool
		ok        bool
	}{
		{name: "write", actions: "write", ok: true},
		{name: "read", actions: "read", permanent: true},
		{name: "none", permanent: true},
		{name: "no installation", status: http.StatusNotFound, permanent: true},
		{name: "server error", status: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := testClient(t, "")
			f.actions = tc.actions
			if tc.status != 0 {
				f.status = map[string]int{"/app/installations/42": tc.status}
			}
			err := g.Permitted(ctx)
			if (err == nil) != tc.ok || errors.Is(err, ErrPermanent) != tc.permanent {
				t.Fatalf("Permitted() = %v; want ok %v, permanent %v", err, tc.ok, tc.permanent)
			}
			if tc.name == "read" && !strings.Contains(err.Error(), "accept the App's new permissions") {
				t.Fatalf("Permitted() = %v; want it to say what to do", err)
			}
			if got := f.seen(); !slices.Equal(got, []string{"GET /app/installations/42"}) {
				t.Fatalf("requests %q", got)
			}
		})
	}
	g, f := testClient(t, "ghp_x")
	if err := g.Permitted(ctx); err != nil || len(f.seen()) != 0 {
		t.Fatalf("with a PAT: Permitted() = %v after %q; want nil and no request", err, f.seen())
	}
}

// An App's token is scoped to the one repository, with actions write and
// metadata read only, and is reused.
func TestGitHubTokenIsScopedAndCached(t *testing.T) {
	g, f := testClient(t, "")
	ctx := context.Background()
	run, err := g.Run(ctx, "acme/app", 100)
	if err != nil || run != (Run{Completed: true, Conclusion: "failure", Attempt: 2}) {
		t.Fatalf("Run = %+v, %v", run, err)
	}
	if err := g.RerunFailedJobs(ctx, "acme/app", 100); err != nil {
		t.Fatal(err)
	}
	if len(f.tokenReq) != 1 {
		t.Fatalf("%d token requests, want 1 (cached)", len(f.tokenReq))
	}
	got, _ := json.Marshal(f.tokenReq[0])
	if want := `{"permissions":{"actions":"write","metadata":"read"},"repositories":["app"]}`; string(got) != want {
		t.Fatalf("token request %s, want %s", got, want)
	}
	want := []string{
		"POST /app/installations/42/access_tokens",
		"GET /repos/acme/app/actions/runs/100",
		"POST /repos/acme/app/actions/runs/100/rerun-failed-jobs",
	}
	if got := f.seen(); !slices.Equal(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
}

// A PAT is used as it is: no token is minted.
func TestGitHubPAT(t *testing.T) {
	g, f := testClient(t, "ghp_x")
	if err := g.RerunFailedJobs(context.Background(), "acme/app", 100); err != nil {
		t.Fatal(err)
	}
	if got, want := f.seen(), []string{"POST /repos/acme/app/actions/runs/100/rerun-failed-jobs"}; !slices.Equal(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
}

// An attempt's jobs are listed page by page, up to their total; a run with
// more than the client will list is not re-run.
func TestGitHubAttemptJobs(t *testing.T) {
	g, f := testClient(t, "ghp_x")
	f.jobs = 150
	jobs, err := g.AttemptJobs(context.Background(), "acme/app", 100, 2)
	if err != nil || len(jobs) != 150 || jobs[0] != (JobResult{ID: 1, Runner: "r1", Conclusion: "failure"}) || jobs[149] != (JobResult{ID: 150, Runner: "r150", Conclusion: "success"}) {
		t.Fatalf("AttemptJobs = %d jobs (%v...), %v", len(jobs), jobs[:min(2, len(jobs))], err)
	}
	if n := len(f.seen()); n != 2 {
		t.Fatalf("%d pages read, want 2", n)
	}
	f.jobs = maxJobPages*100 + 1
	if _, err := g.AttemptJobs(context.Background(), "acme/app", 100, 2); !errors.Is(err, ErrPermanent) {
		t.Fatalf("too many jobs: err %v, want ErrPermanent", err)
	}
}

// How each answer GitHub can give maps onto the Watcher's errors.
func TestGitHubErrors(t *testing.T) {
	for _, c := range []struct {
		name      string
		path      string
		code      int
		headers   map[string]string
		pat       string
		call      func(*GitHub) error
		permanent bool
		gone      bool
		hint      bool   // the error asks about Actions: write
		message   string // GitHub's
	}{
		{"run not found", "/repos/acme/app/actions/runs/100", 404, nil, "p", runCall, false, true, false, ""},
		{"run forbidden for the App", "/repos/acme/app/actions/runs/100", 403, nil, "p", runCall, true, false, true, "Resource not accessible by integration"},
		{"re-run forbidden", "/repos/acme/app/actions/runs/100/rerun-failed-jobs", 403, nil, "p", rerunCall, true, false, true, "Resource not accessible by integration"},
		{"re-run forbidden for the run itself", "/repos/acme/app/actions/runs/100/rerun-failed-jobs", 403, nil, "p", rerunCall, true, false, false, "Unable to retry this workflow run because it was created over a month ago"},
		{"re-run unauthorized", "/repos/acme/app/actions/runs/100/rerun-failed-jobs", 401, nil, "p", rerunCall, true, false, true, ""},
		{"rate limited", "/repos/acme/app/actions/runs/100/rerun-failed-jobs", 403, map[string]string{"X-RateLimit-Remaining": "0"}, "p", rerunCall, false, false, false, ""},
		{"secondary rate limit", "/repos/acme/app/actions/runs/100/rerun-failed-jobs", 403, map[string]string{"Retry-After": "60"}, "p", rerunCall, false, false, false, ""},
		{"server error", "/repos/acme/app/actions/runs/100/rerun-failed-jobs", 502, nil, "p", rerunCall, false, false, false, ""},
		{"token refused for the repository", "/app/installations/42/access_tokens", 422, nil, "", rerunCall, true, false, true, ""},
		{"token server error", "/app/installations/42/access_tokens", 500, nil, "", rerunCall, false, false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, f := testClient(t, c.pat)
			f.status, f.headers, f.message = map[string]int{c.path: c.code}, c.headers, c.message
			err := c.call(g)
			if err == nil || errors.Is(err, ErrPermanent) != c.permanent || errors.Is(err, ErrGone) != c.gone {
				t.Fatalf("err %v; want permanent %v, gone %v", err, c.permanent, c.gone)
			}
			if got := strings.Contains(err.Error(), "Actions: write"); got != c.hint {
				t.Fatalf("err %v; want the permission hint %v", err, c.hint)
			}
			if !strings.Contains(err.Error(), c.message) {
				t.Fatalf("err %v does not carry GitHub's message %q", err, c.message)
			}
		})
	}
}

// A message cut to length stays valid UTF-8.
func TestTruncateKeepsUTF8(t *testing.T) {
	got := truncate(strings.Repeat("a", 199)+"é", 200)
	if !utf8.ValidString(got) || got != strings.Repeat("a", 199)+"..." {
		t.Fatalf("truncate = %q", got)
	}
}

func runCall(g *GitHub) error {
	_, err := g.Run(context.Background(), "acme/app", 100)
	return err
}

func rerunCall(g *GitHub) error { return g.RerunFailedJobs(context.Background(), "acme/app", 100) }

// A malformed repository never reaches GitHub, and the client needs some
// credentials.
func TestGitHubRejects(t *testing.T) {
	g, f := testClient(t, "p")
	for _, r := range []string{"acme", "/app", "acme/", "acme/app/x", "acme/app?x", "acme/..", "ac#me/app"} {
		if err := g.RerunFailedJobs(context.Background(), r, 100); !errors.Is(err, ErrPermanent) {
			t.Errorf("repository %q: err %v, want ErrPermanent", r, err)
		}
	}
	if n := len(f.seen()); n != 0 {
		t.Fatalf("%d requests, want none", n)
	}
	if _, err := NewGitHub("https://github.com/acme", "", ghauth.App{}); err == nil {
		t.Fatal("NewGitHub accepted no credentials")
	}
	if _, err := NewGitHub("http://github.com/acme", "p", ghauth.App{}); err == nil {
		t.Fatal("NewGitHub accepted http")
	}
}
