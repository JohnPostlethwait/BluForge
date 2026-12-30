package web

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/johnpostlethwait/bluforge/internal/discdb"
	"github.com/johnpostlethwait/bluforge/internal/drivestate"
	"github.com/johnpostlethwait/bluforge/internal/makemkv"
	"github.com/johnpostlethwait/bluforge/internal/organizer"
	"github.com/johnpostlethwait/bluforge/internal/workflow"
)

// parseSizeBytes parses a decimal integer from s (e.g. "4294967296") and returns
// it as an int64. Returns 0 if s is empty or not parseable.
func parseSizeBytes(s string) int64 {
	var n int64
	fmt.Sscanf(s, "%d", &n)
	return n
}

// titlesForScan is the one way a title list for the UI is built.
//
// Every path that shows titles — first scan, page refresh, release selection,
// the scan-results fetch — goes through here, so there is a single place that
// resolves the disc match and a single place that names the files. There used
// to be several: an unmatched fork that skipped naming left the Output Filename
// column blank, and each fork was a fresh chance for one field to be forgotten.
//
// A release identifies the disc to match against; with none, or one not found
// in the search results, every title is unmatched. Either way the result is
// fully named.
func titlesForScan(scan *makemkv.DiscScan, rawResults []discdb.MediaItem, releaseID, discID string) []TitleJSON {
	var disc discdb.Disc
	if releaseID != "" && rawResults != nil {
		if d := findDiscForRelease(rawResults, releaseID, discID); d != nil {
			disc = *d
		}
	}
	return enrichTitlesWithMatches(scan, disc)
}

// enrichTitlesWithMatches builds TitleJSON entries for all titles in scan,
// enriched with match data from disc. Matched titles have Selected=true;
// unmatched titles have Selected=false. Callers go through titlesForScan rather
// than here directly, so the disc-resolution step is not duplicated.
func enrichTitlesWithMatches(scan *makemkv.DiscScan, disc discdb.Disc) []TitleJSON {
	matches := discdb.MatchTitles(scan, disc)

	// Build lookup by TitleIndex for fast access. Track whether any title
	// has assigned DiscDB content in the same pass.
	matchByIndex := make(map[int]discdb.ContentMatch, len(matches))
	hasAnyIdentified := false
	for _, m := range matches {
		matchByIndex[m.TitleIndex] = m
		if m.Matched {
			hasAnyIdentified = true
		}
	}

	titles := make([]TitleJSON, 0, len(scan.Titles))
	for _, t := range scan.Titles {
		var streams []StreamJSON
		for i := range t.Streams {
			streams = append(streams, streamToJSON(&t.Streams[i]))
		}
		sizeBytes := parseSizeBytes(t.SizeBytes())
		tj := TitleJSON{
			Index:      t.Index,
			Name:       t.Name(),
			Duration:   t.Duration(),
			Size:       t.SizeHuman(),
			SizeBytes:  sizeBytes,
			SourceFile: t.SourceFile(),
			Clips:      t.Clips(),
			Streams:    streams,
		}
		if m, ok := matchByIndex[t.Index]; ok && m.Matched {
			tj.Matched = true
			tj.Selected = true
			tj.ContentTitle = m.ContentTitle
			tj.ContentType = normalizeContentType(m.ContentType)
			tj.Season = m.Season
			tj.Episode = m.Episode
		} else if !hasAnyIdentified {
			// Fully-stub disc: select everything so the user isn't left with
			// nothing checked.
			tj.Selected = true
		}
		titles = append(titles, tj)
	}

	// Name every title through the one authority, so the page shows exactly what
	// the rip will write — collisions resolved and all. The names are computed
	// over the whole scanned set, and the review form carries each back so the
	// rip writes the same string rather than recomputing it. See
	// workflow.OutputPaths.
	applyOutputNames(titles, scan.DiscName, mediaTitleOf(matches))
	return titles
}

// mediaTitleOf returns the media title shared by the matched titles, or "" when
// the disc is unmatched. Naming a matched title uses it as the directory; an
// unmatched disc is named from its disc label instead.
func mediaTitleOf(matches []discdb.ContentMatch) string {
	for _, m := range matches {
		if m.Matched && m.ContentTitle != "" {
			return m.ContentTitle
		}
	}
	return ""
}

