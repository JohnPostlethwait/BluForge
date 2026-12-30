package web

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"golang.org/x/time/rate"

	"github.com/johnpostlethwait/bluforge/internal/config"
	"github.com/johnpostlethwait/bluforge/internal/db"
	"github.com/johnpostlethwait/bluforge/internal/discdb"
	"github.com/johnpostlethwait/bluforge/internal/drivemanager"
	"github.com/johnpostlethwait/bluforge/internal/ripper"
	"github.com/johnpostlethwait/bluforge/internal/workflow"
)

// ServerDeps groups all dependencies required by the Server.
type ServerDeps struct {
	Config       *config.AppConfig
	ConfigPath   string
	Store        *db.Store
	DriveMgr     *drivemanager.Manager
	RipEngine    *ripper.Engine
	DiscDBClient *discdb.Client
	DiscDBCache  *discdb.Cache
	SSEHub       *SSEHub
	Orchestrator *workflow.Orchestrator
	// OnMakeMKVKeyChange is called after the MakeMKV registration key is updated
	// via the Settings UI. It receives the new key (empty string = clear key).
	OnMakeMKVKeyChange func(string)
	// OnSCSITraceChange is called after settings are saved, with whether drive
	// commands are to be traced.
	OnSCSITraceChange func(bool)
}

// Server wraps an Echo instance and all application dependencies.
type Server struct {
	echo               *echo.Echo
	cfgMu              sync.RWMutex
	cfg                *config.AppConfig
	configPath         string
	store              *db.Store
	driveMgr           *drivemanager.Manager
	ripEngine          *ripper.Engine
	discdbClient       *discdb.Client
	discdbCache        *discdb.Cache
	sseHub             *SSEHub
	orchestrator       *workflow.Orchestrator
	driveSessions      *DriveSessionStore
	onMakeMKVKeyChange func(string)
	onSCSITraceChange  func(bool)
	tmdbBaseURL        string // empty = use TMDB default; overridden in tests
	keydbURL           string // empty = use FindVUK default; overridden in tests
	keydbDataDir       string // empty = default MakeMKV data dir; overridden in tests

	// submitting tracks contributions with a submission in flight, so two tabs
	// cannot open two pull requests for the same disc. Guarded by submitMu.
	submitMu   sync.Mutex
	submitting map[int64]bool
}

