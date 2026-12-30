package web

import (
	"context"
	"testing"
	"time"

	"github.com/johnpostlethwait/bluforge/internal/drivemanager"
	"github.com/johnpostlethwait/bluforge/internal/makemkv"
	"github.com/johnpostlethwait/bluforge/internal/ripper"
	"github.com/johnpostlethwait/bluforge/internal/workflow"
)

func TestTheServerRefusesPartsThatDoNotShareTheDrives(t *testing.T) {
	mgr := drivemanager.NewManager(&stubExecutor{}, nil)
	shared := ripper.NewEngine(&blockingRipExecutor{})
	shared.UseDrives(mgr.State())
	mustShareDrives(ServerDeps{DriveMgr: mgr, RipEngine: shared,
		Orchestrator: workflow.NewOrchestrator(workflow.OrchestratorDeps{Drives: mgr.State()})})

	for name, deps := range map[string]ServerDeps{
		"engine":       {DriveMgr: mgr, RipEngine: ripper.NewEngine(&blockingRipExecutor{})},
		"orchestrator": {DriveMgr: mgr, Orchestrator: workflow.NewOrchestrator(workflow.OrchestratorDeps{})},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("accepted an %s with its own record", name)
				}
			}()
			mustShareDrives(deps)
		}()
	}
}

// Zero Dark Thirty on 2026-12-29, whole: it goes in after a Sopranos disc, its
// name cannot be read, it is scanned, ripped, and pulled out mid-rip. The card
// has to make sense at every step.
func TestAnUnnamedDiscFromInsertToEject(t *testing.T) {
	mgr := drivemanager.NewManager(&driveWithDiscExecutor{discName: "THE_SOPRANOS_SEASON_3_DISC_3"}, nil)
	mgr.Refresh(context.Background())
	state := mgr.State()
	blocker := &blockingRipExecutor{block: make(chan struct{})}
	engine := ripper.NewEngine(blocker)
	engine.UseDrives(state)
	orch := workflow.NewOrchestrator(workflow.OrchestratorDeps{Engine: engine, Drives: state,
		Scanner: &twoDiscSet{discs: []*makemkv.DiscScan{cachedDiscScan("ZERO_DARK_THIRTY", "00001.mpls")}}})
	srv := newTestServer(t, mgr)
	srv.orchestrator, srv.ripEngine = orch, engine

	expect := func(when, wantState, wantText string) {
		t.Helper()
		var got DriveJSON
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
			list, _ := srv.DriveListJSON()
			if got = list[0]; got.State == wantState && got.DiscText == wantText {
				return
			}
		}
		t.Errorf("%s: card says %q, %q; want %q, %q", when, got.State, got.DiscText, wantState, wantText)
	}

	expect("before", "ready", "THE_SOPRANOS_SEASON_3_DISC_3")
	state.Leave(0, "tray open")
	expect("taken out", "empty", "No disc")
	load, _ := state.Arrive(0)
	expect("put in", "reading", "Reading the disc…")
	_ = state.Identified(0, load, "", "makemkvcon reports a disc")
	expect("not named", "ready", "Disc with no name")
	if _, err := orch.RescanDisc(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	expect("scanned", "ready", "ZERO_DARK_THIRTY")

	job := ripper.NewJob(0, 0, "ZERO_DARK_THIRTY", t.TempDir())
	job.Load = load
	_ = engine.Submit(job)
	expect("ripping", "ripping", "ZERO_DARK_THIRTY")
	state.Leave(0, "tray open")
	expect("pulled mid-rip", "stopping", "No disc")
	close(blocker.block)
	engine.Wait()
	expect("after", "empty", "No disc")

	late := ripper.NewJob(0, 1, "ZERO_DARK_THIRTY", t.TempDir())
	late.Load = load
	_ = engine.Submit(late)
	engine.Wait()
	if late.Snapshot().Status != ripper.StatusFailed {
		t.Errorf("a rip of a disc that has gone ended %q", late.Snapshot().Status)
	}
}
