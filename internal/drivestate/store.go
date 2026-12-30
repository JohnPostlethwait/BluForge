package drivestate

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

var (
	// ErrNoDrive: there is no drive with that index.
	ErrNoDrive = errors.New("there is no such drive")
	// ErrNoDisc: the work reads a disc and the drive is empty.
	ErrNoDisc = errors.New("there is no disc in the drive")
	// ErrDiscChanged: the disc the caller means is no longer in the drive.
	ErrDiscChanged = errors.New("that disc is no longer in the drive")
	// ErrBusy: the same work, or work that cannot run beside it, is running.
	ErrBusy = errors.New("the drive is already doing that")
)

// Store holds every drive's record. Safe for concurrent use.
type Store struct {
	mu     sync.Mutex
	drives map[int]Drive
	// seq numbers loads, work and versions. It starts from the clock so that a
	// page left open across a restart never mistakes a new load or version for
	// an old one, and stays within the integers JavaScript holds exactly.
	seq     int64
	version int64
	subs    []func()
}

// NewStore returns a Store with no drives.
func NewStore() *Store {
	seq := time.Now().UnixMilli() * 1000
	return &Store{drives: make(map[int]Drive), seq: seq, version: seq}
}

// OnChange registers fn to run after every change. It is called without the
// Store's lock, on the goroutine that made the change, and must read the Store
// for what is true now: changes made at once may be reported in any order.
func (s *Store) OnChange(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = append(s.subs, fn)
}

// Get returns drive idx's record.
func (s *Store) Get(idx int) (Drive, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.drives[idx]
	return d.clone(), ok
}

// All returns every drive in index order, with the version they are at. A
// higher version is always newer.
func (s *Store) All() ([]Drive, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Drive, 0, len(s.drives))
	for _, d := range s.drives {
		out = append(out, d.clone())
	}
	slices.SortFunc(out, func(a, b Drive) int { return a.index - b.index })
	return out, s.version
}

// next returns a new number. s.mu must be held.
func (s *Store) next() int64 { s.seq++; return s.seq }

// change is the only way a record changes. fn edits a copy; an error from it,
// or a result that breaks the invariants, leaves the record as it was.
func (s *Store) change(idx int, reason string, fn func(d *Drive) error) error {
	s.mu.Lock()
	prev, ok := s.drives[idx]
	if !ok {
		s.mu.Unlock()
		return ErrNoDrive
	}
	next := prev.clone()
	if err := fn(&next); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := next.check(); err != nil {
		s.mu.Unlock()
		slog.Error("drive: refused an impossible state", "drive_index", idx, "device", prev.device,
			"state", prev.State(), "reason", reason, "error", err)
		return err
	}
	s.drives[idx] = next
	s.version = s.next()
	subs := s.subs
	// Logged under the lock so the log has changes in the order they happened.
	if from, to := prev.State(), next.State(); from != to || prev.Load() != next.Load() || prev.DiscName() != next.DiscName() {
		slog.Info("drive: state changed", "drive_index", idx, "device", next.device,
			"from", from, "to", to, "reason", reason, "load", next.Load(), "disc_name", next.DiscName())
	}
	s.mu.Unlock()
	for _, f := range subs {
		f()
	}
	return nil
}

// Attach records a drive, empty. A drive already recorded keeps its state and
// takes the new name.
func (s *Store) Attach(idx int, device, name string) {
	s.mu.Lock()
	if _, ok := s.drives[idx]; !ok {
		s.drives[idx] = Drive{index: idx, device: device}
	}
	s.mu.Unlock()
	_ = s.change(idx, "the drive was found", func(d *Drive) error {
		d.device, d.name = device, name
		return nil
	})
}

// Detach forgets a drive.
func (s *Store) Detach(idx int) {
	s.mu.Lock()
	d, ok := s.drives[idx]
	if !ok {
		s.mu.Unlock()
		return
	}
	delete(s.drives, idx)
	s.version = s.next()
	subs := s.subs
	slog.Info("drive: no longer tracked", "drive_index", idx, "device", d.device, "state", d.State())
	s.mu.Unlock()
	for _, f := range subs {
		f()
	}
}

// Arrive records a disc going into drive idx, taking out any disc still there.
func (s *Store) Arrive(idx int) (LoadID, error) {
	var load LoadID
	err := s.change(idx, "a disc arrived", func(d *Drive) error {
		load = LoadID(s.next())
		d.disc = &Disc{Load: load}
		d.strand()
		return nil
	})
	return load, err
}

// Leave records the disc leaving drive idx. why is what showed it.
func (s *Store) Leave(idx int, why string) {
	_ = s.change(idx, why, func(d *Drive) error {
		d.disc = nil
		d.strand()
		return nil
	})
}

// strand marks work whose disc is no longer in the drive.
func (d *Drive) strand() {
	for i := range d.work {
		w := &d.work[i]
		w.DiscGone = !w.FromCopy && w.Load != d.Load()
	}
}

// Identified records what a load is called, "" for no name. It fails with
// ErrDiscChanged when that load has left: an answer about a disc that is gone
// says nothing about the one there now.
func (s *Store) Identified(idx int, load LoadID, name, why string) error {
	return s.change(idx, why, func(d *Drive) error {
		if d.disc == nil || d.disc.Load != load {
			return ErrDiscChanged
		}
		// A name once read is not lost to a later blank answer.
		if name != "" {
			d.disc.Name = name
		}
		d.disc.Identified = true
		return nil
	})
}

