package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firerunnerhq/firerunner/internal/assigned"
	"github.com/firerunnerhq/firerunner/internal/config"
	"github.com/firerunnerhq/firerunner/internal/core"
	"github.com/firerunnerhq/firerunner/internal/ec2"
	"github.com/firerunnerhq/firerunner/internal/ghauth"
	"github.com/firerunnerhq/firerunner/internal/health"
	"github.com/firerunnerhq/firerunner/internal/jobevent"
	"github.com/firerunnerhq/firerunner/internal/jobidentity"
	"github.com/firerunnerhq/firerunner/internal/provisioner"
	"github.com/firerunnerhq/firerunner/internal/rerun"
	"github.com/firerunnerhq/firerunner/internal/scheduler"
	"github.com/firerunnerhq/firerunner/internal/tenantstate"
)

// A tenant's EC2 tier carries its own owner tag and hears of its own runners'
// jobs: without the hook, a job's cache identity would wait on a message GitHub
// may send only after the job ends.
func TestEC2OptionsAreTheTenants(t *testing.T) {
	s := &shard{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler)}
	var heard string
	hooks := tenantHooks{onRunnerJob: func(runner string) { heard = runner }}
	tier := config.Tier{Name: "t", EC2: &config.EC2Tier{InstanceTypes: []string{"c8a.large"}, Pool: 2}}
	o := s.ec2Options(tenant{Owner: "tenant-1"}, tier, hooks, health.NewTracker("t"), assigned.New(nil))
	if o.Owner != "tenant-1" || o.Tier != "t" {
		t.Fatalf("owner %q, tier %q", o.Owner, o.Tier)
	}
	if o.EC2.Pool != 2 || !o.Pooled || len(o.EC2.InstanceTypes) != 1 {
		t.Fatalf("EC2 = %+v, pooled %v", o.EC2, o.Pooled)
	}
	if o.OnRunnerJob == nil {
		t.Fatal("the tier does not hear of its runners' jobs")
	}
	o.OnRunnerJob("runner-1")
	if heard != "runner-1" {
		t.Fatalf("heard %q", heard)
	}
}

// With --rerun-interrupted, an EC2 tier hands a runner interrupted during
// its job, and the listener each runner's job, to the tenant's re-runs; an
// interruption is counted in the tier's health either way, and the cache's
// own JobStarted hook still runs.
func TestInterruptedJobsReachTheTenantsReruns(t *testing.T) {
	s := &shard{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler)}
	tier := config.Tier{Name: "t", EC2: &config.EC2Tier{InstanceTypes: []string{"c8a.large"}}}
	api := &countingRerunAPI{}
	var cacheHeard string
	var now atomic.Int64
	now.Store(time.Unix(1_800_000_000, 0).UnixNano())
	hooks := tenantHooks{
		onJobStarted: func(_ context.Context, j jobidentity.Job) { cacheHeard = j.Runner },
		rerun:        rerun.New(rerun.Options{API: api, Now: func() time.Time { return time.Unix(0, now.Load()) }}),
	}
	tracker := health.NewTracker("t")
	o := s.ec2Options(tenant{Owner: "o"}, tier, hooks, tracker, assigned.New(nil))
	lc := s.listenerConfig(tenant{Owner: "o"}, tier, hooks, tracker, assigned.New(nil), s.log, nil)
	lc.OnJobStarted(context.Background(), jobidentity.Job{Runner: "r1", Repository: "acme/app", RunID: 100, JobID: "3b1b2dfe-0000-5387-0000-000000000007"})
	lc.OnJobCompleted(jobidentity.Job{Runner: "r2", Repository: "acme/app", RunID: 101, JobID: "3b1b2dfe-0000-5387-0000-000000000008"})
	lc.OnJobStarted(context.Background(), jobidentity.Job{Runner: "r3", Repository: "acme/app", RunID: 102, JobID: "3b1b2dfe-0000-5387-0000-000000000009"})
	o.Interrupted("r1", true)
	o.Interrupted("r2", true)
	o.Interrupted("r3", false) // idle: no re-run
	if cacheHeard != "r3" {
		t.Fatalf("the cache's JobStarted hook heard %q", cacheHeard)
	}
	if got := tracker.Snapshot().Interruptions; got["job"] != 2 || got["idle"] != 1 {
		t.Fatalf("interruptions %v, want job 2, idle 1", got)
	}
	// One Poll on, each pending run is read once: runs 100 and 101.
	now.Add(int64(rerun.DefaultPoll))
	hooks.rerun.Step(context.Background())
	if got := api.read(); !slices.Equal(got, []int64{100, 101}) {
		t.Fatalf("runs read %v, want [100 101]", got)
	}
}

// countingRerunAPI records the runs it is asked for; they never complete.
type countingRerunAPI struct {
	mu   sync.Mutex
	runs []int64
}

func (a *countingRerunAPI) Run(_ context.Context, _ string, id int64) (rerun.Run, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runs = append(a.runs, id)
	return rerun.Run{Attempt: 1}, nil
}

