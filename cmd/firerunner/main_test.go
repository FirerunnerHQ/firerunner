package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/firerunnerhq/firerunner/internal/ghrunners"
	"github.com/firerunnerhq/firerunner/internal/reconcile"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"github.com/firerunnerhq/firerunner/internal/awscreds"
	"github.com/firerunnerhq/firerunner/internal/config"
	"github.com/firerunnerhq/firerunner/internal/core"
	"github.com/firerunnerhq/firerunner/internal/ec2"
	"github.com/firerunnerhq/firerunner/internal/health"
	"github.com/firerunnerhq/firerunner/internal/listener"
	"github.com/firerunnerhq/firerunner/internal/provisioner"
	"github.com/firerunnerhq/firerunner/internal/schedule"
	"github.com/firerunnerhq/firerunner/internal/scheduler"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"", 0, false},
		{"0", 0, false},
		{"1024", 1024, false},
		{"512B", 512, false},
		{"1KB", 1000, false},
		{"1KiB", 1024, false},
		{"50GB", 50_000_000_000, false},
		{"2GiB", 2 << 30, false},
		{"1.5GB", 1_500_000_000, false},
		{" 10 mb ", 10_000_000, false},
		{"-5GB", 0, true},
		{"abc", 0, true},
		{"12xz", 0, true},
	}
	for _, c := range cases {
		got, err := parseSize(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseSize(%q) = %d, want error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSize(%q) unexpected error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestCacheServerRejectsUnsafeScopeConfig(t *testing.T) {
	for _, args := range [][]string{
		{"--jobs-dir", "relative"},
		{"--repository", ""},
		{"--repository", "owner/repo", "--default-ref", "main"},
	} {
		args = append([]string{"--dir", t.TempDir()}, args...)
		if err := cacheServe(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestCacheServerChecksIdentityDirectoryAtStartup(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0750); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--jobs-dir", dir, "--jobs-owner-uid", strconv.Itoa(os.Getuid() + 1)},
		{"--jobs-dir", dir + "/missing"},
	} {
		args = append([]string{"--dir", t.TempDir()}, args...)
		if err := cacheServe(args); err == nil || !strings.Contains(err.Error(), "job identity directory") {
			t.Fatalf("startup check: %v", err)
		}
	}
}

func TestCacheServerCredentialsFileNeedsABucket(t *testing.T) {
	args := []string{"--dir", t.TempDir(), "--s3-credentials-file", "/run/firerunner/cache-s3-credentials.json"}
	if err := cacheServe(args); err == nil || !strings.Contains(err.Error(), "needs --s3-bucket") {
		t.Fatalf("--s3-credentials-file without --s3-bucket: %v", err)
	}
}

func TestS3Credentials(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	if p, err := s3Credentials(ctx, "", quiet); p != nil || err != nil {
		t.Fatalf("no file: %v, %v; want the default chain (nil)", p, err)
	}
	if _, err := s3Credentials(ctx, "creds.json", quiet); err == nil {
		t.Fatal("a relative path was accepted")
	}

	// It waits for the daemon to write the file, then signs with it.
	path := filepath.Join(t.TempDir(), "creds.json")
	type result struct {
		p   aws.CredentialsProvider
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := s3Credentials(ctx, path, quiet)
		done <- result{p, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("returned before the file existed: %v", r.err)
	default:
	}
	if err := awscreds.Write(path, aws.Credentials{AccessKeyID: "AKIAFILE", SecretAccessKey: "s", CanExpire: true, Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting after the file was written")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	c, err := r.p.Retrieve(ctx)
	if err != nil || c.AccessKeyID != "AKIAFILE" {
		t.Fatalf("provider gave %q, %v", c.AccessKeyID, err)
	}

	// A signal ends the wait.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s3Credentials(cctx, filepath.Join(t.TempDir(), "absent"), quiet); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
}

// fakeSTS issues one session for any role.
type fakeSTS struct{ in *sts.AssumeRoleInput }

func (f *fakeSTS) AssumeRole(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	f.in = in
	return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
		AccessKeyId: aws.String("AKIAROLE"), SecretAccessKey: aws.String("s"), SessionToken: aws.String("t"),
		Expiration: aws.Time(time.Now().Add(time.Hour)),
	}}, nil
}

// The daemon's --cache-role-arn and --cache-credentials-file reach the
// refresher: it assumes that role and writes that file, and stops with the
// daemon.
func TestCacheCredentialsWiring(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "creds.json")

	// No role: no STS client, nothing running.
	called := false
	newSTS := func() (awscreds.STSAPI, error) { called = true; return &fakeSTS{}, nil }
	r, stop, err := startCacheCredentials(ctx, &config.Config{CacheCredentialsFile: path}, newSTS, quiet)
	if err != nil || r != nil || called {
		t.Fatalf("no role: refresher %v, STS made %v, err %v", r, called, err)
	}
	stop()

	// A client that cannot be made fails the start.
	cfg := &config.Config{CacheRoleARN: "arn:aws:iam::123456789012:role/cache", CacheCredentialsFile: path}
	if _, _, err := startCacheCredentials(ctx, cfg, func() (awscreds.STSAPI, error) { return nil, errors.New("no region") }, quiet); err == nil {
		t.Fatal("an STS client error was not returned")
	}

	// With the role, it assumes it and writes the file, until stopped.
	api := &fakeSTS{}
	r, stop, err = startCacheCredentials(ctx, cfg, func() (awscreds.STSAPI, error) { return api, nil }, quiet)
	if err != nil || r == nil {
		t.Fatalf("with a role: %v, %v", r, err)
	}
	if err := awscreds.Wait(ctx, path, time.Millisecond, quiet); err != nil {
		t.Fatal(err)
	}
	stop() // returns only once Run has
	if got := aws.ToString(api.in.RoleArn); got != cfg.CacheRoleARN {
		t.Fatalf("assumed %q", got)
	}
	c, err := awscreds.FileProvider{Path: path}.Retrieve(ctx)
	if err != nil || c.AccessKeyID != "AKIAROLE" {
		t.Fatalf("file holds %q, %v", c.AccessKeyID, err)
	}
}

// The health file carries the refresher's state, and nothing without one.
func TestHealthCacheCredentials(t *testing.T) {
	if got := healthCacheCredentials(nil); got != nil {
		t.Fatalf("no refresher: %+v", got)
	}
	path := filepath.Join(t.TempDir(), "creds.json")
	r := cacheCredentials(&config.Config{CacheRoleARN: "arn:aws:iam::123456789012:role/cache", CacheCredentialsFile: path}, &fakeSTS{}, slog.New(slog.DiscardHandler))
	exp, err := r.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := healthCacheCredentials(r)
	if got == nil || got.File != path || got.LastRefresh.IsZero() || !got.Expires.Equal(exp.UTC()) || got.Failing() {
		t.Fatalf("health: %+v", got)
	}
}

// cache-server --s3-credentials-file signs its S3 requests with the file's
// key: its first, loading the index, reaches a fake S3 before the missing
// job identity directory stops the start.
func TestCacheServerSignsS3WithTheCredentialsFile(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := ""
		if _, rest, ok := strings.Cut(r.Header.Get("Authorization"), "Credential="); ok {
			key, _, _ = strings.Cut(rest, "/")
		}
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
	}))
	defer s3.Close()
	// Ambient credentials would sign too; none may stand in for the file.
	t.Setenv("AWS_ENDPOINT_URL_S3", s3.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAAMBIENT")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	creds := filepath.Join(t.TempDir(), "creds.json")
	if err := awscreds.Write(creds, aws.Credentials{AccessKeyID: "AKIAFILE", SecretAccessKey: "s", SessionToken: "t", CanExpire: true, Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	err := cacheServe([]string{"--dir", t.TempDir(), "--jobs-dir", filepath.Join(t.TempDir(), "missing"),
		"--s3-bucket", "bucket", "--s3-region", "us-west-2", "--s3-credentials-file", creds})
	if err == nil || !strings.Contains(err.Error(), "job identity directory") {
		t.Fatalf("start: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) == 0 {
		t.Fatal("cache-server sent no S3 request")
	}
	for _, k := range keys {
		if k != "AKIAFILE" {
			t.Fatalf("signed with %q, want the file's AKIAFILE (all: %v)", k, keys)
		}
	}
}

// stubProvisioner stands in for the host's Firecracker provisioner.
type stubProvisioner struct{ name string }

func (s stubProvisioner) Launch(context.Context, string, string, core.RunnerSpec, func()) error {
	return nil
}
func (s stubProvisioner) Name() string { return s.name }

func TestTierProvisioner(t *testing.T) {
	fc := stubProvisioner{name: "firecracker"}
	ec2 := config.Tier{Name: "cloud", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{}}

	// Every Firecracker tier, implicit or explicit, shares the one host
	// provisioner and its slot budget.
	for _, tier := range []config.Tier{{Name: "a"}, {Name: "b", Provisioner: config.ProvisionerFirecracker}} {
		p, err := tierProvisioner(tier, fc, nil)
		if err != nil || p != fc {
			t.Fatalf("tier %q: got (%v, %v), want the shared firecracker provisioner", tier.Name, p, err)
		}
	}
	// A Firecracker tier on a host without the Firecracker provisioner is a
	// wiring bug and must fail before any scale set is registered.
	if _, err := tierProvisioner(config.Tier{Name: "a"}, nil, nil); err == nil {
		t.Fatal("expected an error for a firecracker tier without a firecracker provisioner")
	}
	// Each ec2 tier gets its own provisioner, built for that tier.
	var built []string
	newEC2 := func(t config.Tier) provisioner.Provisioner {
		built = append(built, t.Name)
		return stubProvisioner{name: "ec2:" + t.Name}
	}
	p, err := tierProvisioner(ec2, fc, newEC2)
	if err != nil || p.Name() != "ec2:cloud" || len(built) != 1 {
		t.Fatalf("ec2 tier: got (%v, %v), built %v", p, err, built)
	}
	if _, err := tierProvisioner(ec2, fc, nil); err == nil {
		t.Fatal("expected an error for an ec2 tier without the ec2 client")
	}
	if _, err := tierProvisioner(config.Tier{Name: "x", Provisioner: "lambda"}, fc, newEC2); err == nil {
		t.Fatal("expected an error for an unknown provisioner")
	}
}

func TestServeTiers_OneTierStoppingLeavesOthersRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bDone := make(chan struct{})
	runs := []func(context.Context) error{
		func(context.Context) error { return errors.New("401 Unauthorized") },
		func(ctx context.Context) error {
			defer close(bDone)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	res := make(chan error, 1)
	go func() { res <- serveTiers(ctx, cancel, []string{"a", "b"}, runs, nil, slog.New(slog.DiscardHandler)) }()

	time.Sleep(50 * time.Millisecond) // tier a has failed by now
	select {
	case <-bDone:
		t.Fatal("tier b stopped because tier a failed")
	default:
	}
	// A shutdown signal still ends everything cleanly.
	cancel()
	if err := <-res; err != nil {
		t.Fatalf("serveTiers after shutdown = %v, want nil", err)
	}
}

func TestServeTiers_AllTiersStoppedShutsDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runs := []func(context.Context) error{
		func(context.Context) error { return errors.New("a: 401") },
		func(context.Context) error { return errors.New("b: 403") },
	}
	err := serveTiers(ctx, cancel, []string{"a", "b"}, runs, nil, slog.New(slog.DiscardHandler))
	// Which tier stopped first is up to the scheduler; either error names it.
	if err == nil || !(strings.Contains(err.Error(), `tier "a": a: 401`) || strings.Contains(err.Error(), `tier "b": b: 403`)) {
		t.Fatalf("err = %v, want one tier's error", err)
	}
	if ctx.Err() == nil {
		t.Fatal("ctx not cancelled once every tier stopped")
	}
}

func TestFirecrackerCacheOnlyWhenItsOwnIsOn(t *testing.T) {
	cfg := &config.Config{}
	if firecrackerCache(cfg) {
		t.Fatal("no Firecracker cache flags, yet microVMs would get cache identities")
	}
	cfg.Firecracker.CachePort = 8099
	if !firecrackerCache(cfg) {
		t.Fatal("--cache-port set, yet microVMs would get no cache identity")
	}
}

func TestLeafTTLCoversTheInstancesLife(t *testing.T) {
	cfg := &config.Config{JITTTL: 5 * time.Minute}
	cfg.Firecracker.MaxVMLifetime = 6 * time.Hour
	if got, want := leafTTL(cfg), 6*time.Hour+20*time.Minute; got != want {
		t.Fatalf("leafTTL = %v, want the backstop plus the config wait and boot (%v)", got, want)
	}
	cfg.Firecracker.MaxVMLifetime = 0
	if got := leafTTL(cfg); got < 24*time.Hour {
		t.Fatalf("leafTTL with no backstop = %v, want at least a day", got)
	}
}

func TestHealthBreakersCarryEveryField(t *testing.T) {
	since, until := time.Unix(100, 0), time.Unix(130, 0)
	got := healthBreakers([]ec2.Breaker{{Market: "spot", Type: "c8a.xlarge", Subnet: "subnet-a", Kind: ec2.BreakerRefusal, Reason: "InsufficientInstanceCapacity", Failures: 2, Since: since, Until: until}})
	want := health.Breaker{Market: "spot", Type: "c8a.xlarge", Subnet: "subnet-a", Kind: "refusal", Reason: "InsufficientInstanceCapacity", Failures: 2, Since: since.UTC(), Until: until.UTC()}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("healthBreakers = %+v, want [%+v]", got, want)
	}
	if healthBreakers(nil) != nil {
		t.Fatal("no breakers should publish none (omitted from the file)")
	}
}

func TestPublishHealth(t *testing.T) {
	path := filepath.Join(t.TempDir(), health.FileName)
	a, b := health.NewTracker("a"), health.NewTracker("b")
	reaped := &health.Reaper{At: time.Unix(5, 0).UTC(), Instances: []string{"i-1"}}
	stop := publishHealth(path, func() []*health.Tracker { return []*health.Tracker{a, b} }, func(f *health.File) { f.Reaper = reaped }, slog.New(slog.DiscardHandler))
	f, err := health.Read(path)
	if err != nil || len(f.Tiers) != 2 || f.PID != os.Getpid() {
		t.Fatalf("initial file = %+v, %v", f, err)
	}
	if p := f.Process; p == nil || p.Goroutines == 0 || p.HeapBytes == 0 || !p.StartedAt.Equal(processStart.UTC().Truncate(0)) {
		t.Fatalf("process = %+v, want this process's goroutines, heap and start", p)
	}
	b.Failed(errors.New("401 Unauthorized"))
	stop() // writes the final state
	f, err = health.Read(path)
	if err != nil || f.Tiers[1].State != health.Failed {
		t.Fatalf("final file = %+v, %v; want tier b failed", f, err)
	}
	if f.Reaper == nil || len(f.Reaper.Instances) != 1 {
		t.Fatalf("reaper state = %+v, want the latest sweep", f.Reaper)
	}
}

func TestServeTiers_StoppedTierContextIsCancelled(t *testing.T) {
	// A tier that stops gets its own context cancelled, which is what makes
	// its scheduler release idle runners, while the others' stay live.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctxs := make(chan context.Context, 2)
	runs := []func(context.Context) error{
		func(c context.Context) error { ctxs <- c; return errors.New("a: 401") },
		func(c context.Context) error { ctxs <- c; <-c.Done(); return c.Err() },
	}
	res := make(chan error, 1)
	go func() { res <- serveTiers(ctx, cancel, []string{"a", "b"}, runs, nil, slog.New(slog.DiscardHandler)) }()
	got := []context.Context{<-ctxs, <-ctxs}
	var failed, live context.Context
	deadline := time.Now().Add(2 * time.Second)
	for failed == nil && time.Now().Before(deadline) {
		for _, c := range got {
			if c.Err() != nil {
				failed = c
			} else {
				live = c
			}
		}
		time.Sleep(time.Millisecond)
	}
	if failed == nil {
		t.Fatal("the stopped tier's context was never cancelled")
	}
	if live == nil || live.Err() != nil {
		t.Fatal("the serving tier's context was cancelled too")
	}
	cancel()
	if err := <-res; err != nil {
		t.Fatalf("serveTiers = %v", err)
	}
}

func TestServeTiers_RestartStopsEveryTier(t *testing.T) {
	// A deleted scale set needs a fresh process to register it again: every
	// tier stops and serveTiers returns the ErrRestart, so main exits non-zero
	// for systemd to restart it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runs := []func(context.Context) error{
		func(context.Context) error { return fmt.Errorf("%w: 404", listener.ErrRestart) },
		func(c context.Context) error { <-c.Done(); return c.Err() },
	}
	err := serveTiers(ctx, cancel, []string{"a", "b"}, runs, nil, slog.New(slog.DiscardHandler))
	if !errors.Is(err, listener.ErrRestart) {
		t.Fatalf("serveTiers = %v, want ErrRestart", err)
	}
	if ctx.Err() == nil {
		t.Fatal("the other tiers were left running")
	}
}

func TestTierPending(t *testing.T) {
	var shared scheduler.PendingLaunches
	if got := tierPending(config.Tier{Name: "fc"}, &shared); got != &shared {
		t.Fatal("a firecracker tier must share the host's pending counter")
	}
	if got := tierPending(config.Tier{Name: "cloud", Provisioner: config.ProvisionerEC2}, &shared); got != nil {
		t.Fatal("an ec2 tier must not share the firecracker tiers' pending counter")
	}
}

func TestReaperOptions(t *testing.T) {
	cfg := &config.Config{EC2Reaper: "dry-run"}
	cfg.Firecracker.MaxVMLifetime = 6 * time.Hour
	tiers := []config.Tier{
		{Name: "fc"},
		{Name: "cold", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{}},
		{Name: "pooled", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{Pool: 2}},
	}
	// Only the Firecracker tier: building an ec2 tier's remover needs a live
	// listener. The fields and the unknown-tier path are what is checked.
	o := reaperOptions(cfg, "me", tiers[:1], []*listener.ScaleSet{nil}, slog.New(slog.DiscardHandler))
	if o.Owner != "me" || !o.DryRun || o.MaxLifetime != 6*time.Hour || len(o.PooledTiers) != 0 {
		t.Fatalf("options = %+v", o)
	}
	if err := o.Remove(context.Background(), "gone-tier", "r"); err == nil {
		t.Fatal("removing a runner of an unconfigured tier must fail, not succeed")
	}
}

func TestPooledTiers(t *testing.T) {
	got := pooledTiers([]config.Tier{
		{Name: "fc"},
		{Name: "cold", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{}},
		{Name: "pooled", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{Pool: 2}},
		{Name: "scheduled", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{},
			Schedule: mustSchedule(t, `{"timezone":"UTC","windows":[{"days":"daily","hours":"06:00-07:00","pool":3}]}`)},
	})
	if len(got) != 2 || !got["pooled"] || !got["scheduled"] {
		t.Fatalf("pooledTiers = %v, want the tiers that keep a pool at some time", got)
	}
}

func TestSetPoolKey(t *testing.T) {
	pooled := []config.Tier{{Name: "pooled", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{Pool: 1}}}
	cold := []config.Tier{{Name: "cold", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{}}}
	fc := []config.Tier{{Name: "fc"}}
	for _, c := range []struct {
		name      string
		key       []byte
		tiers     []config.Tier
		ephemeral bool
		warned    bool
	}{
		{"key", bytes.Repeat([]byte("k"), 64), pooled, false, false},
		{"no key, a pool", nil, pooled, true, true},
		// The reaper trusts only runner tags signed with the key.
		{"no key, no pool", nil, cold, true, true},
		{"no key, no EC2 tier", nil, fc, true, false},
	} {
		var logs bytes.Buffer
		client := ec2.NewClient(nil, nil, 0, nil)
		if err := setPoolKey(client, c.key, c.tiers, slog.New(slog.NewTextHandler(&logs, nil))); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if client.PoolKeyEphemeral() != c.ephemeral || strings.Contains(logs.String(), "no --ec2-pool-key-file") != c.warned {
			t.Errorf("%s: ephemeral %v, log %q", c.name, client.PoolKeyEphemeral(), logs.String())
		}
	}
	if err := setPoolKey(ec2.NewClient(nil, nil, 0, nil), []byte("short"), pooled, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("a short key was accepted")
	}
}

func mustSchedule(t *testing.T, js string) *schedule.Schedule {
	t.Helper()
	var s schedule.Schedule
	if err := json.Unmarshal([]byte(js), &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

func TestBuildVersion(t *testing.T) {
	installed := &debug.BuildInfo{Main: debug.Module{Path: "github.com/firerunnerhq/firerunner", Version: "v0.1.0-rc.3"}}
	local := &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}
	for _, c := range []struct {
		name, ldflags string
		info          *debug.BuildInfo
		ok            bool
		want          string
	}{
		{"release build", "v0.2.0", installed, true, "v0.2.0"},
		{"go install", "dev", installed, true, "v0.1.0-rc.3"},
		{"go build in a checkout", "dev", local, true, "dev"},
		{"no build info", "dev", nil, false, "dev"},
	} {
		if got := buildVersion(c.ldflags, c.info, c.ok); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

type fakeRunnerList []ghrunners.Runner

func (f fakeRunnerList) Runners(context.Context) ([]ghrunners.Runner, error) { return f, nil }

type fakeTierJIT struct {
	owned   map[string]bool
	removed []string
}

func (f *fakeTierJIT) NamePrefix() string { return "cloud-" }
func (f *fakeTierJIT) Owns(_ context.Context, name string) (bool, error) {
	if name == "cloud-lookupfails" {
		return false, errors.New("503")
	}
	return f.owned[name], nil
}
func (f *fakeTierJIT) RemoveRunner(_ context.Context, name string) error {
	f.removed = append(f.removed, name)
	return nil
}

func TestOfflineRunnersAdapter(t *testing.T) {
	jit := &fakeTierJIT{owned: map[string]bool{"cloud-a": true}}
	o := offlineRunners{list: fakeRunnerList{
		{Name: "cloud-a", Status: "offline"},
		{Name: "cloud-busy", Status: "offline", Busy: true},
		{Name: "cloud-online", Status: "online"},
		{Name: "cloud-other", Status: "offline"}, // same prefix; Remove finds out
		{Name: "gpu-a", Status: "offline"},       // another tier
	}, jit: jit}
	names, err := o.Offline(context.Background())
	if err != nil || fmt.Sprint(names) != "[cloud-a cloud-other]" {
		t.Fatalf("Offline = %v, %v", names, err)
	}
	if err := o.Remove(context.Background(), "cloud-a"); err != nil || fmt.Sprint(jit.removed) != "[cloud-a]" {
		t.Fatalf("Remove ours: %v, removed %v", err, jit.removed)
	}
	if err := o.Remove(context.Background(), "cloud-other"); !errors.Is(err, reconcile.ErrNotOurs) {
		t.Fatalf("Remove another scale set's: %v", err)
	}
	if err := o.Remove(context.Background(), "cloud-lookupfails"); err == nil || errors.Is(err, reconcile.ErrNotOurs) {
		t.Fatalf("Remove with a failed lookup: %v, want the error (retried later)", err)
	}
	if fmt.Sprint(jit.removed) != "[cloud-a]" {
		t.Fatalf("removed %v", jit.removed)
	}
}