// Replaced records that the disc in drive idx turned out not to be load but
// another one, swapped in unseen. A scan in progress is what found out, and
// belongs to the new load.
func (s *Store) Replaced(idx int, load LoadID, name string) (LoadID, error) {
	var now LoadID
	err := s.change(idx, "a scan found a different disc", func(d *Drive) error {
		if d.disc == nil || d.disc.Load != load {
			return ErrDiscChanged
		}
		if name == "" {
			name = d.disc.Name
		}
		now = LoadID(s.next())
		d.disc = &Disc{Load: now, Name: name, Identified: true}
		for i := range d.work {
			if d.work[i].Kind == Scan && d.work[i].Load == load {
				d.work[i].Load = now
			}
		}
		d.strand()
		return nil
	})
	return now, err
}

// Request asks to begin work on a drive.
type Request struct {
	Kind Kind
	// Load is the disc the work is for. 0 means whichever is in the drive.
	Load LoadID
	// FromCopy: the work reads a copy on disk and needs no disc in the drive.
	FromCopy  bool
	Label     string
	Operation string
	// Cancel stops the work. See Store.Cancel.
	Cancel context.CancelFunc
}

// Begin records work starting, or says why it cannot.
func (s *Store) Begin(idx int, r Request) (*Handle, error) {
	h := &Handle{s: s, idx: idx}
	err := s.change(idx, "began "+string(r.Kind), func(d *Drive) error {
		if !r.FromCopy {
			if d.disc == nil {
				if r.Load != 0 {
					return ErrDiscChanged
				}
				return ErrNoDisc
			}
			if r.Load == 0 {
				r.Load = d.disc.Load
			}
			if r.Load != d.disc.Load {
				return ErrDiscChanged
			}
		}
		for _, w := range d.work {
			if w.Kind == r.Kind || (w.Kind == Recover && r.Kind == Salvage) || (w.Kind == Salvage && r.Kind == Recover) {
				return ErrBusy
			}
		}
		if r.Label == "" {
			r.Label = d.DiscName()
		}
		h.id, h.load, h.StartedAt = s.next(), r.Load, time.Now()
		d.work = append(d.work, Work{id: h.id, Kind: r.Kind, Load: r.Load, FromCopy: r.FromCopy,
			Label: r.Label, Operation: r.Operation, Progress: -1, StartedAt: h.StartedAt, cancel: r.Cancel})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

// Cancel stops the work of one kind on drive idx through its own cancel. The
// work stays recorded until it ends. False when there is none to stop.
func (s *Store) Cancel(idx int, kind Kind) bool {
	d, _ := s.Get(idx)
	w, ok := d.Work(kind)
	if !ok || w.cancel == nil {
		return false
	}
	w.cancel()
	return true
}

// Handle is the holder's grip on work it began. A nil Handle does nothing.
type Handle struct {
	s         *Store
	idx       int
	id        int64
	load      LoadID
	StartedAt time.Time
}

// Load is the disc the work was begun for.
func (h *Handle) Load() LoadID {
	if h == nil {
		return 0
	}
	return h.load
}

// Progress records how far the work has got.
func (h *Handle) Progress(pct int) {
	h.edit("progress", func(w *Work) { w.Progress = pct })
}

// Label records what the disc is called, for work that finds out late.
func (h *Handle) Label(label string) {
	h.edit("label", func(w *Work) { w.Label = label })
}

// Operation records the step the work is on. It announces nothing: a scan
// changes step many times a second and narrates itself.
func (h *Handle) Operation(op string) {
	if h == nil {
		return
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	d, ok := h.s.drives[h.idx]
	if !ok {
		return
	}
	d = d.clone()
	for i := range d.work {
		if d.work[i].id == h.id {
			d.work[i].Operation = op
		}
	}
	h.s.drives[h.idx] = d
}

// errEnded stops an edit to work that is no longer recorded.
var errEnded = errors.New("the work has ended")

func (h *Handle) edit(reason string, fn func(w *Work)) {
	if h == nil {
		return
	}
	_ = h.s.change(h.idx, reason, func(d *Drive) error {
		for i := range d.work {
			if d.work[i].id == h.id {
				fn(&d.work[i])
				return nil
			}
		}
		return errEnded
	})
}

// End records the work as over. Ending twice is harmless.
func (h *Handle) End() { h.end(nil) }

// EndScan records a scan as over and how it ended, in one step, so nothing sees
// a scan that is neither running nor finished.
func (h *Handle) EndScan(phase, message string) {
	if h != nil {
		h.end(&ScanOutcome{Phase: phase, Message: message, StartedAt: h.StartedAt})
	}
}

func (h *Handle) end(outcome *ScanOutcome) {
	if h == nil {
		return
	}
	_ = h.s.change(h.idx, "the work ended", func(d *Drive) error {
		i := slices.IndexFunc(d.work, func(w Work) bool { return w.id == h.id })
		if i < 0 {
			return errEnded
		}
		d.work = slices.Delete(d.work, i, i+1)
		if outcome != nil {
			d.lastScan = *outcome
		}
		return nil
	})
}
