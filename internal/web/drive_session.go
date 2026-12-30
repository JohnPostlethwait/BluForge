package web

import (
	"sync"

	"github.com/johnpostlethwait/bluforge/internal/discdb"
	"github.com/johnpostlethwait/bluforge/internal/drivestate"
)

// DriveSession holds transient per-drive workflow state: the user's selected
// release from TheDiscDB and cached search results. This state persists across
// browser refreshes, and belongs to the disc it was created for.
type DriveSession struct {
	// DiscLabel is the volume label of the disc that was in the drive when this
	// session was created — the physical disc, not TheDiscDB's DiscID below.
	//
	// A selection describes one disc, and nothing used to tie it to that disc:
	// swapping discs left the previous one's match applying to whatever came
	// next. Both events meant to prevent that miss an ordinary swap, so the
	// binding is recorded here and checked against the drive on every render.
	// Empty on a session created before this field existed, which cannot be
	// proven stale and is therefore kept.
	DiscLabel string
	// Load is that disc. It settles what the label cannot: a disc with no name,
	// and two discs with the same one.
	Load              drivestate.LoadID
	MediaItemID       string
	ReleaseID         string
	DiscID            string
	MediaTitle        string
	MediaYear         string
	MediaType         string
	ReleaseUPC        string
	ReleaseASIN       string
	ReleaseRegionCode string
	ReleaseLocale     string
	SearchResults     []SearchResultJSON
	RawSearchResults  []discdb.MediaItem
}

// DriveSessionStore is a thread-safe map of drive index to session state.
type DriveSessionStore struct {
	mu       sync.RWMutex
	sessions map[int]*DriveSession
}

// NewDriveSessionStore creates an empty session store.
func NewDriveSessionStore() *DriveSessionStore {
	return &DriveSessionStore{
		sessions: make(map[int]*DriveSession),
	}
}

// Get returns the session for the given drive index, or nil if none exists.
func (s *DriveSessionStore) Get(driveIndex int) *DriveSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions[driveIndex]
}

// Snapshot returns a copy of the session for the given drive index, and whether
// one exists.
//
// Get hands out the live pointer, and the setters below mutate the fields of
// that same object — so a caller that reads a field off a Get is racing every
// concurrent search. This is the read for callers that only want to look: the
// copy is taken under the lock, and the slice fields are only ever replaced
// wholesale rather than written through, so the copied headers stay valid.
func (s *DriveSessionStore) Snapshot(driveIndex int) (DriveSession, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	session, ok := s.sessions[driveIndex]
	if !ok {
		return DriveSession{}, false
	}
	return *session, true
}

// Set stores a session for the given drive index.
func (s *DriveSessionStore) Set(driveIndex int, session *DriveSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[driveIndex] = session
}

// Clear removes the session for the given drive index.
func (s *DriveSessionStore) Clear(driveIndex int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, driveIndex)
}

// SetSearchResults stores search results for the given drive index.
// Creates a new session if one does not exist.
func (s *DriveSessionStore) SetSearchResults(driveIndex int, results []SearchResultJSON) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[driveIndex]
	if !ok {
		session = &DriveSession{}
		s.sessions[driveIndex] = session
	}
	session.SearchResults = results
}

// SetRawSearchResults stores raw MediaItem search results for the given drive index.
// Creates a new session if one does not exist.
func (s *DriveSessionStore) SetRawSearchResults(driveIndex int, items []discdb.MediaItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[driveIndex]
	if !ok {
		session = &DriveSession{}
		s.sessions[driveIndex] = session
	}
	session.RawSearchResults = items
}

// SetDisc records which disc a session belongs to, creating the session if it
// does not exist.
func (s *DriveSessionStore) SetDisc(driveIndex int, load drivestate.LoadID, label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[driveIndex]
	if !ok {
		session = &DriveSession{}
		s.sessions[driveIndex] = session
	}
	session.Load, session.DiscLabel = load, label
}

// sessionFor returns the drive's session if it belongs to the disc in it now. A
// session that does not say which disc it was made for is kept.
func (s *Server) sessionFor(d drivestate.Drive) (DriveSession, bool) {
	session, ok := s.driveSessions.Snapshot(d.Index())
	if !ok || (session.Load != 0 && session.Load != d.Load()) ||
		(session.DiscLabel != "" && d.DiscName() != "" && session.DiscLabel != d.DiscName()) {
		return DriveSession{}, false
	}
	return session, true
}
