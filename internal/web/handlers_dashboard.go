package web

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/johnpostlethwait/bluforge/internal/drivestate"
	"github.com/johnpostlethwait/bluforge/internal/ripper"
	"github.com/johnpostlethwait/bluforge/templates"
)

// DriveListJSON describes every drive, with the version of the record it was
// read from. The dashboard, its events and its resync all come from here, and
// everything in it comes from the one record of the drives, read once: the page
// shows it and works nothing out for itself.
func (s *Server) DriveListJSON() ([]DriveJSON, int64) {
	drives, version := s.driveMgr.State().All()
	driveList := make([]DriveJSON, 0, len(drives))
	for _, d := range drives {
		dj := DriveJSON{
			Index:       d.Index(),
			Name:        d.DriveName(),
			DiscName:    d.DiscName(),
			DiscText:    d.DiscText(),
			Load:        d.Load(),
			State:       string(d.State()),
			RipProgress: -1,
		}
		if rip, ok := d.Work(drivestate.Rip); ok {
			dj.RipProgress = max(rip.Progress, 0)
			dj.WorkflowStep = 5
		} else if d.HasDisc() && d.State() != drivestate.Reading {
			dj.WorkflowStep = s.workflowStep(d)
		}
		driveList = append(driveList, dj)
	}
	return driveList, version
}

// workflowStep is how far the user has got with the disc in a drive.
func (s *Server) workflowStep(d drivestate.Drive) int {
	if s.orchestrator != nil && s.orchestrator.GetCachedScanByDrive(d.Index()) != nil {
		return 4
	}
	if session, ok := s.sessionFor(d); ok {
		if session.ReleaseID != "" {
			return 3
		}
		if len(session.SearchResults) > 0 {
			return 2
		}
	}
	return 1
}

// handleDashboard renders the dashboard with Alpine.js store data.
func (s *Server) handleDashboard(c echo.Context) error {
	driveList, version := s.DriveListJSON()

	var activeJobs []*ripper.Job
	var queuedJobs []*ripper.Job
	if s.ripEngine != nil {
		activeJobs = s.ripEngine.ActiveJobs()
		queuedJobs = s.ripEngine.QueuedJobs()
	}

	// Completed today count.
	completedToday := 0
	if s.store != nil {
		if count, err := s.store.CountJobsCompletedToday(); err == nil {
			completedToday = count
		}
	}

	// Recent jobs (last 5).
	recentJobs := make([]DashboardJobJSON, 0, 5)
	if s.store != nil {
		if dbJobs, err := s.store.ListAllJobs(5, 0); err == nil {
			for _, j := range dbJobs {
				recentJobs = append(recentJobs, DashboardJobJSON{
					ID:         j.ID,
					DiscName:   j.DiscName,
					TitleName:  j.TitleName,
					Status:     j.Status,
					FinishedAt: j.UpdatedAt.Format("Jan 2 15:04"),
				})
			}
		}
	}

	storeData := DrivesStoreJSON{
		Ready:          s.driveMgr.Ready(),
		Version:        version,
		List:           driveList,
		ActiveCount:    len(activeJobs),
		QueuedCount:    len(queuedJobs),
		CompletedToday: completedToday,
		RecentJobs:     recentJobs,
	}

	// A page that lost its event stream has no way to catch up: events are
	// delivered once and never replayed. This is the same store the render
	// embeds, served so the page can ask again on reconnect.
	if wantsJSON(c) {
		return c.JSON(http.StatusOK, storeData)
	}

	storeBytes, err := json.Marshal(storeData)
	if err != nil {
		slog.Error("failed to marshal dashboard store", "error", err)
	}

	data := templates.DashboardData{StoreJSON: string(storeBytes)}
	return templates.Dashboard(data).Render(c.Request().Context(), c.Response().Writer)
}
