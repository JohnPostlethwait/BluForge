// Package drivestate is the one record of what every drive is doing: whether it
// holds a disc, which one, and what work is running on it.
//
// It exists because that used to be several records. The drive manager kept a
// state and a disc name, the rip engine a job, the workflow its own idea of the
// disc, the session another, and each page a copy of some of them. Nothing made
// them agree: on 2026-12-29 a drive read "detected", "No disc" and "ripping,
// 25%" on one card.
//
// Three rules keep it honest:
//
//   - A disc is a Load, not a name. Every time a disc goes into a drive it gets
//     a new LoadID. The name is a label on it and may be blank; a blank name is
//     never read as "no disc", and two discs with one name are two loads.
//   - Work is begun here before it runs, against the load it reads. Work that
//     reads a disc cannot begin without that disc in the drive.
//   - Every change goes through Store.change, which refuses one that breaks the
//     invariants, and logs the change of state with its reason.
package drivestate

import (
	"context"
	"fmt"
	"time"
)

// LoadID identifies one disc for as long as it stays in one drive. Unique
// across drives and across restarts. Zero is no disc.
type LoadID int64

// State is a drive's state in one word, derived from its record.
type State string

const (
	// Empty: no disc.
	Empty State = "empty"
	// Reading: a disc is in, and what it is called is being found out.
	Reading State = "reading"
	// Ready: a disc is in and nothing is running on it.
	Ready State = "ready"
	// Scanning, Ripping, Recovering and Salvaging: that work is running.
	Scanning   State = "scanning"
	Ripping    State = "ripping"
	Recovering State = "recovering"
	Salvaging  State = "salvaging"
	// Stopping: the disc left while work was reading it, and the work has not
	// ended yet.
	Stopping State = "stopping"
)

// Disc is the disc in a drive.
type Disc struct {
	Load LoadID
	// Name is the volume label, or "" when the disc has none or it could not be
	// read. See Identified.
	Name string
	// Identified is true once asking for the name has finished, whether or not
	// it gave one.
	Identified bool
}

// Kind is a kind of work. Its value is the State a drive shows for it.
type Kind State

const (
	Scan    = Kind(Scanning)
	Rip     = Kind(Ripping)
	Recover = Kind(Recovering)
	Salvage = Kind(Salvaging)
)

// Work is something running on a drive's behalf.
type Work struct {
	id   int64
	Kind Kind
	// Load is the disc the work was begun for.
	Load LoadID
	// FromCopy marks work that reads a copy on disk, which needs no disc.
	FromCopy bool
	// DiscGone is set when the disc the work reads has left the drive.
	DiscGone bool
	// Label names the disc for people.
	Label string
	// Operation is the step the work is on, in its own words.
	Operation string
	// Progress is a percentage, or -1 when the work has not reported one.
	Progress  int
	StartedAt time.Time
	cancel    context.CancelFunc
}

// ScanOutcome is how a drive's last scan ended.
type ScanOutcome struct {
	Phase     string
	Message   string
	StartedAt time.Time
}

// Drive is a copy of one drive's record at one moment. It never changes.
type Drive struct {
	index    int
	device   string
	name     string
	disc     *Disc
	work     []Work
	lastScan ScanOutcome
}

// Index is the drive's index.
func (d Drive) Index() int { return d.index }

// DevicePath is the drive's node, e.g. "/dev/sr1".
func (d Drive) DevicePath() string { return d.device }

// DriveName is the drive's model, as makemkvcon reports it.
func (d Drive) DriveName() string { return d.name }

// HasDisc reports whether a disc is in the drive.
func (d Drive) HasDisc() bool { return d.disc != nil }

// Disc is the disc in the drive, and whether there is one.
func (d Drive) Disc() (Disc, bool) {
	if d.disc == nil {
		return Disc{}, false
	}
	return *d.disc, true
}

// Load is the disc in the drive, or 0 when there is none.
func (d Drive) Load() LoadID {
	if d.disc == nil {
		return 0
	}
	return d.disc.Load
}

// DiscName is the name of the disc in the drive. "" means it has no name or
// there is no disc: ask HasDisc which.
func (d Drive) DiscName() string {
	if d.disc == nil {
		return ""
	}
	return d.disc.Name
}

// LastScan is how the drive's most recent finished scan ended.
func (d Drive) LastScan() ScanOutcome { return d.lastScan }

// Work returns the work of one kind running on the drive.
func (d Drive) Work(kind Kind) (Work, bool) {
	for _, w := range d.work {
		if w.Kind == kind {
			return w, true
		}
	}
	return Work{}, false
}

// kindOrder is which work names the drive's state when several run: a scan
// asked for during a rip waits for the rip.
var kindOrder = []Kind{Salvage, Recover, Rip, Scan}

// Current is the work the drive's state describes.
func (d Drive) Current() (Work, bool) {
	for _, gone := range []bool{false, true} {
		for _, k := range kindOrder {
			if w, ok := d.Work(k); ok && w.DiscGone == gone {
				return w, true
			}
		}
	}
	return Work{}, false
}

// State is the drive's state.
func (d Drive) State() State {
	if w, ok := d.Current(); ok {
		if w.DiscGone {
			return Stopping
		}
		return State(w.Kind)
	}
	switch {
	case d.disc == nil:
		return Empty
	case !d.disc.Identified:
		return Reading
	default:
		return Ready
	}
}

// DiscText says what is in the drive, in words for a page.
func (d Drive) DiscText() string {
	switch {
	case d.disc == nil:
		if w, ok := d.Current(); ok && w.FromCopy {
			return "Using the saved copy of the disc"
		}
		return "No disc"
	case d.disc.Name != "":
		return d.disc.Name
	case !d.disc.Identified:
		return "Reading the disc…"
	default:
		return "Disc with no name"
	}
}

// check returns what is impossible about the record, or nil.
func (d Drive) check() error {
	if d.disc != nil && d.disc.Load == 0 {
		return fmt.Errorf("a disc with no load")
	}
	if d.disc != nil && d.disc.Name != "" && !d.disc.Identified {
		return fmt.Errorf("a disc that is named but not identified")
	}
	seen := map[Kind]bool{}
	for _, w := range d.work {
		if seen[w.Kind] {
			return fmt.Errorf("two of %s at once", w.Kind)
		}
		seen[w.Kind] = true
		if w.FromCopy {
			if w.DiscGone {
				return fmt.Errorf("%s from a copy stopped by a disc leaving", w.Kind)
			}
			continue
		}
		if here := w.Load != 0 && w.Load == d.Load(); here == w.DiscGone {
			return fmt.Errorf("%s of load %d with load %d in the drive, disc gone %v",
				w.Kind, w.Load, d.Load(), w.DiscGone)
		}
	}
	if seen[Recover] && seen[Salvage] {
		return fmt.Errorf("recovering and salvaging at once")
	}
	return nil
}

func (d Drive) clone() Drive {
	if d.disc != nil {
		disc := *d.disc
		d.disc = &disc
	}
	d.work = append([]Work(nil), d.work...)
	return d
}
