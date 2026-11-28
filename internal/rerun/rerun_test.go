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
	reads     int
	reran     []string // "job 7" or "failed 100"
	duringRun func()   // called inside RerunJob, outside mu
}

func (f *fakeAPI) Run(_ context.Context, r string, runID int64) (Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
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

func (f *fakeAPI) RerunJob(_ context.Context, _ string, jobID int64) error {
	f.mu.Lock()
	hook := f.duringRun
	f.reran = append(f.reran, fmt.Sprintf("job %d", jobID))
	err := f.rerunErr
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

func (f *fakeAPI) RerunFailedJobs(_ context.Context, _ string, runID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reran = append(f.reran, fmt.Sprintf("failed %d", runID))
	return f.rerunErr
}

func (f *fakeAPI) set(fn func(*fakeAPI)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeAPI) reruns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reran)
}

func (f *fakeAPI) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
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

func (h *harness) wantReruns(t *testing.T, want ...string) {
	t.Helper()
	if got := h.api.reruns(); !slices.Equal(got, want) {
		t.Fatalf("re-runs %q, want %q\nlog:\n%s", got, want, h.log)
	}
}

func (h *harness) wantLog(t *testing.T, s string) {
	t.Helper()
	if !strings.Contains(h.log.String(), s) {
		t.Fatalf("log has no %q:\n%s", s, h.log)
	}
}

// An interrupted job is re-run once its run completes, and only once,
// whichever of its two reports came first.
func TestInterruptedJobIsRerunWhenItsRunCompletes(t *testing.T) {
	for _, c := range []struct {
		name  string
		order func(w *Watcher)
	}{
		{"job reported first", func(w *Watcher) {
			w.JobOf("r1", repo, 100, "7", false)
			w.Interrupted("r1")
		}},
		{"interruption first (JobStarted late)", func(w *Watcher) {
			w.Interrupted("r1")
			w.JobOf("r1", repo, 100, "7", false)
		}},
		{"job ended before the interruption was seen", func(w *Watcher) {
			w.JobOf("r1", repo, 100, "7", true)
			w.Interrupted("r1")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness()
			h.api.set(func(f *fakeAPI) { f.jobs = []JobResult{{ID: 7, Failed: true}, {ID: 8}} })
			c.order(h.w)
			h.step(DefaultPoll)
			h.wantReruns(t) // the run is still going
			h.api.set(func(f *fakeAPI) { f.run.Completed = true })
			h.step(DefaultPoll)
			h.wantReruns(t, "job 7")
			h.step(DefaultPoll)
			h.step(DefaultPoll)
			h.wantReruns(t, "job 7")
		})
	}
}

// A runner that was not interrupted, or was interrupted without a job ever
// being reported for it, costs no API call.
func TestOnlyInterruptedJobsAreWatched(t *testing.T) {
	h := newHarness()
	h.api.set(func(f *fakeAPI) { f.run.Completed = true; f.jobs = []JobResult{{ID: 7, Failed: true}} })
	h.w.JobOf("r1", repo, 100, "7", false)
	h.w.JobOf("r2", repo, 100, "8", true)
	h.w.Interrupted("r3")
	for range 5 {
		h.step(DefaultPoll)
	}
	if n := h.api.readCount(); n != 0 {
		t.Fatalf("%d run reads, want none", n)
	}
	h.step(lostMemory)
	h.wantLog(t, "no job was reported for a runner")
	// Too late: r3 is forgotten.
	h.w.JobOf("r3", repo, 100, "9", false)
	h.step(DefaultPoll)
	h.wantReruns(t)
}

// A job remembered past jobMemory after it ended no longer joins a late
// interruption report, so memory stays bounded.
func TestEndedJobIsForgotten(t *testing.T) {
	h := newHarness()
	h.api.set(func(f *fakeAPI) { f.run.Completed = true; f.jobs = []JobResult{{ID: 7, Failed: true}} })
	h.w.JobOf("r1", repo, 100, "7", true)
	h.step(jobMemory)
	h.w.Interrupted("r1")
	h.step(DefaultPoll)
	h.wantReruns(t)
	h.mustBeEmpty(t)
}

func (h *harness) mustBeEmpty(t *testing.T) {
	t.Helper()
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	if len(h.w.runners) != 0 || len(h.w.runs) != 0 {
		t.Fatalf("runners %v, runs %v; want none", h.w.runners, h.w.runs)
	}
}

// Reports without a runner or a usable job ID are ignored.
func TestUnusableReportsAreIgnored(t *testing.T) {
	h := newHarness()
	for _, j := range []struct {
		runner, repo string
		run          int64
		job          string
	}{{"", repo, 1, "7"}, {"r1", "", 1, "7"}, {"r1", repo, 0, "7"}, {"r1", repo, 1, "x"}, {"r1", repo, 1, "0"}} {
		h.w.JobOf(j.runner, j.repo, j.run, j.job, false)
	}
	h.w.Interrupted("")
	h.w.Interrupted("r1") // no job known: waits as lost
	h.step(DefaultPoll)
	if n := h.api.readCount(); n != 0 {
		t.Fatalf("%d run reads, want none", n)
	}
}