func (a *countingRerunAPI) read() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Sorted(slices.Values(a.runs))
}
func (a *countingRerunAPI) AttemptJobs(context.Context, string, int64, int) ([]rerun.JobResult, error) {
	return nil, nil
}
func (a *countingRerunAPI) RerunFailedJobs(context.Context, string, int64) error { return nil }

// A tenant's job limit also bounds its machines' lives, from launch, so a
// machine whose job's start is never reported still ends; the install's own
// backstop applies when it is shorter.
func TestMaxLifetimeFollowsTheJobLimit(t *testing.T) {
	for _, c := range []struct{ install, job, want time.Duration }{
		{6 * time.Hour, 0, 6 * time.Hour},
		{6 * time.Hour, 30 * time.Minute, 45 * time.Minute},
		{0, 30 * time.Minute, 45 * time.Minute},
		{20 * time.Minute, 30 * time.Minute, 20 * time.Minute},
		{0, 0, 0},
	} {
		if got := maxLifetime(c.install, c.job); got != c.want {
			t.Errorf("maxLifetime(%s, %s) = %s, want %s", c.install, c.job, got, c.want)
		}
	}
	s := &shard{cfg: &config.Config{Firecracker: provisioner.FirecrackerConfig{MaxVMLifetime: 6 * time.Hour}}, log: slog.New(slog.DiscardHandler)}
	tier := config.Tier{Name: "t", EC2: &config.EC2Tier{InstanceTypes: []string{"c8a.large"}}}
	o := s.ec2Options(tenant{Owner: "o/t1", Limits: config.Limits{JobDuration: 30 * time.Minute}}, tier, tenantHooks{}, health.NewTracker("t"), assigned.New(nil))
	if o.MaxLifetime != 45*time.Minute {
		t.Fatalf("a limited tenant's tier lives %s", o.MaxLifetime)
	}
	// A tier that keeps warm runners keeps the install's backstop: a warm
	// runner may wait longer than the slack for its job.
	tier.Min = 1
	o = s.ec2Options(tenant{Owner: "o", Limits: config.Limits{JobDuration: 30 * time.Minute}}, tier, tenantHooks{}, health.NewTracker("t"), assigned.New(nil))
	if o.MaxLifetime != 6*time.Hour {
		t.Fatalf("a tier with warm runners lives %s", o.MaxLifetime)
	}
}

// An EC2 instance's job report marks its runner busy, which starts the job
// limit's clock, once the tier's scheduler exists; the cache hook still hears.
func TestInstanceJobReportMarksBusy(t *testing.T) {
	var heard []string
	var sched atomic.Pointer[scheduler.Scheduler]
	f := alsoMarkBusy(func(r string) { heard = append(heard, r) }, sched.Load)
	f("runner-1") // before the scheduler: no panic, the hook hears
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	launched := make(chan struct{})
	s := scheduler.New(scheduler.Options{Max: 1, Logger: slog.New(slog.DiscardHandler), JIT: oneJIT{},
		Provisioner: blockingProv{launched}})
	sched.Store(s)
	s.Reconcile(ctx, 1)
	<-launched
	if idle := s.IdleRunners(-time.Hour); len(idle) != 1 {
		t.Fatalf("idle %v before the report", idle)
	}
	f("runner-2")
	if len(heard) != 2 {
		t.Fatalf("heard %v", heard)
	}
	if idle := s.IdleRunners(-time.Hour); len(idle) != 0 {
		t.Fatalf("idle %v: the report did not mark the runner busy", idle)
	}
	alsoMarkBusy(nil, sched.Load)("runner-3") // no cache hook
}

type oneJIT struct{}

func (oneJIT) Generate(context.Context, core.RunnerSpec) (string, string, error) {
	return "runner-2", "jit", nil
}

// blockingProv's runner runs until its context ends.
type blockingProv struct{ launched chan<- struct{} }

func (p blockingProv) Launch(ctx context.Context, _, _ string, _ core.RunnerSpec, _ func()) error {
	close(p.launched)
	<-ctx.Done()
	return nil
}

func (blockingProv) Name() string { return "fake" }

// The health file lists the tenants with their limits only when there is
// something to say: an install alone and unlimited lists none.
func TestLiveTenantsReportLimits(t *testing.T) {
	install := &servedTenant{t: tenant{}, bound: scheduler.NewTenant("", 0)}
	l := &liveTenants{}
	l.add(install)
	if got := l.tenants(nil, nil); got != nil {
		t.Fatalf("an unlimited install alone: %+v", got)
	}
	flagged := tenantstate.Flags{tenantstate.Install: {Type: "CryptoCurrency:EC2/BitcoinTool.B!DNS", Severity: 8, Count: 1}}
	if got := l.tenants(nil, flagged); len(got) != 1 || got[0].Flag == nil || got[0].Flag.Severity != 8 {
		t.Fatalf("an unlimited install alone, flagged: %+v", got)
	}
	acme := &servedTenant{t: tenant{ID: "acme", Limits: config.Limits{Runners: 2, VCPU: 2, JobDuration: 30 * time.Minute}, Refused: []string{"big"}},
		bound: scheduler.NewTenant("acme", 2)}
	l.add(acme)
	l.skip(tenant{ID: "aaa", Limits: config.Limits{VCPU: 1}}, "none of its tiers is within its limits")
	got := l.tenants(nil, nil)
	if len(got) != 3 || got[0].ID != "" || got[1].ID != "aaa" || got[2].ID != "acme" {
		t.Fatalf("tenants = %+v", got)
	}
	if a := got[2]; a.Limits != (health.Limits{Runners: 2, VCPU: 2, JobDuration: "30m0s"}) || len(a.Refused) != 1 {
		t.Fatalf("acme = %+v", a)
	}
	if got[1].NotServed == "" {
		t.Fatalf("a tenant not served does not say why: %+v", got[1])
	}
	// A flag on a tenant this daemon does not serve still shows.
	got = l.tenants(nil, tenantstate.Flags{"gone": {Type: "x", Count: 1}, "acme": {Type: "y", Count: 1}})
	if len(got) != 4 || got[3].ID != "gone" || got[3].Flag == nil || got[3].NotServed == "" || got[2].Flag == nil || got[2].Flag.Type != "y" {
		t.Fatalf("tenants with flags = %+v", got)
	}
}

