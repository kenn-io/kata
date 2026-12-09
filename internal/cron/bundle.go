package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// BundleLimit bounds the complete encoded portable archive, including metadata.
const BundleLimit = 16 << 20

// RFC3339 lexical checks exclude extensions accepted by time.Parse, such as
// one-digit hours, comma fractions and out-of-range numeric offsets.
var bundleTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)

// Bundle carries independent definitions, without run history or credentials.
// Identities are source provenance; an import must allocate destination IDs.
type Bundle struct {
	Format    string             `json:"format"`
	Version   int                `json:"version"`
	Source    BundleSource       `json:"source"`
	Workflows []BundleDefinition `json:"workflows"`
	Jobs      []BundleDefinition `json:"jobs"`
}

// BundleSource identifies the project and time from which definitions were read.
type BundleSource struct {
	ProjectUID  string `json:"project_uid"`
	ProjectName string `json:"project_name"`
	ExportedAt  string `json:"exported_at"`
}

// BundleDefinition keeps the API document intact, including opaque numbers
// and historical definitions that no longer satisfy current new-write rules.
type BundleDefinition struct {
	UID        string         `json:"uid"`
	Name       string         `json:"name"`
	Definition jsontext.Value `json:"definition"`
}

// DecodeJob reads the API document in a bundle entry. The API can expand a
// historical definition, so the bundle limit applies instead of the stored limit.
func (entry BundleDefinition) DecodeJob() (JobDefinition, error) {
	var job JobDefinition
	err := decode(entry.Definition, &job, BundleLimit)
	return job, err
}

// Validate checks structural documents, provenance, limits and workflow closure.
// Identity is scoped by kind: a workflow and job may share a source UID.
func (b Bundle) Validate() error {
	return b.validate(BundleMaxDefinitions, BundleLimit)
}

// BundleMaxDefinitions bounds workflows plus jobs in one archive.
const BundleMaxDefinitions = 1000

func (b Bundle) validate(maxDefinitions, maxBytes int) error {
	if b.Format != "kata.cron.bundle" || b.Version != 1 {
		return invalid("unsupported bundle format or version")
	}
	if !validUID(b.Source.ProjectUID) || strings.TrimSpace(b.Source.ProjectName) == "" {
		return invalid("invalid bundle source project")
	}
	if _, err := time.Parse(time.RFC3339, b.Source.ExportedAt); err != nil || !bundleTimestamp.MatchString(b.Source.ExportedAt) {
		return invalid("invalid bundle exported_at timestamp")
	}
	if len(b.Workflows)+len(b.Jobs) > maxDefinitions {
		return invalid(fmt.Sprintf("bundle exceeds %d definitions", maxDefinitions))
	}
	workflows := make(map[string]bool, len(b.Workflows))
	for _, group := range []struct {
		kind    string
		entries []BundleDefinition
	}{{"workflow", b.Workflows}, {"job", b.Jobs}} {
		seen := make(map[string]bool, len(group.entries))
		for _, entry := range group.entries {
			if !validUID(entry.UID) || seen[entry.UID] {
				return invalid("invalid or duplicate " + group.kind + " identity")
			}
			seen[entry.UID] = true
			if name := strings.TrimSpace(entry.Name); name == "" || len(name) > 256 {
				return invalid("bundle definition name must be 1-256 bytes")
			}
			if entry.Definition.Kind() != '{' {
				return fmt.Errorf("%s %s: %w", group.kind, entry.UID, invalid("bundle definition must be an object"))
			}
			if group.kind == "workflow" {
				var workflow WorkflowDefinition
				if err := decode(entry.Definition, &workflow, BundleLimit); err != nil {
					return fmt.Errorf("workflow %s: %w", entry.UID, err)
				}
				if workflow.Version != 1 {
					return fmt.Errorf("workflow %s: %w", entry.UID, invalid("unsupported workflow version"))
				}
				workflows[entry.UID] = true
			} else {
				job, err := entry.DecodeJob()
				if err != nil {
					return fmt.Errorf("job %s: %w", entry.UID, err)
				}
				if job.Version != 1 {
					return fmt.Errorf("job %s: %w", entry.UID, invalid("unsupported job version"))
				}
				if ref := job.Action.WorkflowUID; ref != "" && !workflows[ref] {
					return invalid("bundle is missing workflow " + ref)
				}
			}
		}
	}
	encoded, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if len(encoded) > maxBytes {
		return invalid("bundle exceeds size limit")
	}
	return nil
}