// NewServer creates and configures a new Server from the provided dependencies.
func NewServer(deps ServerDeps) *Server {
	mustShareDrives(deps)
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true

	// Custom error handler: log full details but return generic messages to clients.
	e.HTTPErrorHandler = func(err error, c echo.Context) {
		if c.Response().Committed {
			return
		}
		he, ok := err.(*echo.HTTPError)
		if ok {
			if he.Internal != nil {
				slog.Error("http error", "status", he.Code, "internal", he.Internal)
			}
			_ = c.String(he.Code, fmt.Sprintf("%v", he.Message))
			return
		}
		slog.Error("unhandled error", "error", err, "uri", c.Request().RequestURI)
		_ = c.String(http.StatusInternalServerError, "An internal error occurred.")
	}

	e.Use(middleware.Recover())

	// Security headers.
	e.Use(middleware.SecureWithConfig(middleware.SecureConfig{
		XSSProtection:      "1; mode=block",
		ContentTypeNosniff: "nosniff",
		XFrameOptions:      "DENY",
		ReferrerPolicy:     "strict-origin-when-cross-origin",
		ContentSecurityPolicy: "default-src 'self'; " +
			"script-src 'self' 'unsafe-inline' 'unsafe-eval' https://unpkg.com https://cdn.jsdelivr.net; " +
			"style-src 'self' 'unsafe-inline'; " +
			"connect-src 'self'; " +
			"img-src 'self' data: https:;",
	}))

	// CSRF protection for state-changing endpoints. The middleware must run on
	// GET requests to set the cookie and generate the token (it only validates
	// on POST/PUT/DELETE/PATCH).
	//
	// No skipper. There used to be one exempting any non-GET request whose
	// Accept header was "application/json", on the reasoning that only this
	// app's own Alpine fetch() calls send that and the same-origin policy stops
	// anyone else. It does not: Accept is a CORS-safelisted request header, so
	// a cross-origin fetch carrying it triggers no preflight. The browser sends
	// the request with the user's cookies and merely hides the response — by
	// which point the side effect has happened. Any page the user visited could
	// POST /activity/clear-history and wipe their rip history.
	//
	// BluForge has no authentication, so this is not one layer among several.
	// The Alpine callers send the token in X-CSRF-Token instead.
	e.Use(middleware.CSRFWithConfig(middleware.CSRFConfig{
		TokenLookup:    "form:_csrf,header:X-CSRF-Token",
		CookiePath:     "/",
		CookieHTTPOnly: true,
		CookieSameSite: http.SameSiteStrictMode,
	}))

	// Rate limiter: 20 requests/second with a burst of 40.
	e.Use(middleware.RateLimiterWithConfig(middleware.RateLimiterConfig{
		Store: middleware.NewRateLimiterMemoryStoreWithConfig(
			middleware.RateLimiterMemoryStoreConfig{
				Rate:  rate.Limit(20),
				Burst: 40,
			},
		),
	}))

	s := &Server{
		echo:               e,
		cfg:                deps.Config,
		configPath:         deps.ConfigPath,
		store:              deps.Store,
		driveMgr:           deps.DriveMgr,
		ripEngine:          deps.RipEngine,
		discdbClient:       deps.DiscDBClient,
		discdbCache:        deps.DiscDBCache,
		sseHub:             deps.SSEHub,
		orchestrator:       deps.Orchestrator,
		driveSessions:      NewDriveSessionStore(),
		onMakeMKVKeyChange: deps.OnMakeMKVKeyChange,
		onSCSITraceChange:  deps.OnSCSITraceChange,
	}

	// Static files
	e.Static("/static", "static")

	// Routes
	e.GET("/", s.handleDashboard)
	e.GET("/drives/:id", s.handleDriveDetail)
	e.GET("/drives/:id/state", s.handleDriveState)
	e.POST("/drives/:id/search", s.handleDriveSearch)
	e.POST("/drives/:id/select", s.handleDriveSelectAlpine)
	e.POST("/drives/:id/clear-match", s.handleDriveClearMatch)
	// POST reads the disc; GET returns the result of a scan that already ran.
	// Splitting them is what stops the Scan button being answered from a cache
	// that cannot tell one disc from another of the same name.
	e.POST("/drives/:id/scan", s.handleDriveScan)
	e.GET("/drives/:id/scan", s.handleDriveScanResult)
	e.POST("/drives/:id/rip", s.handleDriveRip)
	e.POST("/drives/:id/match", s.handleDriveMatch)
	e.POST("/drives/:id/discard-backup", s.handleDiscardBackup)
	e.POST("/drives/:id/salvage", s.handleDriveSalvage)
	e.POST("/drives/:id/salvage/pause", s.handleDriveSalvagePause)
	e.GET("/activity", s.handleActivity)
	e.GET("/activity/state", s.handleActivityState)
	e.POST("/activity/:id/cancel", s.handleActivityCancel)
	e.POST("/activity/discard-backup", s.handleActivityDiscardBackup)
	e.POST("/activity/clear-history", s.handleActivityClearHistory)
	e.POST("/activity/clear-filtered", s.handleActivityClearFiltered)
	e.GET("/settings", s.handleSettings)
	e.POST("/settings", s.handleSettingsSave)
	e.POST("/settings/refresh-keydb", s.handleRefreshKeyDB)
	// Hidden: TheDiscDB contributions are off until upstream agrees a manifest format.
	// e.GET("/contributions", s.handleContributions)
	// Hidden: TheDiscDB contributions are off until upstream agrees a manifest format.
	// e.GET("/contributions/:id", s.handleContributionDetail)
	// Hidden: TheDiscDB contributions are off until upstream agrees a manifest format.
	// e.POST("/contributions/:id", s.handleContributionSave)
	// Hidden: TheDiscDB contributions are off until upstream agrees a manifest format.
	// e.POST("/contributions/:id/submit", s.handleContributionSubmit)
	// Hidden: TheDiscDB contributions are off until upstream agrees a manifest format.
	// e.POST("/contributions/:id/reset-pr", s.handleContributionResetPR)
	// Hidden: TheDiscDB contributions are off until upstream agrees a manifest format.
	// e.POST("/contributions/:id/delete", s.handleContributionDelete)
	// Hidden: TheDiscDB contributions are off until upstream agrees a manifest format.
	// e.GET("/api/tmdb/search", s.handleTMDBSearch)
	e.GET("/events", s.handleSSE)

	return s
}

