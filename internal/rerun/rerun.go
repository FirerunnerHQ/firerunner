// Package rerun re-runs the jobs a spot interruption failed (#351).
//
// When AWS takes back a spot instance while its runner runs a job, GitHub
// fails the job once it loses the runner. That is the price of spot, not the
// workflow's fault, so a Watcher re-runs it, as a person would with Re-run
// failed jobs, once GitHub lets it: only after the whole run has completed.
//
// Two reports meet in it, in either order: the provisioner's that a runner's
// instance was interrupted during its job, and the listener's of the run a
// runner's job belongs to (JobStarted, which can arrive late, or
// JobCompleted). The scale set's messages name a job by a GUID of its own,
// not the REST API's job ID, so a run's jobs are matched to the interrupted
// runners by runner name, as GitHub records them. Interrupted runners are
// grouped by run; each step checks the runs that are due, and when one has
// completed, decides on its latest attempt:
//
//   - no job of the attempt ran on our runners: someone re-ran it already;
//   - none of ours failed or was cancelled: nothing to do;
//   - the run was cancelled, and so were jobs not ours: a person ended it.
//     (A run whose only cancelled job is ours is GitHub's doing: a lost
//     runner's job can conclude cancelled, and so then does its run.)
//   - another job failed on its own (failure, timed_out, startup_failure):
//     leave it to a person, since re-running a workflow's own failure is not
//     ours to do, and the run could not turn green without it;
//   - the attempt is at MaxAttempt: stop, so a job that keeps landing on
//     reclaimed capacity does not loop;
//   - otherwise, re-run the run's failed jobs. That is ours, the jobs a
//     fail-fast matrix cancelled when ours failed, and their dependents.
//
// Pending runs live in memory: a restart of the process or of the tenant
// drops them, and their jobs need the manual re-run they needed before.
package rerun

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
)

// Run is what a Watcher reads of a workflow run.
type Run struct {
	Completed  bool   // status "completed"
	Conclusion string // the run's, once completed
	Attempt    int    // run_attempt, from 1
}

// JobResult is one job of a run attempt.
type JobResult struct {
	ID         int64
	Runner     string // runner_name; empty for a job that never got one
	Conclusion string
}

// API is the GitHub REST surface a Watcher uses; GitHub implements it.
type API interface {
	Run(ctx context.Context, repo string, runID int64) (Run, error)
	AttemptJobs(ctx context.Context, repo string, runID int64, attempt int) ([]JobResult, error)
	RerunFailedJobs(ctx context.Context, repo string, runID int64) error
}

// Permitter is an API that can say whether its credentials may re-run jobs
// at all; GitHub implements it. A Watcher asks when it starts and then from
// time to time, so that a tenant whose re-runs GitHub will refuse shows in
// status before an interruption finds it out.
type Permitter interface {
	// Permitted is nil when re-runs may be made, an ErrPermanent error when
	// they will be refused, and any other error when it cannot tell now.
	Permitted(ctx context.Context) error
}

// ErrGone is an API's answer for a run that no longer exists.
var ErrGone = errors.New("workflow run not found")

// ErrPermanent marks an API answer that asking again would not change, such
// as a refusal of the credentials: the run gets no more checks.
var ErrPermanent = errors.New("permanent")

// Defaults for Options.
const (
	DefaultPoll       = time.Minute
	DefaultSlowPoll   = 5 * time.Minute
	DefaultSlowAfter  = 30 * time.Minute
	DefaultGiveUp     = 24 * time.Hour
	DefaultMaxAttempt = 3
	// A Permitter's answer is asked again after DefaultPermitEvery while
	// re-runs are permitted, and after DefaultRefusedEvery while they are
	// refused, so that permissions accepted later show soon.
	DefaultPermitEvery  = 6 * time.Hour
	DefaultRefusedEvery = 10 * time.Minute
	// jobMemory is how long a runner's run is remembered after its job
	// ended (GitHub's JobCompleted for a lost runner can come before the
	// provisioner sees the interruption), and lostMemory how long an
	// interrupted runner waits for its run to be reported.
	jobMemory  = time.Hour
	lostMemory = 6 * time.Hour
	// jobMaxAge bounds a runner's job that never ended, so a lost
	// JobCompleted cannot grow the map without end.
	jobMaxAge = 48 * time.Hour
)

// Conclusions a Watcher tells apart.
const (
	conclusionFailure   = "failure"
	conclusionCancelled = "cancelled"
)

// ownFailures are the conclusions of a job that failed on its own, not
// because a sibling did.
var ownFailures = []string{conclusionFailure, "timed_out", "startup_failure"}

// Options configure a Watcher. Zero durations and MaxAttempt take the defaults.
type Options struct {
	API        API
	Logger     *slog.Logger
	Poll       time.Duration // between checks of a pending run
	SlowPoll   time.Duration // between checks once a run has waited SlowAfter
	SlowAfter  time.Duration
	GiveUp     time.Duration // after which a pending run is dropped
	MaxAttempt int           // no re-run of an attempt this high
	// PermitEvery and RefusedEvery space the checks of an API that is a
	// Permitter, while re-runs are permitted and while they are refused.
	PermitEvery  time.Duration
	RefusedEvery time.Duration
	Now          func() time.Time
}

