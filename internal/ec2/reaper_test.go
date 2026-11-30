package ec2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/firerunnerhq/firerunner/internal/core"
)

// put adds an instance to the fake as a previous firerunner left it.
func (f *fakeEC2) put(tags map[string]string, state types.InstanceStateName, launched time.Time, spot bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	i := &fakeInstance{
		id: fmt.Sprintf("i-%04d", f.next), ip: fmt.Sprintf("10.0.2.%d", f.next),
		itype: "c7a.xlarge", subnet: "subnet-a", state: state, tags: map[string]string{},
		volumeTags: map[string]string{}, spotTags: map[string]string{}, launched: launched,
		// As the harness's tier launches them.
		image: "ami-0abc", rootDevice: "/dev/sda1", groups: []string{"sg-1"},
	}
	i.volumes = map[string]string{i.rootDevice: "vol-" + i.id}
	i.attachedAt = map[string]time.Time{i.rootDevice: launched}
	i.kept = map[string]bool{}
	i.tokens, i.hops = types.HttpTokensStateRequired, 1
	for k, v := range tags {
		i.tags[k] = v
		i.volumeTags[k] = v // firerunner tags volumes like their instances
	}
	if spot {
		i.spot = true
		i.spotReq = "sir-" + i.id
		for k, v := range tags {
			i.spotTags[k] = v
		}
	}
	f.instances[i.id] = i
	f.order = append(f.order, i.id)
	return i.id
}

// signPool tags an instance with the pool and disk MACs c's pool would have
// given it, from its own owner and tier tags and its image and volumes now.
func (f *fakeEC2) signPool(c *Client, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.instances[id]
	i.tags[TagPoolMAC] = c.poolMAC(i.tags[TagOwner], i.tags[TagTier], id)
	image, root, volumes, _ := diskOf(f.view(i))
	i.tags[TagPoolDiskMAC] = c.diskMAC(i.tags[TagOwner], i.tags[TagTier], id, image, root, volumes)
}

// signRunner tags an instance with the runner MAC c would have given it, from
// its own owner, tier and runner tags.
func (f *fakeEC2) signRunner(c *Client, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.instances[id]
	i.tags[TagRunnerMAC] = c.runnerMAC(i.tags[TagOwner], i.tags[TagTier], i.tags[TagRunner], id)
}

// githubRunners plays GitHub for the reaper: busy runners refuse removal.
type githubRunners struct {
	busy    map[string]bool
	removed []string
	failing bool
}

func (g *githubRunners) remove(_ context.Context, _, runner string) error {
	if g.failing {
		return fmt.Errorf("503")
	}
	if g.busy[runner] {
		return core.ErrRunnerBusy
	}
	g.removed = append(g.removed, runner)
	return nil
}

func reaperFor(f *fakeEC2, g *githubRunners, mut func(*ReaperOptions)) (*Reaper, *Client) {
	c := NewClient(f, nil, time.Hour, quietLog())
	o := ReaperOptions{Owner: "test-owner", Remove: g.remove, MaxLifetime: 6 * time.Hour, PooledTiers: map[string]bool{"pooled": true}}
	if mut != nil {
		mut(&o)
	}
	return c.NewReaper(o), c
}

var old = time.Now().Add(-10 * time.Minute)

func job(runner string, extra ...string) map[string]string {
	t := map[string]string{TagOwner: "test-owner", TagTier: "cloud", TagRunner: runner}
	for i := 0; i+1 < len(extra); i += 2 {
		t[extra[i]] = extra[i+1]
	}
	return t
}

func TestReaper_StoppedOrphanIsTerminatedWithItsRequestCancelled(t *testing.T) {
	// A pooled instance a crashed firerunner had claimed: its job ended and
	// it stopped. Nobody will terminate it but the reaper.
	f := newFakeEC2(t)
	id := f.put(job("r1", TagPool, PoolClaimed), types.InstanceStateNameStopped, old, true)
	g := &githubRunners{}
	r, _ := reaperFor(f, g, nil)
	rep, err := r.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Instances, []string{id}) || f.state(id) != types.InstanceStateNameShuttingDown {
		t.Fatalf("report %+v, state %q", rep, f.state(id))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.cancelled["sir-"+id] || len(f.termWithOpenRequest) != 0 {
		t.Fatalf("spot request cancelled=%v, terminated-before-cancel %v", f.cancelled["sir-"+id], f.termWithOpenRequest)
	}
}

