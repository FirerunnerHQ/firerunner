package rerun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const repo = "acme/app"

// fakeAPI is a GitHub run whose state a test sets, recording every re-run.
type fakeAPI struct {
	mu        sync.Mutex
	run       Run
	runErr    error
	jobs      []JobResult
	jobsErr   error
	rerunErr  error
	reads     []int64 // runs read
	reran     []int64 // runs whose failed jobs were re-run
	duringRun func()  // called inside RerunFailedJobs, outside mu
}

func (f *fakeAPI) Run(_ context.Context, _ string, runID int64) (Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, runID)
	return f.run, f.runErr
}

func (f *fakeAPI) AttemptJobs(_ context.Context, _ string, _ int64, attempt int) ([]JobResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if attempt != f.run.Attempt {
		return nil, fmt.Errorf("asked for attempt %d of %d", attempt, f.run.Attempt)
	}
	return slices.Clone(f.jobs), f.jobsErr
}

func (f *fakeAPI) RerunFailedJobs(_ context.Context, _ string, runID int64) error {
	f.mu.Lock()
	hook := f.duringRun
	f.reran = append(f.reran, runID)
	err := f.rerunErr
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

func (f *fakeAPI) set(fn func(*fakeAPI)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeAPI) reruns() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reran)
}

func (f *fakeAPI) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reads)
}

// clock is a test's time.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type harness struct {
	api *fakeAPI
	clk *clock
	w   *Watcher
	log *bytes.Buffer
}

