package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/johnpostlethwait/bluforge/internal/config"
	"github.com/johnpostlethwait/bluforge/internal/db"
	"github.com/johnpostlethwait/bluforge/internal/discdb"
	"github.com/johnpostlethwait/bluforge/internal/drivemanager"
	"github.com/johnpostlethwait/bluforge/internal/drives"
	"github.com/johnpostlethwait/bluforge/internal/fsutil"
	"github.com/johnpostlethwait/bluforge/internal/logging"
	"github.com/johnpostlethwait/bluforge/internal/makemkv"
	"github.com/johnpostlethwait/bluforge/internal/organizer"
	"github.com/johnpostlethwait/bluforge/internal/ripper"
	"github.com/johnpostlethwait/bluforge/internal/web"
	"github.com/johnpostlethwait/bluforge/internal/workflow"
)

// revision is the commit this binary was built from, set by the Docker build.
var revision = "unknown"

func main() {
	// 0. The drive-isolation helper. BluForge re-executes itself with this
	// argument to run one makemkvcon confined to one drive; see
	// makemkv.makemkvconCommand. It must run before anything else, since on
	// success it becomes makemkvcon.
	//
	// Run as /app/bluforge-isolate, the binary holds CAP_SYS_ADMIN, and it does
	// this and nothing else: it never starts the server.
	if (len(os.Args) > 1 && os.Args[1] == makemkv.IsolateSubcommand) || makemkv.IsHelperBinary() {
		var err error
		switch {
		case len(os.Args) < 2 || os.Args[1] != makemkv.IsolateSubcommand:
			err = fmt.Errorf("this binary only isolates makemkvcon; run it as %s", makemkv.IsolateSubcommand)
		case len(os.Args) > 2 && os.Args[2] == "--probe":
			err = makemkv.RunIsolateProbe()
		default:
			err = makemkv.RunIsolateHelper(os.Args[2:])
		}
		fmt.Fprintln(os.Stderr, "bluforge:", err)
		os.Exit(1)
	}

	// 1. Structured JSON logging to stdout, filtered at BLUFORGE_LOG_LEVEL.
	//
	// First statement in the process: everything below this line logs, and a
	// level read any later could not govern the lines already emitted.
	logging.Configure(os.Stdout, os.Getenv(logging.LevelEnv))
	slog.Info("BluForge starting", "revision", revision)

	// 1b. Capture the umask before anything else starts a goroutine. Reading it
	// means briefly setting it to 0, so this has to happen while the process is
	// still single-threaded; see fsutil.CaptureUmask.
	slog.Info("umask captured", "umask", fmt.Sprintf("%04o", fsutil.CaptureUmask()))

	// 2. Load config.
	cfg, err := config.Load("/config/config.yaml")
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	slog.Info("config loaded",
		"output_dir", cfg.OutputDir,
		"auto_rip", cfg.AutoRip,
		"poll_interval", cfg.PollInterval,
		"min_title_length", cfg.MinTitleLength,
		"duplicate_action", cfg.DuplicateAction,
	)

	// 2b. Set up MakeMKV data directory, registration key, and settings.
	setupMakeMKVData("/config", cfg.MinTitleLength, cfg.MakeMKVKey)

	// 3. Open SQLite database.
	store, err := db.Open("/config/bluforge.db")
	if err != nil {
		slog.Error("failed to open database", "error", err)
		os.Exit(1)
	}
	defer store.Close()
	slog.Info("database opened", "path", "/config/bluforge.db")

	// 4. Create MakeMKV executor and verify it works.
	//
	// A failed rip's makemkvcon debug log is saved under /config/logs (the
	// persistent volume) so its reason can be read after the fact — the temp HOME
	// it is written to is deleted as soon as the rip returns.
	//
	// makemkvcon opens every drive it can see, whatever it is asked to read, so
	// work on two drives runs at once only if each makemkvcon can be confined to
	// its own drive. Probe that once, for real, and say which mode is in force.
	isolationErr := makemkv.ProbeIsolation(context.Background())
	if isolationErr != nil {
		slog.Warn("makemkvcon cannot be confined to one drive here; running one makemkvcon at a time",
			"error", isolationErr)
	} else {
		slog.Info("makemkvcon confined to one drive per command; drives work at the same time")
	}
	// The broker is the one owner of every drive: nothing else in BluForge
	// opens a drive or runs a program against one. See internal/drives.
	//
	// SCSI tracing is a setting the user turns on and off while BluForge runs,
	// so the executor asks for it as each scan or rip starts.
	var scsiTrace atomic.Bool
	scsiTrace.Store(cfg.SCSITrace)
	broker := drives.New(isolationErr == nil, []makemkv.Option{
		makemkv.WithFailureLogDir("/config/logs"),
		makemkv.WithSCSITrace(scsiTrace.Load),
	})
	if path, err := exec.LookPath("makemkvcon"); err != nil {
		slog.Error("makemkvcon not found in PATH", "error", err)
	} else {
		slog.Info("makemkvcon found", "path", path)
	}

	// 5. Create TheDiscDB client.
	discdbClient := discdb.NewClient()

	// 6. Create TheDiscDB cache.
	discdbCache := discdb.NewCache(store, 24*time.Hour)

	// 7. Create SSE hub.
	sseHub := web.NewSSEHub()

	// 8. Create organizer.
	org := organizer.New()

	// 9. Create rip engine with onUpdate callback.
	ripEngine := ripper.NewEngine(broker)
	ripEngine.OnUpdate(func(job *ripper.Job) {
		slog.Info("rip job update", "drive_index", job.DriveIndex, "status", job.Status, "progress", job.Progress)
		data, err := json.Marshal(job)
		if err != nil {
			slog.Error("failed to marshal rip job", "error", err)
			return
		}
		sseHub.Broadcast(web.SSEEvent{Event: "rip-update", Data: string(data)})
	})

	// 10. Create workflow orchestrator.
	orch := workflow.NewOrchestrator(workflow.OrchestratorDeps{
		Store:     store,
		Engine:    ripEngine,
		Organizer: org,
		OnBroadcast: func(event, data string) {
			sseHub.Broadcast(web.SSEEvent{Event: event, Data: data})
		},
		Scanner:   broker,
		DiscDB:    discdbClient,
		Cache:     discdbCache,
		Backupper: broker,
		Holder:    broker,
	})
	// Recovery writes disc backups under the output directory, so it needs to
	// know where that is even when triggered from the scan path.
	orch.SetOutputDir(cfg.OutputDir)

	// Close out rips that were in flight when the process last stopped. The
	// engine's running job and its queue live in memory, so nothing else will
	// ever move these rows off "ripping" — they would sit there claiming to be
	// ripping a disc for as long as the database lasts.
	if n, err := store.FailInterruptedJobs(); err != nil {
		slog.Warn("could not close out interrupted rips", "error", err)
	} else if n > 0 {
		slog.Info("closed out rips interrupted by the last shutdown", "jobs", n)
	}

	// Reload backups from a previous run before sweeping, so a live ~100GB copy
	// is not mistaken for crash debris and deleted.
	//
	// These two stay on the startup path deliberately: the sweep deletes any
	// scratch directory no record accounts for, so it has to finish before a
	// recovery can create one, or it could delete a backup mid-write.
	restoreStart := time.Now()
	if err := orch.RestoreBackups(); err != nil {
		slog.Warn("could not restore disc backups", "error", err)
	}
	// Only sweep on a complete list. The sweep deletes every scratch directory
	// it is not told to keep, so an incomplete list destroys copies worth hours.
	if tracked, err := orch.TrackedBackupDirs(); err != nil {
		slog.Error("skipping the scratch sweep: could not tell which disc copies are live",
			"error", err)
	} else if err := workflow.SweepScratch(cfg.OutputDir, tracked); err != nil {
		slog.Warn("could not sweep untracked disc backups", "error", err)
	}
	// Rip temp directories outlive only the process that made them, so any left
	// here are from a run that was killed mid-rip. The keep list is consulted
	// first: a rip that finished but could not be moved is still in one of them.
	if keep, err := orch.PreservedRipDirs(); err != nil {
		slog.Warn("skipping the rip temp dir sweep: cannot tell which are still needed", "error", err)
	} else if err := workflow.SweepRipDirs(cfg.OutputDir, keep); err != nil {
		slog.Warn("could not sweep rip temp dirs", "error", err)
	}
	slog.Info("disc backup housekeeping complete", "took", time.Since(restoreStart).String())

	// Report a container that cannot see its optical drives.
	//
	// This runs in the background: it opens every /dev/sg* and /dev/sr* node to
	// test readability, and opening an optical device with a disc loaded blocks
	// while the drive spins up and probes for media. It is pure diagnostics and
	// has no business delaying the web server by tens of seconds.
	go func() {
		start := time.Now()
		drives.CheckOpticalAccess()
		slog.Info("optical access check complete", "took", time.Since(start).String())
	}()

	// 11. Create drive manager with onEvent callback.
	// srv and driveMgr are declared here so the callback closure can read live
	// config via srv.GetConfig() and reference driveMgr.GetAllDrives() without
	// a forward-reference error.
	var srv *web.Server
	var driveMgr *drivemanager.Manager
	driveMgr = drivemanager.NewManager(broker, func(ev drivemanager.DriveEvent) {
		slog.Info("drive event", "type", ev.Type, "drive_index", ev.DriveIndex,
			"device", ev.DevicePath, "state", ev.State, "disc_name", ev.DiscName)
		data, err := json.Marshal(ev)
		if err != nil {
			slog.Error("failed to marshal drive event", "error", err)
			return
		}
		sseHub.Broadcast(web.SSEEvent{Event: "drive-event", Data: string(data)})

		// Release any mount BluForge holds on this drive the moment the media
		// changes or the drive goes.
		//
		// A mounted optical disc is pinned by the kernel: the UDF driver keeps a
		// live reference to the block device. Leave that in place across a disc
		// swap and every I/O to it fails, the driver retries, and the bridge
		// takes a continuous storm of failing commands until the drive stops
		// answering at all — recoverable only by a power cycle. Nothing else in
		// the process did this: every path meaning "the disc is gone" set a
		// retired flag and left the mount live.
		//
		// It happens regardless of who still holds a claim. A reader part-way
		// through has already lost the media; the mount is not worth the drive.
		switch ev.Type {
		case drivemanager.EventDiscEjected, drivemanager.EventDiscInserted, drivemanager.EventDriveDisconnect:
			if ev.DevicePath != "" {
				if err := broker.ReleaseMount(ev.DevicePath); err != nil {
					slog.Warn("could not release the disc mount after a drive event",
						"device", ev.DevicePath, "event", ev.Type, "error", err)
				}
			}
			// A symlink recovery reads through that mount, so it goes with it.
			// A copy on disk does not and is kept.
			orch.DropEphemeralForDrive(ev.DriveIndex)
		}

		// Stop any work still reading a disc that is gone. The physical-drive
		// watcher confirms an eject or unplug at the device node, independently
		// of makemkvcon's mutex, so this fires even mid-scan — makemkvcon then
		// releases the drive rather than hammering media that is no longer there
		// until the bridge wedges. Insert is excluded: a new disc is not a reason
		// to cancel, and the swap that produced it already ejected first.
		if ev.Type == drivemanager.EventDiscEjected || ev.Type == drivemanager.EventDriveDisconnect {
			orch.CancelScan(ev.DriveIndex)
			if ripEngine.CancelActiveForDrive(ev.DriveIndex) {
				slog.Info("cancelled the rip on a drive whose disc is gone",
					"drive_index", ev.DriveIndex, "event", ev.Type)
			}
		}

		// Invalidate cached scan when disc changes.
		if ev.Type == drivemanager.EventDiscEjected || ev.Type == drivemanager.EventDiscInserted {
			orch.InvalidateScan(ev.DriveIndex)
		}

		// A repaired copy is bound to a drive, and the drive outlives the disc.
		// Tell the orchestrator what is actually in there now, or a second disc
		// would keep being read from the first one's copy.
		if ev.Type == drivemanager.EventDiscInserted {
			orch.SetDriveDisc(ev.DriveIndex, ev.DiscName)
		}

		// Clear drive session on eject so stale selection state doesn't persist,
		// and on insert so the previous disc's match does not apply to the one
		// that replaced it. Insert is the event a swap actually produces: an
		// eject is only believed after 30s of continuous absence, which taking
		// one disc out and putting the next in never reaches.
		//
		// buildDriveStore checks the session against the drive on every render
		// and does not depend on this, which is what makes the fix hold when an
		// event is missed or the process restarted. This is the eager path.
		if (ev.Type == drivemanager.EventDiscEjected || ev.Type == drivemanager.EventDiscInserted) && srv != nil {
			srv.ClearDriveSession(ev.DriveIndex)
		}

		// Drop anything still queued for that drive, for the same reason and on
		// the same two events.
		//
		// A queued job is a title chosen from a particular disc. Once that disc
		// is gone each one would take its turn, start, fail and leave a failure
		// row — nine of them for a ten-title batch the user interrupted once.
		// And on a swap they are worse than noise: a list of titles picked from
		// the disc that left, about to be read off the one that replaced it,
		// under the old disc's names. handleDriveRip refuses a disc that
		// changed since the page was rendered; this is the same guarantee for
		// work already accepted.
		//
		// The running job is left to finish or fail on its own; see
		// RemoveQueuedForDrive.
		if ev.Type == drivemanager.EventDiscEjected || ev.Type == drivemanager.EventDiscInserted {
			if n := ripEngine.RemoveQueuedForDrive(ev.DriveIndex); n > 0 {
				slog.Info("dropped queued rips for a disc that is no longer in the drive",
					"drive_index", ev.DriveIndex, "jobs", n, "event", ev.Type)
			}
		}

		// Broadcast drive-update with full drive list for dashboard Alpine store.
		//
		// Built by the server, not here: the dashboard replaces its whole list
		// from this event, and a payload that omits the rip progress and the
		// workflow step does not mean "unknown" to the page — it means "ripping,
		// at 0%" and "no disc". Assembling the four easy fields inline is how a
		// disc going into one drive blanked the progress bar of a rip running in
		// another.
		//
		// The server is built before polling starts, so this only ever guards
		// the theoretical case.
		if srv == nil {
			return
		}
		driveUpdatePayload := struct {
			Ready bool            `json:"ready"`
			List  []web.DriveJSON `json:"list"`
		}{Ready: driveMgr.Ready(), List: srv.DriveListJSON()}
		driveUpdateData, err := json.Marshal(driveUpdatePayload)
		if err != nil {
			slog.Error("failed to marshal drive update payload", "err", err)
			return
		}
		sseHub.Broadcast(web.SSEEvent{Event: "drive-update", Data: string(driveUpdateData)})

		// Auto-rip: trigger on disc insert when enabled.
		snapCfg := srv.GetConfig()
		if ev.Type == drivemanager.EventDiscInserted && snapCfg.AutoRip {
			go func() {
				slog.Info("auto-rip triggered", "drive_index", ev.DriveIndex, "disc_name", ev.DiscName)

				// Build selection opts from config defaults.
				selOpts := makemkv.NewSelectionOpts(
					snapCfg.PreferredAudioLangs,
					snapCfg.PreferredSubtitleLangs,
					snapCfg.KeepForcedSubtitles,
					snapCfg.KeepLosslessAudio,
				)

				autoErr := orch.AutoRip(context.Background(), ev.DriveIndex, workflow.AutoRipConfig{
					OutputDir:       snapCfg.OutputDir,
					DuplicateAction: snapCfg.DuplicateAction,
					SelectionOpts:   selOpts,
				})
				if autoErr != nil {
					slog.Error("auto-rip failed", "error", autoErr, "drive_index", ev.DriveIndex)
				}
			}()
		}
	})

	// Drives the user has told BluForge to leave alone are left out from the
	// first poll. Later changes arrive through the settings page.
	driveMgr.SetIgnoredDrives(cfg.IgnoredDrives)

	// A drive spending tens of minutes on a disc backup should not read as idle,
	// so recovery drives the drive state directly. Wired here because it needs
	// the manager created above.
	orch.SetDriveStateReporter(func(driveIndex int, state string) {
		driveMgr.SetDriveState(driveIndex, drivemanager.DriveState(state))
	})

	// 12. Create web server with all dependencies.
	srv = web.NewServer(web.ServerDeps{
		Config:       &cfg,
		ConfigPath:   "/config/config.yaml",
		Store:        store,
		DriveMgr:     driveMgr,
		RipEngine:    ripEngine,
		DiscDBClient: discdbClient,
		DiscDBCache:  discdbCache,
		SSEHub:       sseHub,
		Orchestrator: orch,
		OnSCSITraceChange: func(on bool) {
			if scsiTrace.Swap(on) != on {
				slog.Info("settings: drive command tracing changed", "enabled", on)
			}
		},
		OnMakeMKVKeyChange: func(key string) {
			applyMakeMKVKey("/config", key)
		},
	})

	// A scan that finds a different disc than the one cached for a drive has to
	// take the old disc's session with it. The release the user picked, the
	// search results behind it and the mapping saved against them all describe
	// the disc that just came out — and a two-disc set sharing one volume label
	// is exactly the case the eject event cannot catch.
	orch.SetOnDiscChanged(func(driveIndex int) {
		slog.Info("a different disc was found in the drive; clearing its session",
			"drive_index", driveIndex)
		srv.ClearDriveSession(driveIndex)
	})

	// 13. Set up graceful shutdown with signal.NotifyContext.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 14. Start drive manager polling in a goroutine.
	pollInterval := time.Duration(cfg.PollInterval) * time.Second
	go driveMgr.Run(ctx, pollInterval)

	// 15. Start web server in a goroutine.
	go func() {
		if err := srv.Start(); err != nil {
			slog.Info("web server stopped", "error", err)
		}
	}()

	// 16. Log "BluForge ready" with URL.
	slog.Info("BluForge ready", "url", fmt.Sprintf("http://0.0.0.0:%d", cfg.Port))

	// 17. Wait for shutdown signal, then stop server.
	<-ctx.Done()
	slog.Info("shutdown signal received, stopping server")
	if err := srv.Stop(); err != nil {
		slog.Error("error stopping server", "error", err)
	}
	slog.Info("BluForge stopped")
}

