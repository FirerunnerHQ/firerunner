// Package rerun re-runs the jobs a spot interruption failed (#351).
//
// When AWS takes back a spot instance while its runner runs a job, GitHub
// fails the job once it loses the runner. That is the price of spot, not the
// workflow's fault, so a Watcher re-runs the job, as a person would from the
// run's page, once GitHub lets it: only after the whole run has completed.
//
// Two reports meet in it, in either order: the provisioner's that a runner's
// instance was interrupted during its job, and the listener's of the job a
// runner started or ended (JobStarted can arrive late). Interrupted jobs are
// grouped by run; each step checks the runs that are due, and re-runs when a
// run has completed:
//
//   - none of the run's latest attempt is ours: someone re-ran it already;
//   - none of ours failed: nothing to do;
//   - the attempt is at MaxAttempt: stop, so a job that keeps landing on
//     reclaimed capacity does not loop;
//   - one of ours failed: re-run that job;
//   - several of ours failed and every failed job is ours: re-run the run's
//     failed jobs;
//   - several of ours failed beside a failure of the workflow's own: leave it
//     to a person. Re-running a real failure is not ours to do, and two job
//     re-runs on one run would race.
//
// Pending runs live in memory: a restart drops them, and their jobs need the
// manual re-run they needed before.
package rerun

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"sync"
	"time"
)

// Job is a GitHub Actions job: its repository ("owner/name"), workflow run and
// job ID.
type Job struct {
	Repository string
	RunID      int64
	JobID      int64
}

// Run is what a Watcher reads of a workflow run.
type Run struct {
	Completed bool // status "completed"
	Attempt   int  // run_attempt, from 1
}

// JobResult is one job of a run attempt.
type JobResult struct {
	ID     int64
	Failed bool // conclusion "failure"
}

// API is the GitHub REST surface a Watcher uses; GitHub implements it.
type API interface {
	Run(ctx context.Context, repo string, runID int64) (Run, error)
	AttemptJobs(ctx context.Context, repo string, runID int64, attempt int) ([]JobResult, error)
	RerunJob(ctx context.Context, repo string, jobID int64) error
	RerunFailedJobs(ctx context.Context, repo string, runID int64) error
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
	// jobMemory is how long a runner's job is remembered after it ended
	// (GitHub's JobCompleted for a lost runner can come before the
	// provisioner sees the interruption), and lostMemory how long an
	// interrupted runner waits for its job to be reported.
	jobMemory  = time.Hour
	lostMemory = 6 * time.Hour
	// jobMaxAge bounds a runner's job that never ended, so a lost
	// JobCompleted cannot grow the map without end.
	jobMaxAge = 48 * time.Hour
)

// Options configure a Watcher. Zero durations and MaxAttempt take the defaults.
type Options struct {
	API        API
	Logger     *slog.Logger
	Poll       time.Duration // between checks of a pending run
	SlowPoll   time.Duration // between checks once a run has waited SlowAfter
	SlowAfter  time.Duration
	GiveUp     time.Duration // after which a pending run is dropped
	MaxAttempt int           // no re-run of an attempt this high
	Now        func() time.Time
}

// Watcher joins interrupted runners with their jobs and re-runs the jobs.
type Watcher struct {
	o   Options
	log *slog.Logger

	mu      sync.Mutex
	runners map[string]seenJob   // runner name → its latest job
	lost    map[string]time.Time // interrupted runners whose job is not known yet
	runs    map[runKey]*pending
}

type seenJob struct {
	job   Job
	at    time.Time // reported
	ended bool
}

type runKey struct {
	repo string
	run  int64
}

type pending struct {
	jobs  map[int64]bool
	since time.Time
	next  time.Time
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
	if o.Now == nil {
		o.Now = time.Now
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Watcher{o: o, log: log, runners: map[string]seenJob{}, lost: map[string]time.Time{}, runs: map[runKey]*pending{}}
}

// JobOf reports the job a runner started (ended false) or ended (true), from
// the listener. A job with no runner or an unusable ID is ignored.
func (w *Watcher) JobOf(runner, repo string, runID int64, jobID string, ended bool) {
	id, err := strconv.ParseInt(jobID, 10, 64)
	if runner == "" || repo == "" || runID <= 0 || err != nil || id <= 0 {
		return
	}
	j := Job{Repository: repo, RunID: runID, JobID: id}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runners[runner] = seenJob{job: j, at: w.o.Now(), ended: ended}
	if _, ok := w.lost[runner]; ok {
		delete(w.lost, runner)
		w.add(runner, j)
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
		w.add(runner, s.job)
		return
	}
	w.lost[runner] = w.o.Now()
}

// add queues j's run for a check. Callers hold mu.
func (w *Watcher) add(runner string, j Job) {
	k := runKey{j.Repository, j.RunID}
	p := w.runs[k]
	if p == nil {
		now := w.o.Now()
		p = &pending{jobs: map[int64]bool{}, since: now, next: now.Add(w.o.Poll)}
		w.runs[k] = p
	}
	p.jobs[j.JobID] = true
	w.log.Info("a spot interruption failed this job; re-running it once its run completes",
		"runner", runner, "repository", j.Repository, "runId", j.RunID, "jobId", j.JobID)
}

// Run checks due runs every Poll until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(w.o.Poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Step(ctx)
		}
	}
}

