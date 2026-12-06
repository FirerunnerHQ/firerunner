// Package health tracks each tier's listener connection and publishes it to a
// state file, so `status` and `doctor` (separate processes) can see a tier that
// is reconnecting or has failed while the daemon keeps serving the others.
package health

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// State is a tier listener's connection state.
type State string

const (
	// Connected: a message session is open and being polled.
	Connected State = "connected"
	// Reconnecting: the session ended and a new one is being opened.
	Reconnecting State = "reconnecting"
	// Failed: the tier stopped on an error that retrying cannot fix. Rejected
	// credentials stop only this tier; a deleted scale set restarts the daemon.
	Failed State = "failed"
)

// Tier is one tier's listener health.
type Tier struct {
	Name  string `json:"name"`
	State State  `json:"state"`
	// Reconnects counts sessions re-opened since the daemon started.
	Reconnects int `json:"reconnects"`
	// BackoffSeconds is the wait before the next reconnect attempt, while
	// reconnecting.
	BackoffSeconds float64 `json:"backoff_seconds,omitempty"`
	// LastMessage is when GetMessage last succeeded (a message or an empty
	// long poll).
	LastMessage time.Time `json:"last_message,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	Since       time.Time `json:"since"`

	// GitHub is the scale set's statistics from the latest message, with
	// firerunner's own count of runners for comparison.
	GitHub *GitHubStats `json:"github,omitempty"`
	// Drift describes any current disagreement between GitHub and
	// firerunner; empty when they agree.
	Drift string `json:"drift,omitempty"`
	// Recycles counts sessions the reconciler recycled to recover jobs.
	Recycles int `json:"recycles,omitempty"`
	// LostRunners counts runners cancelled because GitHub no longer listed
	// them.
	LostRunners int `json:"lost_runners,omitempty"`
	// OfflineRemoved counts offline runners removed because firerunner did
	// not track them.
	OfflineRemoved int `json:"offline_removed,omitempty"`
	// OfflineWouldRemove is how many the last dry-run sweep would have
	// removed.
	OfflineWouldRemove int `json:"offline_would_remove,omitempty"`
	// Sizes are the hot runners and pool size the tier's schedule set last;
	// nil for a tier without a schedule.
	Sizes *Sizes `json:"sizes,omitempty"`
	// Pool is the tier's stopped pool as its last pass left it; nil for a
	// tier that keeps none.
	Pool *PoolState `json:"pool,omitempty"`
	// Pending is the jobs GitHub assigned that have not started, when any.
	Pending *Pending `json:"pending,omitempty"`
	// Launches counts EC2 launches by path: "pool", "cold", or "kept" (a
	// cold launch that left the pool for jobs ec2.pool_for names).
	Launches map[string]int `json:"launches,omitempty"`
	// Fallbacks counts EC2 instances placed elsewhere than the tier's first
	// choice, by the first thing that differed: "market" (on-demand for a
	// spot-then-on-demand tier), "type" or "subnet".
	Fallbacks map[string]int `json:"fallbacks,omitempty"`
	// Interruptions counts spot instances AWS took back under a runner:
	// "job" when its job had started (GitHub marks it failed), "idle"
	// before.
	Interruptions map[string]int `json:"interruptions,omitempty"`
	// Held is the jobs waiting because the tier's tenant is at a limit, when
	// any.
	Held *Held `json:"held,omitempty"`
	// Stopped counts runners ended for their tenant's limits, by kind:
	// "job_duration" for a job that ran past its limit.
	Stopped map[string]int `json:"stopped,omitempty"`
	// HeldJobs counts jobs GitHub assigned while the tier's tenant held its
	// launches back, since the daemon started, by what held them: "limit"
	// (its own runner limit), "plan_limit" (its plan's, narrower),
	// "plan_tier" (its plan leaves the tier out), "held" (by its state or
	// entitlement), "suspended", or "fenced" (this shard's lease on the
	// tenant ended).
	HeldJobs map[string]int `json:"held_jobs,omitempty"`
	// Stranded counts jobs GitHub stopped assigning to the scale set while
	// no session was open, since the daemon started: an outage of more than
	// about 4 minutes. Each was given a runner of its own (Rescuing).
	Stranded int `json:"stranded,omitempty"`
	// Rescuing is how many stranded jobs still have a runner added for them,
	// until GitHub takes them up again or 10 minutes pass.
	Rescuing int `json:"rescuing,omitempty"`
}

// Held is the launches a tier's tenant holds back, and why.
type Held struct {
	Jobs   int       `json:"jobs"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// Tenant is one tenant a daemon serves, with the limits it runs under. ID is
// empty for the install's own.
type Tenant struct {
	ID     string `json:"id"`
	Limits Limits `json:"limits"`
	// Running is how many runners it has now, across its tiers.
	Running int `json:"running"`
	// Refused says why tiers it lists are not served to it.
	Refused []string `json:"refused,omitempty"`
	// NotServed says why it is not served at all, when it is not.
	NotServed string `json:"not_served,omitempty"`
	// State is "suspended" (by an operator) or "held" (its state not read
	// yet) while its launches are refused; empty while it is active.
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Since is when it was suspended.
	Since time.Time `json:"since,omitzero"`
	// Flag is set while GuardDuty findings have flagged it for review
	// (--guardduty). It does not suspend.
	Flag *Flag `json:"flag,omitempty"`
	// Restarts is how often its loop has stopped it and tried again since
	// the daemon started; nil when never.
	Restarts *Restarts `json:"restarts,omitempty"`
	// Entitlement is what billing last said it may run, and what that
	// allows now (--entitlements); nil for the install, or when off.
	Entitlement *Entitlement `json:"entitlement,omitempty"`
	// RerunRefused says why GitHub will refuse to re-run the jobs a spot
	// interruption fails (--rerun-interrupted), such as an installation that
	// has not accepted Actions: write; empty while permitted or unknown.
	RerunRefused string `json:"rerun_refused,omitempty"`
}

// Entitlement is a tenant's entitlement record, as last read, and the
// decision on it now.
type Entitlement struct {
	// None: the store holds no record for the tenant (it is held).
	None bool `json:"none,omitempty"`
	// Invalid says why its record could not be read (it is held).
	Invalid    string    `json:"invalid,omitempty"`
	Plan       string    `json:"plan,omitempty"`
	Account    string    `json:"account_state,omitempty"`
	Budget     string    `json:"budget_state,omitempty"`
	ValidUntil time.Time `json:"valid_until,omitzero"`
	// WrittenAt is when the store last saw its record written; zero when
	// the store does not say.
	WrittenAt time.Time `json:"written_at,omitzero"`
	// FailOpenSince is when it began launching on an expired record, while
	// it does; FailOpens counts the times it has begun to since the daemon
	// started.
	FailOpenSince time.Time `json:"fail_open_since,omitzero"`
	FailOpens     int       `json:"fail_opens,omitempty"`
	// MaxRunners and Tiers are its plan's limits, when it has any: the
	// tenant's Limits.Runners is the narrower bound in force.
	MaxRunners int      `json:"max_runners,omitempty"`
	Tiers      []string `json:"tiers,omitempty"`
	// Held: its launches wait, for Why.
	Held bool `json:"held,omitempty"`
	// FailOpen: the record has expired, and it launches on its last
	// state, an active account.
	FailOpen bool `json:"fail_open,omitempty"`
	// Warning: its budget is near its cap.
	Warning bool   `json:"warning,omitempty"`
	Why     string `json:"why,omitempty"`
}

// Restarts is how a tenant's loop has stopped it and started it again: how
// many times, how many of them for a panic (a bug), and the last error.
type Restarts struct {
	Count     int       `json:"count"`
	Panics    int       `json:"panics,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	LastAt    time.Time `json:"last_at,omitzero"`
}

// Flag is a tenant's flag for review: what the latest GuardDuty finding on
// one of its machines was, the highest severity, and how many flagged it.
type Flag struct {
	Type     string    `json:"type"`
	Severity float64   `json:"severity"`
	Tier     string    `json:"tier,omitempty"`
	Instance string    `json:"instance,omitempty"`
	Finding  string    `json:"finding,omitempty"`
	Count    int       `json:"count"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
}

// TenantStates is how the daemon's reading of the tenants' states goes
// (--tenant-state).
type TenantStates struct {
	Store string `json:"store"`
	// LastRead is the last successful read; zero before the first.
	LastRead    time.Time `json:"last_read,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
}

// Failing reports whether the latest read failed.
func (s TenantStates) Failing() bool {
	return s.LastError != "" && !s.LastErrorAt.Before(s.LastRead)
}

// TenantLeases is how renewing this shard's tenant leases goes
// (--tenant-leases).
type TenantLeases struct {
	// Shard is this process's id among the shards.
	Shard string `json:"shard"`
	// Tenants is how many tenants of the list it holds the lease of, and
	// Listed how many the list has.
	Tenants int `json:"tenants"`
	Listed  int `json:"listed"`
	// AssignerShard is the shard that assigns the tenants to the shards,
	// as of the last renewal; Assigner is set when it is this one. Unplaced
	// says, on that shard, why each tenant it could not place was not
	// ("<id>: <why>"): no shard takes it up, though one may still serve it
	// from before. AssignError is its last failure to assign.
	AssignerShard string    `json:"assigner_shard,omitempty"`
	Assigner      bool      `json:"assigner,omitempty"`
	Unplaced      []string  `json:"unplaced,omitempty"`
	AssignError   string    `json:"assign_error,omitempty"`
	AssignErrorAt time.Time `json:"assign_error_at,omitzero"`
	// Unlisted are the accounts assigned to this shard that its own list
	// does not name, which it does not take: its list is older than the
	// assigner's, or rejected here.
	Unlisted []string `json:"unlisted,omitempty"`
	// Sweeping are the tenants removed while no shard served them whose
	// leftovers this shard is deleting, by id, and SweepsPlanned those it
	// will once it holds their account's lease.
	Sweeping      []string `json:"sweeping,omitempty"`
	SweepsPlanned []string `json:"sweeps_planned,omitempty"`
	// SweepsFailing describes each removal whose sweeps keep failing here,
	// tried again later; SweepsStuck is set once one has failed 3 times.
	SweepsFailing []string `json:"sweeps_failing,omitempty"`
	SweepsStuck   bool     `json:"sweeps_stuck,omitempty"`
	// LastRenewed is the last successful renewal; zero before the first.
	LastRenewed time.Time `json:"last_renewed,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
}

// Failing reports whether the latest renewal failed: the tenants are handed
// off once their leases' deadlines pass.
func (l TenantLeases) Failing() bool {
	return l.LastError != "" && !l.LastErrorAt.Before(l.LastRenewed)
}

// GuardDuty is how the daemon's reading of GuardDuty findings goes
// (--guardduty).
type GuardDuty struct {
	// Flags is where it keeps the flags and its cursor.
	Flags       string  `json:"flags"`
	MinSeverity float64 `json:"min_severity"`
	// Detectors is how many the last read found: 0 means GuardDuty is off
	// in the region, and no finding flags a tenant.
	Detectors   int       `json:"detectors"`
	LastPoll    time.Time `json:"last_poll,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
}

// Failing reports whether the latest read failed.
func (g GuardDuty) Failing() bool {
	return g.LastError != "" && !g.LastErrorAt.Before(g.LastPoll)
}

// Limits are a tenant's; 0 is no limit.
type Limits struct {
	Runners int `json:"max_runners"`
	VCPU    int `json:"max_vcpu"`
	// JobDuration is a duration string, "0s" for none.
	JobDuration string `json:"max_job_duration"`
}

// Pending is a tier's assigned-but-not-started jobs.
type Pending struct {
	Jobs    int            `json:"jobs"`
	ByEvent map[string]int `json:"by_event,omitempty"`
	// Kept is how many ec2.pool_for keeps the pool for.
	Kept int `json:"kept,omitempty"`
}

// Sizes are a scheduled tier's current sizes and the window that set them
// (empty: outside every window, at the tier's base sizes).
type Sizes struct {
	Min    int       `json:"min"`
	Pool   int       `json:"pool"`
	Window string    `json:"window,omitempty"`
	Since  time.Time `json:"since"`
}

// PoolState is a stopped pool: the size it keeps, and how many of its
// instances are ready to start and how many still warm.
type PoolState struct {
	Target  int `json:"target"`
	Ready   int `json:"ready"`
	Warming int `json:"warming"`
}

// GitHubStats is a scale set's statistics as GitHub reported them.
type GitHubStats struct {
	Available  int       `json:"available"`
	Acquired   int       `json:"acquired"`
	Assigned   int       `json:"assigned"`
	Running    int       `json:"running"`
	Registered int       `json:"registered"`
	Busy       int       `json:"busy"`
	Idle       int       `json:"idle"`
	At         time.Time `json:"at"`
	// Tracked is how many runners firerunner itself has live.
	Tracked int `json:"tracked"`
}

// Tracker records one tier's health. It is safe for concurrent use.
type Tracker struct {
	mu  sync.Mutex
	t   Tier
	now func() time.Time
}

// NewTracker returns a tracker for the named tier, starting connected.
func NewTracker(name string) *Tracker {
	tr := &Tracker{now: time.Now}
	tr.t = Tier{Name: name, State: Connected, Since: tr.now()}
	return tr
}

func (tr *Tracker) set(s State) {
	if tr.t.State != s {
		tr.t.State = s
		tr.t.Since = tr.now()
	}
}

// MessageOK records a successful GetMessage.
func (tr *Tracker) MessageOK() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.LastMessage = tr.now()
	tr.t.BackoffSeconds = 0
	tr.set(Connected)
}

// Reconnecting records that the session ended with err and the next attempt
// waits backoff.
func (tr *Tracker) Reconnecting(err error, backoff time.Duration) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.LastError = errString(err)
	tr.t.BackoffSeconds = backoff.Seconds()
	tr.set(Reconnecting)
}

// Reconnected records a newly opened session.
func (tr *Tracker) Reconnected() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.Reconnects++
	tr.t.BackoffSeconds = 0
	tr.set(Connected)
}

// Failed records a fatal error; the tier no longer listens.
func (tr *Tracker) Failed(err error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.LastError = errString(err)
	tr.t.BackoffSeconds = 0
	tr.set(Failed)
}

// GitHubStats records the latest statistics and firerunner's own count.
func (tr *Tracker) GitHubStats(st GitHubStats) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.GitHub = &st
}

// SetDrift records the current drift description; empty clears it.
func (tr *Tracker) SetDrift(d string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.Drift = d
}

// SetSizes records the sizes a schedule applied.
func (tr *Tracker) SetSizes(sz Sizes) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.Sizes = &sz
}

// SetPool records the tier's stopped pool.
func (tr *Tracker) SetPool(p PoolState) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.Pool = &p
}

// SetPending records the pending jobs; nil or empty clears them.
func (tr *Tracker) SetPending(p *Pending) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if p != nil && p.Jobs == 0 {
		p = nil
	}
	tr.t.Pending = p
}

// Launched counts an EC2 launch by path.
func (tr *Tracker) Launched(path string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.t.Launches == nil {
		tr.t.Launches = map[string]int{}
	}
	tr.t.Launches[path]++
}

// FellBack counts an EC2 instance placed elsewhere than the tier's first
// choice.
func (tr *Tracker) FellBack(kind string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.t.Fallbacks == nil {
		tr.t.Fallbacks = map[string]int{}
	}
	tr.t.Fallbacks[kind]++
}

// Interrupted counts a spot instance AWS took back under a runner.
func (tr *Tracker) Interrupted(duringJob bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.t.Interruptions == nil {
		tr.t.Interruptions = map[string]int{}
	}
	if duringJob {
		tr.t.Interruptions["job"]++
	} else {
		tr.t.Interruptions["idle"]++
	}
}

// SetHeld records how many jobs wait on the tier's tenant, and why; 0 clears
// it. Since stays put while the reason does.
func (tr *Tracker) SetHeld(jobs int, reason string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if jobs <= 0 {
		tr.t.Held = nil
		return
	}
	since := tr.now()
	if h := tr.t.Held; h != nil && h.Reason == reason {
		since = h.Since
	}
	tr.t.Held = &Held{Jobs: jobs, Reason: reason, Since: since}
}

// HeldJob counts a job assigned while the tier's tenant held its launches
// back, by what held them.
func (tr *Tracker) HeldJob(kind string) {
	if kind == "" {
		kind = "other"
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.t.HeldJobs == nil {
		tr.t.HeldJobs = map[string]int{}
	}
	tr.t.HeldJobs[kind]++
}

// StrandedJob counts a job stranded while the tier had no session.
func (tr *Tracker) StrandedJob() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.Stranded++
}

// SetRescuing records how many stranded jobs have a runner added for them.
func (tr *Tracker) SetRescuing(n int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.Rescuing = n
}

// Stopped counts a runner ended for its tenant's limits.
func (tr *Tracker) Stopped(kind string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.t.Stopped == nil {
		tr.t.Stopped = map[string]int{}
	}
	tr.t.Stopped[kind]++
}

// OfflineRemoved counts an untracked offline runner removed.
func (tr *Tracker) OfflineRemoved() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.OfflineRemoved++
}

// OfflineWouldRemove records what a dry-run sweep would have removed.
func (tr *Tracker) OfflineWouldRemove(n int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.OfflineWouldRemove = n
}

// Recycled counts a session recycled by the reconciler.
func (tr *Tracker) Recycled() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.Recycles++
}

// LostRunner counts a runner cancelled because GitHub no longer listed it.
func (tr *Tracker) LostRunner() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.t.LostRunners++
}

// Snapshot returns the current health.
func (tr *Tracker) Snapshot() Tier {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	t := tr.t
	if t.GitHub != nil {
		g := *t.GitHub
		t.GitHub = &g
	}
	if t.Pending != nil {
		p := *t.Pending
		p.ByEvent = maps.Clone(p.ByEvent)
		t.Pending = &p
	}
	if t.Held != nil {
		h := *t.Held
		t.Held = &h
	}
	t.Stopped = maps.Clone(t.Stopped)
	t.HeldJobs = maps.Clone(t.HeldJobs)
	t.Launches = maps.Clone(t.Launches)
	t.Fallbacks = maps.Clone(t.Fallbacks)
	t.Interruptions = maps.Clone(t.Interruptions)
	return t
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// File is the published state of every tier in one daemon.
type File struct {
	PID       int       `json:"pid"`
	WrittenAt time.Time `json:"written_at"`
	// Process is the daemon's goroutines, memory, CPU and open files at
	// WrittenAt; absent from a daemon older than v0.1.25.
	Process *Process `json:"process,omitempty"`
	Tiers   []Tier   `json:"tiers"`
	// Reaper is the EC2 reaper's latest sweep, when one runs.
	Reaper *Reaper `json:"reaper,omitempty"`
	// EC2Breakers are the EC2 launch options backing off after a refusal or
	// a spot interruption, shared by every EC2 tier; launches try them last.
	// An option backing off for both is listed once for each.
	EC2Breakers []Breaker `json:"ec2_breakers,omitempty"`
	// CacheCredentials is the cache role's credentials file, when the
	// daemon keeps one (--cache-role-arn).
	CacheCredentials *CacheCredentials `json:"cache_credentials,omitempty"`
	// JITRefused is the EC2 JIT endpoint's connections refused at its caps,
	// when the daemon serves one.
	JITRefused *ConnRefusals `json:"jit_refused,omitempty"`
	// Tenants are the tenants the daemon serves, the install's own first,
	// when any of them runs under limits, or is suspended or flagged.
	Tenants []Tenant `json:"tenants,omitempty"`
	// TenantStates is how reading the tenants' states goes, when the daemon
	// reads them.
	TenantStates *TenantStates `json:"tenant_states,omitempty"`
	// GuardDuty is how reading GuardDuty findings goes, when the daemon
	// reads them.
	GuardDuty *GuardDuty `json:"guardduty,omitempty"`
	// Entitlements is how reading the tenants' entitlements goes, when the
	// daemon reads them.
	Entitlements *TenantStates `json:"entitlements,omitempty"`
	// TenantCatalog is how reading the tenants list goes (--tenants), when
	// the daemon has one. A list read but rejected counts as a failed read:
	// the tenants served stay as they were.
	TenantCatalog *TenantStates `json:"tenant_catalog,omitempty"`
	// InstallStandby is set while the install's own tiers wait for their
	// scale sets' sessions, which another shard of the same configuration
	// holds (--tenant-leases): this one takes them over when that one stops.
	InstallStandby bool `json:"install_standby,omitempty"`
	// TenantLeases is how renewing the tenants' leases goes, when the
	// daemon serves them under leases (--tenant-leases).
	TenantLeases *TenantLeases `json:"tenant_leases,omitempty"`
	// Onboarding is how applying the hosted App's webhooks goes, when the
	// daemon does (--onboard-queue-url).
	Onboarding *Onboarding `json:"onboarding,omitempty"`
}

// Onboarding is hosted onboarding's worker: the deliveries it applied,
// dropped (malformed), rejected (unsigned, left for the dead-letter queue)
// and failed (left on the queue for a retry), the queue's own failures,
// and keeping every installation's runner group.
type Onboarding struct {
	// Active is set on the shard that applies them: the assigner's.
	Active  bool `json:"active"`
	Applied int  `json:"applied"`
	// Dropped are malformed deliveries, deleted.
	Dropped int `json:"dropped"`
	// Rejected are deliveries whose signature does not hold, left for the
	// queue's dead-letter queue.
	Rejected     int       `json:"rejected"`
	LastRejectAt time.Time `json:"last_reject_at,omitzero"`
	// Failed are deliveries that failed to apply, left for a retry.
	Failed       int       `json:"failed"`
	LastDelivery time.Time `json:"last_delivery,omitzero"`
	LastError    string    `json:"last_error,omitempty"`
	LastErrorAt  time.Time `json:"last_error_at,omitzero"`
	// ReceiveError is the queue's last failure, until a receive succeeds.
	ReceiveError   string    `json:"receive_error,omitempty"`
	ReceiveErrorAt time.Time `json:"receive_error_at,omitzero"`
	KeptAllAt      time.Time `json:"kept_all_at,omitzero"`
	KeepAllError   string    `json:"keep_all_error,omitempty"`
}

// Rejecting reports whether deliveries were rejected since the last one
// applied: the webhook secret here is likely not the App's.
func (o *Onboarding) Rejecting() bool {
	return o.Rejected > 0 && !o.LastRejectAt.Before(o.LastDelivery)
}

// Failing reports whether the last thing the worker did was fail.
func (o *Onboarding) Failing() bool {
	return o.LastError != "" && !o.LastErrorAt.Before(o.LastDelivery)
}

// ConnRefusals is a listener's connections refused at its connection caps.
type ConnRefusals struct {
	// ByCap counts them by cap: "per_source" or "total".
	ByCap map[string]uint64 `json:"by_cap"`
	// Last is the latest refusal's time, zero before the first.
	Last time.Time `json:"last,omitzero"`
}

// Total is the refusals at every cap.
func (c ConnRefusals) Total() uint64 {
	var n uint64
	for _, v := range c.ByCap {
		n += v
	}
	return n
}

// CacheCredentials is how the daemon's refresh of the cache role's
// credentials file is going. It never holds the credentials.
type CacheCredentials struct {
	File string `json:"file"`
	// LastRefresh is the last successful rewrite and Expires the session's
	// end; zero before the first.
	LastRefresh time.Time `json:"last_refresh,omitzero"`
	Expires     time.Time `json:"expires,omitzero"`
	// LastError is the latest failed refresh's, at LastErrorAt; a later
	// LastRefresh means it has since recovered.
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
}

// Failing reports whether the latest refresh failed.
func (c CacheCredentials) Failing() bool {
	return c.LastError != "" && !c.LastErrorAt.Before(c.LastRefresh)
}

// Breaker is one EC2 launch option backing off.
type Breaker struct {
	Market string `json:"market"`
	Type   string `json:"type"`
	// Subnet is empty for a vCPU quota, which covers every subnet.
	Subnet string `json:"subnet,omitempty"`
	// Kind is "refusal" (EC2 refused a launch) or "interruption" (AWS took a
	// spot instance back); empty from a daemon before it was reported.
	Kind string `json:"kind,omitempty"`
	// Reason is the latest refusal's error code, or the interruption's.
	Reason   string    `json:"reason"`
	Failures int       `json:"failures"`
	Since    time.Time `json:"since"`
	Until    time.Time `json:"until"`
}

// Reaper is what the EC2 reaper's latest sweep did.
type Reaper struct {
	At           time.Time `json:"at"`
	DryRun       bool      `json:"dry_run,omitempty"`
	Instances    []string  `json:"instances,omitempty"`
	SpotRequests []string  `json:"spot_requests,omitempty"`
	Busy         []string  `json:"busy,omitempty"`
	Young        []string  `json:"young,omitempty"`
	// Unproven are instances and spot requests with the install's owner
	// tag that no MAC proves it launched: left alone, for an operator.
	Unproven []string `json:"unproven,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// FileName is the state file's name inside the daemon's work dir.
const FileName = "listener-health.json"

// Write publishes f at path atomically, so a reader never sees a partial file.
func Write(path string, f File) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".listener-health-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Read loads the state file at path.
func Read(path string) (File, error) {
	var f File
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("parse %s: %w", path, err)
	}
	return f, nil
}
