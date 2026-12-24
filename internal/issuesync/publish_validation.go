package issuesync

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// PublicationValidation identifies a locally established, safe publication
// failure. Messages and remedies come only from the catalog below.
type PublicationValidation string

const (
	// PublicationBindingInvalid means local binding configuration cannot be decoded.
	PublicationBindingInvalid PublicationValidation = "publication_binding_invalid"
	// PublicationTwentyRequiredField means task creation needs an unsupported field.
	PublicationTwentyRequiredField PublicationValidation = "publication_twenty_required_field"
	// PublicationGitHubAdoptionInvalid means GitHub needs a repository issue number.
	PublicationGitHubAdoptionInvalid PublicationValidation = "publication_github_adoption_invalid"
	// PublicationAdoptionIDInvalid means the provider needs a different form of task ID.
	PublicationAdoptionIDInvalid PublicationValidation = "publication_adoption_id_invalid"
	// PublicationContentInvalid means content requires valid UTF-8, no NULs, and bounded title and body.
	PublicationContentInvalid PublicationValidation = "publication_content_invalid"
	// PublicationDestinationUnavailable means the destination is unavailable or mismatched.
	PublicationDestinationUnavailable PublicationValidation = "publication_destination_unavailable"
	// PublicationWritePermissionRequired means the destination explicitly lacks write permission.
	PublicationWritePermissionRequired PublicationValidation = "publication_write_permission_required"
	// PublicationOpenTargetRequired means the destination has no valid initial open status.
	PublicationOpenTargetRequired PublicationValidation = "publication_open_target_required"
	// PublicationSchemaInvalid means the live destination schema no longer supports the binding.
	PublicationSchemaInvalid PublicationValidation = "publication_schema_invalid"
)

type publicationValidationError struct{ reason PublicationValidation }

// PublishableText reports whether a title or body is valid UTF-8 without NUL
// bytes and within maxBytes.
func PublishableText(text string, maxBytes int) bool {
	return utf8.ValidString(text) && !strings.ContainsRune(text, 0) && len(text) <= maxBytes
}

// NewPublicationValidationError accepts only catalog identifiers, never provider
// diagnostics, field names, credentials, or issue content.
func NewPublicationValidationError(reason PublicationValidation) error {
	return &publicationValidationError{reason: reason}
}

func (e *publicationValidationError) Error() string {
	message, _, ok := publicationValidationDetails(string(e.reason), "")
	if !ok {
		return "publication validation failed"
	}
	return message
}

// publicationValidationDetails selects the provider's own remedy where one code
// covers a failure whose limits or fix differ by provider.
func publicationValidationDetails(code, provider string) (message, hint string, ok bool) {
	switch PublicationValidation(code) {
	case PublicationBindingInvalid:
		return "Invalid sync settings.", "Check the daemon provider origin and credential account, then run sync enable with valid source and status settings and retry.", true
	case PublicationTwentyRequiredField:
		return "Twenty requires an additional task field before publication.", "Make the additional required task field optional or give it a default in Twenty, then retry.", true
	case PublicationGitHubAdoptionInvalid, PublicationAdoptionIDInvalid:
		return adoptionIDDetails(PublicationValidation(code), provider)
	case PublicationContentInvalid:
		message = "Publication content is invalid or exceeds its limits."
		switch provider {
		case "github":
			return message, "Use valid UTF-8, a nonempty title of at most 256 characters, and a body of at most 65536 characters, then retry.", true
		case "linear":
			return message, "Use valid UTF-8 without NUL characters, a nonempty title, and a description of at most 1 MiB, then retry.", true
		case "plane":
			return message, "Use valid UTF-8 without NUL characters, a nonempty title of at most 255 characters, and a body whose escaped HTML fits 1 MiB, then retry.", true
		case "notion":
			return message, "Use valid UTF-8, a nonempty title of at most 200000 characters, and shorten the title or body until the serialized request fits 500 KiB, then retry.", true
		}
		return message, "Use valid UTF-8 without NUL characters, a nonempty title, and a title and body of at most 1 MiB each, then retry.", true
	case PublicationDestinationUnavailable:
		return "The destination is unavailable or does not match the binding.", "Restore an active destination with creation enabled, or re-enable sync against the intended source, then retry.", true
	case PublicationWritePermissionRequired:
		return "The publication destination requires write permission.", "Grant the daemon credential create/write access to the selected project, then retry.", true
	case PublicationOpenTargetRequired:
		if provider == "notion" {
			return "Choose an open Notion status.", "Re-enable Notion sync with workflow groups and --todo-group; use --open-status to select the initial status when needed.", true
		}
		return "No valid open status is configured.", "Add an open status to the destination workflow or update the binding's open status selection, then retry.", true
	case PublicationSchemaInvalid:
		return "The destination’s fields or statuses don’t match your sync settings.", "Restore the destination's required fields and statuses or re-enable sync with current field and status mappings, then retry.", true
	default:
		return "", "", false
	}
}

// adoptionIDDetails names the ID a provider takes for an existing task.
func adoptionIDDetails(code PublicationValidation, provider string) (message, hint string, ok bool) {
	if code == PublicationGitHubAdoptionInvalid {
		provider = "github"
	}
	switch provider {
	case "github":
		return "GitHub requires a repository issue number.", "Use the issue number from the bound repository, then retry.", true
	case "linear":
		return "Linear requires an issue UUID.", "Use the UUID of an issue in the bound team, then retry.", true
	case "notion":
		return "Notion requires a page ID.", "Use the ID of a page in the bound data source, then retry.", true
	case "plane":
		return "Plane requires a work item UUID.", "Use the UUID of a work item in the bound project, then retry.", true
	case "twenty":
		return "Twenty requires a task UUID.", "Use the UUID of a task in the bound workspace, then retry.", true
	default:
		return "The task ID is invalid.", "Use the provider's ID for the task, then retry.", true
	}
}

// ValidationDetails returns only allowlisted local validation text.
func (e *PublishError) ValidationDetails() (message, hint string, ok bool) {
	return publicationValidationDetails(e.Code, e.Provider)
}

func publicationValidationCode(err error, fallback string) string {
	if validation, ok := errors.AsType[*publicationValidationError](err); ok {
		code := string(validation.reason)
		if _, _, known := publicationValidationDetails(code, ""); known {
			return code
		}
	}
	return fallback
}

// DefinitiveCreateError identifies a provider rejection that guarantees no object was created.
type DefinitiveCreateError struct{ Cause error }

func (e *DefinitiveCreateError) Error() string { return e.Cause.Error() }
func (e *DefinitiveCreateError) Unwrap() error { return e.Cause }
