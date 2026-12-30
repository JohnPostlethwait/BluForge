package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/johnpostlethwait/bluforge/internal/drivestate"
	"github.com/johnpostlethwait/bluforge/internal/makemkv"
)

// ErrScanInProgress reports that a drive is already being scanned. It is not a
// failure: the page is already watching the scan that is running.
var ErrScanInProgress = errors.New("a scan is already running")

// ProgressScanner is a scanner that narrates itself. Optional: a scanner
// without it still works, it just has nothing to say while it runs.
type ProgressScanner interface {
	ScanDiscWithProgress(ctx context.Context, driveIndex int, onEvent func(makemkv.Event)) (*makemkv.DiscScan, error)
}

// ScanStatus is what the page needs to render the scan banner, including a page
// that just reconnected and missed the events so far.
type ScanStatus struct {
	Active    bool      `json:"active"`
	Operation string    `json:"operation"`
	StartedAt time.Time `json:"startedAt"`

	// How the drive's most recent finished scan ended: the phase its terminal
	// event carried ("done", "failed" or "recovering"), the failure message, and
	// when that scan started. Events are not replayed, so a page that missed the
	// terminal event reads it here. Empty when no scan has finished.
	LastPhase     string    `json:"lastPhase"`
	LastMessage   string    `json:"lastMessage"`
	LastStartedAt time.Time `json:"lastStartedAt"`
}

// scanState paces one running scan's narration.
type scanState struct {
	// handle is the scan's entry in the drive's record.
	handle    *drivestate.Handle
	startedAt time.Time
	operation string
	// lastBroadcast throttles narration. A damaged disc emits a message per
	// retry, and the SSE hub closes a client whose buffer fills, forcing it to
	// reconnect and resync.
	lastBroadcast time.Time
	// menus is set while makemkvcon runs the disc's menu program. Messages
	// then do not replace scanMenusOperation; a new step does.
	menus bool
}

// scanNarrationInterval bounds how often an unchanged scan re-announces itself.
const scanNarrationInterval = time.Second

// scanMenusOperation is shown while makemkvcon runs a disc's Java menu program.
// It prints nothing else until that finishes, which can take several minutes:
// five for El Mariachi on 2026-12-02, under its raw "Using Java runtime from
// /usr/lib/jvm/…" line.
const scanMenusOperation = "Running the disc's menu program to find the main title. This can take several minutes."

// StartScan runs a scan in the background, returning as soon as it is under
// way.
//
// A scan of a disc that retries unreadable sectors runs for the better part of
// an hour. Held open on the request it outlived the browser, and the browser
// giving up killed makemkvcon mid-read — which is what "signal: killed" was.
func (o *Orchestrator) StartScan(driveIndex int) error {
	return o.startScan(driveIndex, false)
}

// StartRescan reads the disc in the drive whatever is cached for it, reporting
// progress the same way StartScan does.
//
// This is what the Scan button runs. A cached scan cannot tell that the disc
// was swapped for another one answering to the same volume label, and finding
// out means reading the disc.
func (o *Orchestrator) StartRescan(driveIndex int) error {
	return o.startScan(driveIndex, true)
}

func (o *Orchestrator) startScan(driveIndex int, force bool) error {
	if o.scanner == nil {
		return errors.New("no scanner configured")
	}
	if err := o.beginScan(driveIndex); err != nil {
		return err
	}

	go func() {
		// A safety net only. runScan releases the slot itself, before the
		// outcome is announced; this catches the case where scanDisc panics.
		defer o.endScan(driveIndex)

		// Detached on purpose: nothing about this scan belongs to a request.
		_, _ = o.runScan(context.Background(), driveIndex, force)
	}()

	return nil
}

// runScan performs a scan and announces how it ended. The caller must already
// hold the scan slot, which this releases.
func (o *Orchestrator) runScan(ctx context.Context, driveIndex int, force bool) (*makemkv.DiscScan, error) {
	scan, err := o.scanDisc(ctx, driveIndex, force)

	var phase, message string
	switch {
	case errors.Is(err, ErrRecoveryInProgress):
		// Recovery took over and broadcasts its own progress. Ending the scan
		// banner here hands the page to the recovery banner.
		phase = "recovering"
	case err != nil:
		slog.Error("scan: failed", "drive_index", driveIndex, "error", err)
		phase, message = "failed", err.Error()
	default:
		slog.Info("scan: complete", "drive_index", driveIndex,
			"disc", scan.DiscName, "titles", len(scan.Titles))
		phase = "done"
	}

	// Release the slot, and record how the scan ended, before saying so.
	//
	// The page reacts to "done" by fetching the titles and resyncing the drive
	// state, and that resync asks ScanStatus. Announcing first left a window
	// where it answered "still scanning", which puts the banner back up over a
	// scan that has finished — and nothing takes it down again, because the
	// event that would have is the one already spent.
	o.finishScan(driveIndex, phase, message)
	o.broadcastScan(driveIndex, phase, message)
	return scan, err
}

