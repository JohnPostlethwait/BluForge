package drives

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/johnpostlethwait/bluforge/internal/makemkv"
)

// inquiry writes a drive's strings to a sysfs fixture, padded as SCSI pads them.
func inquiry(t *testing.T, name, vendor, model, rev string) {
	t.Helper()
	old := sysBlock
	sysBlock = t.TempDir()
	t.Cleanup(func() { sysBlock = old })
	dir := filepath.Join(sysBlock, name, "device")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, v := range map[string]string{"vendor": vendor, "model": model, "rev": rev} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// answer is a GET CONFIGURATION answer holding one feature.
func answer(id uint16, data string) []byte {
	b := []byte{0, 0, 0, byte(8 + len(data)), 0, 0, 0, 0, byte(id >> 8), byte(id), 3, byte(len(data))}
	return append(b, data...)
}

// The ID MakeMKV's author gives as his example, from the parts it is made of.
func TestDriveIDMatchesMakeMKVsOwnExample(t *testing.T) {
	inquiry(t, "sr2", "HL-DT-ST", "BD-RE BU40N     ", "1.00")
	id, err := makemkvDriveID("/dev/sr2", func(_ string, f uint16) ([]byte, error) {
		if f == featureFirmwareInfo {
			return answer(f, "211612201528\x00\x00"), nil
		}
		return answer(f, "KNAS16L2381 "), nil
	})
	if want := "HL-DT-ST_BD-RE_BU40N_1.00_211612201528_KNAS16L2381"; err != nil || id != want {
		t.Errorf("id = %q, %v; want %q", id, err, want)
	}
}

func TestDriveIDKeepsSpacesInsideTheModel(t *testing.T) {
	inquiry(t, "sr1", "PIONEER ", "BD-RW  BDR-XD08U", "1.04")
	id, err := makemkvDriveID("/dev/sr1", func(_ string, f uint16) ([]byte, error) {
		if f == featureFirmwareInfo {
			return answer(f, "20230102030405"), nil
		}
		return answer(f, "DCDL008313UC"), nil
	})
	if want := "PIONEER_BD-RW__BDR-XD08U_1.04_20230102030405_DCDL008313UC"; err != nil || id != want {
		t.Errorf("id = %q, %v; want %q", id, err, want)
	}
}

func TestDriveIDLeavesOutWhatTheDriveDoesNotHave(t *testing.T) {
	inquiry(t, "sr1", "ACME    ", "DRIVE           ", "1.0 ")
	for name, buf := range map[string][]byte{
		"another feature": answer(0x0110, "xxxxxxxxxxxxxxxx"),
		"no features":     {0, 0, 0, 4, 0, 0, 0, 0},
	} {
		id, err := makemkvDriveID("/dev/sr1", func(string, uint16) ([]byte, error) { return buf, nil })
		if err != nil || id != "ACME_DRIVE_1.0" {
			t.Errorf("%s: id = %q, %v", name, id, err)
		}
	}
}

// A rip tells makemkvcon which drive it is on. Not knowing does not stop it.
func TestARipCarriesTheDriveIDWhenThereIsOne(t *testing.T) {
	for name, readErr := range map[string]error{"known": nil, "unknown": errors.New("SG_IO: input/output error")} {
		t.Run(name, func(t *testing.T) {
			eng := &fakeEngine{isolated: true}
			b, _ := newTestBroker(t, eng)
			b.driveID = func(string) (string, error) { return "PIONEER_X", readErr }
			if err := b.StartRip(context.Background(), makemkv.DiscSource(0), 1, "", "", nil, nil); err != nil {
				t.Fatal(err)
			}
			want := "PIONEER_X"
			if readErr != nil {
				want = ""
			}
			if eng.ripDriveID != want {
				t.Errorf("drive ID = %q, want %q", eng.ripDriveID, want)
			}
		})
	}
}
