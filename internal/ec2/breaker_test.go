package ec2

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/firerunnerhq/firerunner/internal/config"
	"github.com/firerunnerhq/firerunner/internal/core"
)

func TestBreakers_BackOffDoublesToTheCapAndSuccessCloses(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := newBreakers()
	b.now = func() time.Time { return now }
	o := option{"spot", "c8a.xlarge", "subnet-a"}
	for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		if i > 0 {
			now = b.open[o].until // refused again once the last backoff ended
		}
		b.fail(o, "InsufficientInstanceCapacity")
		if got := b.open[o].until.Sub(now); got != want {
			t.Fatalf("refusal %d: backs off %v, want %v", i+1, got, want)
		}
	}
	if !b.blocked(o) {
		t.Fatal("not blocked while backing off")
	}
	now = now.Add(10 * time.Minute)
	if b.blocked(o) {
		t.Fatal("still blocked once the backoff passed")
	}
	b.succeeded(o)
	b.fail(o, "InsufficientInstanceCapacity")
	if got := b.open[o].until.Sub(now); got != breakerBase {
		t.Fatalf("after a success the next refusal backs off %v, want %v", got, breakerBase)
	}
}

func TestBreakers_ConcurrentRefusalsCountOnce(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := newBreakers()
	b.now = func() time.Time { return now }
	o := option{"spot", "c8a.xlarge", "subnet-a"}
	for range 6 { // six launches chose o before it opened
		b.fail(o, "InsufficientInstanceCapacity")
	}
	if t0 := b.open[o]; t0.failures != 1 || t0.until.Sub(now) != breakerBase {
		t.Fatalf("after one burst: %d failures, backoff %v; want 1, %v", t0.failures, t0.until.Sub(now), breakerBase)
	}
}

func TestBreakers_QuietOptionStartsOver(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := newBreakers()
	b.now = func() time.Time { return now }
	o := option{"spot", "c8a.xlarge", "subnet-a"}
	for range 6 {
		b.fail(o, "InsufficientInstanceCapacity")
		now = b.open[o].until // each refusal after the last backoff ended
	}
	now = now.Add(7 * 24 * time.Hour) // never tried again: nothing closed it
	b.fail(o, "InsufficientInstanceCapacity")
	if got := b.open[o].until.Sub(now); got != breakerBase {
		t.Fatalf("a refusal a week later backs off %v, want %v", got, breakerBase)
	}
	if !b.open[o].since.Equal(now) {
		t.Fatalf("since = %v, want the new refusal", b.open[o].since)
	}
}

// An interruption backs its option off from interruptBase, doubling with each
// one after a backoff ended up to interruptMax; a successful launch there
// does not end it, as it does a refusal's.
func TestBreakers_InterruptionBacksOffLongerAndOutlastsASuccess(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := newBreakers()
	b.now = func() time.Time { return now }
	o := option{"spot", "m8a.large", "subnet-a"}
	for i, want := range []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 2 * time.Hour} {
		if i > 0 {
			now = b.interrupted[o].until // taken back again once the last backoff ended
		}
		b.interrupt(o, "Server.SpotInstanceTermination")
		if got := b.interrupted[o].until.Sub(now); got != want {
			t.Fatalf("interruption %d: backs off %v, want %v", i+1, got, want)
		}
	}
	b.succeeded(o) // a launch there worked
	if !b.blocked(o) {
		t.Fatal("a successful launch ended an interruption's backoff")
	}
	if bs := (&Client{breakers: b}).Breakers(); len(bs) != 1 || bs[0].Reason != "Server.SpotInstanceTermination" || bs[0].Failures != 5 {
		t.Fatalf("breakers = %+v, want the interruption", bs)
	}
	now = now.Add(2 * time.Hour)
	if b.blocked(o) {
		t.Fatal("still blocked once the backoff passed")
	}
	now = now.Add(interruptQuiet + time.Second) // quiet: starts over
	b.interrupt(o, "Server.SpotInstanceTermination")
	if got := b.interrupted[o].until.Sub(now); got != interruptBase {
		t.Fatalf("after a quiet spell an interruption backs off %v, want %v", got, interruptBase)
	}
}

