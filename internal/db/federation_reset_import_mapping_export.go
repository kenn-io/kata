package db

import (
	"fmt"
	"strings"
)

// ImportKindFederationResetImportMapping is the JSONL kind of a saved external
// import mapping waiting for a federation reset replay to finish. Only full
// backups and cutovers carry it.
const ImportKindFederationResetImportMapping = "federation_reset_import_mapping"

// FederationResetImportMappingExport is the portable full-backup form of one
// row of federation_reset_import_mappings. Preserving these rows across a
// mid-reset backup keeps external import mappings intact when replay finishes
// after restore.
type FederationResetImportMappingExport struct {
	ProjectID        int64   `json:"project_id"`
	OwnerProjectID   int64   `json:"owner_project_id"`
	Source           string  `json:"source"`
	ExternalID       string  `json:"external_id"`
	ObjectType       string  `json:"object_type"`
	IssueUID         string  `json:"issue_uid"`
	CommentUID       *string `json:"comment_uid,omitempty"`
	LinkFromUID      *string `json:"link_from_uid,omitempty"`
	LinkToUID        *string `json:"link_to_uid,omitempty"`
	LinkType         *string `json:"link_type,omitempty"`
	Label            *string `json:"label,omitempty"`
	SourceUpdatedAt  *string `json:"source_updated_at,omitempty"`
	ImportedAt       string  `json:"imported_at"`
	ObservedStatus   *string `json:"observed_status,omitempty"`
	ObservedStatusAt *string `json:"observed_status_at,omitempty"`
	PendingEventUID  *string `json:"pending_event_uid,omitempty"`
	RemoteLocator    *string `json:"remote_locator,omitempty"`
	SourceSnapshot   *string `json:"source_snapshot,omitempty"`
}

// ImportKind identifies a saved federation reset import mapping record.
func (*FederationResetImportMappingExport) ImportKind() string {
	return ImportKindFederationResetImportMapping
}

// ValidateFederationResetImportMappingExport checks required fields and
// object-type target fields before writing a backup row.
func ValidateFederationResetImportMappingExport(r FederationResetImportMappingExport) error {
	if r.ProjectID <= 0 {
		return fmt.Errorf("project_id must be positive")
	}
	if r.OwnerProjectID <= 0 {
		return fmt.Errorf("owner_project_id must be positive")
	}
	if strings.TrimSpace(r.Source) == "" {
		return fmt.Errorf("source must not be empty")
	}
	if strings.TrimSpace(r.ExternalID) == "" {
		return fmt.Errorf("external_id must not be empty")
	}
	if strings.TrimSpace(r.IssueUID) == "" {
		return fmt.Errorf("issue_uid must not be empty")
	}
	if strings.TrimSpace(r.ImportedAt) == "" {
		return fmt.Errorf("imported_at must not be empty")
	}
	switch r.ObjectType {
	case "issue":
		return nil
	case "comment":
		if r.CommentUID == nil || strings.TrimSpace(*r.CommentUID) == "" {
			return fmt.Errorf("comment mapping requires comment_uid")
		}
		return nil
	case "link":
		if r.LinkFromUID == nil || strings.TrimSpace(*r.LinkFromUID) == "" ||
			r.LinkToUID == nil || strings.TrimSpace(*r.LinkToUID) == "" ||
			r.LinkType == nil || strings.TrimSpace(*r.LinkType) == "" {
			return fmt.Errorf("link mapping requires link_from_uid, link_to_uid, and link_type")
		}
		return nil
	case "label":
		if r.Label == nil || strings.TrimSpace(*r.Label) == "" {
			return fmt.Errorf("label mapping requires label")
		}
		return nil
	default:
		return fmt.Errorf("unsupported object_type %q", r.ObjectType)
	}
}