// A tenant whose re-runs GitHub will refuse says so in the health file, the
// install alone included.
func TestLiveTenantsReportRefusedReruns(t *testing.T) {
	api := &permitRerunAPI{err: fmt.Errorf("%w: installation 7 grants actions: %q", rerun.ErrPermanent, "read")}
	w := rerun.New(rerun.Options{API: api, Poll: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	deadline := time.After(5 * time.Second)
	for w.Refused() == "" {
		select {
		case <-deadline:
			t.Fatal("the watcher never checked")
		case <-time.After(time.Millisecond):
		}
	}
	l := &liveTenants{}
	l.add(&servedTenant{t: tenant{}, bound: scheduler.NewTenant("", 0), rerun: w})
	got := l.tenants(nil, nil)
	if len(got) != 1 || !strings.Contains(got[0].RerunRefused, `actions: "read"`) {
		t.Fatalf("tenants = %+v", got)
	}
	l = &liveTenants{}
	l.add(&servedTenant{t: tenant{}, bound: scheduler.NewTenant("", 0), rerun: rerun.New(rerun.Options{API: &countingRerunAPI{}})})
	if got := l.tenants(nil, nil); got != nil {
		t.Fatalf("an install whose re-runs are not refused: %+v", got)
	}
}

// permitRerunAPI is a rerun API that answers whether re-runs are permitted.
type permitRerunAPI struct {
	countingRerunAPI
	err error
}

func (a *permitRerunAPI) Permitted(context.Context) error { return a.err }

// A tenant's listener, provisioner and scheduler name it on every job event,
// as its tiers and runners are named only within it; the install's name
// none.
func TestJobEventsNameTheirTenant(t *testing.T) {
	events := &eventLog{}
	s := &shard{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler), events: events}
	tier := config.Tier{Name: "t", EC2: &config.EC2Tier{InstanceTypes: []string{"c8a.large"}}}
	for _, id := range []string{"acme", ""} {
		ten := tenant{ID: id, Owner: "o/" + id}
		lc := s.listenerConfig(ten, tier, tenantHooks{}, health.NewTracker("t"), assigned.New(nil), s.log, nil)
		lc.Events.Record(jobevent.Event{Kind: jobevent.Assigned})
		s.ec2Options(ten, tier, tenantHooks{}, health.NewTracker("t"), assigned.New(nil)).Events.Record(jobevent.Event{Kind: jobevent.Launched})
		s.stopRecorder(ten, "t", health.NewTracker("t"))(scheduler.Stop{Runner: "r"})
	}
	ev := events.all()
	if len(ev) != 6 {
		t.Fatalf("%d events, want 6", len(ev))
	}
	for i, e := range ev {
		if want := map[bool]string{true: "acme", false: ""}[i < 3]; e.Tenant != want {
			t.Errorf("event %d (%s): tenant %q, want %q", i, e.Kind, e.Tenant, want)
		}
	}
}

// A tier's listener reports the IDs of the runners it registers to the
// tenant's hook, which the job identity matches runners by.
func TestListenerReportsRunnerIDs(t *testing.T) {
	s := &shard{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler)}
	var gotName string
	var gotID int64
	hooks := tenantHooks{onRunnerID: func(name string, id int64) { gotName, gotID = name, id }}
	c := s.listenerConfig(tenant{Owner: "tenant-1"}, config.Tier{Name: "t"}, hooks, health.NewTracker("t"), assigned.New(nil), slog.New(slog.DiscardHandler), nil)
	if c.OnRunnerID == nil {
		t.Fatal("the listener does not report runner IDs")
	}
	c.OnRunnerID("runner-1", 900)
	if gotName != "runner-1" || gotID != 900 {
		t.Fatalf("reported %q %d", gotName, gotID)
	}
}