// Interruptions while an option backs off (AWS takes several back at once,
// or keeps taking them) count once, but push the end out by the current step.
func TestBreakers_InterruptionsWhileBackingOffExtendWithoutDoubling(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	now := start
	b := newBreakers()
	b.now = func() time.Time { return now }
	o := option{"spot", "m8a.large", "subnet-a"}
	for range 4 { // a batch
		b.interrupt(o, "Server.SpotInstanceTermination")
	}
	if tr := b.interrupted[o]; tr.failures != 1 || tr.until.Sub(start) != interruptBase {
		t.Fatalf("after a batch: %d failures, backoff %v; want 1, %v", tr.failures, tr.until.Sub(start), interruptBase)
	}
	now = start.Add(10 * time.Minute)
	b.interrupt(o, "Server.SpotInstanceTermination")
	if tr := b.interrupted[o]; tr.failures != 1 || !tr.until.Equal(now.Add(interruptBase)) {
		t.Fatalf("10 minutes in: %d failures, until +%v; want 1, until 10m+%v", tr.failures, tr.until.Sub(start), interruptBase)
	}
	// A refusal while backing off keeps its end: it is only a launch that
	// chose the option before it opened.
	b.fail(o, "InsufficientInstanceCapacity")
	until := b.open[o].until
	now = now.Add(10 * time.Second)
	b.fail(o, "InsufficientInstanceCapacity")
	if !b.open[o].until.Equal(until) {
		t.Fatalf("a refusal while backing off moved its end from %v to %v", until, b.open[o].until)
	}
}

// After an interruption, launches try the option last even once one has
// launched there.
func TestLaunch_InterruptedOptionStaysLastAfterALaunchThere(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.EC2.Market = config.MarketSpot
		o.EC2.InstanceTypes = []string{"c8a.xlarge"}
	})
	h.p.c.breakers.interrupt(option{config.MarketSpot, "c8a.xlarge", "subnet-a"}, "Server.SpotInstanceTermination")
	h.f.runErrs["c8a.xlarge/subnet-b/*"] = apiErr("InsufficientInstanceCapacity")
	launchOnce(t, h, "runner-1") // subnet-b refused, so it lands on subnet-a
	delete(h.f.runErrs, "c8a.xlarge/subnet-b/*")
	h.f.mu.Lock()
	h.f.attempts = nil
	h.f.mu.Unlock()
	// Both back off now: subnet-b refused, subnet-a interrupted. The refused
	// one comes first, though subnet-a launched since.
	launchOnce(t, h, "runner-2")
	if got, want := h.f.attemptLog(), "c8a.xlarge/subnet-b/spot"; got != want {
		t.Fatalf("attempts after a launch on the interrupted option = %s, want %s", got, want)
	}
}

// Within a market a launch tries options not backing off, then refused ones,
// then interrupted ones, whatever their configured order.
func TestLaunch_RefusedOptionsComeBeforeInterruptedOnes(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.EC2.Market = config.MarketSpotThenOnDemand
		o.EC2.InstanceTypes = []string{"c8a.xlarge", "c7a.xlarge"}
	})
	b := h.p.c.breakers
	b.interrupt(option{config.MarketSpot, "c8a.xlarge", "subnet-a"}, "Server.SpotInstanceTermination")
	b.fail(option{config.MarketSpot, "c8a.xlarge", "subnet-b"}, "InsufficientInstanceCapacity")
	b.fail(option{config.MarketSpot, "c7a.xlarge", "subnet-a"}, "InsufficientInstanceCapacity")
	h.f.runErrs["*/*/spot"] = apiErr("InsufficientInstanceCapacity")
	launchOnce(t, h, "runner-1")
	want := strings.Join([]string{
		"c7a.xlarge/subnet-b/spot", // not backing off
		"c8a.xlarge/subnet-b/spot", // refused, in configured order
		"c7a.xlarge/subnet-a/spot",
		"c8a.xlarge/subnet-a/spot", // interrupted, last in its market
		"c8a.xlarge/subnet-a/on-demand",
	}, " ")
	if got := h.f.attemptLog(); got != want {
		t.Fatalf("attempts = %s\nwant       %s", got, want)
	}
}

// An interruption while backing off at a later step pushes the end out by
// that step, not the base.
func TestBreakers_ExtensionUsesTheCurrentStep(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := newBreakers()
	b.now = func() time.Time { return now }
	o := option{"spot", "m8a.large", "subnet-a"}
	for range 3 { // 15m, 30m, then the 1h step
		b.interrupt(o, "Server.SpotInstanceTermination")
		now = b.interrupted[o].until
	}
	b.interrupt(o, "Server.SpotInstanceTermination") // round 4: 2h
	now = now.Add(90 * time.Minute)
	b.interrupt(o, "Server.SpotInstanceTermination")
	if tr := b.interrupted[o]; tr.failures != 4 || !tr.until.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("%d failures, until now+%v; want 4, now+2h", tr.failures, tr.until.Sub(now))
	}
}

// One option backing off for both reasons is reported once for each, told
// apart by Kind, refusal first when they began together.
func TestBreakers_ReportsBothKinds(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := newBreakers()
	b.now = func() time.Time { return now }
	o := option{"spot", "m8a.large", "subnet-a"}
	b.interrupt(o, "Server.SpotInstanceTermination")
	b.fail(o, "InsufficientInstanceCapacity")
	for range 20 { // map order varies; the report's must not
		bs := (&Client{breakers: b}).Breakers()
		if len(bs) != 2 || bs[0].Kind != BreakerInterruption || bs[1].Kind != BreakerRefusal ||
			bs[0].Reason != "Server.SpotInstanceTermination" || bs[1].Reason != "InsufficientInstanceCapacity" {
			t.Fatalf("breakers = %+v", bs)
		}
	}
	if got := b.backoff(o); got != backingOffInterrupted {
		t.Fatalf("backoff = %d, want interrupted (it outranks a refusal)", got)
	}
}

