package drivemanager

import (
	"sync"
	"time"

	"github.com/johnpostlethwait/bluforge/internal/drives"
)

// DriveStatus is what one probe of a drive reports; see drives.Status.
type DriveStatus = drives.Status

const (
	StatusUnknown  = drives.StatusUnknown
	StatusDiscOK   = drives.StatusDiscOK
	StatusNoDisc   = drives.StatusNoDisc
	StatusTrayOpen = drives.StatusTrayOpen
	StatusNotReady = drives.StatusNotReady
	StatusGone     = drives.StatusGone
)

// MediaTransition is a confirmed change in whether readable media is present.
type MediaTransition int

const (
	MediaNoChange MediaTransition = iota
	MediaGone
	MediaPresent
)

// opticalWatcher turns per-device DriveStatus readings into confirmed
// MediaGone/MediaPresent transitions, with a confirm window that absorbs brief
// blips. It is pure state plus an injectable clock — no I/O, no goroutine — so
// the transition logic is tested without hardware.
type opticalWatcher struct {
	mu         sync.Mutex
	now        func() time.Time
	confirmFor time.Duration
	states     map[string]*watchState
}

type watchState struct {
	// confirmed is the last reading that survived the confirm window.
	confirmed DriveStatus
	// pending is a differing reading awaiting confirmation, or StatusUnknown
	// when nothing is pending.
	pending      DriveStatus
	pendingSince time.Time
	// since is when confirmed was first read.
	since time.Time
}

func newOpticalWatcher(now func() time.Time, confirmFor time.Duration) *opticalWatcher {
	return &opticalWatcher{
		now:        now,
		confirmFor: confirmFor,
		states:     make(map[string]*watchState),
	}
}

// present reports whether a status means readable media is in the drive.
func present(s DriveStatus) bool { return s == StatusDiscOK }

// decisive reports whether a reading is trusted to change the confirmed state.
// NotReady (busy drive) and Unknown (probe could not tell) carry no information
// and must never move the state — a scan keeps a drive busy, and treating that
// as an eject would cancel the very work the drive is doing.
func decisive(s DriveStatus) bool {
	switch s {
	case StatusDiscOK, StatusNoDisc, StatusTrayOpen, StatusGone:
		return true
	default:
		return false
	}
}

// forget drops everything recorded for a device, so its next decisive reading
// is a fresh baseline.
func (w *opticalWatcher) forget(devicePath string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.states, devicePath)
}

// observe records one reading for a device and returns any confirmed transition.
// Drives are probed in parallel, so it is safe for concurrent use.
func (w *opticalWatcher) observe(devicePath string, reading DriveStatus) MediaTransition {
	if !decisive(reading) {
		return MediaNoChange
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	st, ok := w.states[devicePath]
	if !ok {
		// First decisive reading is the baseline; a transition needs a prior.
		w.states[devicePath] = &watchState{confirmed: reading, pending: StatusUnknown, since: w.now()}
		return MediaNoChange
	}

	if reading == st.confirmed {
		st.pending = StatusUnknown
		return MediaNoChange
	}

	// A new candidate resets the confirm clock.
	if st.pending != reading {
		st.pending = reading
		st.pendingSince = w.now()
	}
	if w.now().Sub(st.pendingSince) < w.confirmFor {
		return MediaNoChange
	}

	from := st.confirmed
	st.since = st.pendingSince
	st.confirmed = reading
	st.pending = StatusUnknown
	switch {
	case present(from) && !present(reading):
		return MediaGone
	case !present(from) && present(reading):
		return MediaPresent
	default:
		return MediaNoChange
	}
}

// settled reports whether the drive has a disc by its confirmed reading, and
// whether that reading has stood for the confirm window with nothing
// contradicting it.
func (w *opticalWatcher) settled(devicePath string) (hasDisc, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.states[devicePath]
	if st == nil || st.pending != StatusUnknown || w.now().Sub(st.since) < w.confirmFor {
		return false, false
	}
	return present(st.confirmed), true
}
