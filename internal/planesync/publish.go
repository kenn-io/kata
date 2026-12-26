package planesync

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/util"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type planePublishSession struct {
	session *clientSession
	config  Config
}
type planeCreatePayload struct {
	Name            string `json:"name"`
	DescriptionHTML string `json:"description_html"`
	State           string `json:"state"`
}

// publishMarkdown treats raw HTML as ordinary text, which the renderer escapes.
// Goldmark's own parser recognizes it and its renderer then omits it, so text
// such as <ref> or Vec<String> would be lost.
var publishMarkdown = goldmark.New(goldmark.WithParser(parser.NewParser(
	parser.WithBlockParsers(without(parser.DefaultBlockParsers(), parser.NewHTMLBlockParser())...),
	parser.WithInlineParsers(without(parser.DefaultInlineParsers(), parser.NewRawHTMLParser())...),
	parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
)))

func without(parsers []util.PrioritizedValue, omit any) []util.PrioritizedValue {
	return slices.DeleteFunc(parsers, func(p util.PrioritizedValue) bool { return p.Value == omit })
}

// OpenPublish captures a provider session for the configured source.
func (a *Adapter) OpenPublish(ctx context.Context, b db.IssueSyncBinding) (issuesync.PublishSession, error) {
	if a.fetcher == nil {
		return nil, fmt.Errorf("plane publishing requires a fetcher")
	}
	cfg, err := DecodeConfig(b.Config)
	if err != nil {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	if b.Provider != "plane" || b.SourceKey != cfg.SourceKey() || b.RemoteID != cfg.RemoteID() {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	raw, err := a.fetcher.ForRun(ctx, cfg)
	if err != nil {
		return nil, err
	}
	session, ok := raw.(*clientSession)
	if !ok {
		return nil, fmt.Errorf("plane session does not support publishing")
	}
	return &planePublishSession{session: session, config: cfg}, nil
}
func (s *planePublishSession) Create(ctx context.Context, issue db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
	var zero db.IssuePublicationRemote
	invalid := issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid)
	if strings.TrimSpace(issue.Title) == "" || !issuesync.PublishableText(issue.Title, math.MaxInt) || utf8.RuneCountInString(issue.Title) > 255 || !issuesync.PublishableText(issue.Body, math.MaxInt) {
		return zero, invalid
	}
	var body bytes.Buffer
	if err := publishMarkdown.Convert([]byte(issue.Body), &body); err != nil {
		return zero, err
	}
	payload := planeCreatePayload{Name: issue.Title, DescriptionHTML: body.String()}
	if !issuesync.PublishableText(payload.DescriptionHTML, maxDescriptionBytes) {
		return zero, invalid
	}
	if _, err := s.session.Project(ctx, s.config); err != nil {
		return zero, err
	}
	states, err := s.session.States(ctx, s.config)
	if err != nil {
		return zero, err
	}
	schema, err := resolveStatusSchema(states)
	if err != nil {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationSchemaInvalid)
	}
	if payload.State, err = schema.target(s.config, "open"); err != nil {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationOpenTargetRequired)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return zero, err
	}
	response, err := s.session.mutate(ctx, http.MethodPost, s.session.path()+"work-items/", encoded, func() error { return admit(ctx) })
	if err != nil {
		return zero, issuesync.RejectedCreate(err)
	}
	var identity struct {
		ID      string `json:"id"`
		Project string `json:"project"`
	}
	if json.Unmarshal(response, &identity) != nil {
		return zero, fmt.Errorf("invalid Plane creation response")
	}
	id, idErr := CanonicalID(identity.ID)
	project, projectErr := CanonicalID(identity.Project)
	if idErr != nil || projectErr != nil || project != s.config.ProjectID {
		return zero, fmt.Errorf("plane creation response belongs to a different project")
	}
	remote := db.IssuePublicationRemote{ExternalID: "work-item:" + id}
	observed, err := s.ReadCreated(ctx, remote)
	if err != nil {
		return remote, err
	}
	return observed, nil
}
func (s *planePublishSession) ReadCreated(ctx context.Context, identity db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	var zero db.IssuePublicationRemote
	id, err := CanonicalID(strings.TrimPrefix(identity.ExternalID, "work-item:"))
	if err != nil {
		return zero, fmt.Errorf("plane adoption requires a work item UUID")
	}
	obs, err := s.session.ReadStatus(ctx, s.config, id)
	if err != nil {
		return zero, err
	}
	remote := db.IssuePublicationRemote{ExternalID: "work-item:" + id, Status: obs.Status, RawStatus: obs.RawStatus, ClosedReason: obs.ClosedReason, Version: obs.Version, SourceUpdatedAt: &obs.Version}
	remote.URL = s.config.WebOrigin + "/" + s.config.Workspace + "/projects/" + s.config.ProjectID + "/issues/" + id + "/"
	return remote, nil
}

var _ issuesync.PublishAdapter = (*Adapter)(nil)
var _ issuesync.PublishSession = (*planePublishSession)(nil)