// ScanNarrated reads the disc for a caller that wants the result, and narrates
// it to the page exactly as the Scan button does.
//
// Auto-rip used plain ScanDisc, which does not claim the scan slot — so
// scanProgressFn found no scanState and returned without emitting anything. A
// disc inserted with auto-rip on left the drive page blank for the length of
// the scan, which on a disc that retries unreadable sectors is the better part
// of an hour with no sign the machine is doing anything.
//
// When a scan is already running for this drive, that one is doing the
// narrating; this waits behind it on the per-drive lock inside scanDisc and
// takes its result.
func (o *Orchestrator) ScanNarrated(ctx context.Context, driveIndex int, force bool) (*makemkv.DiscScan, error) {
	if err := o.beginScan(driveIndex); errors.Is(err, ErrScanInProgress) {
		return o.scanDisc(ctx, driveIndex, force)
	} else if err != nil {
		return nil, err
	}
	defer o.endScan(driveIndex) // safety net; runScan releases it itself
	return o.runScan(ctx, driveIndex, force)
}

// scanProgressFn returns the callback that turns makemkvcon's output into
// something the page can show.
func (o *Orchestrator) scanProgressFn(driveIndex int) func(makemkv.Event) {
	return func(ev makemkv.Event) {
		// PRGT/PRGC name the step. A message is the fallback: on a damaged disc
		// the read errors are the only sign of life for minutes at a time.
		operation := ev.Operation
		menus := ev.Message != nil && ev.Message.Code == makemkv.MsgUsingJavaRuntime
		switch {
		case menus:
			operation = scanMenusOperation
		case operation == "" && ev.Message != nil:
			operation = ev.Message.Text
		}
		if operation == "" {
			return
		}

		o.scanMu.Lock()
		st := o.scanning[driveIndex]
		if st == nil {
			o.scanMu.Unlock()
			return
		}
		if st.menus && ev.Operation == "" && !menus {
			o.scanMu.Unlock()
			return
		}
		st.menus = menus
		// A new step (PRGT/PRGC) goes out at once; there are a handful per scan.
		// Message text changes on nearly every line, and makemkvcon prints
		// dozens at once at the end of a scan: sent each time, that burst
		// overflowed a page's event buffer and cost it the stream. Messages
		// share the interval.
		// The menu program is a step too, and makemkvcon says nothing after it
		// that would carry a throttled update out.
		newStep := operation != st.operation && (ev.Operation != "" || menus)
		due := newStep || time.Since(st.lastBroadcast) >= scanNarrationInterval
		st.operation = operation
		if due {
			st.lastBroadcast = time.Now()
		}
		st.handle.Operation(operation)
		payload := scanPayload(driveIndex, "scanning", operation, "", st.startedAt)
		o.scanMu.Unlock()

		if due {
			o.emit(payload)
		}
	}
}

// beginScan records a scan starting on a drive. ErrScanInProgress when one is
// already running: a scan that looks stuck invites another click, and a second
// makemkvcon would only queue behind the first.
func (o *Orchestrator) beginScan(driveIndex int) error {
	const starting = "Starting"
	h, err := o.drives.Begin(driveIndex, drivestate.Request{Kind: drivestate.Scan, Operation: starting})
	if errors.Is(err, drivestate.ErrBusy) {
		return ErrScanInProgress
	}
	if err != nil {
		return err
	}
	st := &scanState{handle: h, startedAt: h.StartedAt, operation: starting}
	o.scanMu.Lock()
	if o.scanning == nil {
		o.scanning = make(map[int]*scanState)
	}
	o.scanning[driveIndex] = st
	payload := scanPayload(driveIndex, "scanning", st.operation, "", st.startedAt)
	o.scanMu.Unlock()

	o.emit(payload)
	return nil
}