// wantsJSON reports that the caller asked for the page's state rather than the
// page. Used by the handlers that serve an Alpine store both ways: rendered
// into the HTML on a page load, and as JSON when a page that lost its event
// stream comes back and needs to resync.
func wantsJSON(c echo.Context) bool {
	return strings.Contains(c.Request().Header.Get("Accept"), "application/json")
}

// GetConfig returns a snapshot of the current configuration. Safe for
// concurrent use; callers receive a copy so mutations do not affect shared
// state.
func (s *Server) GetConfig() config.AppConfig {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return *s.cfg
}

// UpdateConfig applies fn to a locked copy of the config, writes it to disk,
// and replaces the in-memory value. The mutex is held for the duration so
// that concurrent readers always see a consistent value.
func (s *Server) UpdateConfig(fn func(*config.AppConfig)) error {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	candidate := *s.cfg
	fn(&candidate)

	if err := candidate.Validate(); err != nil {
		return err
	}

	s.cfg = &candidate

	// The drive manager applies this on its next poll.
	if s.driveMgr != nil {
		s.driveMgr.SetIgnoredDrives(candidate.IgnoredDrives)
	}

	// Recovery writes disc backups under the output directory, so it has to
	// follow the setting rather than keep using the value from startup.
	if s.orchestrator != nil {
		s.orchestrator.SetOutputDir(candidate.OutputDir)
	}

	return config.Save(candidate, s.configPath)
}

// Start begins listening on the configured port.
func (s *Server) Start() error {
	addr := fmt.Sprintf(":%d", s.GetConfig().Port)
	return s.echo.Start(addr)
}

// Stop gracefully shuts down the server.
func (s *Server) Stop() error {
	return s.echo.Shutdown(context.Background())
}

// ClearDriveSession removes the drive session for the given index.
// Called when a disc is ejected to clear stale selection state.
func (s *Server) ClearDriveSession(driveIndex int) {
	s.driveSessions.Clear(driveIndex)
}

// ssePingInterval is how often the stream sends a ping event. The page treats
// several missed pings as a dead stream and reopens it.
var ssePingInterval = 15 * time.Second

// handleSSE streams Server-Sent Events to the connected client.
//
// A ping event goes out on a fixed schedule. The page reconnects when pings
// stop, which is the only way it can tell a dead stream from a quiet one. The
// stream ends when the hub closes the client for falling behind, so the
// browser reconnects and resyncs.
func (s *Server) handleSSE(c echo.Context) error {
	w := c.Response()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch := s.sseHub.Subscribe()
	defer s.sseHub.Unsubscribe(ch)

	ctx := c.Request().Context()
	ping := time.NewTicker(ssePingInterval)
	defer ping.Stop()

	// The first ping goes out at once, so the page knows the stream is live.
	if _, err := fmt.Fprint(w, "event: ping\ndata: {}\n\n"); err != nil {
		return nil
	}
	w.Flush()

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Event, ev.Data); err != nil {
				return nil
			}
			w.Flush()
		case <-ping.C:
			if _, err := fmt.Fprint(w, "event: ping\ndata: {}\n\n"); err != nil {
				return nil
			}
			w.Flush()
		}
	}
}

// mustShareDrives panics unless everything that works on drives keeps them in
// the one record. Each part runs perfectly well with a record of its own, and
// the pages then show drives that contradict themselves, which is the fault the
// shared record exists to end. It is a mistake in how the program is put
// together, so it stops the program as it starts.
func mustShareDrives(deps ServerDeps) {
	if deps.DriveMgr == nil {
		return
	}
	state := deps.DriveMgr.State()
	if deps.Orchestrator != nil && deps.Orchestrator.Drives() != state {
		panic("web: the orchestrator does not share the drive manager's record of the drives")
	}
	if deps.RipEngine != nil && deps.RipEngine.Drives() != state {
		panic("web: the rip engine does not share the drive manager's record of the drives")
	}
}