func newHarness() *harness {
	h := &harness{api: &fakeAPI{run: Run{Attempt: 1}}, clk: &clock{now: time.Unix(1_800_000_000, 0)}, log: &bytes.Buffer{}}
	h.w = New(Options{API: h.api, Now: h.clk.Now, Logger: slog.New(slog.NewTextHandler(h.log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	return h
}

// step moves time on by d, then checks what is due.
func (h *harness) step(d time.Duration) {
	h.clk.add(d)
	h.w.Step(context.Background())
}

func (h *harness) wantReruns(t *testing.T, want ...int64) {
	t.Helper()
	if got := h.api.reruns(); !slices.Equal(got, want) {
		t.Fatalf("re-runs %v, want %v\nlog:\n%s", got, want, h.log)
	}
}

func (h *harness) wantLog(t *testing.T, s string) {
	t.Helper()
	if !strings.Contains(h.log.String(), s) {
		t.Fatalf("log has no %q:\n%s", s, h.log)
	}
}

func (h *harness) mustBeEmpty(t *testing.T) {
	t.Helper()
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	if len(h.w.runners) != 0 || len(h.w.runs) != 0 {
		t.Fatalf("runners %v, runs %v; want none", h.w.runners, h.w.runs)
	}
}

// failedOn is a job of the attempt that ran on runner and ended so.
func failedOn(id int64, runner, conclusion string) JobResult {
	return JobResult{ID: id, Runner: runner, Conclusion: conclusion}
}

// An interrupted runner's run has its failed jobs re-run once it completes,
// and only once, whichever of its two reports came first.
func TestInterruptedJobIsRerunWhenItsRunCompletes(t *testing.T) {
	for _, c := range []struct {
		name  string
		order func(w *Watcher)
	}{
		{"job reported first", func(w *Watcher) {
			w.JobOf("r1", repo, 100, false)
			w.Interrupted("r1")
		}},
		{"interruption first (JobStarted late)", func(w *Watcher) {
			w.Interrupted("r1")
			w.JobOf("r1", repo, 100, false)
		}},
		{"job ended before the interruption was seen", func(w *Watcher) {
			w.JobOf("r1", repo, 100, true)
			w.Interrupted("r1")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness()
			h.api.set(func(f *fakeAPI) {
				f.jobs = []JobResult{failedOn(7, "r1", "failure"), failedOn(8, "other", "success")}
			})
			c.order(h.w)
			h.step(DefaultPoll)
			h.wantReruns(t) // the run is still going
			h.api.set(func(f *fakeAPI) { f.run.Completed, f.run.Conclusion = true, "failure" })
			h.step(DefaultPoll)
			h.wantReruns(t, 100)
			h.step(DefaultPoll)
			h.step(DefaultPoll)
			h.wantReruns(t, 100)
		})
	}
}

// A runner that was not interrupted, or was interrupted with no run ever
// reported for it, costs no API call.
func TestOnlyInterruptedRunnersAreWatched(t *testing.T) {
	h := newHarness()
	h.api.set(func(f *fakeAPI) {
		f.run = Run{Completed: true, Attempt: 1}
		f.jobs = []JobResult{failedOn(7, "r3", "failure")}
	})
	h.w.JobOf("r1", repo, 100, false)
	h.w.JobOf("r2", repo, 100, true)
	h.w.Interrupted("r3")
	for range 5 {
		h.step(DefaultPoll)
	}
	if n := h.api.readCount(); n != 0 {
		t.Fatalf("%d run reads, want none", n)
	}
	h.step(lostMemory)
	h.wantLog(t, "GitHub reported no job for a runner")
	// Too late: r3 is forgotten.
	h.w.JobOf("r3", repo, 100, false)
	h.step(DefaultPoll)
	h.wantReruns(t)
}

// A run remembered past jobMemory after its job ended no longer joins a
// late interruption report, so memory stays bounded; so does one whose job
// never ended, past jobMaxAge.
func TestEndedJobIsForgotten(t *testing.T) {
	h := newHarness()
	h.api.set(func(f *fakeAPI) {
		f.run = Run{Completed: true, Attempt: 1}
		f.jobs = []JobResult{failedOn(7, "r1", "failure")}
	})
	h.w.JobOf("r1", repo, 100, true)
	h.w.JobOf("r2", repo, 100, false)
	h.step(jobMemory)
	h.w.Interrupted("r1")
	h.step(jobMaxAge)
	h.wantReruns(t)
	h.w.mu.Lock()
	delete(h.w.lost, "r1")
	h.w.mu.Unlock()
	h.mustBeEmpty(t)
}

// Reports without a runner or a run are ignored.
func TestUnusableReportsAreIgnored(t *testing.T) {
	h := newHarness()
	h.w.JobOf("", repo, 1, false)
	h.w.JobOf("r1", "", 1, false)
	h.w.JobOf("r1", repo, 0, false)
	h.w.Interrupted("")
	h.w.Interrupted("r1") // no run known: waits as lost
	h.step(DefaultPoll)
	if n := h.api.readCount(); n != 0 {
		t.Fatalf("%d run reads, want none", n)
	}
	h.wantLog(t, "names no runner or run")
}

// What a completed run's latest attempt says decides the re-run.
func TestRerunDecision(t *testing.T) {
	for _, c := range []struct {
		name       string
		ours       []string // runners interrupted
		conclusion string   // the run's
		attempt    int
		jobs       []JobResult
		rerun      bool
		log        string
	}{
		{"ours failed", []string{"r1"}, "failure", 1,
			[]JobResult{failedOn(7, "r1", "failure"), failedOn(8, "x", "success")}, true, "re-ran"},
		{"ours concluded cancelled, as a lost runner may", []string{"r1"}, "failure", 1,
			[]JobResult{failedOn(7, "r1", "cancelled")}, true, "re-ran"},
		{"fail-fast cancelled our siblings", []string{"r1"}, "failure", 1,
			[]JobResult{failedOn(7, "r1", "failure"), failedOn(8, "x", "cancelled"), failedOn(9, "", "cancelled")}, true, "re-ran"},
		{"two of ours failed", []string{"r1", "r2"}, "failure", 2,
			[]JobResult{failedOn(7, "r1", "failure"), failedOn(8, "r2", "failure"), failedOn(9, "x", "skipped")}, true, "re-ran"},
		{"another job failed on its own", []string{"r1"}, "failure", 1,
			[]JobResult{failedOn(7, "r1", "failure"), failedOn(8, "x", "failure")}, false, "failed on its own"},
		{"another job timed out", []string{"r1"}, "failure", 1,
			[]JobResult{failedOn(7, "r1", "failure"), failedOn(8, "x", "timed_out")}, false, "failed on its own"},
		{"another job failed to start", []string{"r1"}, "failure", 1,
			[]JobResult{failedOn(7, "r1", "failure"), failedOn(8, "", "startup_failure")}, false, "failed on its own"},
		{"a person cancelled the run", []string{"r1"}, "cancelled", 1,
			[]JobResult{failedOn(7, "r1", "cancelled"), failedOn(8, "x", "cancelled")}, false, "was cancelled"},
		{"the run is cancelled because ours was, alone", []string{"r1"}, "cancelled", 1,
			[]JobResult{failedOn(7, "r1", "cancelled"), failedOn(8, "x", "success")}, true, "re-ran"},
		{"ours did not fail", []string{"r1"}, "failure", 1,
			[]JobResult{failedOn(7, "r1", "success"), failedOn(8, "x", "failure")}, false, "did not fail"},
		{"re-run already: our runner is not in the attempt", []string{"r1"}, "failure", 2,
			[]JobResult{failedOn(17, "r9", "failure")}, false, "re-run already"},
		{"at the attempt limit", []string{"r1"}, "failure", DefaultMaxAttempt,
			[]JobResult{failedOn(7, "r1", "failure")}, false, "attempt limit"},
		{"below the attempt limit", []string{"r1"}, "failure", DefaultMaxAttempt - 1,
			[]JobResult{failedOn(7, "r1", "failure")}, true, "re-ran"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness()
			h.api.set(func(f *fakeAPI) {
				f.run = Run{Completed: true, Conclusion: c.conclusion, Attempt: c.attempt}
				f.jobs = c.jobs
			})
			for _, r := range c.ours {
				h.w.JobOf(r, repo, 100, false)
				h.w.Interrupted(r)
			}
			h.step(DefaultPoll)
			var want []int64
			if c.rerun {
				want = []int64{100}
			}
			h.wantReruns(t, want...)
			h.wantLog(t, c.log)
			h.step(DefaultPoll)
			h.wantReruns(t, want...) // decided once
		})
	}
}

// A refusal ends a run's checks; a run that is gone ends them quietly; any
// other error is tried again at the next check.
func TestAPIErrors(t *testing.T) {
	transient := errors.New("HTTP 502")
	for _, c := range []struct {
		name         string
		set          func(*fakeAPI)
		wantAfterFix []int64
		log          string
	}{
		{"run read refused", func(f *fakeAPI) { f.runErr = fmt.Errorf("%w: 403", ErrPermanent) }, nil, "could not read the run for a job"},
		{"run gone or not visible", func(f *fakeAPI) { f.runErr = fmt.Errorf("%w: 404", ErrGone) }, nil, "level=WARN msg=\"the run of a job a spot interruption failed is gone, or these credentials cannot see it"},
		{"re-run refused", func(f *fakeAPI) { f.rerunErr = fmt.Errorf("%w: 403", ErrPermanent) }, []int64{100}, "could not re-run for a job"},
		{"run read fails for a while", func(f *fakeAPI) { f.runErr = transient }, []int64{100}, "trying again"},
		{"listing fails for a while", func(f *fakeAPI) { f.jobsErr = transient }, []int64{100}, "trying again"},
		{"re-run fails for a while", func(f *fakeAPI) { f.rerunErr = transient }, []int64{100, 100}, "trying again"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness()
			h.api.set(func(f *fakeAPI) {
				f.run = Run{Completed: true, Conclusion: "failure", Attempt: 1}
				f.jobs = []JobResult{failedOn(7, "r1", "failure")}
				c.set(f)
			})
			h.w.JobOf("r1", repo, 100, false)
			h.w.Interrupted("r1")
			h.step(DefaultPoll)
			h.wantLog(t, c.log)
			h.api.set(func(f *fakeAPI) { f.runErr, f.jobsErr, f.rerunErr = nil, nil, nil })
			h.step(DefaultPoll)
			h.step(DefaultPoll)
			h.wantReruns(t, c.wantAfterFix...)
		})
	}
}

// A pending run is checked every Poll, every SlowPoll once it has waited
// SlowAfter, and dropped at GiveUp.
func TestPollingPace(t *testing.T) {
	h := newHarness()
	h.w.JobOf("r1", repo, 100, false)
	h.w.Interrupted("r1")
	reads := h.api.readCount
	h.step(DefaultPoll - time.Second)
	if reads() != 0 {
		t.Fatal("checked before its first Poll")
	}
	h.step(time.Second)
	if reads() != 1 {
		t.Fatalf("%d reads after one Poll, want 1", reads())
	}
	for reads() < 3 {
		h.step(DefaultPoll)
	}
	h.step(DefaultSlowAfter) // now slow
	n := reads()
	h.step(DefaultSlowPoll - time.Second)
	if reads() != n {
		t.Fatal("checked before SlowPoll once slow")
	}
	h.step(time.Second)
	if reads() != n+1 {
		t.Fatalf("%d reads, want %d after SlowPoll", reads(), n+1)
	}
	h.step(DefaultGiveUp)
	h.wantLog(t, "gave up waiting")
	n = reads()
	h.step(DefaultSlowPoll)
	h.step(DefaultSlowPoll)
	if reads() != n {
		t.Fatal("a run given up on is still checked")
	}
}

// A runner of the same run interrupted while its run is being checked is
// not lost: the run is checked again for it, from the attempt it is in.
func TestRunnerAddedDuringACheckIsCheckedAgain(t *testing.T) {
	h := newHarness()
	h.api.set(func(f *fakeAPI) {
		f.run = Run{Completed: true, Conclusion: "failure", Attempt: 1}
		f.jobs = []JobResult{failedOn(7, "r1", "failure")}
		f.duringRun = func() {
			h.w.JobOf("r2", repo, 100, false)
			h.w.Interrupted("r2")
		}
	})
	h.w.JobOf("r1", repo, 100, false)
	h.w.Interrupted("r1")
	h.step(DefaultPoll)
	h.wantReruns(t, 100)
	// The re-run made attempt 2, where r2's job was interrupted too.
	h.api.set(func(f *fakeAPI) {
		f.duringRun = nil
		f.run = Run{Completed: true, Conclusion: "failure", Attempt: 2}
		f.jobs = []JobResult{failedOn(17, "r2", "failure")}
	})
	h.step(0) // due at once
	h.wantReruns(t, 100, 100)
}

// Run checks on its own ticker and stops with its context.
func TestRunStopsWithItsContext(t *testing.T) {
	api := &fakeAPI{run: Run{Completed: true, Conclusion: "failure", Attempt: 1}, jobs: []JobResult{failedOn(7, "r1", "failure")}}
	w := New(Options{API: api, Poll: time.Millisecond})
	w.JobOf("r1", repo, 100, false)
	w.Interrupted("r1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for len(api.reruns()) == 0 {
		select {
		case <-deadline:
			t.Fatal("Run never re-ran the job")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
}

// permitAPI is a fakeAPI that is also a Permitter, answering in turn.
type permitAPI struct {
	*fakeAPI
	pmu     sync.Mutex
	answers []error
	asked   int
}

func (p *permitAPI) Permitted(context.Context) error {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	err := p.answers[min(p.asked, len(p.answers)-1)]
	p.asked++
	return err
}

func (p *permitAPI) askedTimes() int {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	return p.asked
}

// A refusal shows in Refused, is asked again only after RefusedEvery, and
// clears once GitHub permits. An answer it cannot give leaves the refusal and
// is asked again after Poll.
func TestWatcherTracksWhetherReRunsArePermitted(t *testing.T) {
	refused := fmt.Errorf("%w: installation 9 grants actions: %q", ErrPermanent, "read")
	api := &permitAPI{fakeAPI: &fakeAPI{}, answers: []error{refused, errors.New("timeout"), nil, nil}}
	clk := &clock{now: time.Unix(1_800_000_000, 0)}
	var log bytes.Buffer
	w := New(Options{API: api, Now: clk.Now, Poll: time.Minute, RefusedEvery: 10 * time.Minute, PermitEvery: time.Hour,
		Logger: slog.New(slog.NewTextHandler(&log, nil))})
	ctx := context.Background()

	w.checkPermitted(ctx)
	if got := w.Refused(); got != refused.Error() {
		t.Fatalf("Refused() = %q, want %q", got, refused)
	}
	if !strings.Contains(log.String(), "GitHub will refuse") {
		t.Fatalf("no warning logged: %s", log.String())
	}
	clk.add(9 * time.Minute)
	w.checkPermitted(ctx)
	if n := api.askedTimes(); n != 1 {
		t.Fatalf("asked %d times before RefusedEvery passed, want 1", n)
	}
	clk.add(time.Minute) // RefusedEvery: asked again, cannot tell
	w.checkPermitted(ctx)
	if n, got := api.askedTimes(), w.Refused(); n != 2 || got != refused.Error() {
		t.Fatalf("after a failed check: asked %d, Refused() = %q; want 2 and the refusal kept", n, got)
	}
	clk.add(time.Minute) // Poll: asked again, now permitted
	w.checkPermitted(ctx)
	if n, got := api.askedTimes(), w.Refused(); n != 3 || got != "" {
		t.Fatalf("once permitted: asked %d, Refused() = %q; want 3 and empty", n, got)
	}
	if !strings.Contains(log.String(), "permits the re-runs") {
		t.Fatalf("no recovery logged: %s", log.String())
	}
	clk.add(59 * time.Minute)
	w.checkPermitted(ctx)
	if n := api.askedTimes(); n != 3 {
		t.Fatalf("asked %d times before PermitEvery passed, want 3", n)
	}
}

// Run asks at once, before its first tick.
func TestRunChecksPermissionAtStart(t *testing.T) {
	api := &permitAPI{fakeAPI: &fakeAPI{}, answers: []error{fmt.Errorf("%w: no", ErrPermanent)}}
	w := New(Options{API: api, Poll: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	deadline := time.After(5 * time.Second)
	for w.Refused() == "" {
		select {
		case <-deadline:
			t.Fatal("Run never checked whether re-runs are permitted")
		case <-time.After(time.Millisecond):
		}
	}
}

// An API that is not a Permitter is never refused.
func TestWatcherWithoutPermitterIsNotRefused(t *testing.T) {
	h := newHarness()
	h.w.checkPermitted(context.Background())
	if got := h.w.Refused(); got != "" {
		t.Fatalf("Refused() = %q, want empty", got)
	}
}