// takeScan removes and returns a drive's narration, or nil.
func (o *Orchestrator) takeScan(driveIndex int) *scanState {
	o.scanMu.Lock()
	defer o.scanMu.Unlock()
	st := o.scanning[driveIndex]
	delete(o.scanning, driveIndex)
	return st
}

// endScan ends a scan that did not finish by itself. Harmless after finishScan.
func (o *Orchestrator) endScan(driveIndex int) {
	if st := o.takeScan(driveIndex); st != nil {
		st.handle.End()
	}
}

// finishScan ends a scan and records how it ended, in one step, so ScanStatus
// never reports a scan that is neither running nor finished.
func (o *Orchestrator) finishScan(driveIndex int, phase, message string) {
	if st := o.takeScan(driveIndex); st != nil {
		st.handle.EndScan(phase, message)
	}
}

// registerScanCancel records the cancel for a drive's running scan. Scans
// serialise per drive, so there is at most one at a time.
func (o *Orchestrator) registerScanCancel(driveIndex int, cancel context.CancelFunc) {
	o.scanMu.Lock()
	if o.scanCancel == nil {
		o.scanCancel = make(map[int]context.CancelFunc)
	}
	o.scanCancel[driveIndex] = cancel
	o.scanMu.Unlock()
}

// clearScanCancel forgets a drive's scan cancel once the scan returns.
func (o *Orchestrator) clearScanCancel(driveIndex int) {
	o.scanMu.Lock()
	delete(o.scanCancel, driveIndex)
	o.scanMu.Unlock()
}

// CancelScan stops an in-flight scan for a drive, if one is running. It is what
// a physical drive change calls so makemkvcon stops reading a disc that is no
// longer there. Safe to call when nothing is scanning.
func (o *Orchestrator) CancelScan(driveIndex int) {
	o.scanMu.Lock()
	cancel := o.scanCancel[driveIndex]
	o.scanMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// ScanStatus reports the in-flight scan for a drive.
//
// Exposed because a client that lost its event stream cannot tell: events are
// delivered once and never replayed, so the page has to be able to ask rather
// than wait for one that already happened.
func (o *Orchestrator) ScanStatus(driveIndex int) ScanStatus {
	d, _ := o.drives.Get(driveIndex)
	last := d.LastScan()
	status := ScanStatus{
		LastPhase:     last.Phase,
		LastMessage:   last.Message,
		LastStartedAt: last.StartedAt,
	}
	if w, ok := d.Work(drivestate.Scan); ok {
		status.Active = true
		status.Operation = w.Operation
		status.StartedAt = w.StartedAt
	}
	return status
}

// broadcastScan pushes a terminal scan phase to the page.
func (o *Orchestrator) broadcastScan(driveIndex int, phase, message string) {
	o.scanMu.Lock()
	var startedAt time.Time
	var operation string
	if st := o.scanning[driveIndex]; st != nil {
		startedAt, operation = st.startedAt, st.operation
	}
	payload := scanPayload(driveIndex, phase, operation, message, startedAt)
	o.scanMu.Unlock()

	o.emit(payload)
}

// scanPayload builds the SSE body. The start time goes with it so the client
// can tick the elapsed count itself rather than needing a heartbeat.
func scanPayload(driveIndex int, phase, operation, message string, startedAt time.Time) map[string]any {
	var started int64
	if !startedAt.IsZero() {
		started = startedAt.Unix()
	}
	return map[string]any{
		"drive_index": driveIndex,
		"phase":       phase,
		"operation":   operation,
		"message":     message,
		"started_at":  started,
	}
}

// emit sends a scan payload. Marshalling happens outside the lock so a slow
// subscriber cannot stall a scan.
func (o *Orchestrator) emit(payload map[string]any) {
	if o.onBroadcast == nil {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		slog.Error("scan: could not marshal SSE payload", "error", err)
		return
	}
	o.onBroadcast("disc_scan", string(data))
}

// scanOnce runs the scanner, narrating it when the scanner supports it.
func (o *Orchestrator) scanOnce(ctx context.Context, driveIndex int) (*makemkv.DiscScan, error) {
	if ps, ok := o.scanner.(ProgressScanner); ok {
		return ps.ScanDiscWithProgress(ctx, driveIndex, o.scanProgressFn(driveIndex))
	}
	return o.scanner.ScanDisc(ctx, driveIndex)
}
