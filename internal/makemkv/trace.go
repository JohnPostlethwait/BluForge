package makemkv

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SCSI tracing runs makemkvcon under strace, which records every command
// makemkvcon sends a drive: the CDB bytes, the SCSI status, and the sense data
// the drive answered with. makemkvcon's own log does not carry these. When a
// drive started refusing reads of Bruce Almighty, the sense code was found only
// in the host's dmesg, and only for the kernel's own reads.
//
// A rip sends hundreds of thousands of commands, so nothing is written while
// it runs. The trace keeps the last traceRingLines lines in memory, and every
// line where a command failed. A failed scan or rip saves them beside the
// makemkvcon debug log; a run that succeeds discards them.

// traceRingLines is how many of the most recent traced syscalls are kept.
const traceRingLines = 2000

// traceFailedLines caps the failed commands kept. The first failures say what
// went wrong; a drive that refuses everything repeats itself.
const traceFailedLines = 5000

// straceArgs are strace's arguments for a traced makemkvcon, writing to out.
//
//	-f        follow makemkvcon's threads and the Java runtime it starts
//	-qq       no attach/exit chatter
//	-ttt -T   wall time and duration of each call, to see a command that hung
//	-v -xx -s 32
//	          decode SG_IO fully and print CDBs and sense bytes as hex
//	-e trace= the drive's commands (ioctl), plus the opens and reads that say
//	          which fd is the drive and what the kernel was asked to read
func straceArgs(out string) []string {
	return []string{
		"-f", "-qq", "-ttt", "-T", "-v", "-xx", "-s", "32",
		"-e", "trace=openat,close,ioctl,read,pread64",
		"-e", "signal=none",
		"-o", out,
	}
}

// straceOut is where strace writes: the pipe the trace passes as the command's
// first extra file, which is fd 3 in the child. strace opens it by path, and
// /proc is the same inside the isolated namespace.
const straceOut = "/proc/self/fd/3"

// straceProgram is the strace binary. A fixed path for the same reason as
// makemkvconPath: the isolation helper runs it.
const straceProgram = "/usr/bin/strace"

// failedCommandRE matches a traced call that went wrong: an SG_IO whose SCSI,
// host or driver status is nonzero or that returned sense data, or any call
// that returned an error.
var failedCommandRE = regexp.MustCompile(`\b(status|host_status|driver_status)=0x[0-9a-f]*[1-9a-f]|\bsb_len_wr=[1-9]|\) = -1 E`)

// speedCommandRE matches SET STREAMING (B6) and SET CD SPEED (BB).
var speedCommandRE = regexp.MustCompile(`cmdp="\\xb[6b]`)

// Trace collects strace output for one operation, across every makemkvcon
// command it runs.
type Trace struct {
	mu      sync.Mutex
	ring    []string
	next    int
	full    bool
	failed  []string
	dropped int // failed lines past traceFailedLines
	speed   int // see SpeedCommands

	// pipes is the open pipe of each command started under this trace, until
	// the command ends.
	pipes map[*exec.Cmd]*tracePipe
}

type tracePipe struct {
	w    *os.File
	done chan struct{}
}

// NewTrace returns an empty trace.
func NewTrace() *Trace {
	return &Trace{ring: make([]string, traceRingLines), pipes: map[*exec.Cmd]*tracePipe{}}
}

type traceKey struct{}

// WithTrace marks ctx so each makemkvcon command built under it runs under
// strace, recording into t.
func WithTrace(ctx context.Context, t *Trace) context.Context {
	return context.WithValue(ctx, traceKey{}, t)
}

// TraceFrom returns the trace ctx carries, or nil.
func TraceFrom(ctx context.Context) *Trace {
	t, _ := ctx.Value(traceKey{}).(*Trace)
	return t
}

// attach gives cmd the pipe strace writes to and starts reading it. header is
// recorded first, so a trace of several commands says where each begins.
func (t *Trace) attach(cmd *exec.Cmd, header string) error {
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("makemkv: trace pipe: %w", err)
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, w)
	p := &tracePipe{w: w, done: make(chan struct{})}
	t.mu.Lock()
	t.pipes[cmd] = p
	t.mu.Unlock()

	t.add("### " + header)
	go func() {
		defer close(p.done)
		defer r.Close()
		t.consume(r)
	}()
	return nil
}

// started closes this process's copy of cmd's pipe, so the reader sees EOF when
// strace and its children are gone. Call it once cmd has started, or failed to.
func (t *Trace) started(cmd *exec.Cmd) {
	t.mu.Lock()
	p := t.pipes[cmd]
	t.mu.Unlock()
	if p != nil {
		p.w.Close()
	}
}

// finished waits for cmd's trace to be read to the end. A child that outlives
// makemkvcon and still holds the pipe would keep it open; the wait is bounded
// so it cannot hold up the drive.
func (t *Trace) finished(cmd *exec.Cmd) {
	t.mu.Lock()
	p := t.pipes[cmd]
	delete(t.pipes, cmd)
	t.mu.Unlock()
	if p == nil {
		return
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		slog.Warn("makemkvcon: SCSI trace still open after the command ended; saving what arrived")
	}
}

func (t *Trace) consume(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		t.add(sc.Text())
	}
}

func (t *Trace) add(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ring[t.next] = line
	t.next = (t.next + 1) % len(t.ring)
	if t.next == 0 {
		t.full = true
	}
	if speedCommandRE.MatchString(line) {
		t.speed++
	}
	if strings.HasPrefix(line, "### ") || failedCommandRE.MatchString(line) {
		if len(t.failed) < traceFailedLines {
			t.failed = append(t.failed, line)
		} else {
			t.dropped++
		}
	}
}

// SpeedCommands is how many times the drive was told what speed to read at.
func (t *Trace) SpeedCommands() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.speed
}

// Failed returns the failed commands recorded, and the command headers.
func (t *Trace) Failed() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.failed...)
}

// Recent returns the last lines recorded, oldest first.
func (t *Trace) Recent() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.full {
		return append([]string(nil), t.ring[:t.next]...)
	}
	return append(append([]string(nil), t.ring[t.next:]...), t.ring[:t.next]...)
}

// Save writes the trace to path: the failed commands first, then the most
// recent calls.
func (t *Trace) Save(path string) error {
	failed, recent := t.Failed(), t.Recent()
	t.mu.Lock()
	dropped := t.dropped
	t.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "# SCSI trace: makemkvcon under strace, saved %s\n", time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "# status=0x2 is CHECK CONDITION; sbp holds the sense bytes (byte 2 & 0x0f is the sense key, bytes 12-13 are ASC/ASCQ).\n\n")
	fmt.Fprintf(&b, "## Failed commands (%d", len(failed))
	if dropped > 0 {
		fmt.Fprintf(&b, ", %d more not kept", dropped)
	}
	b.WriteString(")\n")
	for _, l := range failed {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "\n## Last %d calls\n", len(recent))
	for _, l := range recent {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// startCmd starts cmd, and closes this process's end of its trace pipe.
func startCmd(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Start()
	if t := TraceFrom(ctx); t != nil {
		t.started(cmd)
		if err != nil {
			t.finished(cmd)
		}
	}
	return err
}

// waitCmd waits for cmd, then for its trace to be read.
func waitCmd(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Wait()
	if t := TraceFrom(ctx); t != nil {
		t.finished(cmd)
	}
	return err
}