// With an EC2 cache, the identity hooks note each runner's ID in the job
// registry, which Discover then matches the runner's job by.
func TestIdentityHooksNoteRunnerIDs(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	jobs, err := jobidentity.NewRegistry(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)
	cfg := &config.Config{Tiers: []config.Tier{{Name: "t", Provisioner: config.ProvisionerEC2, EC2: &config.EC2Tier{Cache: true}}}}
	if !cfg.UsesEC2Cache() {
		t.Fatal("the test config uses no EC2 cache")
	}
	s := &shard{cfg: cfg, log: slog.New(slog.DiscardHandler), cacheJobs: jobs}
	hooks, err := s.identityHooks(context.Background(), tenant{URL: "https://github.com/acme", Token: "pat"})
	if err != nil {
		t.Fatal(err)
	}
	if hooks.onRunnerID == nil {
		t.Fatal("the hooks do not note runner IDs")
	}
	// The noted ID reaches the runner's lookup once it registers.
	hooks.onRunnerID("runner-1", 900)
	if err := jobs.Register("runner-1", "172.16.0.2"); err != nil {
		t.Fatal(err)
	}
	cands := &jobidentity.Candidates{}
	cands.Offer(jobidentity.Job{Repository: "acme/app", RunID: 1})
	f := &idFinder{}
	jobs.Discover(context.Background(), "runner-1", cands, f, noResolve{})
	if f.got != 900 {
		t.Fatalf("the runner's lookup got ID %d, want 900", f.got)
	}
}

// idFinder records the runner ID it is asked about and reports a job, so
// Discover stops at once.
type idFinder struct{ got int64 }

func (f *idFinder) RunnerJob(_ context.Context, _ string, _ int64, _ string, runnerID int64) (int64, bool, error) {
	f.got = runnerID
	return 1, true, nil
}

// noResolve leaves the identity unresolved; the test looks only at the lookup.
type noResolve struct{}

func (noResolve) Resolve(context.Context, jobidentity.Job) (jobidentity.Identity, error) {
	return jobidentity.Identity{}, errors.New("not resolved in this test")
}

func TestExtraTenant(t *testing.T) {
	cfg := &config.Config{AppClientID: "Iv1", RunnerGroup: "home", Owner: "base"}
	jwt := ghauth.NewJWT("Iv1", nil)
	got := extraTenant(cfg, config.Tenant{ID: "t1", URL: "https://github.com/acme", InstallationID: 7}, "base", jwt)
	if got.Owner != "base/t1" {
		t.Fatalf("owner = %q: it scopes the reaper, and must differ from the install's", got.Owner)
	}
	if got.Auth.InstallationID != 7 || got.Auth.JWT != jwt || got.Token != "" {
		t.Fatalf("auth = %+v: the tenant would act as another installation", got.Auth)
	}
	if got.URL != "https://github.com/acme" || got.RunnerGroup != "home" || !got.KeepOnClose {
		t.Fatalf("tenant = %+v", got)
	}
	if got.Limits != (config.Limits{Runners: config.DefaultTenantRunners, VCPU: config.DefaultTenantVCPU, JobDuration: config.DefaultTenantJobDuration}) {
		t.Fatalf("limits = %+v: a tenant with none set runs under the defaults", got.Limits)
	}
	if got := extraTenant(cfg, config.Tenant{ID: "t1", RunnerGroup: "own"}, "base", nil); got.RunnerGroup != "own" {
		t.Fatalf("group = %q", got.RunnerGroup)
	}
}

// A tenant whose entry names its runner group by id registers there, and
// one whose group is not ready (0) is not served: by name alone its scale
// sets could go in a group of that name the organization keeps for itself.
// An entry without one finds the group by name, as before.
func TestTenantGroupByID(t *testing.T) {
	cfg := &config.Config{AppClientID: "Iv1", RunnerGroup: "home"}
	id := func(n int64) *int64 { return &n }
	if got := extraTenant(cfg, config.Tenant{ID: "t1", RunnerGroup: "firerunner", RunnerGroupID: id(42)}, "base", nil); got.RunnerGroupID != 42 || got.GroupPending {
		t.Fatalf("ready group: %+v", got)
	}
	if got := extraTenant(cfg, config.Tenant{ID: "t1", RunnerGroup: "firerunner", RunnerGroupID: id(0)}, "base", nil); got.RunnerGroupID != 0 || !got.GroupPending {
		t.Fatalf("group not ready: %+v", got)
	}
	if got := extraTenant(cfg, config.Tenant{ID: "t1"}, "base", nil); got.RunnerGroupID != 0 || got.GroupPending || got.RunnerGroup != "home" {
		t.Fatalf("no id: %+v", got)
	}
	s := &shard{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler)}
	lc := s.listenerConfig(tenant{RunnerGroup: "firerunner", RunnerGroupID: 42}, config.Tier{Name: "t"}, tenantHooks{}, health.NewTracker("t"), assigned.New(nil), s.log, nil)
	if lc.RunnerGroupID != 42 || lc.RunnerGroup != "firerunner" {
		t.Fatalf("listener config: group %q id %d", lc.RunnerGroup, lc.RunnerGroupID)
	}

	// Its run registers nothing, and says why it is not served.
	live := &liveTenants{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runTenant(ctx, func() config.Tenant {
			return config.Tenant{ID: "acme", URL: "https://github.com/acme", InstallationID: 7, Tiers: []string{"small"}, RunnerGroup: "firerunner", RunnerGroupID: id(0)}
		}, nil, live, "base", nil)
	}()
	var why string
	waitFor(t, "the tenant to be skipped", func() bool {
		live.mu.Lock()
		defer live.mu.Unlock()
		if len(live.skipped) == 1 {
			why = live.skipped[0].NotServed
		}
		return why != ""
	})
	// Its run ends with ctx, forgetting it.
	cancel()
	<-done
	if !strings.Contains(why, "runner group is not ready") {
		t.Fatalf("not served because %q", why)
	}
}