func TestReaper_RunningOrphanIdleIsDeregisteredAndTerminated(t *testing.T) {
	f := newFakeEC2(t)
	id := f.put(job("idle-runner"), types.InstanceStateNameRunning, old, false)
	g := &githubRunners{}
	r, c := reaperFor(f, g, nil)
	f.signRunner(c, id)
	r.Sweep(context.Background())
	if !slices.Equal(g.removed, []string{"idle-runner"}) || f.state(id) != types.InstanceStateNameShuttingDown {
		t.Fatalf("removed %v, state %q", g.removed, f.state(id))
	}
}

func TestReaper_RunningOrphanBusyIsLeftUntilItStops(t *testing.T) {
	// The chaos case: firerunner killed mid-job and restarted. The job must
	// finish; the instance is ended by the first sweep after it stops.
	f := newFakeEC2(t)
	id := f.put(job("busy-runner", TagPool, PoolClaimed), types.InstanceStateNameRunning, old, true)
	g := &githubRunners{busy: map[string]bool{"busy-runner": true}}
	r, c := reaperFor(f, g, nil)
	f.signRunner(c, id)
	rep, _ := r.Sweep(context.Background())
	if f.state(id) != types.InstanceStateNameRunning || !slices.Equal(rep.Busy, []string{id}) {
		t.Fatalf("busy orphan: state %q report %+v", f.state(id), rep)
	}
	f.setState(id, types.InstanceStateNameStopped) // the job ended; it powered off
	r.Sweep(context.Background())
	if f.state(id) != types.InstanceStateNameShuttingDown || len(f.openSpotRequests()) != 0 {
		t.Fatalf("after the job: state %q open requests %v", f.state(id), f.openSpotRequests())
	}
}

func TestReaper_LeavesWhatItMustNotTouch(t *testing.T) {
	f := newFakeEC2(t)
	live := f.put(job("live"), types.InstanceStateNameRunning, old, false)
	young := f.put(job("young"), types.InstanceStateNameRunning, time.Now(), false)
	pooled := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	foreign := f.put(map[string]string{TagOwner: "someone-else", TagTier: "cloud", TagRunner: "x"}, types.InstanceStateNameStopped, old, false)
	g := &githubRunners{}
	r, c := reaperFor(f, g, nil)
	f.signPool(c, pooled)
	c.track(live)
	rep, _ := r.Sweep(context.Background())
	if len(rep.Instances) != 0 || len(g.removed) != 0 {
		t.Fatalf("reaped %v, deregistered %v", rep.Instances, g.removed)
	}
	for _, id := range []string{live, young, pooled, foreign} {
		if s := f.state(id); s == types.InstanceStateNameShuttingDown {
			t.Errorf("%s was terminated", id)
		}
	}
}

func TestReaper_PoolInstanceOfATierWithoutAPool(t *testing.T) {
	f := newFakeEC2(t)
	id := f.put(job("", TagPool, PoolReady, TagTier, "unpooled"), types.InstanceStateNameStopped, old, true)
	r, _ := reaperFor(f, &githubRunners{}, nil)
	r.Sweep(context.Background())
	if f.state(id) != types.InstanceStateNameShuttingDown {
		t.Fatalf("state %q, want the leftover pool instance terminated", f.state(id))
	}
}

func TestReaper_PoolInstanceFailingItsMAC(t *testing.T) {
	// The pool never uses a pool instance without a valid MAC; the reaper
	// ends one the pool could not (its request would not cancel then), or
	// that appeared since. One just launched is not signed yet: it waits
	// out the grace period.
	f := newFakeEC2(t)
	forged := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	otherKey := f.put(job("", TagPool, PoolWarming, TagTier, "pooled"), types.InstanceStateNameRunning, old, true)
	young := f.put(job("", TagPool, PoolWarming, TagTier, "pooled"), types.InstanceStateNameRunning, time.Now(), true)
	signed := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	r, c := reaperFor(f, &githubRunners{}, nil)
	f.signPool(c, signed)
	f.signPool(NewClient(f, nil, time.Hour, quietLog()), otherKey)
	rep, err := r.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(rep.Instances)
	if want := []string{forged, otherKey}; !slices.Equal(rep.Instances, want) {
		t.Fatalf("reaped %v, want %v", rep.Instances, want)
	}
	if !slices.Equal(rep.Young, []string{young}) || f.state(young) != types.InstanceStateNameRunning || f.state(signed) != types.InstanceStateNameStopped {
		t.Fatalf("young %v; states: young %s, signed %s", rep.Young, f.state(young), f.state(signed))
	}
}

