package listener

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"

	"github.com/firerunnerhq/firerunner/internal/assigned"
	"github.com/firerunnerhq/firerunner/internal/core"
	"github.com/firerunnerhq/firerunner/internal/health"
	"github.com/firerunnerhq/firerunner/internal/jobidentity"
	"github.com/firerunnerhq/firerunner/internal/scheduler"
)

// fakeSession is one message session. While failing is set, GetMessage
// errors as the library does once its retries give up; otherwise it hands
// out queued messages, or an empty long poll.
type fakeSession struct {
	assigned int // initial TotalAssignedJobs
	failing  atomic.Bool
	// failAcquire makes AcquireJobs fail; dels records deleted messages.
	failAcquire atomic.Bool
	delMu       sync.Mutex
	dels        []int
	msgs        chan *scaleset.RunnerScaleSetMessage
	closed      atomic.Bool
	gets        atomic.Int32
}

func newFakeSession(assigned int, failing bool) *fakeSession {
	f := &fakeSession{assigned: assigned, msgs: make(chan *scaleset.RunnerScaleSetMessage, 8)}
	f.failing.Store(failing)
	return f
}

func (f *fakeSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{
		SessionID:  uuid.New(),
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: f.assigned},
	}
}

func (f *fakeSession) GetMessage(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	f.gets.Add(1)
	if f.failing.Load() {
		return nil, errors.New(`request GET https://pipelines/messages failed(status="503 Service Unavailable")`)
	}
	select {
	case m := <-f.msgs:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Millisecond):
		return nil, nil // empty long poll
	}
}

func (f *fakeSession) DeleteMessage(_ context.Context, id int) error {
	f.delMu.Lock()
	defer f.delMu.Unlock()
	f.dels = append(f.dels, id)
	return nil
}

func (f *fakeSession) deleted() []int {
	f.delMu.Lock()
	defer f.delMu.Unlock()
	return append([]int(nil), f.dels...)
}

func (f *fakeSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	if f.failAcquire.Load() {
		return nil, errors.New("acquire: 503")
	}
	return ids, nil
}
func (f *fakeSession) Close(context.Context) error { f.closed.Store(true); return nil }

// message builds a message whose statistics assign n jobs.
func message(id, n int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{MessageID: id, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: n}}
}

// opener hands out sessions in order; when it runs out it keeps returning
// the last one's error, or a fresh healthy session.
type opener struct {
	mu       sync.Mutex
	results  []openResult
	calls    int
	sessions []*fakeSession
}

type openResult struct {
	sess *fakeSession
	err  error
}

func (o *opener) open(context.Context) (session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls++
	if len(o.results) == 0 {
		return nil, errors.New(`status="503 Service Unavailable"`)
	}
	r := o.results[0]
	if len(o.results) > 1 {
		o.results = o.results[1:]
	}
	if r.err != nil {
		return nil, r.err
	}
	o.sessions = append(o.sessions, r.sess)
	return r.sess, nil
}

// opened returns how many sessions were opened.
func (o *opener) opened() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.sessions)
}

func fastReconnect(t *testing.T) {
	t.Helper()
	oldMin, oldMax, oldReset := reconnectMin, reconnectMax, reconnectReset
	reconnectMin, reconnectMax, reconnectReset = time.Millisecond, 5*time.Millisecond, time.Hour
	t.Cleanup(func() { reconnectMin, reconnectMax, reconnectReset = oldMin, oldMax, oldReset })
}

func testScaleSet(name string, first *fakeSession, o *opener, tr *health.Tracker) *ScaleSet {
	return &ScaleSet{
		cfg:        Config{Name: name, MaxRunners: 4},
		log:        testLogger(),
		session:    first,
		open:       o.open,
		health:     tr,
		scaleSetID: 1,
	}
}

// fakeProv is a provisioner whose runners live until their context is
// cancelled or release is closed.
type fakeProv struct {
	mu        sync.Mutex
	launched  int
	cancelled int
	release   chan struct{}
}

func newFakeProv() *fakeProv { return &fakeProv{release: make(chan struct{})} }

