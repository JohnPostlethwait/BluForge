package drives

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sysBlock is where the kernel publishes each block device. A variable so tests
// can point it at a fixture tree.
var sysBlock = "/sys/block"

// Counters is the kernel's own account of a drive: how many SCSI commands it
// was sent, how many came back, and how many of those failed, plus the SCSI
// device's state ("running", "offline", "blocked"...). The kernel keeps these
// whoever sends the commands, so they record what makemkvcon did to the drive
// even when makemkvcon says nothing.
//
// Read from sysfs, which needs no access to the drive itself and sends it
// nothing.
type Counters struct {
	Requests uint64 // iorequest_cnt: commands sent
	Done     uint64 // iodone_cnt: commands that completed, failed or not
	Errors   uint64 // ioerr_cnt: commands that ended in an error
	State    string // the SCSI device's state
	OK       bool   // false when the counters could not be read
}

// readCounters reads device's counters from sysfs. device is a /dev/srN path.
func readCounters(device string) Counters {
	dir := filepath.Join(sysBlock, filepath.Base(device), "device")
	var c Counters
	var ok1, ok2, ok3 bool
	c.Requests, ok1 = readHex(filepath.Join(dir, "iorequest_cnt"))
	c.Done, ok2 = readHex(filepath.Join(dir, "iodone_cnt"))
	c.Errors, ok3 = readHex(filepath.Join(dir, "ioerr_cnt"))
	if b, err := os.ReadFile(filepath.Join(dir, "state")); err == nil {
		c.State = strings.TrimSpace(string(b))
	}
	c.OK = ok1 && ok2 && ok3
	return c
}

// readHex reads a sysfs counter, which the SCSI layer prints as 0x-prefixed hex.
func readHex(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(string(b)), "0x"), 16, 64)
	return n, err == nil
}

// sub returns how far each counter moved from before to c. The counters are
// 32 bits wide in the kernel and wrap; a counter that went backwards wrapped.
func (c Counters) sub(before Counters) (requests, done, errs uint64) {
	d := func(a, b uint64) uint64 {
		if a >= b {
			return a - b
		}
		return a + (1 << 32) - b
	}
	return d(c.Requests, before.Requests), d(c.Done, before.Done), d(c.Errors, before.Errors)
}