// With no Remove, as for a tenant no scale set serves, a running orphan is
// never deregistered: it is left until MaxLifetime ends it.
func TestReaper_NoRemoveLeavesOrphansToTheLifetime(t *testing.T) {
	f := newFakeEC2(t)
	idle := f.put(job("idle-runner"), types.InstanceStateNameRunning, old, false)
	aged := f.put(job("aged-runner"), types.InstanceStateNameRunning, time.Now().Add(-7*time.Hour), false)
	r, c := reaperFor(f, &githubRunners{}, func(o *ReaperOptions) { o.Remove = nil })
	f.signRunner(c, idle)
	f.signRunner(c, aged)
	rep, err := r.Sweep(context.Background())
	if err != nil || f.state(idle) != types.InstanceStateNameRunning || f.state(aged) != types.InstanceStateNameShuttingDown ||
		!slices.Equal(rep.Instances, []string{aged}) {
		t.Fatalf("err %v, idle %q, aged %q, report %+v", err, f.state(idle), f.state(aged), rep)
	}
}

func TestReaper_MaxLifetimeEndsEvenABusyOrphan(t *testing.T) {
	f := newFakeEC2(t)
	id := f.put(job("stuck"), types.InstanceStateNameRunning, time.Now().Add(-7*time.Hour), false)
	g := &githubRunners{busy: map[string]bool{"stuck": true}}
	r, _ := reaperFor(f, g, nil)
	r.Sweep(context.Background())
	if f.state(id) != types.InstanceStateNameShuttingDown {
		t.Fatalf("state %q, want a 7h-old orphan terminated", f.state(id))
	}
}

// A suspended tenant's orphan, which a restarted firerunner no longer
// tracks, is ended even while its runner is busy; once resumed, a busy one is
// left to finish again.
func TestReaper_SuspendedTenantsBusyOrphanIsEnded(t *testing.T) {
	f := newFakeEC2(t)
	busy := f.put(job("busy-runner"), types.InstanceStateNameRunning, old, true)
	g := &githubRunners{busy: map[string]bool{"busy-runner": true}}
	why := "abuse report"
	r, c := reaperFor(f, g, func(o *ReaperOptions) { o.Suspended = func() string { return why } })
	f.signRunner(c, busy)
	rep, _ := r.Sweep(context.Background())
	if f.state(busy) != types.InstanceStateNameShuttingDown || !slices.Equal(rep.Instances, []string{busy}) || len(f.openSpotRequests()) != 0 {
		t.Fatalf("suspended: state %q, report %+v, open requests %v", f.state(busy), rep, f.openSpotRequests())
	}

	why = ""
	other := f.put(job("busy-2"), types.InstanceStateNameRunning, old, false)
	g.busy["busy-2"] = true
	f.signRunner(c, other)
	r.Sweep(context.Background())
	if f.state(other) != types.InstanceStateNameRunning {
		t.Fatalf("resumed: a busy orphan was ended: %q", f.state(other))
	}
}

func TestReaper_LookupFailureLeavesTheOrphan(t *testing.T) {
	f := newFakeEC2(t)
	id := f.put(job("r"), types.InstanceStateNameRunning, old, false)
	r, c := reaperFor(f, &githubRunners{failing: true}, nil)
	f.signRunner(c, id)
	r.Sweep(context.Background())
	if f.state(id) != types.InstanceStateNameRunning {
		t.Fatalf("state %q: terminated without knowing whether it ran a job", f.state(id))
	}
}

