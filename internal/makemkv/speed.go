package makemkv

import (
	"bufio"
	"context"
	"os"
	"strings"
)

// speedControl turns on MakeMKV's drive speed control for triple-layer UHD
// discs, with no cap. MakeMKV then reads at full speed and drops to the slowest
// around layer breaks, disc edges and read errors. Without a setting it leaves
// the speed to the drive, and slim drives failed at the first layer break.
//
// The format is its author's: https://forum.makemkv.com/forum/viewtopic.php?t=22689
const speedControl = "U3=99"

type driveIDKey struct{}

// WithDriveID names the drive a rip reads, as MakeMKV names it in its settings.
// The rip then runs with speed control on for that drive.
func WithDriveID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, driveIDKey{}, id)
}

// DriveIDFrom returns the ID given to WithDriveID, or "".
func DriveIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(driveIDKey{}).(string)
	return id
}

// enableSpeedControl writes the speed setting for drive id to the settings file
// at path and returns the setting in force. One the user has already written for
// that drive is kept.
func enableSpeedControl(path, id string) string {
	key := "speed_" + id
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			name, value, ok := strings.Cut(sc.Text(), "=")
			if !ok || strings.TrimSpace(name) != key {
				continue
			}
			if v := strings.Trim(strings.TrimSpace(value), `"`); v != "" {
				return v
			}
		}
	}
	mergeSettingsFile(path, map[string]string{key: speedControl})
	return speedControl
}

// speedLogLines returns what makemkvcon's debug log at path says about speed, at
// most limit lines. Its author says the log records the speed commands sent.
func speedLogLines(path string, limit int) (lines []string, total int) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if !strings.Contains(strings.ToLower(sc.Text()), "speed") {
			continue
		}
		total++
		if len(lines) < limit {
			lines = append(lines, sc.Text())
		}
	}
	return lines, total
}
