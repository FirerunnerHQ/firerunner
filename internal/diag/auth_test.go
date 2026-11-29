package diag

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/firerunnerhq/firerunner/internal/config"
)

func TestGithubAPIBase(t *testing.T) {
	cases := map[string]string{
		"https://github.com/solcreek":  "https://api.github.com",
		"https://github.com/org/repo":  "https://api.github.com",
		"https://www.github.com/org":   "https://api.github.com",
		"https://ghe.example.com/org":  "https://ghe.example.com/api/v3",
		"http://ghe.internal/org/repo": "http://ghe.internal/api/v3",
		"":                             "https://api.github.com",
		"://bogus":                     "https://api.github.com",
		"ghe.example.com/org":          "https://api.github.com", // no scheme => no host
	}
	for in, want := range cases {
		if got := githubAPIBase(in); got != want {
			t.Errorf("githubAPIBase(%q) = %q, want %q", in, got, want)
		}
	}
}

func testRSAKeyPEM(t *testing.T) (string, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	p := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der})
	return string(p), key
}

func TestAppJWT(t *testing.T) {
	pemStr, key := testRSAKeyPEM(t)
	now := time.Unix(1_700_000_000, 0)
	tok, err := appJWT("Iv1.client", pemStr, now)
	if err != nil {
		t.Fatalf("appJWT: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts, want 3", len(parts))
	}

	// Signature must verify against the public key.
	signing := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	sum := sha256.Sum256([]byte(signing))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}

	// Claims must carry issuer and a sane iat/exp window.
	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	var claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(rawClaims, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims.Iss != "Iv1.client" {
		t.Errorf("iss = %q, want Iv1.client", claims.Iss)
	}
	if claims.Iat != now.Add(-60*time.Second).Unix() {
		t.Errorf("iat = %d", claims.Iat)
	}
	if claims.Exp <= now.Unix() || claims.Exp > now.Add(10*time.Minute).Unix() {
		t.Errorf("exp %d outside GitHub's 10-min window", claims.Exp)
	}
}

func TestAuthVerify_PAT(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rate_limit" {
			t.Errorf("PAT path = %q, want /rate_limit", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer ghp_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if c := authVerify1(&config.Config{Token: "ghp_valid"}, srv.URL); c.Level != levelPass {
		t.Errorf("valid PAT: got %s %s", c.Level, c.Detail)
	}
	if c := authVerify1(&config.Config{Token: "ghp_wrong"}, srv.URL); c.Level != levelFail {
		t.Errorf("wrong PAT: want FAIL, got %s", c.Level)
	}
	// Unreachable endpoint => WARN, not FAIL.
	if c := authVerify1(&config.Config{Token: "ghp_valid"}, "http://127.0.0.1:1"); c.Level != levelWarn {
		t.Errorf("offline: want WARN, got %s %s", c.Level, c.Detail)
	}
}

func TestAuthVerify_App(t *testing.T) {
	pemStr, _ := testRSAKeyPEM(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/123" {
			t.Errorf("App path = %q", r.URL.Path)
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") || strings.Count(auth, ".") != 2 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := &config.Config{AppClientID: "Iv1.client", AppInstallID: 123, AppPrivateKey: pemStr}
	if c := authVerify1(cfg, srv.URL); c.Level != levelPass {
		t.Errorf("valid App: got %s %s", c.Level, c.Detail)
	}

	bad := &config.Config{AppClientID: "Iv1.client", AppInstallID: 123, AppPrivateKey: "PRIVATE KEY garbage"}
	if c := authVerify1(bad, srv.URL); c.Level != levelFail {
		t.Errorf("bad key: want FAIL, got %s", c.Level)
	}
}

func TestReflinkProbe_BogusDir(t *testing.T) {
	if reflinkProbe("/nonexistent/firerunner-does-not-exist") {
		t.Error("reflinkProbe on missing dir should be false")
	}
}

// authVerify1 is authVerify's first check, auth-verify itself.
func authVerify1(cfg *config.Config, apiBase string) Check { return authVerify(cfg, apiBase)[0] }

func TestAuthVerify_AppPermissions(t *testing.T) {
	pemStr, _ := testRSAKeyPEM(t)
	perms := `{"metadata":"read","organization_self_hosted_runners":"write","packages":"read"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":123,"permissions":%s}`, perms)
	}))
	defer srv.Close()
	cfg := &config.Config{URL: "https://github.com/acme", AppClientID: "Iv1.client", AppInstallID: 123, AppPrivateKey: pemStr}
	checks := authVerify(cfg, srv.URL)
	if len(checks) != 2 || checks[1].Name != "app-permissions" {
		t.Fatalf("checks = %+v, want auth-verify then app-permissions", checks)
	}
	if c := checks[1]; c.Level != levelWarn || !strings.Contains(c.Detail, "packages: read (lets the key pull private packages") {
		t.Fatalf("extra packages: %s %s", c.Level, c.Detail)
	}
	perms = `{"metadata":"read","organization_self_hosted_runners":"write"}`
	if c := authVerify(cfg, srv.URL)[1]; c.Level != levelPass {
		t.Fatalf("least privilege: %s %s", c.Level, c.Detail)
	}
	// A PAT has no installation to inspect.
	if n := len(authVerify(&config.Config{Token: "ghp_x"}, srv.URL)); n != 1 {
		t.Fatalf("PAT returned %d checks", n)
	}
}