func TestReaper_CancelsSpotRequestsWithoutAnInstance(t *testing.T) {
	f := newFakeEC2(t)
	gone := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameTerminated, old, true)
	kept := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	r, c := reaperFor(f, &githubRunners{}, nil)
	f.signPool(c, kept)
	rep, _ := r.Sweep(context.Background())
	if !slices.Equal(rep.SpotRequests, []string{"sir-" + gone}) {
		t.Fatalf("cancelled %v, want only the request whose instance is gone", rep.SpotRequests)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelled["sir-"+kept] {
		t.Fatal("cancelled the request of a live pool instance")
	}
}

// TestReaper_LeavesOneTimeRequestsAlone: a cold spot instance's one-time
// request carries the owner tag and may still read active for a moment after
// the instance ends. It can never launch a replacement, so the reaper must
// neither cancel nor count it (#131).
func TestReaper_LeavesOneTimeRequestsAlone(t *testing.T) {
	f := newFakeEC2(t)
	f.lagClose = true
	id := f.put(job("runner-1"), types.InstanceStateNameShuttingDown, old, false)
	f.mu.Lock()
	f.instances[id].spot = true
	f.instances[id].spotTags = map[string]string{TagOwner: "test-owner"}
	f.mu.Unlock()
	r, _ := reaperFor(f, &githubRunners{}, nil)
	rep, err := r.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.SpotRequests) != 0 {
		t.Fatalf("reaper cancelled %v, want no one-time request touched", rep.SpotRequests)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelled["sir-once-"+id] {
		t.Fatal("cancelled a one-time request")
	}
}

func TestReaper_DryRunChangesNothing(t *testing.T) {
	f := newFakeEC2(t)
	stopped := f.put(job("a", TagPool, PoolClaimed), types.InstanceStateNameStopped, old, true)
	running := f.put(job("b"), types.InstanceStateNameRunning, old, false)
	gone := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameTerminated, old, true)
	g := &githubRunners{}
	r, c := reaperFor(f, g, func(o *ReaperOptions) { o.DryRun = true })
	f.signRunner(c, running)
	rep, _ := r.Sweep(context.Background())
	if len(rep.Instances) != 2 || len(rep.SpotRequests) != 1 {
		t.Fatalf("dry-run report %+v, want 2 instances and 1 request", rep)
	}
	if f.state(stopped) != types.InstanceStateNameStopped || f.state(running) != types.InstanceStateNameRunning || len(g.removed) != 0 {
		t.Fatal("dry run changed something")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelled["sir-"+gone] || len(f.terminated) != 0 {
		t.Fatal("dry run cancelled or terminated")
	}
	// The orphan request a dry run leaves open is the state under test, not
	// one the fake's end-of-test invariants should report: close it here.
	f.cancelled["sir-"+gone] = true
}

func TestReaper_NeverTerminatesWithAnOpenRequest(t *testing.T) {
	f := newFakeEC2(t)
	id := f.put(job("a", TagPool, PoolClaimed), types.InstanceStateNameStopped, old, true)
	f.cancelErrs = 1
	r, _ := reaperFor(f, &githubRunners{}, nil)
	r.Sweep(context.Background())
	if f.state(id) != types.InstanceStateNameStopped {
		t.Fatal("terminated although the spot request could not be cancelled")
	}
	r.Sweep(context.Background()) // the next sweep succeeds
	if f.state(id) != types.InstanceStateNameShuttingDown {
		t.Fatalf("state %q after the retry", f.state(id))
	}
}

func TestReaper_ClaimedByThisProcessIsLeftAlone(t *testing.T) {
	// A claim in flight is tagged claimed but owned here: never reaped.
	h := readyPool(t, 1)
	in, err := h.p.pool.claim(context.Background(), "runner-x")
	if err != nil {
		t.Fatal(err)
	}
	h.f.mu.Lock()
	h.f.instances[in.id].launched = old
	h.f.mu.Unlock()
	r := h.p.c.NewReaper(ReaperOptions{Owner: "test-owner", Remove: (&githubRunners{}).remove, PooledTiers: map[string]bool{"cloud-4c": true}})
	rep, _ := r.Sweep(context.Background())
	if len(rep.Instances) != 0 {
		t.Fatalf("reaped a claim this process holds: %v", rep.Instances)
	}
}