func (p *fakeProv) Launch(ctx context.Context, _, _ string, _ core.RunnerSpec, _ func()) error {
	p.mu.Lock()
	p.launched++
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		p.mu.Lock()
		p.cancelled++
		p.mu.Unlock()
	case <-p.release:
	}
	return nil
}
func (p *fakeProv) Name() string { return "fake" }
func (p *fakeProv) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.launched, p.cancelled
}

type fakeJIT struct{ n atomic.Int32 }

func (j *fakeJIT) Generate(context.Context, core.RunnerSpec) (string, string, error) {
	return "runner-" + string(rune('a'+j.n.Add(1))), "jit", nil
}

// tier wires a ScaleSet to a real scheduler, as main does.
type tier struct {
	ss    *ScaleSet
	sched *scheduler.Scheduler
	prov  *fakeProv
	done  chan error
}

func startTier(ctx context.Context, ss *ScaleSet, max int) *tier {
	prov := newFakeProv()
	sched := scheduler.New(scheduler.Options{
		Max: max, Spec: core.RunnerSpec{}, Provisioner: prov, JIT: &fakeJIT{}, Logger: testLogger(),
	})
	t := &tier{ss: ss, sched: sched, prov: prov, done: make(chan error, 1)}
	go func() {
		t.done <- ss.Run(ctx,
			func(ctx context.Context, desired int) int { sched.Reconcile(ctx, desired); return sched.Running() },
			sched.MarkBusy,
			sched.MarkCompleted,
			sched.Capacity)
	}()
	return t
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReconnect_TierIsolation(t *testing.T) {
	// Tier A's session fails repeatedly and its reconnects fail too; tier B
	// keeps taking work throughout. A recovers once GitHub does, and neither
	// tier is drained or cancelled.
	fastReconnect(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	trA := health.NewTracker("a")
	healed := newFakeSession(1, false)
	oA := &opener{results: []openResult{
		{err: errors.New(`status="503 Service Unavailable"`)},
		{err: errors.New(`status="502 Bad Gateway"`)},
		{sess: healed},
	}}
	firstA := newFakeSession(0, true)
	a := startTier(ctx, testScaleSet("a", firstA, oA, trA), 4)

	firstB := newFakeSession(0, false)
	b := startTier(ctx, testScaleSet("b", firstB, &opener{}, health.NewTracker("b")), 4)
	firstB.msgs <- message(1, 2)

	eventually(t, "tier B to launch 2 runners", func() bool { l, _ := b.prov.counts(); return l == 2 })
	eventually(t, "tier A to reconnect", func() bool { return trA.Snapshot().Reconnects == 1 })
	if !firstA.closed.Load() {
		t.Fatal("tier A's failed session was not closed")
	}
	// The healed session's initial statistics (1 assigned job) drive A.
	eventually(t, "tier A to launch from its new session's statistics", func() bool { l, _ := a.prov.counts(); return l == 1 })
	if s := trA.Snapshot(); s.State != health.Connected || s.LastError == "" {
		t.Fatalf("tier A health = %+v, want connected with the last error kept", s)
	}
	// B keeps working after A's outage.
	firstB.msgs <- message(2, 3)
	eventually(t, "tier B to launch a third runner", func() bool { l, _ := b.prov.counts(); return l == 3 })

	for name, tr := range map[string]*tier{"a": a, "b": b} {
		select {
		case err := <-tr.done:
			t.Fatalf("tier %s Run returned %v; a reconnect must not end it", name, err)
		default:
		}
		if _, c := tr.prov.counts(); c != 0 {
			t.Fatalf("tier %s had %d runners cancelled", name, c)
		}
	}
	cancel()
	for _, tr := range []*tier{a, b} {
		if err := <-tr.done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Run after cancel = %v", err)
		}
	}
}

func TestReconnect_FatalErrorStopsOnlyThatTier(t *testing.T) {
	fastReconnect(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	trA := health.NewTracker("a")
	oA := &opener{results: []openResult{
		{err: exchangeErr},
	}}
	a := startTier(ctx, testScaleSet("a", newFakeSession(0, true), oA, trA), 4)
	firstB := newFakeSession(0, false)
	b := startTier(ctx, testScaleSet("b", firstB, &opener{}, health.NewTracker("b")), 4)

	select {
	case err := <-a.done:
		if !errors.Is(err, ErrFatal) {
			t.Fatalf("tier A Run = %v, want ErrFatal", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tier A did not stop on a 401")
	}
	if s := trA.Snapshot(); s.State != health.Failed || s.LastError == "" {
		t.Fatalf("tier A health = %+v, want failed", s)
	}
	oA.mu.Lock()
	calls := oA.calls
	oA.mu.Unlock()
	if calls != 1 {
		t.Fatalf("tier A retried a fatal error %d times", calls)
	}
	// Tier B carries on.
	firstB.msgs <- message(1, 1)
	eventually(t, "tier B to launch", func() bool { l, _ := b.prov.counts(); return l == 1 })
	select {
	case err := <-b.done:
		t.Fatalf("tier B stopped: %v", err)
	default:
	}
}

func TestReconnect_BusyRunnersSurvive(t *testing.T) {
	// Runners busy with jobs are untouched by a reconnect, and the desired
	// count after it comes from the new session's statistics: lower demand
	// cancels no busy runner, higher demand launches more.
	for _, c := range []struct {
		name         string
		after        int // TotalAssignedJobs in the new session
		wantLaunched int
	}{
		{"demand drops to 0", 0, 2},
		{"demand rises to 3", 3, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			fastReconnect(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			first := newFakeSession(2, false)
			next := newFakeSession(c.after, false)
			o := &opener{results: []openResult{{sess: next}}}
			tr := startTier(ctx, testScaleSet("a", first, o, health.NewTracker("a")), 4)

			eventually(t, "two runners", func() bool { l, _ := tr.prov.counts(); return l == 2 })
			for _, name := range []string{"runner-b", "runner-c"} {
				tr.sched.MarkBusy(name)
			}
			first.failing.Store(true)
			eventually(t, "the new session to be polled", func() bool { return o.opened() == 1 && next.gets.Load() > 1 })
			eventually(t, "launches from the new statistics", func() bool { l, _ := tr.prov.counts(); return l == c.wantLaunched })

			time.Sleep(20 * time.Millisecond) // let any wrong cancel land
			if _, cancelled := tr.prov.counts(); cancelled != 0 {
				t.Fatalf("%d busy runners cancelled across the reconnect", cancelled)
			}
			if n := tr.sched.Running(); n != c.wantLaunched {
				t.Fatalf("scheduler tracks %d runners, want %d", n, c.wantLaunched)
			}
		})
	}
}

func TestReconnect_BackoffGrowsAndIsCapped(t *testing.T) {
	fastReconnect(t)
	reconnectMin, reconnectMax = time.Millisecond, 4*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := health.NewTracker("a")
	o := &opener{} // every open fails with a 503
	done := make(chan error, 1)
	ss := testScaleSet("a", newFakeSession(0, true), o, tr)
	go func() { done <- ss.Run(ctx, func(context.Context, int) int { return 0 }, nil, nil, nil) }()

	var peak float64
	eventually(t, "several attempts", func() bool {
		if b := tr.Snapshot().BackoffSeconds; b > peak {
			peak = b
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.calls >= 8
	})
	// Capped at reconnectMax plus 20% jitter.
	if limit := (4 * time.Millisecond).Seconds() * 1.2; peak > limit {
		t.Fatalf("backoff reached %vs, cap is %vs", peak, limit)
	}
	if s := tr.Snapshot(); s.State != health.Reconnecting {
		t.Fatalf("state = %s, want reconnecting", s.State)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}

func TestIsFatal(t *testing.T) {
	cases := map[string]bool{
		`failed(status="401 Unauthorized"): bad credentials`:                     true,
		`failed(status="403 Forbidden"): resource not accessible by integration`: true,
		`failed(status="404 Not Found"): runner scale set not found`:             false, // restarts the daemon (ErrRestart), not fatal
		`failed(status="403 Forbidden"): API rate limit exceeded`:                false,
		`failed(status="503 Service Unavailable")`:                               false,
		`dial tcp: i/o timeout`:                                                  false,
		`failed(status="409 Conflict")`:                                          false,
	}
	for msg, want := range cases {
		if got := isFatal(errors.New(msg)); got != want {
			t.Errorf("isFatal(%q) = %v, want %v", msg, got, want)
		}
	}
	if isFatal(nil) {
		t.Error("isFatal(nil) = true")
	}
}

// staleTokenErr and exchangeErr are the errors actions/scaleset v0.5.0
// returns when opening a session: the broker rejecting the cached admin token
// (as on 2026-12-12), and GitHub rejecting the credentials on the exchange
// for a new one.
var (
	staleTokenErr = fmt.Errorf(`failed to create message session: failed to do the session request: %w: request POST https://broker.actions.githubusercontent.com/rest/_apis/runtime/runnerscalesets/1/sessions?api-version=6.0-preview failed(status="401 Unauthorized"): unexpected status code 401 Unauthorized: InvalidTokenException: Invalid token`, scaleset.UnauthorizedError)
	exchangeErr   = fmt.Errorf(`failed to create message session: failed to do the session request: failed to create new actions service request: failed to issue update token if needed: failed to get runner registration token on refresh: %w: request POST https://api.github.com/orgs/o/actions/runners/registration-token failed(status="401 Unauthorized"): failed to get runner registration token (401 Unauthorized): : Bad credentials`, scaleset.UnauthorizedError)
)

func TestIsStaleAdminToken(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		stale bool
	}{
		{"broker rejects the cached token", staleTokenErr, true},
		{"GitHub rejects the credentials", exchangeErr, false},
		{"a 401 the library did not classify", errors.New(`failed(status="401 Unauthorized"): bad credentials`), false},
		{"another error", errors.New(`failed(status="503 Service Unavailable")`), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := isStaleAdminToken(c.err); got != c.stale {
			t.Errorf("%s: isStaleAdminToken = %v, want %v", c.name, got, c.stale)
		}
	}
	if !isFatal(errors.New(`failed(status="401 Unauthorized"): bad credentials`)) {
		t.Error("isFatal(a 401 the library did not classify) = false")
	}
	if isFatal(staleTokenErr) {
		t.Error("isFatal(stale admin token) = true: a fresh client fixes it")
	}
	if !isFatal(exchangeErr) {
		t.Error("isFatal(rejected credentials) = false")
	}
}

func TestRenewOnStaleToken(t *testing.T) {
	made := 0
	r := &renewable[int]{cur: 1, make: func() (int, error) { made++; return 1 + made, nil }, log: testLogger()}
	var used []int
	// open runs one renewOnStaleToken whose attempts fail with errs in turn.
	open := func(errs ...error) error {
		_, err := renewOnStaleToken(context.Background(), r, func(_ context.Context, c int) (struct{}, error) {
			used = append(used, c)
			e := errs[0]
			errs = errs[1:]
			return struct{}{}, e
		})
		return err
	}
	open(exchangeErr) // credentials: a new client would fail the same way
	open(errors.New("dial tcp: i/o timeout"))
	open(nil)
	if made != 0 || fmt.Sprint(used) != "[1 1 1]" {
		t.Fatalf("clients used %v, made %d, without a stale token; want [1 1 1], 0", used, made)
	}

	// Client 1's token is stale: replaced by client 2, retried at once.
	used = nil
	if err := open(staleTokenErr, nil); err != nil || fmt.Sprint(used) != "[1 2]" || made != 1 {
		t.Fatalf("stale token: err %v, clients used %v, made %d; want nil, [1 2], 1", err, used, made)
	}
	// The fresh token is rejected too: returned for the caller's backoff,
	// after one retry, not a loop.
	used = nil
	if err := open(staleTokenErr, staleTokenErr); !isStaleAdminToken(err) || fmt.Sprint(used) != "[2 3]" {
		t.Fatalf("fresh token rejected: err %v, clients used %v; want the stale error, [2 3]", err, used)
	}

	// Only the client that failed is replaced: a caller that saw a stale
	// token on an older client does not discard a newer one.
	if c := r.renew(1, staleTokenErr); c != 3 || made != 2 {
		t.Fatalf("renewing a replaced client gave %d (made %d), want 3 (2)", c, made)
	}

	// A client that cannot be made leaves the current one, and no retry.
	r.make = func() (int, error) { return 0, errors.New("no key") }
	used = nil
	if err := open(staleTokenErr); !isStaleAdminToken(err) || fmt.Sprint(used) != "[3]" || r.get() != 3 {
		t.Fatalf("failed make: err %v, clients used %v, current %d; want the stale error, [3], 3", err, used, r.get())
	}
}

func TestReconnect_StaleAdminTokenKeepsReconnecting(t *testing.T) {
	// The broker rejects the session client's admin token. Before the fix
	// this stopped the tier for good (2026-12-12); now Run keeps trying, on
	// a fresh client, and reconnects once a token is accepted.
	fastReconnect(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := health.NewTracker("a")
	next := newFakeSession(0, false)
	o := &opener{results: []openResult{{err: staleTokenErr}, {err: staleTokenErr}, {sess: next}}}
	a := startTier(ctx, testScaleSet("a", newFakeSession(0, true), o, tr), 4)

	eventually(t, "the tier to reconnect", func() bool { return o.opened() == 1 })
	next.msgs <- message(1, 1)
	eventually(t, "a launch on the new session", func() bool { l, _ := a.prov.counts(); return l == 1 })
	select {
	case err := <-a.done:
		t.Fatalf("Run stopped on a stale admin token: %v", err)
	default:
	}
	if s := tr.Snapshot(); s.State != health.Connected {
		t.Fatalf("health = %+v, want connected", s)
	}
}

func TestReconnect_DeletedScaleSetRestarts(t *testing.T) {
	// The scale set is gone (another instance that created it deleted it on
	// shutdown). Reopening gets 404 and Run returns ErrRestart at once, for
	// the daemon to restart and register it again; it is not retried.
	fastReconnect(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := health.NewTracker("a")
	o := &opener{results: []openResult{
		{err: errors.New(`request POST .../sessions failed(status="404 Not Found"): runner scale set not found`)},
	}}
	ss := testScaleSet("a", newFakeSession(0, true), o, tr)
	done := make(chan error, 1)
	go func() { done <- ss.Run(ctx, func(context.Context, int) int { return 0 }, nil, nil, nil) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run kept retrying a deleted scale set")
	}
	if !errors.Is(err, ErrRestart) || errors.Is(err, ErrFatal) {
		t.Fatalf("Run = %v, want ErrRestart (not ErrFatal)", err)
	}
	o.mu.Lock()
	calls := o.calls
	o.mu.Unlock()
	if calls != 1 {
		t.Fatalf("opened %d times, want no retry after a 404", calls)
	}
	if s := tr.Snapshot(); s.State != health.Failed || s.LastError == "" {
		t.Fatalf("health = %+v, want failed with the 404", s)
	}
}

func TestJitterBounds(t *testing.T) {
	for range 1000 {
		if j := jitter(time.Second); j < 800*time.Millisecond || j > 1200*time.Millisecond {
			t.Fatalf("jitter(1s) = %v, outside ±20%%", j)
		}
	}
}

func TestTrackedSessionRecordsMessages(t *testing.T) {
	tr := health.NewTracker("a")
	f := newFakeSession(0, false)
	ts := trackedSession{session: f, health: tr}
	if _, err := ts.GetMessage(context.Background(), 0, 1); err != nil {
		t.Fatal(err)
	}
	if tr.Snapshot().LastMessage.IsZero() {
		t.Fatal("a successful GetMessage was not recorded")
	}
	f.failing.Store(true)
	before := tr.Snapshot().LastMessage
	_, _ = ts.GetMessage(context.Background(), 0, 1)
	if !tr.Snapshot().LastMessage.Equal(before) {
		t.Fatal("a failed GetMessage counted as a message")
	}
}

func TestTrackedSessionKeepsPendingJobs(t *testing.T) {
	tr := health.NewTracker("a")
	f := newFakeSession(0, false)
	jobs := assigned.New(&assigned.Policy{Events: []string{"pull_request"}})
	ts := trackedSession{session: f, health: tr, pending: jobs, log: slog.New(slog.DiscardHandler)}
	b := func(req int64, event string) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{RunnerRequestID: req, EventName: event}
	}
	f.msgs <- &scaleset.RunnerScaleSetMessage{JobAssignedMessages: []*scaleset.JobAssigned{
		{JobMessageBase: b(1, "push")}, {JobMessageBase: b(2, "pull_request")}}}
	if _, err := ts.GetMessage(context.Background(), 0, 1); err != nil {
		t.Fatal(err)
	}
	p := tr.Snapshot().Pending
	if p == nil || p.Jobs != 2 || p.Kept != 1 || p.ByEvent["push"] != 1 {
		t.Fatalf("pending = %+v", p)
	}
	if ok, _ := jobs.ClaimPool(); !ok {
		t.Fatal("the pull_request job did not let a launch take the pool")
	}
	if ok, _ := jobs.ClaimPool(); ok {
		t.Fatal("want one pool claim, for the pull_request job")
	}
	f.msgs <- &scaleset.RunnerScaleSetMessage{
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: b(1, "push")}},
		JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: b(2, "pull_request")}}}
	if _, err := ts.GetMessage(context.Background(), 0, 1); err != nil {
		t.Fatal(err)
	}
	if p := tr.Snapshot().Pending; p != nil {
		t.Fatalf("pending after start and completion = %+v, want none", p)
	}
}

// TestTrackedSessionOffersJobs: the jobs GitHub offers and assigns are the
// cache's candidate runs, handed on as each message arrives.
func TestTrackedSessionOffersJobs(t *testing.T) {
	f := newFakeSession(0, false)
	var offered []jobidentity.Job
	ts := trackedSession{session: f, offered: func(j jobidentity.Job) { offered = append(offered, j) }}
	base := func(run int64) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{OwnerName: "owner", RepositoryName: "repo", WorkflowRunID: run, EventName: "push", JobID: "j", JobWorkflowRef: "owner/repo/.github/workflows/ci.yml@refs/heads/main"}
	}
	f.msgs <- &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base(1)}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: base(2)}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: base(3)}}}
	if _, err := ts.GetMessage(context.Background(), 0, 1); err != nil {
		t.Fatal(err)
	}
	if len(offered) != 2 || offered[0].RunID != 1 || offered[1].RunID != 2 ||
		offered[0].Repository != "owner/repo" || offered[0].Event != "push" || offered[0].WorkflowRef == "" {
		t.Fatalf("offered = %+v, want runs 1 and 2 (not the started one) with their repository and event", offered)
	}
}

