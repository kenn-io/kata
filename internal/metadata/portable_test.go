package metadata

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

func goRoot(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "go", "env", "GOROOT").Output()
	return strings.TrimSpace(string(out)), err
}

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

	root, err := goRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(filepath.Join(root, "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	var data []byte
	for _, f := range z.File {
		if f.Name == "America/New_York" {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err = io.ReadAll(r)
			_ = r.Close()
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
	if err := os.MkdirAll(filepath.Join(dir, "Example"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Example", "Office"), data, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPortableTimezoneRejectsHostOnlyZone$") //nolint:gosec // Re-executes this test binary.
	cmd.Env = append(os.Environ(), "ZONEINFO="+dir, "KATA_ZONE_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestPortableTimezoneMatchesZoneinfo(t *testing.T) {
	root, err := goRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(filepath.Join(root, "lib", "time", "zoneinfo.zip"))
	if os.IsNotExist(err) {
		t.Skip("zoneinfo.zip unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = z.Close() }()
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
