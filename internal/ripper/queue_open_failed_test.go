package ripper

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/johnpostlethwait/bluforge/internal/makemkv"
)

// openFailingExecutor holds its first rip until released, then reports what
// makemkvcon says when it cannot open the disc, and fails.
type openFailingExecutor struct {
	release chan struct{}
	mu      sync.Mutex
	calls   int
}

func (m *openFailingExecutor) StartRip(_ context.Context, _ makemkv.Source, _ int, _ string, _ string, onEvent func(makemkv.Event), _ *makemkv.SelectionOpts) error {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
	<-m.release
	onEvent(makemkv.Event{Type: "MSG", Message: &makemkv.Message{Code: makemkv.MsgFailedToOpenDisc, Text: "Failed to open disc"}})
	return errors.New("exit status 11")
}

// On Bruce Almighty the drive stopped opening the disc. The four titles queued
// behind the failure each started, got "Failed to open disc" in half a second,
// and wrote a failure row. When makemkvcon says it cannot open the disc, the
// rest of that drive's queue is settled without running.
func TestQueueStopsWhenTheDiscWillNotOpen(t *testing.T) {
	exec := &openFailingExecutor{release: make(chan struct{})}
	engine := NewEngine(exec)

	first := NewJob(0, 1, "DISC", t.TempDir())
	if err := engine.Submit(first); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitUntil(t, func() bool { return engine.IsActive(0) })

	var (
		mu      sync.Mutex
		reasons []error
	)
	for i := int64(2); i <= 4; i++ {
		j := NewJob(0, int(i), "DISC", t.TempDir())
		j.ID = i
		j.OnComplete = func(_ *Job, err error) error {
			mu.Lock()
			reasons = append(reasons, err)
			mu.Unlock()
			return nil
		}
		if err := engine.Submit(j); err != nil {
			t.Fatalf("Submit: %v", err)
		}
	}

	// Another drive's queue is not this disc's, and keeps its jobs.
	otherRunning := NewJob(1, 1, "OTHER", t.TempDir())
	otherQueued := NewJob(1, 2, "OTHER", t.TempDir())
	_ = engine.Submit(otherRunning)
	waitUntil(t, func() bool { return engine.IsActive(1) })
	_ = engine.Submit(otherQueued)
	// Active is set before makemkvcon runs; wait for both runs to have begun.
	waitUntil(t, func() bool {
		exec.mu.Lock()
		defer exec.mu.Unlock()
		return exec.calls == 2
	})

	exec.release <- struct{}{} // drive 0's rip fails to open the disc
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reasons) == 3
	})

	exec.mu.Lock()
	calls := exec.calls
	exec.mu.Unlock()
	if calls != 2 {
		t.Errorf("makemkvcon ran %d times, want 2 (drive 0's failed rip and drive 1's running one)", calls)
	}
	for _, err := range reasons {
		if !errors.Is(err, ErrDiscWouldNotOpen) {
			t.Errorf("queued job settled with %v, want ErrDiscWouldNotOpen", err)
		}
	}
	if engine.IsActive(0) {
		t.Error("a queued job started on drive 0 after the disc would not open")
	}
	if got := len(engine.QueuedJobs()); got != 1 {
		t.Errorf("%d jobs queued, want 1 (drive 1's)", got)
	}

	close(exec.release)
	engine.Wait()
}

// A rip that fails for another reason leaves the queue to run.
func TestQueueContinuesAfterAnOrdinaryFailure(t *testing.T) {
	engine := NewEngine(&instantRipExecutor{err: errors.New("exit status 12")})

	var mu sync.Mutex
	ran := 0
	for i := 1; i <= 3; i++ {
		j := NewJob(0, i, "DISC", t.TempDir())
		j.OnComplete = func(_ *Job, err error) error {
			mu.Lock()
			if !errors.Is(err, ErrDiscWouldNotOpen) {
				ran++
			}
			mu.Unlock()
			return nil
		}
		if err := engine.Submit(j); err != nil {
			t.Fatalf("Submit: %v", err)
		}
	}
	engine.Wait()
	if ran != 3 {
		t.Errorf("%d jobs ran, want 3", ran)
	}
}
