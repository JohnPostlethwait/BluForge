package ripper

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/johnpostlethwait/bluforge/internal/drivestate"
	"github.com/johnpostlethwait/bluforge/internal/makemkv"
)

// RipExecutor is the interface for starting a rip operation.
//
// The source is passed explicitly rather than derived from the drive index,
// because a disc recovered from a spurious AACS directory is ripped from a
// backup folder on disk while still belonging to the drive it came from.
type RipExecutor interface {
	StartRip(ctx context.Context, src makemkv.Source, titleID int, expectSource string, outputDir string, onEvent func(makemkv.Event), selection *makemkv.SelectionOpts) error
}

// readErrorNotifyInterval bounds how often a rip's read errors reach the page.
const readErrorNotifyInterval = time.Second

// Engine manages concurrent rip jobs, enforcing one active rip per drive.
// Additional jobs for the same drive are queued and processed sequentially.
type Engine struct {
	mu       sync.Mutex
	executor RipExecutor
	active   map[int]*Job
	queued   map[int][]*Job // per-drive FIFO queue
	onUpdate func(*Job)
	// running counts rip goroutines, from start to their last notification. See
	// Wait.
	running sync.WaitGroup
	// failures holds what MakeMKV said during recent failed rips, so the
	// activity page can show it beside a job it can otherwise only read back
	// out of the database. Its own lock: it is read by page requests while a
	// rip goroutine writes it.
	failures *recentFailures
	// drives is where each rip is recorded before it runs. See UseDrives.
	drives *drivestate.Store
}

// NewEngine creates a new Engine with the given RipExecutor.
func NewEngine(executor RipExecutor) *Engine {
	return &Engine{
		executor: executor,
		active:   make(map[int]*Job),
		queued:   make(map[int][]*Job),
		failures: newRecentFailures(),
	}
}

// UseDrives records rips in store. A rip then starts only if the disc it was
// chosen from is still in the drive. Call it before the first Submit.
func (e *Engine) UseDrives(store *drivestate.Store) { e.drives = store }

// Drives is the record rips are kept in, or nil.
func (e *Engine) Drives() *drivestate.Store { return e.drives }

// beginOnDrive records job on its drive, or says why it cannot run there. The
// returned handle is nil, and harmless, when there is no record to keep.
func (e *Engine) beginOnDrive(job *Job, cancel context.CancelFunc) (*drivestate.Handle, error) {
	if e.drives == nil {
		return nil, nil
	}
	h, err := e.drives.Begin(job.DriveIndex, drivestate.Request{
		Kind: drivestate.Rip, Load: job.Load, FromCopy: job.Source.Detached,
		Label: job.DiscName, Cancel: cancel,
	})
	if errors.Is(err, drivestate.ErrNoDrive) && job.Source.Detached {
		return nil, nil // the drive was unplugged; the copy is still on disk
	}
	return h, err
}

// OnUpdate registers a callback invoked whenever a job changes state or progress.
func (e *Engine) OnUpdate(fn func(*Job)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onUpdate = fn
}

// Submit queues a job for execution. If no rip is active on the drive, the job
// starts immediately. Otherwise it is queued and will start automatically when
// the current (and any earlier queued) jobs finish.
func (e *Engine) Submit(job *Job) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if _, exists := e.active[job.DriveIndex]; exists {
		e.queued[job.DriveIndex] = append(e.queued[job.DriveIndex], job)
		return nil
	}

	e.active[job.DriveIndex] = job
	e.start(job)
	return nil
}

// start runs job on its own goroutine, counted for Wait. The caller holds e.mu.
func (e *Engine) start(job *Job) {
	e.running.Add(1)
	go func() {
		defer e.running.Done()
		e.run(job)
	}()
}

// Wait blocks until every rip started so far, and any it starts from its
// drive's queue, has finished: completed or failed, organized, and announced.
// A rip runs on its own goroutine and outlives the request that submitted it,
// so anything that must not race one (a test tearing down its temp dir and
// database, or a shutdown) waits here.
func (e *Engine) Wait() {
	e.running.Wait()
}

// drainQueue starts the next queued job for a drive, if any.
// Must NOT hold e.mu when calling — run() releases the lock before calling this.
func (e *Engine) drainQueue(driveIndex int) {
	e.mu.Lock()
	defer e.mu.Unlock()

	q := e.queued[driveIndex]
	if len(q) == 0 {
		return
	}

	next := q[0]
	e.queued[driveIndex] = q[1:]
	if len(e.queued[driveIndex]) == 0 {
		delete(e.queued, driveIndex)
	}

	e.active[driveIndex] = next
	e.start(next)
}