func TestAuthVerify_AppRepositories(t *testing.T) {
	pemStr, _ := testRSAKeyPEM(t)
	const repos = `{"total_count":2,"repositories":[{"full_name":"acme/api"},{"full_name":"acme/web"}]}`
	const truncated = `{"total_count":250,"repositories":[{"full_name":"acme/api"},{"full_name":"acme/web"}]}`
	const empty = `{"total_count":0,"repositories":[]}`
	for _, c := range []struct {
		name      string
		url       string
		selection string
		noCache   bool
		noToken   bool // the check ends before asking for one
		noAccount bool // GitHub named no account: nothing to compare
		tokenCode int
		listCode  int
		list      string
		scoped    string // the repository the token must be limited to
		level     string // "" means the check does not run
		detail    string
	}{
		{name: "all repositories", url: "https://github.com/acme/api", selection: "all"},
		{name: "no cache", url: "https://github.com/acme/api", selection: "selected", noCache: true},
		{name: "repo present", url: "https://github.com/acme/api", selection: "selected", scoped: "api", level: levelPass, detail: "acme/api"},
		{name: "repo, .git", url: "https://github.com/acme/api.git/", selection: "selected", scoped: "api", level: levelPass},
		{name: "repo absent", url: "https://github.com/acme/billing", selection: "selected", scoped: "billing", tokenCode: http.StatusUnprocessableEntity, level: levelFail, detail: "not installed on acme/billing"},
		{name: "repo, token refused otherwise", url: "https://github.com/acme/api", selection: "selected", scoped: "api", tokenCode: http.StatusForbidden, level: levelWarn, detail: "HTTP 403"},
		{name: "repo, owner in another case", url: "https://github.com/ACME/api", selection: "selected", scoped: "api", level: levelPass},
		{name: "repo of another account", url: "https://github.com/other/api", selection: "selected", noToken: true, level: levelFail, detail: "installation on acme, not other"},
		{name: "repo, no account named", url: "https://github.com/other/api", selection: "selected", noAccount: true, scoped: "api", level: levelPass},
		{name: "organization", url: "https://github.com/acme", selection: "selected", list: repos, level: levelWarn, detail: "(acme/api, acme/web)"},
		{name: "organization, many", url: "https://github.com/acme", selection: "selected", list: truncated, level: levelWarn, detail: "acme/web and 248 more"},
		{name: "organization, none", url: "https://github.com/acme", selection: "selected", list: empty, level: levelWarn, detail: "(none)"},
		{name: "organization, 422 is no verdict", url: "https://github.com/acme", selection: "selected", tokenCode: http.StatusUnprocessableEntity, level: levelWarn, detail: "HTTP 422"},
		{name: "organization, list refused", url: "https://github.com/acme", selection: "selected", listCode: http.StatusBadGateway, level: levelWarn, detail: "HTTP 502"},
		{name: "enterprise is not a repository", url: "https://github.com/enterprises/acme", selection: "selected", list: repos, level: levelWarn, detail: "(acme/api, acme/web)"},
		{name: "enterprise in another case", url: "https://github.com/Enterprises/acme", selection: "selected", list: repos, level: levelWarn, detail: "(acme/api, acme/web)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				switch r.URL.Path {
				case "/app/installations/123":
					account := `{"login":"acme"}`
					if c.noAccount {
						account = "null"
					}
					fmt.Fprintf(w, `{"id":123,"repository_selection":%q,"permissions":{},"account":%s}`, c.selection, account)
				case "/app/installations/123/access_tokens":
					if c.noToken {
						t.Error("asked for a token")
					}
					var body struct {
						Repositories []string          `json:"repositories"`
						Permissions  map[string]string `json:"permissions"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					if r.Method != http.MethodPost || strings.Count(auth, ".") != 2 || len(body.Permissions) != 1 || body.Permissions["metadata"] != "read" {
						t.Errorf("token request: %s auth=%q permissions=%v", r.Method, auth, body.Permissions)
					}
					if got := strings.Join(body.Repositories, ","); got != c.scoped {
						t.Errorf("token limited to %q, want %q", got, c.scoped)
					}
					if c.tokenCode != 0 {
						w.WriteHeader(c.tokenCode)
						return
					}
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"token":"ghs_listing"}`)
				case "/installation/repositories":
					if auth != "Bearer ghs_listing" || r.URL.Query().Get("per_page") != "100" {
						t.Errorf("list request: auth=%q query=%q", auth, r.URL.RawQuery)
					}
					if c.listCode != 0 {
						w.WriteHeader(c.listCode)
						return
					}
					fmt.Fprint(w, c.list)
				default:
					t.Errorf("unexpected path %q", r.URL.Path)
				}
			}))
			defer srv.Close()
			cfg := &config.Config{URL: c.url, AppClientID: "Iv1.client", AppInstallID: 123, AppPrivateKey: pemStr}
			if !c.noCache {
				cfg.Firecracker.CachePort = 8081
			}
			checks := authVerify(cfg, srv.URL)
			var got *Check
			for i := range checks {
				if checks[i].Name == "app-repositories" {
					got = &checks[i]
				}
			}
			if c.level == "" {
				if got != nil {
					t.Fatalf("the check ran: %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("no app-repositories check in %+v", checks)
			}
			if got.Level != c.level || !strings.Contains(got.Detail, c.detail) {
				t.Fatalf("got %s %q, want %s containing %q", got.Level, got.Detail, c.level, c.detail)
			}
		})
	}
}

