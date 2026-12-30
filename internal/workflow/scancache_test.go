package workflow

import (
	"testing"

	"github.com/johnpostlethwait/bluforge/internal/makemkv"
)

func scanOf(disc string, titles int) *makemkv.DiscScan {
	s := &makemkv.DiscScan{DiscName: disc}
	for i := range titles {
		s.Titles = append(s.Titles, makemkv.TitleInfo{Index: i})
	}
	return s
}

// The cache is keyed by drive and disc, but nearly every caller has only a
// drive index. Answering those with whatever was cached for that drive shows
// one disc's titles for another — it was only ever safe because a disc change
// clears the cache, and that is an event.
func TestACachedScanIsNotServedForADifferentDisc(t *testing.T) {
	orch := NewOrchestrator(OrchestratorDeps{})
	orch.InjectDisc(1, "RAMBO_DISC2")
	orch.cacheScanFor(1, orch.loadIn(1), scanOf("RAMBO_DISC2", 3), false)

	// The drive now holds something else, and the cache was never cleared.
	orch.InjectDisc(1, "INVICTUS")

	if got := orch.GetCachedScanByDrive(1); got != nil {
		t.Errorf("a scan of INVICTUS was answered with %d titles from %q", len(got.Titles), got.DiscName)
	}
}

// The disc that was actually scanned still gets its scan.
func TestACachedScanIsServedForItsOwnDisc(t *testing.T) {
	orch := NewOrchestrator(OrchestratorDeps{})
	orch.InjectDisc(1, "RAMBO_DISC2")
	orch.cacheScanFor(1, orch.loadIn(1), scanOf("RAMBO_DISC2", 3), false)

	orch.InjectDisc(1, "RAMBO_DISC2")

	got := orch.GetCachedScanByDrive(1)
	if got == nil || len(got.Titles) != 3 {
		t.Errorf("GetCachedScanByDrive = %v, want the disc's own 3-title scan", got)
	}
}

// A scan of a repaired copy is a folder scan, and a folder scan names itself
// after the copied BDMV rather than the disc. Filed under that name it is
// unreachable to everyone asking about the disc — which is everyone — and the
// page loses the titles a salvage just spent hours recovering.
func TestASalvagedScanIsFiledUnderTheDiscNotTheFolder(t *testing.T) {
	orch := NewOrchestrator(OrchestratorDeps{})

	// What ScanSource makes of a copied folder.
	orch.InjectDisc(1, "RAMBO_DISC2")
	orch.cacheScanFor(1, orch.loadIn(1), scanOf("BDMV", 2), true)
	orch.InjectDisc(1, "RAMBO_DISC2")

	got := orch.GetCachedScanByDrive(1)
	if got == nil {
		t.Fatal("the salvaged scan cannot be found under the disc it came from")
	}
	if len(got.Titles) != 2 {
		t.Errorf("got %d titles, want the 2 the salvage recovered", len(got.Titles))
	}
}

// 2026-12-29: a disc whose name could not be read went in after a Sopranos disc.
// The drive was still taken to hold the Sopranos disc, and the scan was filed
// under it.
func TestAnUnnamedDiscDoesNotInheritTheLastDiscsScan(t *testing.T) {
	orch := NewOrchestrator(OrchestratorDeps{})
	orch.InjectDisc(1, "THE_SOPRANOS_SEASON_3_DISC_3")
	orch.cacheScanFor(1, orch.loadIn(1), scanOf("THE_SOPRANOS_SEASON_3_DISC_3", 3), false)
	orch.drives.Leave(1, "tray open")
	load, _ := orch.drives.Arrive(1)
	_ = orch.drives.Identified(1, load, "", "makemkvcon reports a disc")

	if got := orch.GetCachedScanByDrive(1); got != nil {
		t.Errorf("the new disc was answered with the scan of %q", got.DiscName)
	}
	if got := orch.driveDiscName(1); got != "" {
		t.Errorf("the new disc is called %q", got)
	}

	// A scan reads the name the drive did not give.
	orch.cacheScanFor(1, load, scanOf("ZERO_DARK_THIRTY", 2), false)
	if got := orch.driveDiscName(1); got != "ZERO_DARK_THIRTY" {
		t.Errorf("after the scan the disc is called %q", got)
	}
}

// One drive's cache must never answer for another.
func TestDrivesDoNotShareCachedScans(t *testing.T) {
	orch := NewOrchestrator(OrchestratorDeps{})
	orch.InjectDisc(1, "RAMBO_DISC2")
	orch.cacheScanFor(1, orch.loadIn(1), scanOf("RAMBO_DISC2", 3), false)
	orch.InjectDisc(1, "RAMBO_DISC2")
	orch.InjectDisc(2, "RAMBO_DISC2")

	if got := orch.GetCachedScanByDrive(2); got != nil {
		t.Error("drive 2 was answered from drive 1's cache")
	}
}