// setupMakeMKVData ensures MakeMKV's data directory (~/.MakeMKV) is persisted
// under the given configDir so AACS keys, SDF/LibreDrive data
// (_private_data.tar), and settings survive container restarts.
//
// It also writes required settings to settings.conf:
//   - app_Key: registration key from cfg.MakeMKVKey (empty string removes the key)
//   - app_DataDir: persistent data directory for SDF.bin and hashed keys
//   - dvd_MinimumTitleLength: title length filter (applies to BD too, despite the name)
func setupMakeMKVData(configDir string, minTitleLength int, makemkvKey string) {
	home := os.Getenv("HOME")
	if home == "" {
		home = "/root"
	}

	homeMakeMKV := filepath.Join(home, ".MakeMKV")
	persistDir := filepath.Join(configDir, ".MakeMKV")

	// Create the persistent directory if it doesn't exist.
	if err := os.MkdirAll(persistDir, 0755); err != nil {
		slog.Error("failed to create MakeMKV data dir", "path", persistDir, "error", err)
		return
	}

	// Symlink ~/.MakeMKV → /config/.MakeMKV (skip if already correct).
	target, err := os.Readlink(homeMakeMKV)
	if err == nil && target == persistDir {
		// Already symlinked correctly.
	} else {
		// Remove whatever is there (old dir or broken symlink) and create symlink.
		if err := os.RemoveAll(homeMakeMKV); err != nil {
			slog.Warn("failed to remove existing MakeMKV home dir", "path", homeMakeMKV, "err", err)
		}
		if err := os.Symlink(persistDir, homeMakeMKV); err != nil {
			slog.Error("failed to symlink MakeMKV data dir", "from", homeMakeMKV, "to", persistDir, "error", err)
			return
		}
	}
	slog.Info("MakeMKV data dir configured", "path", persistDir)

	// Build the settings we need to ensure are present.
	required := map[string]string{
		"app_DataDir":            persistDir,
		"app_UpdateEnable":       "1",
		"dvd_MinimumTitleLength": fmt.Sprintf("%d", minTitleLength),
		"app_Key":                makemkvKey, // empty string removes key from settings.conf
	}

	settingsPath := filepath.Join(persistDir, "settings.conf")
	writeMakeMKVSettings(settingsPath, required)
}