func TestTrackedSessionCountsJobsAssignedBeforeIt(t *testing.T) {
	jobs := assigned.New(&assigned.Policy{Events: []string{"pull_request"}})
	ts := trackedSession{session: newFakeSession(2, false), pending: jobs}
	if st := ts.Session().Statistics; st == nil || st.TotalAssignedJobs != 2 {
		t.Fatalf("session statistics = %+v", st)
	}
	for i := range 2 {
		if ok, _ := jobs.ClaimPool(); !ok {
			t.Fatalf("claim %d: a job assigned before the session may not take the pool", i)
		}
	}
	if ok, _ := jobs.ClaimPool(); ok {
		t.Fatal("more pool claims than jobs")
	}
}

func TestJobAssignedAttrsOmitMissingTimes(t *testing.T) {
	keys := func(attrs []any) string {
		var ks []string
		for i := 0; i < len(attrs); i += 2 {
			ks = append(ks, attrs[i].(string))
		}
		return strings.Join(ks, ",")
	}
	if got := keys(jobAssignedAttrs(scaleset.JobMessageBase{JobID: "j"})); strings.Contains(got, "githubDelay") || strings.Contains(got, "queuedAt") {
		t.Fatalf("attrs without times = %s", got)
	}
	q := time.Date(2026, 10, 25, 23, 0, 0, 0, time.UTC)
	attrs := jobAssignedAttrs(scaleset.JobMessageBase{QueueTime: q, ScaleSetAssignTime: q.Add(1500 * time.Millisecond)})
	if !strings.HasSuffix(keys(attrs), "queuedAt,assignedAt,githubDelay") || attrs[len(attrs)-1] != 1500*time.Millisecond {
		t.Fatalf("attrs = %v", attrs)
	}
}

