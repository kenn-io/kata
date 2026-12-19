package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

const fileEvidenceTimeout = 15 * time.Second

// FileEvidenceRequest selects a zero-based file-only index within a visible close event.
type FileEvidenceRequest struct {
	ProjectID  int64  `path:"project_id"`
	Ref        string `path:"ref"`
	EventUID   string `query:"event_uid,omitempty"`
	Index      int    `query:"index,omitempty" minimum:"0"`
	Historical bool   `query:"historical,omitempty"`
	Content    bool   `query:"content,omitempty"`
}

// FileEvidenceResponse wraps a retained file reference and its verification result.
type FileEvidenceResponse struct {
	Body FileEvidenceBody
}

// FileEvidenceBody reports the status of a retained file reference against current bytes.
type FileEvidenceBody struct {
	EventUID  string             `json:"event_uid"`
	Index     int                `json:"index"`
	Status    string             `json:"status"`
	Reference db.FileEvidenceRef `json:"reference"`
	Content   []byte             `json:"content,omitzero"`
}

func captureFileEvidence(ctx context.Context, cfg ServerConfig, projectUID string, evidence []db.Evidence) error {
	count := 0
	for _, e := range evidence {
		if e.Type != "file" {
			if e.File != nil {
				return errors.New("file payload requires file type")
			}
			continue
		}
		if e.File == nil {
			return errors.New("file reference is required")
		}
		count++
	}
	if count == 0 {
		return nil
	}
	if count > 16 {
		return errors.New("at most 16 file evidence entries per close")
	}
	sources, err := cfg.FileEvidence.Canonicalized()
	if err != nil {
		return err
	}
	origin := cfg.DB.InstanceUID()
	ctx, cancel := context.WithTimeout(ctx, fileEvidenceTimeout)
	defer cancel()
	for i, e := range evidence {
		if e.Type != "file" {
			continue
		}
		ref, err := captureFileReference(ctx, sources, *e.File, origin, projectUID, db.MaxFileEvidenceBytes)
		if err != nil {
			return err
		}
		evidence[i].File = &ref
	}
	return nil
}

func captureFileReference(ctx context.Context, cfg config.FileEvidenceConfig, ref db.FileEvidenceRef, origin, projectUID string, maxBytes int64) (db.FileEvidenceRef, error) {
	if ctx.Err() != nil {
		return db.FileEvidenceRef{}, errors.New("file evidence unreachable")
	}
	if err := ref.ValidateRequest(); err != nil {
		return db.FileEvidenceRef{}, err
	}
	source, ok := cfg.Sources[ref.Source]
	if !ok {
		return db.FileEvidenceRef{}, errors.New("file evidence source is not configured")
	}
	endpoint := source.ResolverURL
	raw, status := readEvidenceSource(ctx, source, nil, ref, projectUID, false, maxBytes)
	if ctx.Err() != nil {
		return db.FileEvidenceRef{}, errors.New("file evidence unreachable")
	}
	if status != "ok" {
		return db.FileEvidenceRef{}, errors.New("file evidence " + status)
	}
	frozen := db.FreezeFileEvidence(ref, origin, raw, source.SHA256 || ref.CaptureSHA256)
	if endpoint != "" {
		frozen.ResolverID = resolverID(endpoint, projectUID)
	}
	if err := frozen.ValidateRetained(); err != nil {
		return db.FileEvidenceRef{}, err
	}
	return frozen, nil
}

func verifyFileReference(ctx context.Context, cfg config.FileEvidenceConfig, ref db.FileEvidenceRef, origin, projectUID string, historical bool, maxBytes int64) (status string, content []byte) {
	ctx, cancel := context.WithTimeout(ctx, fileEvidenceTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return "unreachable", nil
	}
	if ref.ValidateRetained() != nil {
		return "invalid", nil
	}
	if ref.Origin != origin {
		return "foreign-origin", nil
	}
	validated, err := cfg.Canonicalized()
	if err != nil {
		return "unreachable", nil
	}
	source, ok := validated.Sources[ref.Source]
	if !ok {
		return "unreachable", nil
	}
	raw, readStatus := readEvidenceSource(ctx, source, &ref.ResolverID, ref, projectUID, historical, maxBytes)
	if ctx.Err() != nil {
		return "unreachable", nil
	}
	if readStatus != "ok" {
		return fileReadStatus(readStatus), nil
	}
	if ref.SHA256 == "" {
		return "unverified", raw
	}
	got := db.FreezeFileEvidence(ref, origin, raw, true)
	if got.SHA256 != ref.SHA256 || got.Size == nil || ref.Size == nil || *got.Size != *ref.Size {
		if historical {
			return "history-unavailable", nil
		}
		return "changed", raw
	}
	if historical {
		return "history-verified", raw
	}
	return "unchanged", raw
}

func fileReadStatus(status string) string {
	if status == "grant-denied" {
		return "unreachable"
	}
	return status
}

