package drives

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The MMC features that carry the two parts of a drive's ID the kernel does not
// keep.
const (
	featureSerialNumber = 0x0108
	featureFirmwareInfo = 0x010C
)

// featureReader asks a drive for one feature descriptor with GET CONFIGURATION
// and returns the whole answer.
type featureReader func(device string, feature uint16) ([]byte, error)

// makemkvDriveID returns the name MakeMKV files a drive's settings under:
// vendor, product, revision, firmware date and serial number, joined by "_".
//
// It follows BuildDriveId in MakeMKV's open-source libdriveio (scsihlp.cpp),
// which leaves out the date or the serial when the drive has none. The inquiry
// strings come from sysfs, where the kernel kept them; the rest is asked of the
// drive, so this is called only under its hold.
func makemkvDriveID(device string, read featureReader) (string, error) {
	dir := filepath.Join(sysBlock, filepath.Base(device), "device")
	var parts []string
	for _, attr := range []string{"vendor", "model", "rev"} {
		raw, err := os.ReadFile(filepath.Join(dir, attr))
		if err != nil {
			return "", fmt.Errorf("read the drive's %s: %w", attr, err)
		}
		parts = append(parts, idPart(bytes.TrimSuffix(raw, []byte("\n"))))
	}
	for _, f := range []struct {
		id       uint16
		min, max int
	}{{featureFirmwareInfo, 14, 14}, {featureSerialNumber, 0, 32}} {
		buf, err := read(device, f.id)
		if err != nil {
			return "", fmt.Errorf("ask the drive for feature %#04x: %w", f.id, err)
		}
		data := featureData(buf, f.id)
		if len(data) < f.min {
			continue
		}
		if p := idPart(data[:min(len(data), f.max)]); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "_"), nil
}

// featureData returns the data of feature id from a GET CONFIGURATION answer,
// or nil when the drive does not have it: it then answers with the next feature
// it does have, or with none.
func featureData(buf []byte, id uint16) []byte {
	const header, descriptor = 8, 4
	if len(buf) < header+descriptor || binary.BigEndian.Uint16(buf[header:]) != id {
		return nil
	}
	data := buf[header+descriptor:]
	return data[:min(len(data), int(buf[header+3]))]
}

// idPart writes one field as MakeMKV does: trailing spaces dropped, anything
// after a NUL or outside printable ASCII left out, and each space an underscore.
func idPart(raw []byte) string {
	raw = bytes.TrimRight(raw, " ")
	if i := bytes.IndexByte(raw, 0); i >= 0 {
		raw = raw[:i]
	}
	var b strings.Builder
	for _, c := range raw {
		switch {
		case c == ' ':
			b.WriteByte('_')
		case c > ' ' && c <= '~':
			b.WriteByte(c)
		}
	}
	return b.String()
}