func TestRecycleReconnectsAndStatsAreRecorded(t *testing.T) {
	fastReconnect(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := health.NewTracker("a")
	first := newFakeSession(0, false)
	next := newFakeSession(2, false)
	o := &opener{results: []openResult{{sess: next}}}
	ss := testScaleSet("a", first, o, tr)
	tier := startTier(ctx, ss, 4)

	if _, _, ok := ss.Stats(); ok {
		t.Fatal("stats reported before any message")
	}
	first.msgs <- &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{
		TotalAvailableJobs: 3, TotalAssignedJobs: 1, TotalRegisteredRunners: 5,
	}}
	eventually(t, "the message's statistics recorded", func() bool {
		st, at, ok := ss.Stats()
		return ok && st.TotalAvailableJobs == 3 && st.TotalRegisteredRunners == 5 && !at.IsZero()
	})

	if !ss.Recycle("test") {
		t.Fatal("Recycle reported no live session")
	}
	eventually(t, "a new session after the recycle", func() bool { return o.opened() == 1 && next.gets.Load() > 0 })
	if !first.closed.Load() {
		t.Fatal("the recycled session was not closed")
	}
	// A recycle is not a failure: no reconnect, no error, no backoff.
	if h := tr.Snapshot(); h.State != health.Connected || h.Reconnects != 0 || h.LastError != "" {
		t.Fatalf("health after a recycle = %+v", h)
	}
	// The new session's statistics drive demand as after any reconnect.
	eventually(t, "launches from the new session", func() bool { l, _ := tier.prov.counts(); return l == 2 })
	select {
	case err := <-tier.done:
		t.Fatalf("Run returned %v after a recycle", err)
	default:
	}
}

