package metadata

import (
	"archive/zip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

func TestPortableTimezone(t *testing.T) {
	for _, name := range []string{"UTC", "America/New_York", "US/Eastern", "Etc/GMT+5"} {
		if !PortableTimezone(name) {
			t.Errorf("%q should be portable", name)
		}
	}
	for _, name := range []string{"", "Local", "EST", "Japan", "GMT", "EST5EDT", "america/new_york", "America//New_York", "posix/America/New_York"} {
		if PortableTimezone(name) {
			t.Errorf("%q should not be portable", name)
		}
	}
	for _, name := range strings.Fields(portableZoneNames) {
		if _, err := time.LoadLocation(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestPortableTimezoneRejectsHostOnlyZone(t *testing.T) {
	if os.Getenv("KATA_ZONE_CHILD") == "1" {
		if _, err := time.LoadLocation("Example/Office"); err != nil {
			t.Fatal(err)
		}
		if PortableTimezone("Example/Office") {
			t.Fatal("host-only zone accepted")
		}
		return
	}

	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(filepath.Join(strings.TrimSpace(string(root)), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var data []byte
	for _, f := range z.File {
		if f.Name == "America/New_York" {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err = io.ReadAll(r)
			r.Close()
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if len(data) == 0 {
		t.Fatal("zone missing")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "Example"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Example", "Office"), data, 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPortableTimezoneRejectsHostOnlyZone$")
	cmd.Env = append(os.Environ(), "ZONEINFO="+dir, "KATA_ZONE_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestPortableTimezoneMatchesZoneinfo(t *testing.T) {
	z, err := zip.OpenReader(filepath.Join(runtime.GOROOT(), "lib", "time", "zoneinfo.zip"))
	if os.IsNotExist(err) {
		t.Skip("zoneinfo.zip unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var names []string
	for _, f := range z.File {
		if f.Name == "UTC" || strings.Contains(f.Name, "/") {
			names = append(names, f.Name)
		}
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, strings.Fields(portableZoneNames)) {
		t.Fatal("portable timezone list differs from zoneinfo.zip")
	}
}
