//go:build darwin && cgo

package reminderssync

import (
	"debug/macho"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// This intentionally exercises only input rejection. It never constructs an
// EKEventStore, requests TCC access, or reads a personal Reminders account.
func TestNativeCallRejectsUnsupportedActionWithoutAccess(t *testing.T) {
	_, err := nativeCall("not-an-action", "", "", "", "", false)
	require.EqualError(t, err, "unsupported")
}

func TestNativeMachOLinksEventKitAndEmbedsInfoPlist(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	binary, err := macho.Open(executable)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, binary.Close()) })

	libraries, err := binary.ImportedLibraries()
	require.NoError(t, err)
	require.Contains(t, strings.Join(libraries, "\n"), "EventKit")

	plistSection := binary.Section("__info_plist")
	require.NotNil(t, plistSection)
	plist, err := plistSection.Data()
	require.NoError(t, err)
	plistText := string(plist)
	require.Contains(t, plistText, "NSRemindersUsageDescription")
	require.Contains(t, plistText, "NSRemindersFullAccessUsageDescription")
	require.Contains(t, plistText, "CFBundleIdentifier</key><string>io.kenn.kata.reminders</string>")
	require.Contains(t, plistText, "CFBundleName</key><string>Kata</string>")
}

func TestNativeSerializationFixture(t *testing.T) {
	packageDir, err := os.Getwd()
	require.NoError(t, err)
	tmpDir := t.TempDir()
	fixture := filepath.Join(packageDir, "testdata", "eventkit_serialization_fixture.m")
	executable := filepath.Join(tmpDir, "eventkit-serialization-fixture")
	//nolint:gosec // G204: fixed repository fixture and output under t.TempDir.
	compile := exec.CommandContext(t.Context(), "/usr/bin/xcrun", "clang", "-fobjc-arc", fixture,
		"-framework", "EventKit", "-framework", "Foundation", "-o", executable)
	compile.Dir = tmpDir
	compiled, err := compile.CombinedOutput()
	require.NoErrorf(t, err, "fixture compiler output: %s", compiled)

	run := exec.CommandContext(t.Context(), executable) //nolint:gosec // G204: only the fixture just built under t.TempDir.
	output, err := run.CombinedOutput()
	require.NoErrorf(t, err, "fixture output: %s", output)
	var result struct {
		Snapshot     Snapshot `json:"snapshot"`
		Get          Reminder `json:"get"`
		Set          Reminder `json:"set"`
		NegativeCode int      `json:"negative_code"`
	}
	require.NoError(t, json.Unmarshal(output, &result))
	require.True(t, result.Snapshot.Complete)
	require.Equal(t, "fixture-list", result.Snapshot.List.ID)
	require.Len(t, result.Snapshot.Reminders, 1)
	require.Equal(t, "fixture-reminder", result.Get.ID)
	require.Equal(t, "fixture-list", result.Get.ListID)
	require.NotNil(t, result.Get.DueAt)
	require.NotNil(t, result.Get.StartAt)
	require.True(t, result.Get.IsRecurring)
	body, _ := reminderBody(Config{ListID: result.Get.ListID}, result.Get)
	require.Contains(t, body, "every 2 weeks")
	require.False(t, result.Get.Completed)
	require.True(t, result.Set.Completed)
	require.Equal(t, 4, result.NegativeCode)
}