func TestLaunch_BackingOffSpotStillComesBeforeOnDemand(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.EC2.Market = config.MarketSpotThenOnDemand })
	for _, s := range []string{"subnet-a", "subnet-b"} {
		for _, it := range []string{"c8a.xlarge", "c7a.xlarge"} {
			h.p.c.breakers.fail(option{"spot", it, s}, "InsufficientInstanceCapacity")
		}
	}
	launchOnce(t, h, "runner-1") // spot has capacity again
	if got := h.f.attemptLog(); got != "c8a.xlarge/subnet-a/spot" {
		t.Fatalf("attempts = %s, want spot first though every spot option backs off", got)
	}
}

func TestBreakers_QuotaBlocksEverySubnet(t *testing.T) {
	b := newBreakers()
	b.fail(option{"spot", "c8a.xlarge", ""}, "MaxSpotInstanceCountExceeded")
	for _, o := range []option{{"spot", "c8a.xlarge", "subnet-a"}, {"spot", "c8a.xlarge", "subnet-b"}} {
		if !b.blocked(o) {
			t.Fatalf("%v not blocked by its type's quota", o)
		}
	}
	for _, o := range []option{{"on-demand", "c8a.xlarge", "subnet-a"}, {"spot", "c7a.xlarge", "subnet-a"}} {
		if b.blocked(o) {
			t.Fatalf("%v blocked by another market's or type's quota", o)
		}
	}
	b.succeeded(option{"spot", "c8a.xlarge", "subnet-b"})
	if b.blocked(option{"spot", "c8a.xlarge", "subnet-a"}) {
		t.Fatal("a launch of the type did not lift its quota breaker")
	}
}

// launchOnce runs one job launch to its end on h's provisioner, as name.
func launchOnce(t *testing.T, h *harness, name string) {
	t.Helper()
	before := len(h.f.launched())
	errc := make(chan error, 1)
	go func() { errc <- h.p.Launch(context.Background(), name, testJIT, core.RunnerSpec{}, nil) }()
	var id string
	eventually(t, "an instance for "+name, func() bool {
		l := h.f.launched()
		if len(l) <= before {
			return false
		}
		id = l[before].id
		return true
	})
	h.f.setState(id, types.InstanceStateNameTerminated)
	if err := waitErr(t, errc); err != nil {
		t.Fatalf("launch %s: %v", name, err)
	}
}

func TestLaunch_RefusedOptionIsTriedLast(t *testing.T) {
	h := newHarness(t, nil)
	h.f.runErrs["c8a.xlarge/subnet-a/*"] = apiErr("InsufficientInstanceCapacity")
	launchOnce(t, h, "runner-1")
	h.f.mu.Lock()
	h.f.attempts = nil
	h.f.mu.Unlock()

	// Still refused: the next launch starts with what worked, not the refusal.
	launchOnce(t, h, "runner-2")
	if got, want := h.f.attemptLog(), "c8a.xlarge/subnet-b/on-demand"; got != want {
		t.Fatalf("second launch attempts = %s, want %s", got, want)
	}
	if bs := h.p.c.Breakers(); len(bs) != 1 || bs[0].Type != "c8a.xlarge" || bs[0].Subnet != "subnet-a" || bs[0].Reason != "InsufficientInstanceCapacity" {
		t.Fatalf("breakers = %+v, want c8a.xlarge in subnet-a", bs)
	}
}

func TestLaunch_EveryOptionBackingOffIsStillTried(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.EC2.Market = config.MarketSpot })
	h.f.runErrs["*/*/*"] = apiErr("InsufficientInstanceCapacity")
	if err := waitErr(t, h.launch(context.Background())); err == nil {
		t.Fatal("launch succeeded with no capacity anywhere")
	}
	delete(h.f.runErrs, "*/*/*") // capacity is back, every option still backing off
	h.f.mu.Lock()
	h.f.attempts = nil
	h.f.mu.Unlock()
	launchOnce(t, h, "runner-2")
	if got := h.f.attemptLog(); got != "c8a.xlarge/subnet-a/spot" {
		t.Fatalf("attempts = %s, want the first option despite its breaker", got)
	}
	bs := h.p.c.Breakers()
	if len(bs) != 3 {
		t.Fatalf("breakers = %+v, want the three options not launched since", bs)
	}
	for _, b := range bs {
		if b.Type == "c8a.xlarge" && b.Subnet == "subnet-a" {
			t.Fatalf("breakers = %+v: the option that launched is still backing off", bs)
		}
	}
}
