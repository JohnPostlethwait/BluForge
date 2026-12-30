package templates

import (
	"strings"
	"testing"
)

// ripUpdateBody returns the dashboard's rip-update handler.
func ripUpdateBody(t *testing.T) string {
	t.Helper()
	html := renderDashboard(t)
	start := strings.Index(html, "evtSource.on('rip-update'")
	if start < 0 {
		t.Fatal("no rip-update handler on the dashboard")
	}
	body := html[start:]
	if end := strings.Index(body, "evtSource.on('contribution_available'"); end > 0 {
		body = body[:end]
	}
	return body
}

// The dashboard kept its own running totals by arithmetic on events, and the
// arithmetic was wrong in two ways that only drift further apart the longer the
// page stays open:
//
//   - completedToday was incremented for a failed rip as readily as a completed
//     one, so the "Today" figure counted failures as successes.
//   - queuedCount was decremented on every terminal event, whether or not the
//     job had ever been queued. A single-title rip, which never queues at all,
//     still took one off the count.
//
// Neither figure needs deriving. The server computes all three from the engine
// and the database, and since the dashboard can now ask it, guessing is the
// only thing producing wrong numbers.
func TestDashboardDoesNotGuessItsCounters(t *testing.T) {
	body := ripUpdateBody(t)

	if strings.Contains(body, "completedToday++") {
		t.Error("the dashboard still increments completedToday itself; " +
			"a failed rip is counted as one completed today")
	}
	if strings.Contains(body, "queuedCount--") {
		t.Error("the dashboard still decrements queuedCount itself; " +
			"a rip that was never queued still takes one off")
	}
	if !strings.Contains(body, "resyncDrives()") {
		t.Error("a finished rip does not ask the server for the real counts")
	}
}

// A card is the server's record of its drive, whole. The rip-update handler used
// to write a job's progress onto it, which is how a card came to say "No disc"
// and "Ripping 25%" at once.
func TestDashboardDoesNotAssembleCardsFromRipEvents(t *testing.T) {
	body := ripUpdateBody(t)

	for _, field := range []string{"ripProgress", "workflowStep", "store.list"} {
		if strings.Contains(body, field) {
			t.Errorf("the rip-update handler writes %s onto a card", field)
		}
	}
}
