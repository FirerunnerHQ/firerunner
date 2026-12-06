package ec2

import (
	"sort"
	"sync"
	"time"
)

// quotaCodes are RunInstances errors that mean the account's vCPU quota is
// used up in that market for the type's quota group (one covers every
// Standard type: A, C, D, H, I, M, R, T, Z). The quota is regional, so no
// other subnet helps. Another market may, as may a type in another group or a
// smaller type that fits the vCPUs left, so the walk goes on by type.
var quotaCodes = []string{
	"MaxSpotInstanceCountExceeded", // spot vCPU quota for the group
	"VcpuLimitExceeded",            // on-demand vCPU quota for the group
	"InstanceLimitExceeded",        // the older per-type instance count limit
}

func isQuotaErr(err error) bool {
	for _, c := range quotaCodes {
		if isCode(err, c) {
			return true
		}
	}
	return false
}

// Breaker backoff: a refused option goes last for breakerBase, doubling with
// each refusal after a backoff ended, up to breakerMax. An option quiet for
// breakerQuiet past its backoff starts over.
const (
	breakerBase  = 30 * time.Second
	breakerMax   = 10 * time.Minute
	breakerQuiet = 30 * time.Minute
)

// Interruption backoff: a spot option AWS took an instance back from goes
// last for interruptBase, doubling with each interruption after a backoff
// ended, up to interruptMax, and starts over once quiet for interruptQuiet.
// Unlike a refusal's, a successful launch there does not end it: AWS wanting
// capacity back is not a lack of it, so the next launch usually succeeds and
// is then taken back. Measured on dogfood (firerunner#362), a launch 1-5
// minutes after an interruption on its option was taken back 24% of the
// time, against 11% after 15-30 minutes and 4% after 4 hours.
const (
	interruptBase  = 15 * time.Minute
	interruptMax   = 2 * time.Hour
	interruptQuiet = 2 * time.Hour
)

// schedule is how one kind of trip backs off.
type schedule struct {
	base, max, quiet time.Duration
	// extend: a trip while backing off pushes the end out by the current
	// step, as for interruptions that keep coming. A refusal while backing
	// off is only a launch that chose the option before it opened.
	extend bool
}

var (
	refusalBackoff   = schedule{base: breakerBase, max: breakerMax, quiet: breakerQuiet}
	interruptBackoff = schedule{base: interruptBase, max: interruptMax, quiet: interruptQuiet, extend: true}
)

// wait is the backoff after the n-th trip in a row.
func (s schedule) wait(n int) time.Duration {
	w := s.base
	for i := 1; i < n && w < s.max; i++ {
		w *= 2
	}
	return min(w, s.max)
}

// option is one launch choice. An empty subnet stands for every subnet: a
// quota is regional.
type option struct {
	market, itype, subnet string
}

type trip struct {
	failures int
	since    time.Time
	until    time.Time
	reason   string
}

// breakers remember the launch options EC2 refused lately, and the spot
// options AWS took instances back from, shared by every tier of a Client:
// capacity and quota belong to the account, not to a tier. A launch tries the
// options that are not backing off first, so a run of jobs does not walk the
// same refusals one by one, each paying for the calls. The map is bounded by
// markets, types and subnets, so expired trips are kept, not pruned.
type breakers struct {
	mu   sync.Mutex
	now  func() time.Time
	open map[option]*trip
	// interrupted are the spot options AWS took instances back from lately;
	// a successful launch does not close them.
	interrupted map[option]*trip
}

func newBreakers() *breakers {
	return &breakers{now: time.Now, open: map[option]*trip{}, interrupted: map[option]*trip{}}
}

// How an option is backing off, in the order a launch's walk tries them
// within a market: not at all, after a refusal, after an interruption. A
// refused option costs one fail-fast call to try again; an interrupted one
// may launch, then be taken back mid-job.
const (
	notBackingOff = iota
	backingOffRefused
	backingOffInterrupted
)

// backoff says how the option is backing off: after an interruption, or a
// refusal of it or of its market and type in every subnet, or not at all.
func (b *breakers) backoff(o option) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if t := b.interrupted[o]; t != nil && now.Before(t.until) {
		return backingOffInterrupted
	}
	for _, k := range []option{o, {o.market, o.itype, ""}} {
		if t := b.open[k]; t != nil && now.Before(t.until) {
			return backingOffRefused
		}
	}
	return notBackingOff
}

// blocked reports whether the option is backing off, for any reason.
func (b *breakers) blocked(o option) bool { return b.backoff(o) != notBackingOff }

// fail records a refusal of o and backs it off. Refusals while it backs off
// (concurrent launches that chose it before it opened) do not count again:
// one capacity event is one refusal, however many jobs met it.
func (b *breakers) fail(o option, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trip(b.open, o, reason, refusalBackoff)
}

// interrupt records that AWS took back a spot instance launched on o, and
// backs o off for longer than a refusal does. Interruptions while it backs
// off (AWS often takes several at once) do not count again, but push its end
// out by the current step.
func (b *breakers) interrupt(o option, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trip(b.interrupted, o, reason, interruptBackoff)
}

// trip records one trip of o in m. Callers hold mu.
func (b *breakers) trip(m map[option]*trip, o option, reason string, s schedule) {
	now := b.now()
	t := m[o]
	if t != nil && now.Before(t.until) {
		t.reason = reason
		if end := now.Add(s.wait(t.failures)); s.extend && end.After(t.until) {
			t.until = end
		}
		return
	}
	if t == nil || now.After(t.until.Add(s.quiet)) {
		t = &trip{since: now}
		m[o] = t
	}
	t.failures++
	t.reason = reason
	t.until = now.Add(s.wait(t.failures))
}

// succeeded closes o's breaker and its market and type's quota breaker. It
// leaves an interruption's backoff: capacity to launch on is not capacity
// AWS will leave alone.
func (b *breakers) succeeded(o option) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.open, o)
	delete(b.open, option{o.market, o.itype, ""})
}

// Kinds of Breaker. One option can back off for both at once, and is then
// reported twice.
const (
	BreakerRefusal      = "refusal"
	BreakerInterruption = "interruption"
)

// Breaker is one launch option backing off, as Client.Breakers reports it.
type Breaker struct {
	Market string
	Type   string
	// Subnet is empty for a quota: every subnet backs off.
	Subnet string
	// Kind is BreakerRefusal or BreakerInterruption.
	Kind     string
	Reason   string
	Failures int
	Since    time.Time
	Until    time.Time
}

// Breakers returns the launch options backing off now, oldest first.
func (c *Client) Breakers() []Breaker {
	b := c.breakers
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	var out []Breaker
	for kind, m := range map[string]map[option]*trip{BreakerRefusal: b.open, BreakerInterruption: b.interrupted} {
		for o, t := range m {
			if !now.Before(t.until) {
				continue
			}
			out = append(out, Breaker{Market: o.market, Type: o.itype, Subnet: o.subnet, Kind: kind, Reason: t.reason, Failures: t.failures, Since: t.since, Until: t.until})
		}
	}
	key := func(x Breaker) string { return x.Market + "\x00" + x.Type + "\x00" + x.Subnet + "\x00" + x.Kind }
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.Before(out[j].Since)
		}
		return key(out[i]) < key(out[j])
	})
	return out
}
