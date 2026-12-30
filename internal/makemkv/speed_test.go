package makemkv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSpeedControlIsWrittenUnlessTheUserSetTheirOwn(t *testing.T) {
	for name, tc := range map[string]struct{ before, want string }{
		"no setting":    {"app_Key = \"T-x\"\n", `speed_DRIVE = "U3=99"`},
		"empty stub":    {"speed_DRIVE = \"\"\n", `speed_DRIVE = "U3=99"`},
		"user's own":    {"speed_DRIVE = \"0=8\"\n", `speed_DRIVE = "0=8"`},
		"another drive": {"speed_OTHER = \"0=8\"\n", `speed_DRIVE = "U3=99"`},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.conf")
			if err := os.WriteFile(path, []byte(tc.before), 0o600); err != nil {
				t.Fatal(err)
			}
			got := enableSpeedControl(path, "DRIVE")
			b, _ := os.ReadFile(path)
			if !strings.Contains(string(b), tc.want+"\n") || strings.Count(string(b), "speed_DRIVE") != 1 {
				t.Errorf("settings:\n%s\nwant %s once", b, tc.want)
			}
			if !strings.Contains(tc.want, `"`+got+`"`) {
				t.Errorf("reported %q", got)
			}
			if name != "empty stub" && name != "user's own" && !strings.Contains(string(b), strings.TrimSpace(tc.before)) {
				t.Errorf("lost the other settings:\n%s", b)
			}
		})
	}
}

// makemkvcon itself is what has to find the setting, in the HOME it is given.
func TestARipRunsWithSpeedControlForItsDrive(t *testing.T) {
	bin := t.TempDir()
	seen := filepath.Join(t.TempDir(), "seen")
	script := "#!/bin/sh\ncat \"$HOME/.MakeMKV/settings.conf\" > " + seen +
		"\necho 'Set speed to minimum' > \"$HOME/MakeMKV_log.txt\"\n"
	if err := os.WriteFile(filepath.Join(bin, "makemkvcon"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())

	ctx := WithDriveID(context.Background(), "PIONEER_X_1.04")
	out := captureLogs(t, func() {
		err := NewExecutor(WithUnmountBefore(func(string) error { return nil })).
			StartRip(ctx, DeviceSource(0, "/dev/sr0"), 0, "", t.TempDir(), nil, nil)
		if err != nil {
			t.Logf("StartRip: %v", err)
		}
	})
	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("makemkvcon did not run: %v\n%s", err, out)
	}
	if !strings.Contains(string(b), `speed_PIONEER_X_1.04 = "U3=99"`) {
		t.Errorf("makemkvcon saw:\n%s", b)
	}
	if !strings.Contains(out, "drive speed control") || !strings.Contains(out, "Set speed to minimum") {
		t.Errorf("the log does not say what became of the setting:\n%s", out)
	}
}

func TestTraceCountsSpeedCommands(t *testing.T) {
	tr := NewTrace()
	tr.add(servedRead)
	tr.add(strings.Replace(servedRead, `cmdp="\x28`, `cmdp="\xbb`, 1))
	tr.add(strings.Replace(servedRead, `cmdp="\x28`, `cmdp="\xb6`, 1))
	if n := tr.SpeedCommands(); n != 2 {
		t.Errorf("counted %d speed commands, want 2", n)
	}
}