// Watcher joins interrupted runners with their runs and re-runs the jobs.
type Watcher struct {
	o   Options
	log *slog.Logger

	mu      sync.Mutex
	runners map[string]seenRun   // runner name → the run of its latest job
	lost    map[string]time.Time // interrupted runners whose run is not known yet
	runs    map[runKey]*pending
	// refused is why GitHub will refuse re-runs, as a Permitter last said;
	// empty while permitted or not known. permitNext is the next check.
	refused    string
	permitNext time.Time
}

type runKey struct {
	repo string
	run  int64
}

type seenRun struct {
	run   runKey
	at    time.Time // reported
	ended bool
}

type pending struct {
	runners map[string]bool // interrupted during their job in this run
	since   time.Time
	next    time.Time
}

// New returns a Watcher; call Run to start it.
func New(o Options) *Watcher {
	if o.Poll <= 0 {
		o.Poll = DefaultPoll
	}
	if o.SlowPoll <= 0 {
		o.SlowPoll = DefaultSlowPoll
	}
	if o.SlowAfter <= 0 {
		o.SlowAfter = DefaultSlowAfter
	}
	if o.GiveUp <= 0 {
		o.GiveUp = DefaultGiveUp
	}
	if o.MaxAttempt <= 0 {
		o.MaxAttempt = DefaultMaxAttempt
	}
	if o.PermitEvery <= 0 {
		o.PermitEvery = DefaultPermitEvery
	}
	if o.RefusedEvery <= 0 {
		o.RefusedEvery = DefaultRefusedEvery
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Watcher{o: o, log: log, runners: map[string]seenRun{}, lost: map[string]time.Time{}, runs: map[runKey]*pending{}}
}

// JobOf reports the run of the job a runner started (ended false) or ended
// (true), from the listener. A report with no runner or run is ignored.
func (w *Watcher) JobOf(runner, repo string, runID int64, ended bool) {
	if runner == "" || repo == "" || runID <= 0 {
		w.log.Debug("a job report names no runner or run; it cannot be re-run", "runner", runner, "repository", repo, "runId", runID)
		return
	}
	k := runKey{repo, runID}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runners[runner] = seenRun{run: k, at: w.o.Now(), ended: ended}
	if _, ok := w.lost[runner]; ok {
		delete(w.lost, runner)
		w.add(runner, k)
	}
}

// Interrupted reports a runner whose instance AWS took back during its job.
func (w *Watcher) Interrupted(runner string) {
	if runner == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if s, ok := w.runners[runner]; ok {
		w.add(runner, s.run)
		return
	}
	w.lost[runner] = w.o.Now()
}

// add queues k for a check, for runner. Callers hold mu.
func (w *Watcher) add(runner string, k runKey) {
	p := w.runs[k]
	if p == nil {
		now := w.o.Now()
		p = &pending{runners: map[string]bool{}, since: now, next: now.Add(w.o.Poll)}
		w.runs[k] = p
	}
	p.runners[runner] = true
	w.log.Info("a spot interruption failed a runner's job; re-running it once its run completes",
		"runner", runner, "repository", k.repo, "runId", k.run)
}

// Run checks due runs every Poll until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(w.o.Poll)
	defer t.Stop()
	w.checkPermitted(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.checkPermitted(ctx)
			w.Step(ctx)
		}
	}
}

// Refused says why GitHub will refuse this Watcher's re-runs, as its API
// last said; empty while they are permitted, or when the API cannot say.
func (w *Watcher) Refused() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.refused
}

// checkPermitted asks an API that is a Permitter whether re-runs may be
// made, once its next check is due. An answer it cannot give now leaves
// what it said last, and is asked again after Poll.
func (w *Watcher) checkPermitted(ctx context.Context) {
	p, ok := w.o.API.(Permitter)
	if !ok {
		return
	}
	now := w.o.Now()
	w.mu.Lock()
	due := !now.Before(w.permitNext)
	w.mu.Unlock()
	if !due {
		return
	}
	err := p.Permitted(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case err == nil:
		if w.refused != "" {
			w.log.Info("GitHub permits the re-runs of jobs a spot interruption failed again")
		}
		w.refused, w.permitNext = "", now.Add(w.o.PermitEvery)
	case errors.Is(err, ErrPermanent):
		if w.refused == "" {
			w.log.Warn("GitHub will refuse to re-run the jobs a spot interruption fails; they need a manual re-run until this is fixed", "err", err)
		}
		w.refused, w.permitNext = err.Error(), now.Add(w.o.RefusedEvery)
	default:
		w.log.Debug("could not check whether GitHub permits re-runs; asking again", "err", err)
		w.permitNext = now.Add(w.o.Poll)
	}
}