// applyOutputNames fills each title's OutputName with the file name the rip will
// produce, computed by workflow.OutputPaths over the full set.
func applyOutputNames(titles []TitleJSON, discName, mediaTitle string) {
	sels := make([]workflow.TitleSelection, len(titles))
	for i, t := range titles {
		name := ""
		if t.Matched {
			name = buildMatchedName(t)
		}
		sels[i] = workflow.TitleSelection{
			TitleIndex: t.Index,
			SourceFile: t.SourceFile,
			TitleName:  name,
		}
	}
	paths := workflow.OutputPaths(organizer.New(), discName, mediaTitle, sels)
	for i := range titles {
		if p, ok := paths[titles[i].Index]; ok {
			titles[i].OutputName = filepath.Base(p)
		}
	}
}

// buildMatchedName is the file stem for a matched title: the episode designation
// when there is one, else the content title.
func buildMatchedName(t TitleJSON) string {
	if t.Season != "" && t.Episode != "" && discdb.IsEpisodeType(t.ContentType) {
		sn, _ := strconv.Atoi(t.Season)
		ep, _ := strconv.Atoi(t.Episode)
		return fmt.Sprintf("S%02dE%02d - %s", sn, ep, t.ContentTitle)
	}
	return t.ContentTitle
}

// findDiscForRelease finds the first disc of the release identified by releaseID
// (as a decimal string) within items. Returns nil if not found or the release
// has no discs.
func findDiscForRelease(items []discdb.MediaItem, releaseID string, discID string) *discdb.Disc {
	relID, err := strconv.Atoi(releaseID)
	if err != nil {
		return nil
	}
	for _, item := range items {
		for _, rel := range item.Releases {
			if rel.ID == relID {
				if len(rel.Discs) == 0 {
					return nil
				}
				// If a specific disc was selected, find it by ID.
				if discID != "" {
					if dID, err := strconv.Atoi(discID); err == nil {
						for _, d := range rel.Discs {
							if d.ID == dID {
								disc := d
								return &disc
							}
						}
					}
				}
				// Fallback to first disc (backward compat / single-disc releases).
				disc := rel.Discs[0]
				return &disc
			}
		}
	}
	return nil
}

// DriveJSON is the JSON representation of a drive for Alpine.js stores.
type DriveJSON struct {
	Index    int    `json:"index"`
	Name     string `json:"name"`
	DiscName string `json:"discName"`
	// DiscText says what is in the drive, in words: the disc's name, "No disc",
	// "Disc with no name". The page prints it as it is.
	DiscText string `json:"discText"`
	// Load identifies the disc for as long as it is in the drive. 0 is no disc.
	Load         drivestate.LoadID `json:"load"`
	State        string            `json:"state"`
	WorkflowStep int               `json:"workflowStep"` // 0=no disc, 1-5=wizard step
	RipProgress  int               `json:"ripProgress"`  // -1=not ripping, 0-100=progress
}

// StreamJSON is the JSON representation of a single audio/video/subtitle stream.
type StreamJSON struct {
	StreamIndex int    `json:"streamIndex"`
	Type        string `json:"type"` // "video", "audio", "subtitle"
	LangCode    string `json:"langCode"`
	LangName    string `json:"langName"`
	Codec       string `json:"codec"`              // short name like "TrueHD", "AC3"
	Channels    string `json:"channels,omitempty"` // audio only
	IsDefault   bool   `json:"isDefault"`
	IsForced    bool   `json:"isForced"`
}

// LangOptionJSON represents a language choice at the disc level.
type LangOptionJSON struct {
	Code     string `json:"code"`     // ISO 639-2 (e.g., "eng")
	Name     string `json:"name"`     // Human readable (e.g., "English")
	Selected bool   `json:"selected"` // pre-checked based on settings defaults
}

