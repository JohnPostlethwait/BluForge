package drives

import (
	"os"
	"path/filepath"
	"strings"
)

// ReadsInFlight reports whether the kernel has block reads or writes of device
// outstanding: a mount, or a host program such as udev looking at a new disc.
// Read from sysfs, so it sends the drive nothing. False when it cannot be read.
func (b *Broker) ReadsInFlight(device string) bool {
	raw, err := os.ReadFile(filepath.Join(sysBlock, filepath.Base(device), "inflight"))
	if err != nil {
		return false
	}
	for _, n := range strings.Fields(string(raw)) {
		if n != "0" {
			return true
		}
	}
	return false
}