func TestReaper_YoungAreReportedAndLastIsKept(t *testing.T) {
	// A pooled instance a job just started has a fresh LaunchTime (AWS
	// resets it on start): an orphan sweep must wait, and say so.
	f := newFakeEC2(t)
	young := f.put(job("r", TagPool, PoolClaimed), types.InstanceStateNameRunning, time.Now(), true)
	r, _ := reaperFor(f, &githubRunners{busy: map[string]bool{"r": true}}, nil)
	r.o.Interval = time.Hour
	if _, ok := r.Last(); ok {
		t.Fatal("a report before any sweep")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if rep, ok := r.Last(); ok {
			if !slices.Equal(rep.Young, []string{young}) || len(rep.Instances) != 0 || rep.At.IsZero() {
				t.Fatalf("report = %+v", rep)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no report from Run")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
}

func TestReaper_StoppedOrphanIsNotDeregistered(t *testing.T) {
	// The runner name on a stopped claimed instance may belong to a live
	// cold launch that fell back after the claim failed: never deregister it.
	f := newFakeEC2(t)
	f.put(job("shared-name", TagPool, PoolClaimed), types.InstanceStateNameStopped, old, true)
	g := &githubRunners{}
	r, _ := reaperFor(f, g, nil)
	r.Sweep(context.Background())
	if len(g.removed) != 0 {
		t.Fatalf("deregistered %v for a stopped instance", g.removed)
	}
}

func TestReaper_YoungRequestOfAnUnlistedInstanceIsKept(t *testing.T) {
	// A pool instance launched while the sweep lists: its request is listed,
	// the instance not yet. The request must not be cancelled.
	f := newFakeEC2(t)
	id := f.put(job("", TagPool, PoolWarming, TagTier, "pooled"), types.InstanceStateNamePending, time.Now(), true)
	f.invisible[id] = true
	r, _ := reaperFor(f, &githubRunners{}, nil)
	rep, _ := r.Sweep(context.Background())
	if len(rep.SpotRequests) != 0 {
		t.Fatalf("cancelled %v: a young request whose instance was not listed yet", rep.SpotRequests)
	}
}

func TestReaper_RequestOfATrackedInstanceIsKept(t *testing.T) {
	f := newFakeEC2(t)
	id := f.put(job("", TagPool, PoolWarming, TagTier, "pooled"), types.InstanceStateNamePending, old, true)
	f.invisible[id] = true
	r, c := reaperFor(f, &githubRunners{}, nil)
	c.track(id)
	rep, _ := r.Sweep(context.Background())
	if len(rep.SpotRequests) != 0 {
		t.Fatalf("cancelled %v: the request of an instance this process tracks", rep.SpotRequests)
	}
}

func TestReaper_ReadsEveryPage(t *testing.T) {
	f := newFakeEC2(t)
	f.pageSize = 2
	for i := range 5 {
		f.put(job(fmt.Sprintf("r%d", i), TagPool, PoolClaimed), types.InstanceStateNameStopped, old, true)
	}
	gone := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameTerminated, old, true)
	r, _ := reaperFor(f, &githubRunners{}, nil)
	rep, err := r.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Instances) != 5 {
		t.Fatalf("reaped %d of 5 stopped orphans across pages", len(rep.Instances))
	}
	if !slices.Contains(rep.SpotRequests, "sir-"+gone) {
		t.Fatalf("missed the orphan request on a later page: %v", rep.SpotRequests)
	}
}

// A tenant removed from the tenants list keeps nothing: its pool, a busy
// runner left by a stop, and a pool launch its pool had in flight, once
// that is old enough to judge. Another owner's instance stays.
func TestEndAll_LeavesNothingOfARemovedTenant(t *testing.T) {
	f := newFakeEC2(t)
	ready := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	busy := f.put(job("busy-runner"), types.InstanceStateNameRunning, old, true)
	warming := f.put(job("", TagPool, PoolWarming, TagTier, "pooled"), types.InstanceStateNameRunning, time.Now(), true)
	foreign := f.put(map[string]string{TagOwner: "someone-else", TagTier: "cloud", TagRunner: "x"}, types.InstanceStateNameStopped, old, false)
	g := &githubRunners{busy: map[string]bool{"busy-runner": true}}
	_, c := reaperFor(f, g, nil)
	f.signPool(c, ready)
	f.signPool(c, warming)
	f.signRunner(c, busy)
	o := ReaperOptions{Owner: "test-owner", Remove: g.remove, PooledTiers: map[string]bool{"pooled": true}, Grace: 50 * time.Millisecond, Logger: quietLog()}

	rep, err := c.EndAll(context.Background(), o, "removed from the tenants list")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(rep.Instances)
	if want := []string{ready, busy, warming}; !slices.Equal(rep.Instances, want) {
		t.Fatalf("ended %v, want %v", rep.Instances, want)
	}
	for _, id := range []string{ready, busy, warming} {
		if s := f.state(id); s != types.InstanceStateNameShuttingDown {
			t.Errorf("%s: state %q, want terminated", id, s)
		}
	}
	for _, id := range []string{foreign} {
		if s := f.state(id); s != types.InstanceStateNameStopped {
			t.Errorf("%s: state %q, want left alone", id, s)
		}
	}
	if open := f.openSpotRequests(); len(open) != 0 {
		t.Fatalf("spot requests left open: %v", open)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.termWithOpenRequest) != 0 {
		t.Fatalf("terminated with its request open: %v", f.termWithOpenRequest)
	}
}

// A daemon stopping still sweeps once, as nothing would sweep for the
// tenant after, then skips the wait for what is too young, and says so.
func TestEndAll_StopsWithItsContext(t *testing.T) {
	f := newFakeEC2(t)
	ready := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	young := f.put(job("", TagPool, PoolWarming, TagTier, "pooled"), types.InstanceStateNameRunning, time.Now(), true)
	_, c := reaperFor(f, &githubRunners{}, nil)
	f.signPool(c, ready)
	f.signPool(c, young)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep, err := c.EndAll(ctx, ReaperOptions{Owner: "test-owner", Grace: 5 * time.Minute, Logger: quietLog()}, "removed")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the context's", err)
	}
	if !slices.Equal(rep.Instances, []string{ready}) || f.state(young) != types.InstanceStateNameRunning {
		t.Fatalf("ended %v, young %q: want the first sweep only", rep.Instances, f.state(young))
	}
}