// Step checks each pending run that is due, re-running what it can, and
// forgets what is too old. Run calls it; tests call it with their own clock.
func (w *Watcher) Step(ctx context.Context) {
	now := w.o.Now()
	type due struct {
		k       runKey
		runners map[string]bool
	}
	var todo []due
	w.mu.Lock()
	w.prune(now)
	for k, p := range w.runs {
		if !p.next.After(now) {
			todo = append(todo, due{k, maps.Clone(p.runners)})
		}
	}
	w.mu.Unlock()

	for _, d := range todo {
		if ctx.Err() != nil {
			return
		}
		done := w.check(ctx, d.k, d.runners)
		w.mu.Lock()
		if p := w.runs[d.k]; p != nil {
			switch {
			case done && len(p.runners) == len(d.runners):
				delete(w.runs, d.k)
			case done:
				// A runner of the run was interrupted while this check
				// ran: check again, from the attempt its job is in.
				p.next = now
				for r := range d.runners {
					delete(p.runners, r)
				}
			case now.Sub(p.since) >= w.o.GiveUp:
				w.log.Warn("gave up waiting for the run of a job a spot interruption failed; re-run it from the run's page",
					"repository", d.k.repo, "runId", d.k.run, "waited", now.Sub(p.since).Round(time.Minute))
				delete(w.runs, d.k)
			case now.Sub(p.since) >= w.o.SlowAfter:
				p.next = now.Add(w.o.SlowPoll)
			default:
				p.next = now.Add(w.o.Poll)
			}
		}
		w.mu.Unlock()
	}
}

// prune forgets runners too old to join. Callers hold mu.
func (w *Watcher) prune(now time.Time) {
	for r, s := range w.runners {
		if age := now.Sub(s.at); age >= jobMaxAge || (s.ended && age >= jobMemory) {
			delete(w.runners, r)
		}
	}
	for r, at := range w.lost {
		if now.Sub(at) >= lostMemory {
			w.log.Warn("GitHub reported no job for a runner a spot interruption took during its job; re-run its job from the run's page", "runner", r)
			delete(w.lost, r)
		}
	}
}

// check looks at one run and re-runs what it should. It reports whether the
// run needs no more checks.
func (w *Watcher) check(ctx context.Context, k runKey, ours map[string]bool) bool {
	log := w.log.With("repository", k.repo, "runId", k.run)
	run, err := w.o.API.Run(ctx, k.repo, k.run)
	if errors.Is(err, ErrGone) {
		log.Warn("the run of a job a spot interruption failed is gone, or these credentials cannot see it; nothing to re-run", "err", err)
		return true
	}
	if err != nil {
		return w.failed(log, "could not read the run", err)
	}
	if !run.Completed {
		return false
	}
	log = log.With("attempt", run.Attempt)
	jobs, err := w.o.API.AttemptJobs(ctx, k.repo, k.run, run.Attempt)
	if err != nil {
		return w.failed(log, "could not list the run's jobs", err)
	}
	var lost, own []int64
	present, othersCancelled := false, false
	for _, j := range jobs {
		switch {
		case ours[j.Runner]:
			present = true
			if j.Conclusion == conclusionFailure || j.Conclusion == conclusionCancelled {
				lost = append(lost, j.ID)
			}
		case slices.Contains(ownFailures, j.Conclusion):
			own = append(own, j.ID)
		case j.Conclusion == conclusionCancelled:
			othersCancelled = true
		}
	}
	switch {
	case !present:
		log.Info("the run of a job a spot interruption failed was re-run already")
		return true
	case len(lost) == 0:
		log.Info("the job a spot interruption hit did not fail; nothing to re-run")
		return true
	case run.Conclusion == conclusionCancelled && othersCancelled:
		log.Info("the run of a job a spot interruption failed was cancelled; nothing to re-run")
		return true
	case len(own) > 0:
		log.Warn("not re-running a job a spot interruption failed: the run also failed on its own; re-run it from the run's page", "jobs", lost, "failedOnItsOwn", own)
		return true
	case run.Attempt >= w.o.MaxAttempt:
		log.Warn("not re-running a job a spot interruption failed: the run is at its attempt limit; re-run it from the run's page if you want",
			"limit", w.o.MaxAttempt, "jobs", lost)
		return true
	}
	if err := w.o.API.RerunFailedJobs(ctx, k.repo, k.run); err != nil {
		return w.failed(log.With("jobs", lost), "could not re-run", err)
	}
	log.Info("re-ran the failed jobs of a run a spot interruption failed", "jobs", lost)
	return true
}

// failed logs an API error and reports whether the run needs no more checks:
// a refusal ends them, since asking again gets the same answer; anything else
// is tried again at the next check.
func (w *Watcher) failed(log *slog.Logger, what string, err error) bool {
	if errors.Is(err, ErrPermanent) {
		log.Warn(what+" for a job a spot interruption failed; re-run it from the run's page", "err", err)
		return true
	}
	log.Debug(what+"; trying again", "err", err)
	return false
}