// A tenant's scale sets authenticate as its own installation, with the shard's
// one JWT source: the library is given no key.
func TestListenerConfigIsTheTenantsApp(t *testing.T) {
	s := &shard{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler)}
	jwt := ghauth.NewJWT("Iv1", nil)
	ten := tenant{URL: "https://github.com/acme", Auth: ghauth.App{InstallationID: 7, JWT: jwt}}
	lc := s.listenerConfig(ten, config.Tier{Name: "t", Max: 3}, tenantHooks{}, health.NewTracker("t"), assigned.New(nil), s.log, nil)
	if lc.App.InstallationID != 7 || lc.App.JWT != jwt || lc.URL != ten.URL || lc.MaxRunners != 3 || lc.WaitForSession {
		t.Fatalf("listener config = %+v", lc)
	}
	// The install of a shard waits for sessions another shard holds.
	ten.WaitForSession = true
	if lc := s.listenerConfig(ten, config.Tier{Name: "t"}, tenantHooks{}, health.NewTracker("t"), assigned.New(nil), s.log, nil); !lc.WaitForSession {
		t.Fatal("WaitForSession not passed to the listener")
	}
}

// A tier's scheduler and listener share its tenant's bound and limits: the
// scheduler holds launches past the bound and ends jobs past the limit,
// reporting both in the tier's health, and the listener records a job
// assigned meanwhile as held.
func TestTierGetsItsTenantsLimits(t *testing.T) {
	s := &shard{cfg: &config.Config{}, log: slog.New(slog.DiscardHandler)}
	ten := tenant{ID: "acme", Limits: config.Limits{Runners: 1, JobDuration: 30 * time.Minute}}
	bound := scheduler.NewTenant("acme", 1)
	tracker := health.NewTracker("acme/t")
	tier := config.Tier{Name: "t", Max: 3}
	o := s.schedulerOptions(ten, tier, bound, tracker, nil, nil, s.log)
	if o.Tenant != bound || o.Tier != "t" || o.MaxJob != 30*time.Minute || o.Max != 3 {
		t.Fatalf("scheduler options = %+v", o)
	}
	o.OnHold(2, "at its limit")
	if h := tracker.Snapshot().Held; h == nil || h.Jobs != 2 {
		t.Fatalf("a hold is not in the tier's health: %+v", h)
	}
	o.OnStop(scheduler.Stop{Runner: "r", Kind: scheduler.StopJobDuration, Reason: "past"})
	if n := tracker.Snapshot().Stopped[scheduler.StopJobDuration]; n != 1 {
		t.Fatalf("a stop is not in the tier's health: %d", n)
	}

	held := heldBy(func() *scheduler.Scheduler { return nil })
	if n, kind, why := held(); n != 0 || kind != "" || why != "" {
		t.Fatalf("before the scheduler: %d %q %q", n, kind, why)
	}
	sched := scheduler.New(o)
	lc := s.listenerConfig(ten, tier, tenantHooks{}, tracker, assigned.New(nil), s.log, heldBy(func() *scheduler.Scheduler { return sched }))
	if lc.Held == nil {
		t.Fatal("the listener does not ask the tier's scheduler what it holds")
	}
	if n, _, _ := lc.Held(); n != 0 {
		t.Fatalf("held %d", n)
	}
	// Held at its limit, the kind comes with the reason.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bound.Hold("billing says so")
	sched.Reconcile(ctx, 1)
	if n, kind, why := lc.Held(); n != 1 || kind != "held" || !strings.Contains(why, "billing says so") {
		t.Fatalf("held %d %q %q, want 1 held by its tenant", n, kind, why)
	}
}

// Tenants share tier names, so the shard's names must tell them apart, in the
// order of the runs they label.
func TestServedTenantNames(t *testing.T) {
	tiers := []config.Tier{{Name: "a"}, {Name: "b"}}
	home, other := servedTenant{tiers: tiers}, servedTenant{t: tenant{ID: "t1"}, tiers: tiers}
	if got := fmt.Sprint(home.names(), other.names()); got != "[a b] [t1/a t1/b]" {
		t.Fatalf("names = %s", got)
	}
}

func TestLiveTenantsReaper(t *testing.T) {
	early, late := time.Unix(100, 0), time.Unix(200, 0)
	first := &health.Reaper{At: early, Instances: []string{"i-1"}}
	l := &liveTenants{served: []*servedTenant{
		{},
		{reaperState: func() *health.Reaper { return nil }},
		{reaperState: func() *health.Reaper { return first }},
		{reaperState: func() *health.Reaper { return &health.Reaper{At: late, Instances: []string{"i-2"}, Error: "denied"} }},
	}}
	got := l.reaper()
	if !got.At.Equal(late) || fmt.Sprint(got.Instances) != "[i-1 i-2]" || got.Error != "denied" {
		t.Fatalf("sum = %+v", got)
	}
	if len(first.Instances) != 1 {
		t.Fatalf("the sum changed a reaper's own report: %+v", first)
	}
	if (&liveTenants{served: []*servedTenant{{}}}).reaper() != nil {
		t.Fatal("no reaper reports something")
	}
}