// writeMakeMKVSettings merges the given key/value pairs into a MakeMKV
// settings.conf file, preserving all other existing settings.
func writeMakeMKVSettings(path string, settings map[string]string) {
	// Read existing settings (may not exist yet).
	var lines []string
	written := make(map[string]bool)

	if f, err := os.Open(path); err == nil {
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := scanner.Text()
			// Check if this line matches any setting we want to set.
			replaced := false
			for key, val := range settings {
				prefix := key + " "
				if strings.HasPrefix(line, prefix) {
					if val != "" {
						lines = append(lines, fmt.Sprintf(`%s = "%s"`, key, val))
					}
					// val == "" means delete this key — skip the line.
					written[key] = true
					replaced = true
					break
				}
			}
			if !replaced {
				lines = append(lines, line)
			}
		}
		f.Close()
	}

	// Append any settings that weren't already in the file.
	for key, val := range settings {
		if !written[key] && val != "" {
			lines = append(lines, fmt.Sprintf(`%s = "%s"`, key, val))
		}
	}

	var buf strings.Builder
	for _, l := range lines {
		buf.WriteString(l)
		buf.WriteByte('\n')
	}

	if err := os.WriteFile(path, []byte(buf.String()), 0600); err != nil {
		slog.Error("failed to write MakeMKV settings", "path", path, "error", err)
		return
	}

	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	slog.Info("MakeMKV settings configured", "path", path, "keys", keys)
}

// applyMakeMKVKey writes the given registration key to MakeMKV's settings.conf.
// An empty key removes app_Key from the file, reverting to trial mode.
func applyMakeMKVKey(configDir, key string) {
	settingsPath := filepath.Join(configDir, ".MakeMKV", "settings.conf")
	writeMakeMKVSettings(settingsPath, map[string]string{"app_Key": key})
}