// TitleJSON is the JSON representation of a disc title for Alpine.js stores.
type TitleJSON struct {
	Index      int    `json:"index"`
	Name       string `json:"name"`
	Duration   string `json:"duration"`
	Size       string `json:"size"`
	SizeBytes  int64  `json:"sizeBytes,omitempty"`
	SourceFile string `json:"sourceFile"`
	// Clips is the clip list the title plays, as MakeMKV reports it. On a disc
	// that hides the movie among same-length playlists, it is what tells them
	// apart.
	Clips        string       `json:"clips,omitempty"`
	OutputName   string       `json:"outputName,omitempty"`
	Selected     bool         `json:"selected"`
	Matched      bool         `json:"matched"`
	ContentTitle string       `json:"contentTitle,omitempty"`
	ContentType  string       `json:"contentType,omitempty"`
	Season       string       `json:"season,omitempty"`
	Episode      string       `json:"episode,omitempty"`
	Streams      []StreamJSON `json:"streams,omitempty"`
}

// SelectedReleaseJSON is the JSON representation of a user-selected release.
type SelectedReleaseJSON struct {
	MediaItemID string `json:"mediaItemID"`
	ReleaseID   string `json:"releaseID"`
	DiscID      string `json:"discID"`
	Title       string `json:"title"`
	Year        string `json:"year"`
	Type        string `json:"type"`
	UPC         string `json:"upc,omitempty"`
	ASIN        string `json:"asin,omitempty"`
	RegionCode  string `json:"regionCode,omitempty"`
	Locale      string `json:"locale,omitempty"`
}

// DiscJSON is the JSON representation of a disc within a release.
type DiscJSON struct {
	ID    string `json:"id"`
	Index int    `json:"index"`
	Name  string `json:"name"`
}

// SearchResultJSON is the JSON representation of a search result row.
type SearchResultJSON struct {
	MediaTitle   string     `json:"mediaTitle"`
	MediaYear    int        `json:"mediaYear"`
	MediaType    string     `json:"mediaType"`
	ReleaseTitle string     `json:"releaseTitle"`
	ReleaseUPC   string     `json:"releaseUPC,omitempty"`
	ReleaseASIN  string     `json:"releaseASIN,omitempty"`
	RegionCode   string     `json:"regionCode,omitempty"`
	Locale       string     `json:"locale,omitempty"`
	Format       string     `json:"format"`
	DiscCount    int        `json:"discCount"`
	Discs        []DiscJSON `json:"discs"`
	ReleaseID    string     `json:"releaseID"`
	MediaItemID  string     `json:"mediaItemID"`
}

