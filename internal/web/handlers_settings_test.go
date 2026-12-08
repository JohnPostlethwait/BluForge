package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/johnpostlethwait/bluforge/internal/config"
)

// testSettingsServer creates a Server with a minimal config and a real config
// file on disk so that UpdateConfig can persist changes.
func testSettingsServer(t *testing.T) *Server {
	t.Helper()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	cfg := &config.AppConfig{
		Port:            9160,
		OutputDir:       "/old/output",
		AutoRip:         false,
		MinTitleLength:  120,
		PollInterval:    5,
		DuplicateAction: "skip",
		MakeMKVKey:      "existing-key",
	}

	if err := config.Save(*cfg, cfgPath); err != nil {
		t.Fatalf("failed to write initial config: %v", err)
	}

	e := echo.New()
	s := &Server{
		echo:          e,
		cfg:           cfg,
		configPath:    cfgPath,
		sseHub:        NewSSEHub(),
		driveSessions: NewDriveSessionStore(),
	}
	e.POST("/settings", s.handleSettingsSave)

	return s
}

func TestHandleSettingsSave_UpdatesConfig(t *testing.T) {
	srv := testSettingsServer(t)

	form := url.Values{}
	form.Set("output_dir", "/new/output")
	form.Set("auto_rip", "true")
	form.Set("min_title_length", "90")
	form.Set("poll_interval", "10")
	form.Set("duplicate_action", "overwrite")

	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()

	srv.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d: %s", rec.Code, rec.Body.String())
	}

	cfg := srv.GetConfig()

	if cfg.OutputDir != "/new/output" {
		t.Errorf("OutputDir: expected %q, got %q", "/new/output", cfg.OutputDir)
	}
	if !cfg.AutoRip {
		t.Error("AutoRip: expected true, got false")
	}
	if cfg.MinTitleLength != 90 {
		t.Errorf("MinTitleLength: expected 90, got %d", cfg.MinTitleLength)
	}
	if cfg.PollInterval != 10 {
		t.Errorf("PollInterval: expected 10, got %d", cfg.PollInterval)
	}
	if cfg.DuplicateAction != "overwrite" {
		t.Errorf("DuplicateAction: expected %q, got %q", "overwrite", cfg.DuplicateAction)
	}
}

func TestHandleSettingsSave_PartialUpdate(t *testing.T) {
	srv := testSettingsServer(t)

	// Submit required fields but omit min_title_length and poll_interval to
	// verify the handler skips updating numeric fields with empty values (-1).
	form := url.Values{}
	form.Set("output_dir", "/new/path")
	form.Set("duplicate_action", "skip") // required by Validate(); real form always sends this

	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()

	srv.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d: %s", rec.Code, rec.Body.String())
	}

	cfg := srv.GetConfig()

	if cfg.OutputDir != "/new/path" {
		t.Errorf("OutputDir: expected %q, got %q", "/new/path", cfg.OutputDir)
	}

	// MinTitleLength and PollInterval should be unchanged because empty form
	// values result in -1 which the handler skips.
	if cfg.MinTitleLength != 120 {
		t.Errorf("MinTitleLength should remain 120 when form value is empty, got %d", cfg.MinTitleLength)
	}
	if cfg.PollInterval != 5 {
		t.Errorf("PollInterval should remain 5 when form value is empty, got %d", cfg.PollInterval)
	}

	// AutoRip is always set from the form value (false when omitted).
	if cfg.AutoRip {
		t.Error("AutoRip: expected false when omitted from form")
	}
}

func TestHandleSettingsSave_MakeMKVKeyUpdated(t *testing.T) {
	var callbackKey string
	srv := testSettingsServer(t)
	srv.onMakeMKVKeyChange = func(key string) { callbackKey = key }

	form := url.Values{}
	form.Set("output_dir", "/old/output")
	form.Set("min_title_length", "120")
	form.Set("poll_interval", "5")
	form.Set("duplicate_action", "skip")
	form.Set("makemkv_key", "T-newkey123")

	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d", rec.Code)
	}
	if srv.GetConfig().MakeMKVKey != "T-newkey123" {
		t.Errorf("MakeMKVKey: want %q, got %q", "T-newkey123", srv.GetConfig().MakeMKVKey)
	}
	if callbackKey != "T-newkey123" {
		t.Errorf("callback: want key %q, got %q", "T-newkey123", callbackKey)
	}
}

func TestHandleSettingsSave_MakeMKVKeyMaskedPreservesExisting(t *testing.T) {
	var callbackCalled bool
	srv := testSettingsServer(t)
	srv.onMakeMKVKeyChange = func(key string) { callbackCalled = true }

	form := url.Values{}
	form.Set("output_dir", "/old/output")
	form.Set("min_title_length", "120")
	form.Set("poll_interval", "5")
	form.Set("duplicate_action", "skip")
	form.Set("makemkv_key", "••••••••")

	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d", rec.Code)
	}
	if srv.GetConfig().MakeMKVKey != "existing-key" {
		t.Errorf("MakeMKVKey should remain %q when masked value submitted, got %q",
			"existing-key", srv.GetConfig().MakeMKVKey)
	}
	if callbackCalled {
		t.Error("callback should not be called when masked value is submitted")
	}
}

func TestHandleSettingsSave_MakeMKVKeyCleared(t *testing.T) {
	var callbackKey = "not-called"
	srv := testSettingsServer(t)
	srv.onMakeMKVKeyChange = func(key string) { callbackKey = key }

	form := url.Values{}
	form.Set("output_dir", "/old/output")
	form.Set("min_title_length", "120")
	form.Set("poll_interval", "5")
	form.Set("duplicate_action", "skip")
	form.Set("makemkv_key", "") // empty = clear

	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d", rec.Code)
	}
	if srv.GetConfig().MakeMKVKey != "" {
		t.Errorf("MakeMKVKey: want empty after clear, got %q", srv.GetConfig().MakeMKVKey)
	}
	if callbackKey != "" {
		t.Errorf("callback: want empty key on clear, got %q", callbackKey)
	}
}

// Drive command tracing is switched on and off from the settings page, and the
// executor hears of it without a restart.
func TestHandleSettingsSave_SCSITraceTakesEffect(t *testing.T) {
	srv := testSettingsServer(t)
	var heard []bool
	srv.onSCSITraceChange = func(on bool) { heard = append(heard, on) }

	post := func(trace bool) {
		form := url.Values{}
		form.Set("output_dir", "/old/output")
		form.Set("duplicate_action", "skip")
		if trace {
			form.Set("scsi_trace", "true")
		}
		req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.echo.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("expected 303 redirect, got %d", rec.Code)
		}
	}

	post(true)
	if !srv.GetConfig().SCSITrace {
		t.Error("SCSITrace not saved as on")
	}
	post(false)
	if srv.GetConfig().SCSITrace {
		t.Error("SCSITrace not saved as off")
	}
	if len(heard) != 2 || !heard[0] || heard[1] {
		t.Errorf("callback heard %v, want [true false]", heard)
	}
}