// Proceed is asked before each sweep: one it refuses sweeps nothing, and
// the second sweep is skipped once it refuses, with its error.
func TestEndAll_AsksBeforeEachSweep(t *testing.T) {
	f := newFakeEC2(t)
	ready := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	_, c := reaperFor(f, &githubRunners{}, nil)
	f.signPool(c, ready)
	listed := errors.New("the tenant is listed again")
	asked := 0
	o := ReaperOptions{Owner: "test-owner", Grace: 10 * time.Millisecond, Logger: quietLog(),
		Proceed: func(context.Context) error {
			asked++
			if asked > 1 {
				return listed
			}
			return nil
		}}
	rep, err := c.EndAll(context.Background(), o, "removed")
	if !errors.Is(err, listed) || asked != 2 {
		t.Fatalf("err = %v after %d asks, want the refusal at the second", err, asked)
	}
	if !slices.Equal(rep.Instances, []string{ready}) {
		t.Fatalf("ended %v, want the first sweep's", rep.Instances)
	}

	f2 := newFakeEC2(t)
	kept := f2.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	_, c2 := reaperFor(f2, &githubRunners{}, nil)
	f2.signPool(c2, kept)
	o.Proceed = func(context.Context) error { return listed }
	if _, err := c2.EndAll(context.Background(), o, "removed"); !errors.Is(err, listed) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if s := f2.state(kept); s != types.InstanceStateNameStopped {
		t.Fatalf("state %q: swept though refused", s)
	}
}

// A dry run changes nothing, so it sweeps once and does not wait.
func TestEndAll_DryRunSweepsOnce(t *testing.T) {
	f := newFakeEC2(t)
	ready := f.put(job("", TagPool, PoolReady, TagTier, "pooled"), types.InstanceStateNameStopped, old, true)
	_, c := reaperFor(f, &githubRunners{}, nil)
	f.signPool(c, ready)
	rep, err := c.EndAll(context.Background(), ReaperOptions{Owner: "test-owner", Grace: 5 * time.Minute, DryRun: true, Logger: quietLog()}, "removed")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Instances, []string{ready}) || f.state(ready) != types.InstanceStateNameStopped {
		t.Fatalf("would end %v, state %q", rep.Instances, f.state(ready))
	}
}