// A tenant that cannot start is reported, is tried again, and leaves health
// when it stops.
func TestTenantLoopRetriesAFailedStart(t *testing.T) {
	live := &liveTenants{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serving := make(chan *servedTenant, 1)
	stopped := make(chan *servedTenant, 1)
	sawDown := make(chan bool, 1)
	tries := 0
	l := &tenantLoop{
		id: "t1", live: live, log: slog.New(slog.DiscardHandler), min: time.Millisecond, max: time.Millisecond,
		start: func(context.Context) (*servedTenant, error) {
			tries++
			if tries == 1 {
				return nil, errors.New("no such App")
			}
			sawDown <- slices.ContainsFunc(live.trackers(), func(tr *health.Tracker) bool {
				return tr.Snapshot().Name == "t1" && tr.Snapshot().State == health.Reconnecting
			})
			return &servedTenant{t: tenant{ID: "t1"}, trackers: []*health.Tracker{health.NewTracker("t1/a")}}, nil
		},
		serve: func(ctx context.Context, _ context.CancelFunc, st *servedTenant, _ func()) error {
			serving <- st
			<-ctx.Done()
			return nil
		},
		stop: func(_ context.Context, st *servedTenant) { stopped <- st },
	}
	done := make(chan struct{})
	go func() { l.run(ctx); close(done) }()

	st := <-serving
	if !<-sawDown {
		t.Fatal("a tenant that failed to start was not reported")
	}
	if names := trackerNames(live); names != "[t1/a]" {
		t.Fatalf("while serving, health shows %s", names)
	}
	cancel()
	if got := <-stopped; got != st {
		t.Fatal("stopped another tenant")
	}
	<-done
	if names := trackerNames(live); names != "[]" {
		t.Fatalf("after stopping, health shows %s", names)
	}
}

// The context a try runs in ends before the tenant is drained, taking its
// pools and reaper, and the tenant is then tried again.
func TestTenantLoopEndsATriesContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	tries := 0
	l := &tenantLoop{
		id: "t1", live: &liveTenants{}, log: slog.New(slog.DiscardHandler), min: time.Millisecond, max: time.Millisecond,
		start: func(tctx context.Context) (*servedTenant, error) {
			tries++
			if tries == 1 {
				go func() { <-tctx.Done(); close(ended) }()
				return &servedTenant{t: tenant{ID: "t1"}}, nil
			}
			cancel()
			return nil, errors.New("done")
		},
		serve: func(context.Context, context.CancelFunc, *servedTenant, func()) error { return errors.New("restart") },
		stop:  func(context.Context, *servedTenant) { <-ended },
	}
	l.run(ctx)
	if tries != 2 {
		t.Fatalf("tries = %d, want it tried again after stopping", tries)
	}
}

// Between the tries of a tenant that fails to start, idle runs (its reaper),
// and it has returned before the next try starts; it does not run while the
// tenant is served.
func TestTenantLoopIdlesBetweenTries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var idling atomic.Int32
	idled := make(chan struct{}, 4)
	serving := make(chan bool, 1)
	tries := 0
	l := &tenantLoop{
		id: "t1", live: &liveTenants{}, log: slog.New(slog.DiscardHandler), min: 20 * time.Millisecond, max: 20 * time.Millisecond,
		idle: func(ctx context.Context) {
			idling.Add(1)
			defer idling.Add(-1)
			idled <- struct{}{}
			<-ctx.Done()
		},
		start: func(context.Context) (*servedTenant, error) {
			tries++
			if idling.Load() != 0 {
				t.Error("a try started while idle still ran")
			}
			if tries < 3 {
				return nil, errors.New("no such App")
			}
			return &servedTenant{t: tenant{ID: "t1"}}, nil
		},
		serve: func(ctx context.Context, _ context.CancelFunc, _ *servedTenant, _ func()) error {
			serving <- idling.Load() == 0
			<-ctx.Done()
			return nil
		},
		stop: func(context.Context, *servedTenant) {},
	}
	done := make(chan struct{})
	go func() { l.run(ctx); close(done) }()
	if !<-serving {
		t.Fatal("idle ran while the tenant was served")
	}
	if n := len(idled); n != 2 {
		t.Fatalf("idle ran %d times for 2 failed tries", n)
	}
	cancel()
	<-done
}

// A panic in idle is recovered: the loop waits on and tries again.
func TestTenantLoopIdlePanicIsRecovered(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tries := 0
	l := &tenantLoop{
		id: "t1", live: &liveTenants{}, log: slog.New(slog.DiscardHandler), min: time.Millisecond, max: time.Millisecond,
		idle: func(context.Context) { panic("idle bug") },
		start: func(context.Context) (*servedTenant, error) {
			tries++
			if tries == 2 {
				cancel()
			}
			return nil, errors.New("no such App")
		},
	}
	l.run(ctx)
	if tries != 2 {
		t.Fatalf("tries = %d, want a second try after idle panicked", tries)
	}
}