func readLocalFile(root, name string, maxBytes int64) ([]byte, string) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, "unreachable"
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, localFileStatus(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, "invalid-file"
	}
	f, err := openLocalFile(dir, name)
	if err != nil {
		return nil, localFileStatus(err)
	}
	defer func() { _ = f.Close() }()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return nil, "invalid-file"
	}
	if before.Size() > maxBytes {
		return nil, "too-large"
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, "unreachable"
	}
	after, err := f.Stat()
	if err != nil {
		return nil, "unreachable"
	}
	current, err := dir.Stat(name)
	if err != nil || !os.SameFile(before, current) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || int64(len(raw)) != after.Size() {
		return nil, "changed-during-read"
	}
	if int64(len(raw)) > maxBytes {
		return nil, "too-large"
	}
	return raw, "ok"
}

func localFileStatus(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "missing"
	}
	if isInvalidLocalFileErr(err) {
		return "invalid-file"
	}
	return "unreachable"
}

func closePayloadEvidence(payload string) []db.Evidence {
	var fields struct {
		Evidence jsontext.Value `json:"evidence"`
	}
	if json.Unmarshal([]byte(payload), &fields) != nil || len(fields.Evidence) == 0 || fields.Evidence.Kind() != '[' {
		return nil
	}
	var evidence []db.Evidence
	if json.Unmarshal(fields.Evidence, &evidence) != nil {
		return nil
	}
	return evidence
}

func registerFileEvidenceHandlers(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "readFileEvidence",
		Method:      http.MethodGet,
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/file-evidence",
	}, func(ctx context.Context, in *FileEvidenceRequest) (*FileEvidenceResponse, error) {
		issue, err := activeIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		var event *db.Event
		eventUID := in.EventUID
		if eventUID == "" {
			effective, effectiveErr := effectiveCloseEventForShow(ctx, cfg.DB, issue)
			if effectiveErr != nil {
				return nil, internalAPIError(effectiveErr)
			}
			if effective != nil {
				eventUID = effective.UID
			}
		}
		if eventUID != "" {
			query := db.EventsAfterParams{IssueUID: issue.UID, Types: []string{"issue.closed"}, Limit: 100}
			for {
				events, readErr := cfg.DB.EventsAfter(ctx, query)
				if readErr != nil {
					err = readErr
					break
				}
				for _, e := range events {
					if e.UID == eventUID && e.Type == "issue.closed" && e.IssueUID != nil && *e.IssueUID == issue.UID {
						selected := e
						event = &selected
					}
				}
				if event != nil || len(events) < query.Limit {
					break
				}
				query.AfterID = events[len(events)-1].ID
			}
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		if event != nil && event.ProjectUID != "" && event.ProjectUID != issue.ProjectUID {
			allowed, accessErr := hostAccessAllowsProjectUID(ctx, event.ProjectUID)
			if accessErr != nil {
				return nil, accessErr
			}
			if !allowed {
				event = nil
			}
		}
		canonicalOrigin := ""
		if event != nil {
			canonicalOrigin = event.OriginInstanceUID
			resolved := attachResolvedIssueID(issue, []db.Event{*event})
			event = &resolved[0]
			event, err = scopedMutationEvent(ctx, cfg.DB, event)
			if err != nil {
				return nil, err
			}
		}
		missing := func() (*FileEvidenceResponse, error) {
			return nil, api.NewError(404, "file_evidence_not_found", "file evidence not found on a visible close event", "", nil)
		}
		if event == nil || in.Index < 0 {
			return missing()
		}
		files := []db.FileEvidenceRef{}
		for _, e := range closePayloadEvidence(event.Payload) {
			if e.Type == "file" && e.File != nil {
				files = append(files, *e.File)
			}
		}
		if in.Index >= len(files) {
			return missing()
		}
		ref := files[in.Index]
		if ref.ResolverID != "" && insecureReadonlyRequest(ctx) {
			return nil, api.NewError(403, "file_evidence_forbidden", "anonymous clients cannot read remote file evidence", "", nil)
		}
		status := "invalid"
		var content []byte
		if ref.Origin == canonicalOrigin {
			status, content = verifyFileReference(ctx, cfg.FileEvidence, ref, cfg.DB.InstanceUID(), issue.ProjectUID, in.Historical, db.MaxFileEvidenceBytes)
		}
		if !in.Content {
			content = nil
		}
		return &FileEvidenceResponse{Body: FileEvidenceBody{
			EventUID:  event.UID,
			Index:     in.Index,
			Status:    status,
			Reference: ref,
			Content:   content,
		}}, nil
	})
}

func effectiveCloseEventForShow(ctx context.Context, store db.Storage, issue db.Issue) (*db.Event, error) {
	if issue.Status != "closed" {
		return nil, nil
	}
	return effectiveIssueCloseEvent(ctx, store, issue)
}
