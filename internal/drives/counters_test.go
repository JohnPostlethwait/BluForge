package drives

import (
	"os"
	"path/filepath"
	"testing"
)

func writeCounters(t *testing.T, root, name, req, done, errs, state string) {
	t.Helper()
	dir := filepath.Join(root, name, "device")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, v := range map[string]string{"iorequest_cnt": req, "iodone_cnt": done, "ioerr_cnt": errs, "state": state} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadCountersParsesSysfs(t *testing.T) {
	root := t.TempDir()
	old := sysBlock
	sysBlock = root
	defer func() { sysBlock = old }()

	writeCounters(t, root, "sr2", "0x1f4", "0x1f3", "0xd", "running")
	c := readCounters("/dev/sr2")
	if !c.OK || c.Requests != 500 || c.Done != 499 || c.Errors != 13 || c.State != "running" {
		t.Errorf("got %+v", c)
	}

	before := Counters{Requests: 400, Done: 400, Errors: 1}
	req, done, errs := c.sub(before)
	if req != 100 || done != 99 || errs != 12 {
		t.Errorf("sub = %d %d %d, want 100 99 12", req, done, errs)
	}
}

func TestReadCountersMissingDrive(t *testing.T) {
	old := sysBlock
	sysBlock = t.TempDir()
	defer func() { sysBlock = old }()
	if c := readCounters("/dev/sr9"); c.OK {
		t.Errorf("counters read for a drive that is not there: %+v", c)
	}
}

func TestCountersWrap(t *testing.T) {
	before := Counters{Requests: 0xFFFFFFF0}
	after := Counters{Requests: 0x10}
	if req, _, _ := after.sub(before); req != 0x20 {
		t.Errorf("wrapped delta = %#x, want 0x20", req)
	}
}