// A tenant this shard holds but does not serve, none of its tiers being
// within its limits, has its reaper run until it ends: the hot runners a
// crashed run left end at the tenant's lifetime, not never. With no scale
// set, it deregisters no runner, and keeps no pool.
func TestSkippedTenantIsReaped(t *testing.T) {
	type call struct {
		o   ec2.ReaperOptions
		end <-chan struct{}
	}
	calls := make(chan call, 1)
	s := &shard{cfg: &config.Config{AppClientID: "Iv1", EC2Reaper: "on"}, log: slog.New(slog.DiscardHandler)}
	s.cfg.Firecracker.MaxVMLifetime = 6 * time.Hour
	s.reap = func(ctx context.Context, o ec2.ReaperOptions) {
		calls <- call{o, ctx.Done()}
		<-ctx.Done()
	}
	id := int64(42)
	hour := config.Duration(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runTenant(ctx, func() config.Tenant {
			return config.Tenant{ID: "acme", URL: "https://github.com/acme", InstallationID: 7, Tiers: []string{"unknown"},
				RunnerGroup: "firerunner", RunnerGroupID: &id, Limits: &config.TenantLimits{MaxJobDuration: &hour}}
		}, nil, &liveTenants{}, "base", nil)
	}()
	c := <-calls
	if c.o.Owner != "base/acme" || c.o.Remove != nil || len(c.o.PooledTiers) != 0 ||
		c.o.MaxLifetime != time.Hour+tenantHotIdle+jobLifetimeSlack || c.o.Suspended == nil {
		t.Fatalf("reaper options: %+v", c.o)
	}
	select {
	case <-c.end:
		t.Fatal("the reaper ended while the tenant was still held")
	default:
	}
	cancel()
	<-done
}

// reapUnserved keeps a tenant's stopped pools while it waits to try again,
// and runs nothing with the reaper off.
func TestReapUnservedOptions(t *testing.T) {
	var got []ec2.ReaperOptions
	s := &shard{cfg: &config.Config{EC2Reaper: "on"}, log: slog.New(slog.DiscardHandler)}
	s.reap = func(_ context.Context, o ec2.ReaperOptions) { got = append(got, o) }
	ten := tenant{ID: "acme", Owner: "base/acme", Tiers: []config.Tier{
		{Name: "ec2", Provisioner: "ec2"}, {Name: "fc", Provisioner: "firecracker"}}}
	s.reapUnserved(context.Background(), ten, s.log)
	if len(got) != 1 || !got[0].PooledTiers["ec2"] || got[0].PooledTiers["fc"] || got[0].Remove != nil || got[0].Owner != "base/acme" {
		t.Fatalf("options: %+v", got)
	}
	s.cfg.EC2Reaper = "off"
	s.reapUnserved(context.Background(), ten, s.log)
	if len(got) != 1 {
		t.Fatal("reaped with the reaper off")
	}

	// A shard's tenant loop reaps the tenant as listed now while it waits.
	s.cfg.EC2Reaper = "on"
	l := s.loop(func() tenant { return ten }, &liveTenants{})
	if l.idle == nil {
		t.Fatal("the tenant loop reaps nothing while it waits")
	}
	l.idle(context.Background())
	if len(got) != 2 || got[1].Owner != "base/acme" || !got[1].PooledTiers["ec2"] {
		t.Fatalf("loop's idle options: %+v", got)
	}
}

func trackerNames(l *liveTenants) string {
	names := []string{}
	for _, tr := range l.trackers() {
		names = append(names, tr.Snapshot().Name)
	}
	return fmt.Sprint(names)
}