// DriveStoreJSON is the full Alpine.store('drive') shape for the drive detail page.
type DriveStoreJSON struct {
	DriveIndex        int                  `json:"driveIndex"`
	DriveName         string               `json:"driveName"`
	DiscName          string               `json:"discName"`
	DiscText          string               `json:"discText"`
	Load              drivestate.LoadID    `json:"load"`
	Version           int64                `json:"version"`
	State             string               `json:"state"`
	CurrentStep       int                  `json:"currentStep"`
	Scanning          bool                 `json:"scanning"`
	ScanError         string               `json:"scanError"`
	HasMapping        bool                 `json:"hasMapping"`
	MatchedMedia      string               `json:"matchedMedia"`
	MatchedRelease    string               `json:"matchedRelease"`
	MatchedDiscID     string               `json:"matchedDiscID"`
	Titles            []TitleJSON          `json:"titles"`
	SelectedRelease   *SelectedReleaseJSON `json:"selectedRelease"`
	SearchResults     []SearchResultJSON   `json:"searchResults"`
	AudioLanguages    []LangOptionJSON     `json:"audioLanguages"`
	SubtitleLanguages []LangOptionJSON     `json:"subtitleLanguages"`
	// PreferredAudioLangs and PreferredSubtitleLangs carry the configured
	// language preferences to the browser. The page rebuilds the language list
	// itself whenever a scan finishes, and without these it had nothing to
	// prefer and pre-selected every language on the disc. An empty slice means
	// "no preference", which selects all — distinct from never being told.
	PreferredAudioLangs    []string `json:"preferredAudioLangs"`
	PreferredSubtitleLangs []string `json:"preferredSubtitleLangs"`
	HasLosslessAudio       bool     `json:"hasLosslessAudio"`
	// RecoveryActive reports whether a spurious-AACS recovery is running for
	// this drive. The client cannot infer this from the event stream alone: a
	// dropped connection loses the "done" phase and leaves the banner up
	// indefinitely, so the server has to be able to answer it directly.
	RecoveryActive bool `json:"recoveryActive"`
	// HasBackup reports that a stripped scratch copy exists for this drive,
	// which is what makes the discard control meaningful.
	HasBackup bool `json:"hasBackup"`
	// ScanOutput is everything MakeMKV said, unfiltered. It sits behind a
	// disclosure so a scan can always be checked without a support request —
	// and without every ordinary line reading as a warning.
	ScanOutput []makemkv.ScanWarning `json:"scanOutput"`
	// ScanDiagnosis reads those same messages back in terms of what the user
	// lost. The raw form is nine lines of SCSI sense data; this says which
	// titles are missing.
	ScanDiagnosis makemkv.ScanDiagnosis `json:"scanDiagnosis"`
	// SalvageActive reports a salvage running for this drive. It takes hours,
	// so a page that reconnects has to be able to ask rather than wait for an
	// event it already missed.
	SalvageActive bool `json:"salvageActive"`
	// ScanActive and its companions let a page that reconnected mid-scan draw
	// the banner it missed the events for. ScanStartedAt is a Unix time so the
	// client can tick the elapsed count itself, rather than needing a heartbeat.
	ScanActive    bool   `json:"scanActive"`
	ScanOperation string `json:"scanOperation"`
	ScanStartedAt int64  `json:"scanStartedAt"`
	// LastScanPhase, LastScanMessage and LastScanStartedAt say how the drive's
	// most recent finished scan ended, for a page that missed its terminal
	// event. LastScanStartedAt is a Unix time; it tells the page whether that
	// outcome belongs to the scan it is waiting on.
	LastScanPhase     string `json:"lastScanPhase"`
	LastScanMessage   string `json:"lastScanMessage"`
	LastScanStartedAt int64  `json:"lastScanStartedAt"`
	// ScanCachedAt is when the drive's cached scan was taken, as a Unix time, or
	// 0 when no scan is cached. A cached title list and one just read out of the
	// drive are otherwise indistinguishable to the page — which is how a
	// two-disc set sharing a volume label showed the wrong disc's titles with
	// nothing to suggest anything was wrong.
	ScanCachedAt   int64 `json:"scanCachedAt"`
	KeepForcedSubs bool  `json:"keepForcedSubs"`
	KeepLossless   bool  `json:"keepLossless"`
	RipActive      bool  `json:"ripActive"`
	ActiveJobCount int   `json:"activeJobCount"`
}

