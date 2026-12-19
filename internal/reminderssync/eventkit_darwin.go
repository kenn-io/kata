//go:build darwin && cgo

package reminderssync

/*
#cgo darwin CFLAGS: -fobjc-arc
#cgo darwin LDFLAGS: -framework EventKit -framework Foundation
#include <stddef.h>
#include <stdlib.h>

void *kata_reminders_eventkit_call(const char *action,
	const char *list_id,
	const char *reminder_id,
	const char *title,
	const char *notes,
	int completed,
	size_t *out_len,
	int *error_code);
void kata_reminders_eventkit_free(void *value);
*/
import "C"

import (
	"errors"
	"strings"
	"unicode/utf8"
	"unsafe"
)

const maxNativeResponseBytes = 8 << 20

// nativeCall is the only Go/Objective-C boundary for the direct macOS build.
// It returns the provider payload, rather than the helper's versioned envelope;
// the Go client adds the same validation it uses for the process transport.
func nativeCall(action, listID, reminderID, title, notes string, completed bool) ([]byte, error) {
	for _, value := range []string{action, listID, reminderID, title, notes} {
		if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return nil, errors.New("unsupported")
		}
	}

	cAction := C.CString(action)
	cListID := C.CString(listID)
	cReminderID := C.CString(reminderID)
	cTitle := C.CString(title)
	cNotes := C.CString(notes)
	defer C.free(unsafe.Pointer(cAction))
	defer C.free(unsafe.Pointer(cListID))
	defer C.free(unsafe.Pointer(cReminderID))
	defer C.free(unsafe.Pointer(cTitle))
	defer C.free(unsafe.Pointer(cNotes))

	var outLen C.size_t
	var errorCode C.int
	value := C.kata_reminders_eventkit_call(
		cAction,
		cListID,
		cReminderID,
		cTitle,
		cNotes,
		C.int(boolToInt(completed)),
		&outLen,
		&errorCode,
	)
	if value == nil {
		if errorCode == 0 {
			return nil, nil
		}
		return nil, errors.New(nativeErrorCode(int(errorCode)))
	}
	defer C.kata_reminders_eventkit_free(value)
	if uint64(outLen) > uint64(maxNativeResponseBytes) {
		return nil, errors.New("partial")
	}
	return C.GoBytes(value, C.int(outLen)), nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func nativeErrorCode(code int) string {
	switch code {
	case 1:
		return "permission_denied"
	case 2:
		return "unavailable"
	case 3:
		return "list_not_found"
	case 4:
		return "reminder_not_found"
	case 5:
		return "unsupported"
	case 6:
		return "partial"
	case 7:
		return "write_failed"
	default:
		return "unavailable"
	}
}