// What a completed run's latest attempt says decides the re-run.
func TestRerunDecision(t *testing.T) {
	for _, c := range []struct {
		name    string
		ours    []string // job IDs interrupted
		attempt int
		jobs    []JobResult
		want    []string
		log     string
	}{
		{"one of ours failed", []string{"7"}, 1, []JobResult{{7, true}, {8, false}}, []string{"job 7"}, "re-ran"},
		{"one of ours failed beside a real failure", []string{"7"}, 1, []JobResult{{7, true}, {8, true}}, []string{"job 7"}, "re-ran"},
		{"two of ours failed, nothing else", []string{"7", "8"}, 2, []JobResult{{7, true}, {8, true}, {9, false}}, []string{"failed 100"}, "re-ran"},
		{"two of ours failed beside a real failure", []string{"7", "8"}, 1, []JobResult{{7, true}, {8, true}, {9, true}}, nil, "also failed on its own"},
		{"two interrupted, one failed", []string{"7", "8"}, 1, []JobResult{{7, true}, {8, false}, {9, true}}, []string{"job 7"}, "re-ran"},
		{"ours did not fail", []string{"7"}, 1, []JobResult{{7, false}, {8, true}}, nil, "did not fail"},
		{"re-run already", []string{"7"}, 2, []JobResult{{17, true}, {18, false}}, nil, "re-run already"},
		{"at the attempt limit", []string{"7"}, DefaultMaxAttempt, []JobResult{{7, true}}, nil, "attempt limit"},
		{"below the attempt limit", []string{"7"}, DefaultMaxAttempt - 1, []JobResult{{7, true}}, []string{"job 7"}, "re-ran"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness()
			h.api.set(func(f *fakeAPI) { f.run = Run{Completed: true, Attempt: c.attempt}; f.jobs = c.jobs })
			for i, id := range c.ours {
				r := fmt.Sprintf("r%d", i)
				h.w.JobOf(r, repo, 100, id, false)
				h.w.Interrupted(r)
			}
			h.step(DefaultPoll)
			h.wantReruns(t, c.want...)
			h.wantLog(t, c.log)
			h.step(DefaultPoll)
			h.wantReruns(t, c.want...) // decided once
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
		wantAfterFix []string
		log          string
	}{
		{"run read refused", func(f *fakeAPI) { f.runErr = fmt.Errorf("%w: 403", ErrPermanent) }, nil, "could not read the run for a job"},
		{"run gone", func(f *fakeAPI) { f.runErr = fmt.Errorf("%w: 404", ErrGone) }, nil, "is gone"},
		{"re-run refused", func(f *fakeAPI) { f.rerunErr = fmt.Errorf("%w: 403", ErrPermanent) }, []string{"job 7"}, "could not re-run for a job"},
		{"run read fails for a while", func(f *fakeAPI) { f.runErr = transient }, []string{"job 7"}, "trying again"},
		{"listing fails for a while", func(f *fakeAPI) { f.jobsErr = transient }, []string{"job 7"}, "trying again"},
		{"re-run fails for a while", func(f *fakeAPI) { f.rerunErr = transient }, []string{"job 7", "job 7"}, "trying again"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness()
			h.api.set(func(f *fakeAPI) {
				f.run.Completed = true
				f.jobs = []JobResult{{ID: 7, Failed: true}}
				c.set(f)
			})
			h.w.JobOf("r1", repo, 100, "7", false)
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
	h.w.JobOf("r1", repo, 100, "7", false)
	h.w.Interrupted("r1")
	reads := func() int { return h.api.readCount() }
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

// A job of the same run interrupted while its run is being checked is not
// lost: the run is checked again for it.
func TestJobAddedDuringACheckIsCheckedAgain(t *testing.T) {
	h := newHarness()
	h.api.set(func(f *fakeAPI) {
		f.run.Completed = true
		f.jobs = []JobResult{{ID: 7, Failed: true}}
		f.duringRun = func() {
			h.w.JobOf("r2", repo, 100, "8", false)
			h.w.Interrupted("r2")
		}
	})
	h.w.JobOf("r1", repo, 100, "7", false)
	h.w.Interrupted("r1")
	h.step(DefaultPoll)
	h.wantReruns(t, "job 7")
	// The re-run made attempt 2, where job 8 failed again.
	h.api.set(func(f *fakeAPI) {
		f.duringRun = nil
		f.run = Run{Completed: true, Attempt: 2}
		f.jobs = []JobResult{{ID: 17, Failed: false}, {ID: 8, Failed: true}}
	})
	h.step(0) // due at once
	h.wantReruns(t, "job 7", "job 8")
}

// Run checks on its own ticker and stops with its context.
func TestRunStopsWithItsContext(t *testing.T) {
	api := &fakeAPI{run: Run{Completed: true, Attempt: 1}, jobs: []JobResult{{ID: 7, Failed: true}}}
	w := New(Options{API: api, Poll: time.Millisecond})
	w.JobOf("r1", repo, 100, "7", false)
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
