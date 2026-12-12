package listener

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/firerunnerhq/firerunner/internal/core"
)

// staleTokenGitHub fakes the GitHub API and the Actions service for one
// scale set, "small" (id 7). Each exchange mints a new admin token; the
// broker rejects the first rejectFirst distinct tokens a session POST
// carries with InvalidTokenException, as on 2026-12-12. With exchangeFails, every exchange after the first is
// refused as GitHub refuses rejected credentials.
type staleTokenGitHub struct {
	rejectFirst   int
	exchangeFails bool

	mu        sync.Mutex
	exchanges int
	sessions  []string        // the admin token each session POST carried
	rejected  map[string]bool // the tokens the broker rejects
}

func (g *staleTokenGitHub) start(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v3/orgs/acme/actions/runners/registration-token":
			if g.exchangeFails && g.exchanges > 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"message":"Bad credentials"}`)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"reg","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case r.URL.Path == "/api/v3/actions/runner-registration":
			g.exchanges++
			fmt.Fprintf(w, `{"url":%q,"token":%q}`, srv.URL+"/svc", adminToken(g.exchanges))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/_apis/runtime/runnerscalesets"):
			fmt.Fprint(w, `{"count":1,"value":[{"id":7,"name":"small","runnerGroupId":1}]}`)
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/_apis/runtime/runnerscalesets/7"):
			fmt.Fprint(w, `{"id":7,"name":"small","runnerGroupId":1}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_apis/runtime/runnerscalesets/7/sessions"):
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			g.sessions = append(g.sessions, tok)
			if g.rejected == nil {
				g.rejected = map[string]bool{}
			}
			if !g.rejected[tok] && len(g.rejected) < g.rejectFirst {
				g.rejected[tok] = true
			}
			if g.rejected[tok] {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"typeName":"InvalidTokenException","message":"Invalid token"}`)
				return
			}
			fmt.Fprint(w, `{"sessionId":"6ba7b810-9dad-11d1-80b4-00c04fd430c8","ownerName":"o","runnerScaleSet":{"id":7},"messageQueueUrl":"https://x","messageQueueAccessToken":"q","statistics":{}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	old := clientOptions
	clientOptions = []scaleset.HTTPOption{scaleset.WithHTTPClient(scaleset.NewHTTPClient(scaleset.HTTPClientConfig{RootCAs: pool}))}
	t.Cleanup(func() { clientOptions = old })
	return srv
}