// The repository check has its own deadline: time spent on the request before
// it must not turn its verdict into a timeout's WARN.
func TestAuthVerify_AppRepositoriesDeadline(t *testing.T) {
	pemStr, _ := testRSAKeyPEM(t)
	defer func(d time.Duration) { authTimeout = d }(authTimeout)
	authTimeout = 2 * time.Second
	wait := 1200 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(wait) // each fits the deadline, and the two together do not
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		fmt.Fprint(w, `{"repository_selection":"selected","permissions":{},"account":{"login":"acme"}}`)
	}))
	defer srv.Close()
	cfg := &config.Config{URL: "https://github.com/acme/api", AppClientID: "Iv1.client", AppInstallID: 123, AppPrivateKey: pemStr}
	cfg.Firecracker.CachePort = 8081
	checks := authVerify(cfg, srv.URL)
	if c := checks[len(checks)-1]; c.Name != "app-repositories" || c.Level != levelFail {
		t.Fatalf("got %s %s %q, want a FAIL", c.Name, c.Level, c.Detail)
	}
}

func TestAppPermissions(t *testing.T) {
	for _, c := range []struct {
		name    string
		granted map[string]string
		repo    bool
		level   string
		detail  string
		cache   bool
	}{
		{"cache, its reads", map[string]string{"metadata": "read", "organization_self_hosted_runners": "write", "actions": "read", "contents": "read", "pull_requests": "read"}, false, levelPass, "for the cache", true},
		{"cache, a read missing", map[string]string{"metadata": "read", "organization_self_hosted_runners": "write", "actions": "read", "contents": "read"}, false, levelFail, "missing pull_requests", true},
		{"cache, a write where read is enough", map[string]string{"organization_self_hosted_runners": "write", "actions": "read", "contents": "write", "pull_requests": "read"}, false, levelWarn, "contents: write", true},
		{"no cache, the cache's reads are extra", map[string]string{"organization_self_hosted_runners": "write", "actions": "read", "contents": "read", "pull_requests": "read"}, false, levelWarn, "actions: read", false},
		{"org, minimal", map[string]string{"metadata": "read", "organization_self_hosted_runners": "write"}, false, levelPass, "least privilege", false},
		{"repo, minimal", map[string]string{"metadata": "read", "administration": "write"}, true, levelPass, "administration (write)", false},
		{"org, runners read only", map[string]string{"metadata": "read", "organization_self_hosted_runners": "read"}, false, levelFail, "needs write", false},
		{"repo given org permission", map[string]string{"organization_self_hosted_runners": "write"}, true, levelFail, "administration", false},
		{"org, extras sorted", map[string]string{"organization_self_hosted_runners": "write", "packages": "read", "contents": "read", "zz_new": "read"}, false, levelWarn,
			"contents: read (lets the key read (or write) repository source); packages: read (lets the key pull private packages and container images, which often hold source or dependencies); zz_new: read (lets the key access GitHub beyond managing runners)", false},
	} {
		got := appPermissions(c.granted, c.repo, c.cache, false)
		if got.Level != c.level || !strings.Contains(got.Detail, c.detail) {
			t.Errorf("%s: %s %q, want %s containing %q", c.name, got.Level, got.Detail, c.level, c.detail)
		}
	}
	// --rerun-interrupted needs actions: write, which also covers the cache's
	// actions read; without it, write is more than firerunner uses.
	all := map[string]string{"organization_self_hosted_runners": "write", "actions": "write", "contents": "read", "pull_requests": "read"}
	for _, c := range []struct {
		name         string
		granted      map[string]string
		cache, rerun bool
		level        string
		detail       string
	}{
		{"rerun, actions write", map[string]string{"metadata": "read", "organization_self_hosted_runners": "write", "actions": "write"}, false, true, levelPass, "actions (write) to re-run"},
		{"rerun, actions read only", map[string]string{"metadata": "read", "organization_self_hosted_runners": "write", "actions": "read"}, false, true, levelFail, `actions: "read"`},
		{"rerun, no actions", map[string]string{"metadata": "read", "organization_self_hosted_runners": "write"}, false, true, levelFail, `actions: ""`},
		{"rerun and cache", all, true, true, levelPass, "for the cache, and actions (write)"},
		{"cache, no rerun: actions write is extra", all, true, false, levelWarn, "actions: write"},
	} {
		got := appPermissions(c.granted, false, c.cache, c.rerun)
		if got.Level != c.level || !strings.Contains(got.Detail, c.detail) {
			t.Errorf("%s: %s %q, want %s containing %q", c.name, got.Level, got.Detail, c.level, c.detail)
		}
	}
	if !repoScoped("https://github.com/acme/app") || repoScoped("https://github.com/acme") || repoScoped("https://github.com/acme/") {
		t.Error("repoScoped")
	}
}