// IsActive reports whether a rip is currently running on the given drive.
func (e *Engine) IsActive(driveIndex int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.active[driveIndex]
	return ok
}

// ActiveJobs returns a snapshot of all currently active jobs.
func (e *Engine) ActiveJobs() []*Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	jobs := make([]*Job, 0, len(e.active))
	for _, j := range e.active {
		jobs = append(jobs, j)
	}
	return jobs
}

// QueuedJobs returns a snapshot of all jobs waiting in per-drive queues.
func (e *Engine) QueuedJobs() []*Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	var jobs []*Job
	for _, q := range e.queued {
		jobs = append(jobs, q...)
	}
	return jobs
}

// ErrRemovedFromQueue is the reason reported for a job cancelled before its
// rip ever started.
var ErrRemovedFromQueue = errors.New("cancelled before the rip started")

// ErrDiscRemoved is the reason reported for a queued job whose disc left the
// drive before its turn came.
var ErrDiscRemoved = errors.New("cancelled: the disc this rip was queued for is no longer in the drive")

// RemoveQueued removes a pending job from the per-drive queue by job ID.
// Returns true if the job was found and removed.
//
// The removed job still gets its OnComplete callback. A queued job that is
// dropped never reaches run, so this is the only place that can settle it, and
// the caller relies on that: the orchestrator's WaitGroup only drops to zero
// once every submitted job has completed. Without this the goroutine waiting on
// it blocks forever, the batch's parent .rip- temp directory is never removed,
// the DB row stays at "ripping", and any claim the job held on a scratch disc
// backup is never released.
func (e *Engine) RemoveQueued(jobID int64) bool {
	e.mu.Lock()
	var removed *Job
search:
	for driveIdx, q := range e.queued {
		for i, j := range q {
			if j.ID == jobID {
				removed = j
				e.queued[driveIdx] = append(q[:i], q[i+1:]...)
				if len(e.queued[driveIdx]) == 0 {
					delete(e.queued, driveIdx)
				}
				break search
			}
		}
	}
	e.mu.Unlock()

	if removed == nil {
		return false
	}

	// Settle the job outside the lock: OnComplete writes to the database,
	// broadcasts, and releases backup claims, any of which can re-enter the
	// engine.
	//
	// A job dropped from the queue was never ripped, so there is nothing for
	// OnComplete to organize and nothing it can report that would change the
	// outcome. It is called for its cleanup — the WaitGroup, the backup claim —
	// and the job is settled here, once, either side of it.
	removed.Fail(ErrRemovedFromQueue.Error())
	if removed.OnComplete != nil {
		_ = removed.OnComplete(removed, ErrRemovedFromQueue)
	}
	e.notify(removed)
	return true
}

// RemoveQueuedForDrive drops every job still waiting on a drive, returning how
// many there were. The job currently running is left alone.
//
// Queued jobs name titles chosen from a particular disc. When that disc leaves,
// each one used to take its turn, start, fail and write a failure row — nine of
// them for a ten-title batch the user interrupted once. And if another disc had
// gone in, they were worse than noise: a list of titles picked from the disc
// that left, about to be read off the one that replaced it, under the old
// disc's names.
//
// The running job is deliberately not cancelled. It will fail on its own if the
// disc really is gone, and an eject is a debounced inference — one that has
// been wrong before — so throwing away a rip that may be most of the way
// through is the worse mistake to make on it.
func (e *Engine) RemoveQueuedForDrive(driveIndex int) int {
	return e.dropQueued(driveIndex, ErrDiscRemoved)
}

// ErrDiscWouldNotOpen is the reason reported for a queued job dropped because
// makemkvcon could not open the disc for the rip before it.
var ErrDiscWouldNotOpen = errors.New("cancelled: makemkvcon could not open the disc for the rip before this one")

// dropQueued settles every job waiting on a drive with reason, and returns how
// many there were. The running job is left alone.
func (e *Engine) dropQueued(driveIndex int, reason error) int {
	e.mu.Lock()
	dropped := e.queued[driveIndex]
	delete(e.queued, driveIndex)
	e.mu.Unlock()

	// Settle outside the lock: OnComplete writes to the database, broadcasts,
	// and releases backup claims, any of which can re-enter the engine.
	for _, job := range dropped {
		job.Fail(reason.Error())
		if job.OnComplete != nil {
			_ = job.OnComplete(job, reason)
		}
		e.notify(job)
	}
	return len(dropped)
}

// notify calls the onUpdate callback if one has been registered.
func (e *Engine) notify(job *Job) {
	e.mu.Lock()
	fn := e.onUpdate
	e.mu.Unlock()
	if fn != nil {
		fn(job)
	}
}

