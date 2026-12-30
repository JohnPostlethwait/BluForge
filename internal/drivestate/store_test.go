package drivestate

import (
	"errors"
	"math/rand"
	"sync"
	"testing"
)

func newDrive(t *testing.T) *Store {
	t.Helper()
	s := NewStore()
	s.Attach(1, "/dev/sr1", "BDR-XD08U")
	return s
}

func get(t *testing.T, s *Store) Drive {
	t.Helper()
	d, ok := s.Get(1)
	if !ok {
		t.Fatal("no drive 1")
	}
	return d
}

func load(t *testing.T, s *Store, name string) LoadID {
	t.Helper()
	l, err := s.Arrive(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Identified(1, l, name, "test"); err != nil {
		t.Fatal(err)
	}
	return l
}

// The card of 2026-12-29: "detected", "No disc", "ripping 25%".
func TestARippingDriveWithAnUnnamedDiscSaysSo(t *testing.T) {
	s := newDrive(t)
	load(t, s, "")
	if d := get(t, s); d.State() != Ready || d.DiscText() != "Disc with no name" {
		t.Errorf("unnamed disc = %s, %q", d.State(), d.DiscText())
	}
	h, err := s.Begin(1, Request{Kind: Rip})
	if err != nil {
		t.Fatal(err)
	}
	h.Progress(25)
	d := get(t, s)
	if w, _ := d.Current(); d.State() != Ripping || w.Progress != 25 || d.DiscText() == "No disc" {
		t.Errorf("ripping = %s, %q", d.State(), d.DiscText())
	}
}

func TestAnEmptyDriveCannotBeRippedOrScanned(t *testing.T) {
	s := newDrive(t)
	for _, k := range kindOrder {
		if _, err := s.Begin(1, Request{Kind: k}); !errors.Is(err, ErrNoDisc) {
			t.Errorf("%s began in an empty drive: %v", k, err)
		}
	}
	if _, err := s.Begin(1, Request{Kind: Rip, FromCopy: true}); err != nil {
		t.Errorf("a rip from a copy needs no disc: %v", err)
	}
}

// Two discs of a set share a label. They are still two discs.
func TestWorkForOneDiscCannotBeginOnAnotherOfTheSameName(t *testing.T) {
	s := newDrive(t)
	first := load(t, s, "PERFECT_BLUE")
	s.Leave(1, "tray open")
	load(t, s, "PERFECT_BLUE")
	if _, err := s.Begin(1, Request{Kind: Rip, Load: first}); !errors.Is(err, ErrDiscChanged) {
		t.Errorf("err = %v, want ErrDiscChanged", err)
	}
}

func TestALateNameForADiscThatLeftIsRefused(t *testing.T) {
	s := newDrive(t)
	old, _ := s.Arrive(1)
	now, _ := s.Arrive(1)
	if err := s.Identified(1, old, "OLD", "late"); !errors.Is(err, ErrDiscChanged) {
		t.Errorf("err = %v, want ErrDiscChanged", err)
	}
	if d := get(t, s); d.DiscName() != "" || d.Load() != now || d.State() != Reading {
		t.Errorf("the new disc took the old one's name: %+v", d)
	}
}

func TestABlankAnswerDoesNotEraseAName(t *testing.T) {
	s := newDrive(t)
	l := load(t, s, "AKIRA")
	_ = s.Identified(1, l, "", "again")
	if d := get(t, s); d.DiscName() != "AKIRA" {
		t.Errorf("name = %q", d.DiscName())
	}
}

func TestADiscPulledMidRipIsStoppingUntilTheRipEnds(t *testing.T) {
	s := newDrive(t)
	load(t, s, "AKIRA")
	h, _ := s.Begin(1, Request{Kind: Rip})
	s.Leave(1, "tray open")
	if d := get(t, s); d.State() != Stopping || d.DiscText() != "No disc" {
		t.Errorf("after the pull = %s, %q", d.State(), d.DiscText())
	}
	h.End()
	h.End()
	if d := get(t, s); d.State() != Empty {
		t.Errorf("after the rip ended = %s", d.State())
	}
}

func TestADiscSwappedUnseenBelongsToTheScanThatFoundIt(t *testing.T) {
	s := newDrive(t)
	l := load(t, s, "PERFECT_BLUE")
	h, _ := s.Begin(1, Request{Kind: Scan})
	now, err := s.Replaced(1, l, "PERFECT_BLUE")
	if err != nil || now == l {
		t.Fatalf("Replaced = %d, %v", now, err)
	}
	if d := get(t, s); d.State() != Scanning || d.Load() != now {
		t.Errorf("state = %s", d.State())
	}
	h.EndScan("done", "")
	if d := get(t, s); d.State() != Ready || d.LastScan().Phase != "done" {
		t.Errorf("after = %s, %+v", d.State(), d.LastScan())
	}
}

func TestEveryChangeRaisesTheVersion(t *testing.T) {
	s := newDrive(t)
	calls := 0
	s.OnChange(func() { calls++ })
	_, before := s.All()
	load(t, s, "AKIRA")
	if _, after := s.All(); after <= before {
		t.Errorf("version %d did not pass %d", after, before)
	}
	if calls != 2 {
		t.Errorf("told of %d changes, want 2", calls)
	}
}

// Every event in every state it can reach, at random, checking after each one
// that nothing impossible is recorded and that the words agree with it.
func TestNoSequenceOfEventsReachesAnImpossibleState(t *testing.T) {
	for seed := int64(0); seed < 300; seed++ {
		r := rand.New(rand.NewSource(seed))
		s := newDrive(t)
		loads := []LoadID{0}
		var handles []*Handle
		seen := map[State]bool{}
		for step := 0; step < 200; step++ {
			some := loads[r.Intn(len(loads))]
			switch r.Intn(9) {
			case 0:
				l, _ := s.Arrive(1)
				loads = append(loads, l)
			case 1:
				s.Leave(1, "test")
			case 2:
				_ = s.Identified(1, some, []string{"", "AKIRA"}[r.Intn(2)], "test")
			case 3:
				if l, err := s.Replaced(1, some, ""); err == nil {
					loads = append(loads, l)
				}
			case 4, 5:
				if h, err := s.Begin(1, Request{Kind: kindOrder[r.Intn(4)], Load: some, FromCopy: r.Intn(4) == 0}); err == nil {
					handles = append(handles, h)
				}
			case 6, 7:
				if len(handles) > 0 {
					handles[r.Intn(len(handles))].End()
				}
			case 8:
				if len(handles) > 0 {
					handles[r.Intn(len(handles))].Progress(r.Intn(101))
				}
			}
			d := get(t, s)
			if err := d.check(); err != nil {
				t.Fatalf("seed %d step %d: %v", seed, step, err)
			}
			st := d.State()
			seen[st] = true
			w, working := d.Current()
			copyOnly := !d.HasDisc() && working && w.FromCopy
			if saysNone := d.DiscText() == "No disc"; saysNone != (!d.HasDisc() && !copyOnly) {
				t.Fatalf("seed %d step %d: has disc %v but says %q", seed, step, d.HasDisc(), d.DiscText())
			}
			if (st == Ready || st == Reading) && !d.HasDisc() || st == Empty && d.HasDisc() {
				t.Fatalf("seed %d step %d: %s with disc %v", seed, step, st, d.HasDisc())
			}
			if working && st != Stopping && !w.FromCopy && !d.HasDisc() {
				t.Fatalf("seed %d step %d: %s from a disc that is not there", seed, step, st)
			}
		}
		if seed == 0 && len(seen) < 6 {
			t.Errorf("the walk only reached %v", seen)
		}
	}
}

func TestConcurrentUse(t *testing.T) {
	s := newDrive(t)
	s.OnChange(func() { s.All() })
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				l, _ := s.Arrive(1)
				_ = s.Identified(1, l, "X", "test")
				if h, err := s.Begin(1, Request{Kind: Scan}); err == nil {
					h.Operation("x")
					h.EndScan("done", "")
				}
				s.Leave(1, "test")
			}
		}()
	}
	wg.Wait()
	if d, _ := s.Get(1); d.State() != Empty {
		t.Errorf("state = %s", d.State())
	}
}
