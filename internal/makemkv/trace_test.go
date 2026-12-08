package makemkv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The lines strace 6 writes for a read the drive refused and one it served.
const (
	refusedRead = `1765154277.357480 ioctl(5, SG_IO, {interface_id='S', dxfer_direction=SG_DXFER_FROM_DEV, cmd_len=10, cmdp="\x28\x00\x00\xa9\x69\xf9\x00\x00\x01\x00", mx_sb_len=32, iovec_count=0, dxfer_len=2048, timeout=30000, flags=0} => {status=0x2, masked_status=0x1, msg_status=0, sb_len_wr=18, sbp="\x70\x00\x05\x00\x00\x00\x00\x0a\x00\x00\x00\x00\x24\x00", host_status=0, driver_status=0x8, resid=2048, duration=1, info=0x1}) = 0 <0.001200>`
	servedRead  = `1765154277.300000 ioctl(5, SG_IO, {interface_id='S', dxfer_direction=SG_DXFER_FROM_DEV, cmd_len=10, cmdp="\x28\x00\x00\xa9\x69\x00\x00\x00\x20\x00", mx_sb_len=32, iovec_count=0, dxfer_len=65536, timeout=30000, flags=0} => {status=0, masked_status=0, msg_status=0, sb_len_wr=0, sbp="", host_status=0, driver_status=0, resid=0, duration=12, info=0}) = 0 <0.012000>`
	failedOpen  = `1765154277.100000 openat(AT_FDCWD, "/dev/sg9", O_RDWR) = -1 ENOENT (No such file or directory) <0.000010>`
)

func TestTraceKeepsFailedCommands(t *testing.T) {
	tr := NewTrace()
	tr.add("### makemkvcon -r mkv dev:/dev/sr2 2 /out")
	tr.add(servedRead)
	tr.add(refusedRead)
	tr.add(failedOpen)

	want := []string{"### makemkvcon -r mkv dev:/dev/sr2 2 /out", refusedRead, failedOpen}
	if got := tr.Failed(); !slices.Equal(got, want) {
		t.Errorf("failed = %q\nwant %q", got, want)
	}
}

func TestTraceRingKeepsTheMostRecent(t *testing.T) {
	tr := NewTrace()
	for i := 0; i < traceRingLines+10; i++ {
		tr.add(servedRead)
	}
	tr.add("last")
	recent := tr.Recent()
	if len(recent) != traceRingLines || recent[len(recent)-1] != "last" {
		t.Errorf("recent has %d lines ending %q, want %d ending %q", len(recent), recent[len(recent)-1], traceRingLines, "last")
	}
}

func TestTraceSave(t *testing.T) {
	tr := NewTrace()
	tr.add(servedRead)
	tr.add(refusedRead)
	path := filepath.Join(t.TempDir(), "x-scsi.log")
	if err := tr.Save(path); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	out := string(b)
	failedAt, recentAt := strings.Index(out, "## Failed commands (1)"), strings.Index(out, "## Last 2 calls")
	if failedAt < 0 || recentAt < failedAt || !strings.Contains(out[failedAt:recentAt], `status=0x2`) {
		t.Errorf("saved trace:\n%s", out)
	}
}

// A traced command's output arrives through the pipe on fd 3, and waiting for
// the command waits for all of it.
func TestTracedCommandDeliversItsPipe(t *testing.T) {
	tr := NewTrace()
	ctx := WithTrace(context.Background(), tr)
	cmd := exec.CommandContext(ctx, "sh", "-c", `printf '%s\n' "$1" >&3`, "sh", refusedRead)
	if err := tr.attach(cmd, "test"); err != nil {
		t.Fatal(err)
	}
	if err := startCmd(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if err := waitCmd(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if got := tr.Failed(); !slices.Equal(got, []string{"### test", refusedRead}) {
		t.Errorf("failed = %q", got)
	}
}

// With a trace, makemkvcon runs under strace, isolated or not.
func TestTracedCommandRunsUnderStrace(t *testing.T) {
	ctx := WithTrace(context.Background(), NewTrace())
	cmd := makemkvconCommand(ctx, "-r", "info", "dev:/dev/sr2")
	if cmd.Path != straceProgram || !slices.Contains(cmd.Args, "makemkvcon") || len(cmd.ExtraFiles) != 1 {
		t.Errorf("unisolated traced command = %v (path %s, %d extra files)", cmd.Args, cmd.Path, len(cmd.ExtraFiles))
	}

	iso := withIsolation(ctx, "/dev/sr2")
	cmd = makemkvconCommand(iso, "-r", "info", "dev:/dev/sr2")
	if !slices.Contains(cmd.Args, TraceFlag) || len(cmd.ExtraFiles) != 1 {
		t.Errorf("isolated traced command = %v, want the helper with %s", cmd.Args, TraceFlag)
	}
}