// CancelActive cancels the active rip job with the given ID.
// Returns true if the job was found and cancelled.
func (e *Engine) CancelActive(jobID int64) bool {
	e.mu.Lock()
	var target *Job
	for _, j := range e.active {
		if j.ID == jobID {
			target = j
			break
		}
	}
	e.mu.Unlock()

	if target == nil {
		return false
	}
	target.Cancel()
	return true
}

// CancelActiveForDrive cancels the rip currently active on a drive, if any.
// Returns true when a rip was found and cancelled.
//
// This is what a physical drive change calls: the eject event knows the drive
// that lost its disc, not the job id. Unlike an eject inferred from a debounced
// makemkvcon poll — where the running job is deliberately left to fail on its
// own — a change confirmed at the device node is authoritative, and a rip
// reading a disc that is gone must stop so makemkvcon releases the drive.
func (e *Engine) CancelActiveForDrive(driveIndex int) bool {
	e.mu.Lock()
	target := e.active[driveIndex]
	e.mu.Unlock()

	if target == nil {
		return false
	}
	target.Cancel()
	return true
}

// run executes the rip job, updating status and progress along the way.
func (e *Engine) run(job *Job) {
	ctx, cancel := context.WithCancel(context.Background())
	// Carry the job ID so a failed rip's saved makemkv log is named after it.
	ctx = makemkv.WithRipJobID(ctx, job.ID)
	// Carry the playlists the scan found equal to this title, so the rip's guard
	// accepts a duplicate at the requested index rather than killing a correct
	// rip on a seamless-branching disc.
	ctx = makemkv.WithExpectedDuplicates(ctx, job.DuplicatePlaylists)
	// Carry the playlists the scan dropped, so the guard numbers the rip pass
	// the way the scan numbered this title.
	ctx = makemkv.WithSkippedPlaylists(ctx, job.SkippedPlaylists)
	job.mu.Lock()
	job.cancel = cancel
	job.mu.Unlock()
	defer cancel()

	onDrive, err := e.beginOnDrive(job, cancel)
	defer onDrive.End() // ended below, before the next job; this is for a panic

	job.Start()
	e.notify(job)

	if err != nil || job.OnStart != nil {
		if err == nil {
			err = job.OnStart(job)
		}
		if err != nil {
			slog.Error("rip: could not start", "job_id", job.ID, "drive", job.DriveIndex,
				"disc", job.DiscName, "title_index", job.TitleIndex, "error", err)
			onDrive.End()
			job.Fail(err.Error())
			// Remove from active map and drain queue so subsequent jobs aren't blocked.
			e.mu.Lock()
			delete(e.active, job.DriveIndex)
			e.mu.Unlock()
			// The rip never began, so there is nothing to organize; OnComplete
			// runs for its cleanup and cannot change an already-settled failure.
			if job.OnComplete != nil {
				_ = job.OnComplete(job, err)
			}
			e.notify(job)
			e.drainQueue(job.DriveIndex)
			return
		}
	}

	// MakeMKV analyses the disc before it copies anything, reporting progress
	// throughout. Until the copy starts, that percentage says nothing about how
	// much of the title exists on disk.
	job.SetPhase(PhaseAnalyzing)

	// State the intent before acting on it.
	//
	// Diagnosing the Kiki's Delivery Service rip meant spotting that a line
	// reading title=1 sat three lines from a directory named t4-, and that the
	// two disagreed. Nothing said what the rip was for, so a rip copying the
	// wrong title read exactly like a rip copying the right one. Everything
	// needed to contradict what follows belongs on one line, before it happens.
	slog.Info("rip: starting",
		"job_id", job.ID, "drive", job.DriveIndex, "disc", job.DiscName,
		"title_index", job.TitleIndex, "source_file", job.SourceFile,
		"expected_bytes", job.TrackMetadata.SizeBytes,
		"output_dir", job.OutputDir)

	// Everything MakeMKV says during the rip, kept in case the rip fails.
	// Nothing else retains it: the messages are logged as they arrive and then
	// dropped, so a failure explained by the enumeration could only be
	// diagnosed from the container's log, by someone who knew the timestamp.
	capture := makemkv.NewMessageCapture(makemkv.DefaultCaptureLimit)

	var lastPct int
	var lastReadErrorNotify time.Time
	var openFailed bool
	err = ripWithRetry(ctx, e.executor, job, func(ev makemkv.Event) {
		capture.Observe(ev)

		if ev.Type == "MSG" && ev.Message != nil && ev.Message.Code == makemkv.MsgFailedToOpenDisc {
			openFailed = true
		}

		// A read error goes to the page. makemkvcon prints them in bursts of
		// hundreds, and one event each would overflow the page's stream, so
		// the job keeps the latest and the page hears at most once a second.
		if ev.Type == "MSG" && ev.Message != nil && makemkv.IsReadError(ev.Message.Code) {
			job.NoteReadError(ev.Message.Text)
			if time.Since(lastReadErrorNotify) >= readErrorNotifyInterval {
				lastReadErrorNotify = time.Now()
				e.notify(job)
			}
		}

		// "Saving N titles into directory" is the copy starting.
		if ev.Type == "MSG" && ev.Message != nil && ev.Message.Code == makemkv.MsgSavingTitles {
			job.SetPhase(PhaseCopying)
			e.notify(job)
		}
		if ev.Type == "PRGV" && ev.Progress != nil {
			p := ev.Progress
			if p.Max > 0 {
				pct := int(float64(p.Total) / float64(p.Max) * 100)
				if pct > 100 {
					pct = 100
				}
				// When progress drops significantly, a new stage has
				// started (e.g. analysis → rip). Reset so we track
				// the new stage from zero.
				if pct < lastPct-5 {
					lastPct = pct
				}
				// Only update when progress advances within the
				// current stage.
				if pct > lastPct {
					lastPct = pct
					job.UpdateProgress(pct)
					onDrive.Progress(pct)
					e.notify(job)
				}
			}
		}
	})

	// The copy ends here, before the file is moved. A slow move to another
	// disk is not copy time and must not lower the job's recorded rate.
	if err == nil {
		job.MarkCopyFinished()
	}

	// A failed rip reports what MakeMKV said on the way down, at ERROR and
	// therefore whatever the log level is. The alternative — keeping it for
	// DEBUG — is no use for a rip: turning the level up afterwards cannot
	// recover what the failure did not report at the time, and repeating the
	// rip costs the disc and half an hour.
	//
	// Only when the rip itself failed. A rip that copied cleanly and then could
	// not be moved is not explained by its enumeration.
	//
	// A rip stopped from outside — cancelled, or its disc ejected — did not
	// fail, and what MakeMKV said before it was stopped explains nothing.
	if errors.Is(err, makemkv.ErrRipStopped) {
		slog.Info("rip stopped",
			"job_id", job.ID, "drive", job.DriveIndex, "disc", job.DiscName,
			"title_index", job.TitleIndex, "playlist", job.SourceFile)
	} else if err != nil {
		messages, dropped := capture.Result(), capture.Dropped()
		job.SetFailureOutput(messages, dropped)
		e.recordFailure(job.ID, messages, dropped)
		// One actionable line: what failed, on which disc and title, and why.
		// The captured MakeMKV messages are NOT dumped here — that was a wall of
		// text that buried the point. They live on the job (FailureOutput) for
		// the activity page, and "captured" says how many there are to look at.
		slog.Error("rip failed",
			"job_id", job.ID, "drive", job.DriveIndex, "disc", job.DiscName,
			"title_index", job.TitleIndex, "playlist", job.SourceFile,
			"error", err, "captured", len(messages))
	}

	// Organizing is the job's state for as long as OnComplete is actually doing
	// the organizing. Announced before the callback runs and left in place
	// until it returns, rather than set and immediately superseded.
	//
	// Only for a rip that produced something: OnComplete runs either way, but
	// on the failure path all it has to do is clean up, and announcing
	// "Organizing" there would name work that is not happening.
	if err == nil {
		job.SetStatus(StatusOrganizing)
		e.notify(job)
	}

	// The drive is done with; moving the file does not use it.
	onDrive.End()

	// Remove from active map and start next queued job.
	e.mu.Lock()
	delete(e.active, job.DriveIndex)
	e.mu.Unlock()

	// OnComplete moves the ripped file to its destination. A rip whose file
	// could not be placed has not succeeded, so its error settles the job just
	// as the rip's own would — and nothing terminal is announced until both
	// have had their say.
	postErr := err
	if job.OnComplete != nil {
		if cbErr := job.OnComplete(job, err); cbErr != nil && postErr == nil {
			postErr = cbErr
		}
	}

	if postErr != nil {
		job.Fail(postErr.Error())
	} else {
		job.Complete(job.OutputDir)
	}
	e.notify(job)

	// makemkvcon said it could not open the disc. Every title queued behind
	// this one reads the same disc in the same drive, and each would start,
	// fail the same way in half a second, and write its own failure row.
	if openFailed && err != nil && !errors.Is(err, makemkv.ErrRipStopped) {
		if n := e.dropQueued(job.DriveIndex, ErrDiscWouldNotOpen); n > 0 {
			slog.Warn("rip: makemkvcon could not open the disc, dropping the drive's queue",
				"job_id", job.ID, "drive", job.DriveIndex, "disc", job.DiscName, "dropped", n)
		}
	}
	e.drainQueue(job.DriveIndex)
}