// Step checks each pending run that is due, re-running what it can, and
// forgets what is too old. Run calls it; tests call it with their own clock.
func (w *Watcher) Step(ctx context.Context) {
	now := w.o.Now()
	type due struct {
		k    runKey
		jobs map[int64]bool
	}
	var todo []due
	w.mu.Lock()
	w.prune(now)
	for k, p := range w.runs {
		if !p.next.After(now) {
			todo = append(todo, due{k, maps.Clone(p.jobs)})
		}
	}
	w.mu.Unlock()

	for _, d := range todo {
		if ctx.Err() != nil {
			return
		}
		done := w.check(ctx, d.k, d.jobs)
		w.mu.Lock()
		if p := w.runs[d.k]; p != nil {
			switch {
			case done && len(p.jobs) == len(d.jobs):
				delete(w.runs, d.k)
			case done:
				// A job of the run was interrupted while this check ran:
				// check again, from the attempt it is in.
				p.next = now
				for id := range d.jobs {
					delete(p.jobs, id)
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

// prune forgets jobs and interrupted runners too old to join. Callers hold mu.
func (w *Watcher) prune(now time.Time) {
	for r, s := range w.runners {
		if age := now.Sub(s.at); age >= jobMaxAge || (s.ended && age >= jobMemory) {
			delete(w.runners, r)
		}
	}
	for r, at := range w.lost {
		if now.Sub(at) >= lostMemory {
			w.log.Warn("no job was reported for a runner a spot interruption took during its job; re-run its job from the run's page", "runner", r)
			delete(w.lost, r)
		}
	}
}

// check looks at one run and re-runs what it should. It reports whether the
// run needs no more checks.
func (w *Watcher) check(ctx context.Context, k runKey, ours map[int64]bool) bool {
	log := w.log.With("repository", k.repo, "runId", k.run)
	run, err := w.o.API.Run(ctx, k.repo, k.run)
	if errors.Is(err, ErrGone) {
		log.Info("the run of a job a spot interruption failed is gone; nothing to re-run")
		return true
	}
	if err != nil {
		return w.failed(log, "could not read the run", err)
	}
	if !run.Completed {
		return false
	}
	jobs, err := w.o.API.AttemptJobs(ctx, k.repo, k.run, run.Attempt)
	if err != nil {
		return w.failed(log.With("attempt", run.Attempt), "could not list the run's jobs", err)
	}
	var failed []int64
	present, othersFailed := false, false
	for _, j := range jobs {
		switch {
		case ours[j.ID] && j.Failed:
			present = true
			failed = append(failed, j.ID)
		case ours[j.ID]:
			present = true
		case j.Failed:
			othersFailed = true
		}
	}
	log = log.With("attempt", run.Attempt)
	switch {
	case !present:
		log.Info("the run of a job a spot interruption failed was re-run already")
		return true
	case len(failed) == 0:
		log.Info("the job a spot interruption hit did not fail; nothing to re-run")
		return true
	case run.Attempt >= w.o.MaxAttempt:
		log.Warn("not re-running a job a spot interruption failed: the run is at its attempt limit; re-run it from the run's page if you want",
			"limit", w.o.MaxAttempt, "jobs", failed)
		return true
	case len(failed) == 1:
		err = w.o.API.RerunJob(ctx, k.repo, failed[0])
	case !othersFailed:
		err = w.o.API.RerunFailedJobs(ctx, k.repo, k.run)
	default:
		log.Warn("not re-running jobs a spot interruption failed: the run also failed on its own; re-run them from the run's page", "jobs", failed)
		return true
	}
	if err != nil {
		return w.failed(log.With("jobs", failed), "could not re-run", err)
	}
	log.Info("re-ran the jobs a spot interruption failed", "jobs", failed)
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
