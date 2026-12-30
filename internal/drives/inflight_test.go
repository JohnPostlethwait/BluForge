package drives

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadsInFlight(t *testing.T) {
	old := sysBlock
	sysBlock = t.TempDir()
	defer func() { sysBlock = old }()
	dir := filepath.Join(sysBlock, "sr1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b := &Broker{}
	for content, want := range map[string]bool{
		"       0        0\n": false,
		"       1        0\n": true,
	} {
		if err := os.WriteFile(filepath.Join(dir, "inflight"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := b.ReadsInFlight("/dev/sr1"); got != want {
			t.Errorf("inflight %q = %v, want %v", content, got, want)
		}
	}
	if b.ReadsInFlight("/dev/sr9") {
		t.Error("a drive with no sysfs entry reads as busy")
	}
}