// DashboardJobJSON is a compact job representation for the dashboard.
type DashboardJobJSON struct {
	ID         int64  `json:"id"`
	DiscName   string `json:"discName"`
	TitleName  string `json:"titleName"`
	Status     string `json:"status"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// DrivesStoreJSON is the Alpine.store('drives') shape for the dashboard page.
type DrivesStoreJSON struct {
	// Version orders this against drive-update events: a lower one is older.
	Version        int64              `json:"version"`
	Ready          bool               `json:"ready"`
	List           []DriveJSON        `json:"list"`
	ActiveCount    int                `json:"activeCount"`
	QueuedCount    int                `json:"queuedCount"`
	CompletedToday int                `json:"completedToday"`
	RecentJobs     []DashboardJobJSON `json:"recentJobs"`
}

// mediaItemsToSearchJSON converts MediaItems to SearchResultJSON rows.
func mediaItemsToSearchJSON(items []discdb.MediaItem) []SearchResultJSON {
	var rows []SearchResultJSON
	for _, item := range items {
		for _, rel := range item.Releases {
			format := ""
			if len(rel.Discs) > 0 {
				format = rel.Discs[0].Format
			}
			discs := make([]DiscJSON, 0, len(rel.Discs))
			for _, d := range rel.Discs {
				discs = append(discs, DiscJSON{
					ID:    strconv.Itoa(d.ID),
					Index: d.Index,
					Name:  d.Name,
				})
			}
			rows = append(rows, SearchResultJSON{
				MediaTitle:   item.Title,
				MediaYear:    item.Year,
				MediaType:    item.Type,
				ReleaseTitle: rel.Title,
				ReleaseUPC:   rel.UPC,
				ReleaseASIN:  rel.ASIN,
				RegionCode:   rel.RegionCode,
				Locale:       rel.Locale,
				Format:       format,
				DiscCount:    len(rel.Discs),
				Discs:        discs,
				ReleaseID:    strconv.Itoa(rel.ID),
				MediaItemID:  strconv.Itoa(item.ID),
			})
		}
	}
	if rows == nil {
		rows = []SearchResultJSON{}
	}
	return rows
}

// streamToJSON converts a makemkv.StreamInfo to a StreamJSON value.
func streamToJSON(s *makemkv.StreamInfo) StreamJSON {
	return StreamJSON{
		StreamIndex: s.StreamIndex,
		Type:        s.Type(),
		LangCode:    s.LangCode(),
		LangName:    s.LangName(),
		Codec:       s.CodecShort(),
		Channels:    s.Channels(),
		IsDefault:   s.IsDefault(),
		IsForced:    s.IsForced(),
	}
}

// extractDiscLanguages aggregates unique audio and subtitle languages across all
// titles in scan. The Selected field is set to true for languages that appear in
// preferredLangs (a comma-separated list of ISO 639-2 codes).
func extractDiscLanguages(scan *makemkv.DiscScan, preferredAudio, preferredSubtitle string) (audio, subtitle []LangOptionJSON) {
	seenAudio := make(map[string]bool)
	seenSub := make(map[string]bool)

	// Build lookup sets for preferred languages.
	preferAudioSet := make(map[string]bool)
	for _, code := range splitLangCodes(preferredAudio) {
		preferAudioSet[code] = true
	}
	preferSubSet := make(map[string]bool)
	for _, code := range splitLangCodes(preferredSubtitle) {
		preferSubSet[code] = true
	}

	for i := range scan.Titles {
		t := &scan.Titles[i]
		for j := range t.Streams {
			s := &t.Streams[j]
			lc := s.LangCode()
			if lc == "" {
				continue
			}
			switch {
			case s.IsAudio() && !seenAudio[lc]:
				seenAudio[lc] = true
				audio = append(audio, LangOptionJSON{
					Code:     lc,
					Name:     s.LangName(),
					Selected: len(preferAudioSet) == 0 || preferAudioSet[lc],
				})
			case s.IsSubtitle() && !seenSub[lc]:
				seenSub[lc] = true
				subtitle = append(subtitle, LangOptionJSON{
					Code:     lc,
					Name:     s.LangName(),
					Selected: len(preferSubSet) == 0 || preferSubSet[lc],
				})
			}
		}
	}

	if audio == nil {
		audio = []LangOptionJSON{}
	}
	if subtitle == nil {
		subtitle = []LangOptionJSON{}
	}
	return audio, subtitle
}

// splitLangCodesSlice is splitLangCodes with an empty — rather than nil —
// result for empty input, so the field marshals as [] and the page can tell
// "no preference" apart from a field it was never sent.
func splitLangCodesSlice(s string) []string {
	if codes := splitLangCodes(s); codes != nil {
		return codes
	}
	return []string{}
}

// splitLangCodes splits a comma-separated list of language codes into a slice,
// trimming whitespace and dropping empty entries.
func splitLangCodes(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if code := strings.TrimSpace(part); code != "" {
			out = append(out, code)
		}
	}
	return out
}

// normalizeContentType maps raw TheDiscDB ItemType values to a canonical lowercase
// set that matches the CSS badge classes: movie, episode, series, extra, unknown.
// Returns "" for empty input so omitempty JSON tags suppress the field.
func normalizeContentType(ct string) string {
	switch strings.ToLower(ct) {
	case "movie":
		return "movie"
	case "episode":
		return "episode"
	case "series":
		return "series"
	case "extra", "deletedscene", "featurette", "behindthescenes",
		"interview", "scene", "short", "trailer":
		return "extra"
	case "":
		return ""
	default:
		return "unknown"
	}
}

// discHasLosslessAudio reports whether any title in scan has lossless audio.
func discHasLosslessAudio(scan *makemkv.DiscScan) bool {
	for i := range scan.Titles {
		if scan.Titles[i].HasLosslessAudio() {
			return true
		}
	}
	return false
}