func TestChaosExitAfterDelete(t *testing.T) {
	// The fault switch exits once GitHub accepted the deletion, which since
	// actions/scaleset v0.5.0 follows acting on the message. Run it in a child
	// process, since it calls os.Exit.
	if os.Getenv("FR_CHAOS_CHILD") == "1" {
		f := newFakeSession(0, false)
		ts := trackedSession{session: f, chaos: chaosExitAfterDelete()}
		_ = ts.DeleteMessage(context.Background(), 42)
		os.Exit(0) // not reached when chaos is on
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestChaosExitAfterDelete$")
	cmd.Env = append(os.Environ(), "FR_CHAOS_CHILD=1", "FR_CHAOS_EXIT_AFTER_DELETE=1")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 137 || !strings.Contains(string(out), "after deleting message 42") {
		t.Fatalf("child exit = %v, output:\n%s", err, out)
	}
	// Off by default: DeleteMessage passes through.
	f := newFakeSession(0, false)
	if err := (trackedSession{session: f}).DeleteMessage(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
}

func TestRecycleWithoutALiveSession(t *testing.T) {
	ss := testScaleSet("a", newFakeSession(0, false), &opener{}, nil)
	if ss.Recycle("before Run") {
		t.Fatal("Recycle reported success with no session running")
	}
}

func TestCloseKeepsACreatedScaleSetWhenAsked(t *testing.T) {
	// A nil client: Close must not reach it.
	sess := &fakeSession{}
	s := &ScaleSet{cfg: Config{KeepOnClose: true}, log: testLogger(), session: sess, scaleSetID: 4, created: true}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sess.closed.Load() {
		t.Fatal("the message session was not closed")
	}
}