// adminToken is the n-th admin token the fake mints: a JWT the library can
// read an expiry an hour ahead from, distinct for each n.
func adminToken(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"n":%d}`, time.Now().Add(time.Hour).Unix(), n))) + ".sig"
}

func TestNew_StaleAdminTokenOpensOnAFreshClient(t *testing.T) {
	// The session client's admin token is rejected by the broker. Each way a
	// session opens replaces the client, whose exchange mints a new token,
	// and opens the session with it: through the real library, so its error
	// text and token cache are what is tested.
	for name, open := range map[string]func(*testing.T, Config) *ScaleSet{
		"New": func(t *testing.T, cfg Config) *ScaleSet {
			ss, err := New(context.Background(), cfg, "o")
			if err != nil {
				t.Fatalf("New = %v, want the session opened on a fresh token", err)
			}
			return ss
		},
		"TryOpenSession": func(t *testing.T, cfg Config) *ScaleSet {
			cfg.WaitForSession = true
			ss, err := New(context.Background(), cfg, "o")
			if err != nil {
				t.Fatalf("New = %v", err)
			}
			if ok, err := ss.TryOpenSession(context.Background()); !ok || err != nil {
				t.Fatalf("TryOpenSession = %v, %v; want the session opened on a fresh token", ok, err)
			}
			return ss
		},
		"reconnect": func(t *testing.T, cfg Config) *ScaleSet {
			cfg.WaitForSession = true
			ss, err := New(context.Background(), cfg, "o")
			if err != nil {
				t.Fatalf("New = %v", err)
			}
			if ss.session, err = ss.open(context.Background()); err != nil {
				t.Fatalf("open = %v, want the session opened on a fresh token", err)
			}
			return ss
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := &staleTokenGitHub{rejectFirst: 1}
			srv := g.start(t)
			ss := open(t, Config{URL: srv.URL + "/acme", Token: "ghp_x", Name: "small", KeepOnClose: true, Logger: testLogger()})
			defer ss.Close(context.Background())
			g.mu.Lock()
			defer g.mu.Unlock()
			if len(g.sessions) != 2 || g.sessions[0] == g.sessions[1] {
				t.Fatalf("session POSTs carried %d tokens (distinct: %v), want 2: the stale one, then a fresh one",
					len(g.sessions), len(g.sessions) == 2 && g.sessions[0] != g.sessions[1])
			}
		})
	}
}

func TestNew_RejectedCredentialsAfterStaleTokenAreFatal(t *testing.T) {
	// The fresh client's exchange is refused: the credentials, not the
	// token, are rejected, and that stays fatal rather than retried forever.
	g := &staleTokenGitHub{rejectFirst: 1, exchangeFails: true}
	srv := g.start(t)
	_, err := New(context.Background(), Config{URL: srv.URL + "/acme", Token: "ghp_x", Name: "small", KeepOnClose: true, Logger: testLogger()}, "o")
	if err == nil {
		t.Fatal("New succeeded with rejected credentials")
	}
	if isStaleAdminToken(err) || !isFatal(err) {
		t.Fatalf("New = %v: stale %v, fatal %v; want fatal, not stale", err, isStaleAdminToken(err), isFatal(err))
	}
}

func TestNew_FreshTokenRejectedTooIsNotFatal(t *testing.T) {
	// The broker rejects the fresh token as well (an outage on its side):
	// the error stays retryable, for Run's backoff, not fatal.
	g := &staleTokenGitHub{rejectFirst: 2}
	srv := g.start(t)
	_, err := New(context.Background(), Config{URL: srv.URL + "/acme", Token: "ghp_x", Name: "small", KeepOnClose: true, Logger: testLogger()}, "o")
	if err == nil || !isStaleAdminToken(err) || isFatal(err) {
		t.Fatalf("New = %v; want a stale-token error that is not fatal", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.sessions) != 2 {
		t.Fatalf("%d session POSTs, want 2: one retry on the fresh client, no more", len(g.sessions))
	}
}

// staleJIT is a JIT client whose admin token, if stale, fails every call.
type staleJIT struct {
	stale bool
	calls int
}

func (c *staleJIT) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	c.calls++
	if c.stale {
		return nil, staleTokenErr
	}
	return &scaleset.RunnerScaleSetJitRunnerConfig{EncodedJITConfig: "jit-" + s.Name}, nil
}

func TestJITSource_StaleTokenReplacesTheClient(t *testing.T) {
	var made []*staleJIT
	src := &JITSource{clients: newClientPool(1, func() (jitClient, error) {
		c := &staleJIT{stale: len(made) == 0}
		made = append(made, c)
		return c, nil
	}), namePrefix: "t"}
	if _, _, err := src.Generate(context.Background(), core.RunnerSpec{}); !errors.Is(err, scaleset.UnauthorizedError) {
		t.Fatalf("first Generate = %v, want the stale token error", err)
	}
	if _, jit, err := src.Generate(context.Background(), core.RunnerSpec{}); err != nil || jit == "" {
		t.Fatalf("second Generate = %q, %v; want it served by a fresh client", jit, err)
	}
	if len(made) != 2 || made[0].calls != 1 {
		t.Fatalf("made %d clients, the stale one called %d times; want the stale client dropped after 1", len(made), made[0].calls)
	}
}

func TestClientPool_DiscardPutsAFreshClientBack(t *testing.T) {
	// At the limit, a get waits on the idle channel. Discarding the client
	// handed out must put a fresh one there, or that waiter would wait on.
	n := 0
	p := newClientPool(1, func() (jitClient, error) { n++; return &staleJIT{calls: n}, nil })
	a, _ := p.get(context.Background())
	p.discard()
	select {
	case c := <-p.idle:
		if c == a {
			t.Fatal("discard put back the discarded client")
		}
	default:
		t.Fatal("discard left no idle client: a waiting get would never wake")
	}

	// A client that cannot be made frees the slot instead.
	p.make = func() (jitClient, error) { return nil, errors.New("no key") }
	p.discard()
	p.make = func() (jitClient, error) { return &staleJIT{}, nil }
	if _, err := p.get(context.Background()); err != nil {
		t.Fatalf("get after a failed discard = %v, want a new client in the freed slot", err)
	}
}