// A key in another region is signed with there.
func TestKMSClientUsesTheKeysRegion(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	cfg := &config.Config{AWSRegion: "us-east-1", AppKMSKey: "arn:aws:kms:eu-west-1:111122223333:key/0aaa"}
	c, err := kmsClient(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Options().Region; got != "eu-west-1" {
		t.Fatalf("region = %s, want the key's", got)
	}
	cfg.AppKMSKey = "alias/github-app"
	if c, _ := kmsClient(context.Background(), cfg); c.Options().Region != "us-east-1" {
		t.Fatalf("an alias left the VM's region: %s", c.Options().Region)
	}
}

// causeProv's runner runs until its context ends, or release closes, and
// sends the context's cause.
type causeProv struct {
	launched chan<- string
	release  <-chan struct{}
	cause    chan<- error
}

func (p causeProv) Launch(ctx context.Context, name, _ string, _ core.RunnerSpec, _ func()) error {
	p.launched <- name
	select {
	case <-ctx.Done():
	case <-p.release:
	}
	p.cause <- context.Cause(ctx)
	return nil
}

func (causeProv) Name() string { return "fake" }

// A process exiting leaves its EC2 tiers' busy runners to the next one, and
// waits for a microVM's job, which ends with it.
func TestDrainHandsOffOnlyEC2Tiers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	launched := make(chan string, 2)
	release := make(chan struct{})
	fcCause, ec2Cause := make(chan error, 1), make(chan error, 1)
	st := &servedTenant{log: slog.New(slog.DiscardHandler), tiers: []config.Tier{
		{Name: "vm"}, {Name: "cloud", Provisioner: config.ProvisionerEC2},
	}}
	for _, p := range []causeProv{{launched, release, fcCause}, {launched, release, ec2Cause}} {
		sched := scheduler.New(scheduler.Options{Max: 1, Provisioner: p, JIT: oneJIT{}, Logger: slog.New(slog.DiscardHandler)})
		st.scheds = append(st.scheds, sched)
		sched.Reconcile(ctx, 1)
		<-launched
		sched.MarkBusy("runner-2")
	}
	cancel()
	drained := make(chan struct{})
	go func() { st.drain(true); close(drained) }()
	select {
	case err := <-ec2Cause:
		if !errors.Is(err, core.ErrHandedOff) {
			t.Fatalf("EC2 runner's cause = %v, want ErrHandedOff", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the EC2 tier's busy runner was not handed off")
	}
	select {
	case err := <-fcCause:
		t.Fatalf("the microVM's busy runner ended (%v); its job is waited for", err)
	case <-drained:
		t.Fatal("drain did not wait for the microVM's job")
	default:
	}
	close(release)
	if err := <-fcCause; err != nil {
		t.Fatalf("microVM runner's cause = %v, want none", err)
	}
	<-drained
}

// Only a process told to exit, or a tenant handed to another shard, hands
// off, and only what the next one will find and end: not a tenant removed,
// nor without the reaper on and an --owner that outlives the host.
func TestHandsOff(t *testing.T) {
	exiting, exit := context.WithCancel(context.Background())
	exit()
	removed, drop := context.WithCancelCause(context.Background())
	drop(errTenantRemoved)
	stopped, stop := context.WithCancel(context.Background())
	stop()
	handedOff, handOff := context.WithCancelCause(context.Background())
	handOff(errTenantHandedOff)
	for _, c := range []struct {
		name    string
		exiting context.Context
		ec2     bool
		reaper  string
		tenant  context.Context
		want    bool
	}{
		{"exiting", exiting, true, "on", stopped, true},
		{"not exiting", context.Background(), true, "on", stopped, false},
		{"in a test", nil, true, "on", stopped, false},
		{"tenant removed", exiting, true, "on", removed, false},
		{"no EC2", exiting, false, "on", stopped, false},
		{"reaper dry-run", exiting, true, "dry-run", stopped, false},
		{"reaper off", exiting, true, "off", stopped, false},
		{"no --owner", exiting, true, "on", stopped, false},
		{"handed off", context.Background(), true, "on", handedOff, true},
		{"handed off, no EC2", context.Background(), false, "on", handedOff, false},
		{"handed off, reaper dry-run", context.Background(), true, "dry-run", handedOff, false},
		{"no --owner, handed off", context.Background(), true, "on", handedOff, false},
	} {
		owner := "dogfood"
		if strings.HasPrefix(c.name, "no --owner") {
			owner = ""
		}
		s := &shard{cfg: &config.Config{EC2Reaper: c.reaper, Owner: owner}, exiting: c.exiting}
		if c.ec2 {
			s.ec2Client = &ec2.Client{}
		}
		if got := s.handsOff(c.tenant); got != c.want {
			t.Errorf("%s: handsOff = %v, want %v", c.name, got, c.want)
		}
		p := s.stopPlan(c.tenant)
		want := tenantStop{handOff: c.want, sessionsFirst: c.tenant == handedOff, remove: c.tenant == removed}
		if p != want {
			t.Errorf("%s: stopPlan = %+v, want %+v", c.name, p, want)
		}
	}

	// A removed tenant whose lease has lapsed deletes nothing: another
	// shard may serve its account under the same scale set names.
	held, lapsed := context.WithValue(context.Background(), leaseKey{}, func() bool { return false }),
		context.WithValue(context.Background(), leaseKey{}, func() bool { return true })
	s := &shard{cfg: &config.Config{EC2Reaper: "on", Owner: "dogfood"}}
	for _, c := range []struct {
		name   string
		parent context.Context
		want   bool
	}{{"lease held", held, true}, {"lease lapsed", lapsed, false}} {
		ctx, drop := context.WithCancelCause(c.parent)
		drop(errTenantRemoved)
		if p := s.stopPlan(ctx); p.remove != c.want {
			t.Errorf("removed, %s: stopPlan = %+v, want remove %v", c.name, p, c.want)
		}
	}

	// Planned while it held, then lapsed as its runners finished: it
	// deletes nothing after all.
	lapsing := false
	ctx, drop := context.WithCancelCause(context.WithValue(context.Background(), leaseKey{}, func() bool { return lapsing }))
	drop(errTenantRemoved)
	p := s.stopPlan(ctx)
	if !p.removesNow(ctx) {
		t.Fatal("a removal under its lease does not remove")
	}
	lapsing = true
	if p.removesNow(ctx) {
		t.Fatal("a removal whose lease lapsed while it drained removes")
	}
}
