// Package mcpserver exposes Kata issue operations through MCP.
package mcpserver

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/brief"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/mcpicon"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/searchhint"
	"go.kenn.io/kata/internal/storageadmin"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/transcript"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const catalogTTL = 5 * time.Minute

const (
	toolCallsPerSecond  = 20
	toolCallBurst       = 20
	toolCallConcurrency = 8
)

// ToolAdmission bounds tool-call rate and concurrency. Share one between the
// servers of a process so two protocol paths cannot double the limits.
type ToolAdmission struct {
	limiter    *rate.Limiter
	concurrent chan struct{}
}

// NewToolAdmission creates the default process-wide tool-call limits.
func NewToolAdmission() *ToolAdmission {
	return newToolAdmission(toolCallsPerSecond, toolCallBurst, toolCallConcurrency)
}

func newToolAdmission(perSecond rate.Limit, burst, concurrency int) *ToolAdmission {
	return &ToolAdmission{limiter: rate.NewLimiter(perSecond, burst), concurrent: make(chan struct{}, concurrency)}
}

// Options fixes the Kata daemon scope and actor for one MCP process.
type Options struct {
	TranscriptConfig  config.CloseTranscriptConfig
	TranscriptDefault *transcript.Transcript
	// Events registers the MCP Events methods, which forward to the daemon. Set
	// it for stdio and the 2026-07-28 HTTP server only; the legacy-session
	// server must not serve Events.
	Events bool
	// Admission is shared across servers of one process; nil creates its own.
	Admission *ToolAdmission
	// LoadedSections shares selected section IDs across servers; nil keeps selections local.
	LoadedSections    *LoadedSections
	Client            *kataclient.Client
	LongRunningClient *kataclient.Client
	Scope             *Scope
	ProjectID         int64
	ProjectName       string
	Teammate          string
	Actor             string
	Version           string
	StorageAdmin      *storageadmin.Admin
	EnableTokenAdmin  bool

	// ResolveCreateProject resolves the local repository for issue creation.
	ResolveCreateProject func(context.Context) (int64, error)
	// StartupSections preloads section IDs; empty keeps the loader-only catalog.
	StartupSections []string
	// ServeStartup lists kata_close and kata_projects at startup, plus
	// kata_project_create in daemon-wide scope, for clients that keep the first list.
	ServeStartup bool
	// ObserveToolCall must return immediately; nil disables activity reporting.
	ObserveToolCall func()
}

// New creates a scoped MCP server with optional native webhook Events.
func New(options Options) (*sdkmcp.Server, error) {
	if options.Client == nil {
		return nil, errors.New("kata API client is required")
	}
	if options.LongRunningClient == nil {
		options.LongRunningClient = options.Client
	}
	if options.Scope == nil {
		scope, err := NewBoundScope(ProjectIdentity{ID: options.ProjectID, Name: options.ProjectName})
		if err != nil {
			return nil, err
		}
		options.Scope = scope
	}

	if options.Scope.Mode() != ScopeAll {
		refs := make([]string, 0, len(options.Scope.projects))
		for _, project := range options.Scope.projects {
			ref := project.UID
			if ref == "" {
				ref = fmt.Sprintf("id:%d", project.ID)
			}
			refs = append(refs, ref)
		}
		var err error
		options.Client, err = options.Client.WithProjectScope(refs)
		if err != nil {
			return nil, err
		}
		options.LongRunningClient, err = options.LongRunningClient.WithProjectScope(refs)
		if err != nil {
			return nil, err
		}
	}
	if options.Scope.Mode() == ScopeBound {
		projects, err := options.Scope.Projects(context.Background(), nil, false)
		if err != nil {
			return nil, err
		}
		options.ProjectID = projects[0].ID
		options.ProjectName = projects[0].Name
	}
	if err := teammate.Validate(options.Teammate); err != nil {
		return nil, err
	}
	if strings.TrimSpace(options.Actor) == "" {
		return nil, errors.New("kata actor is required")
	}
	if strings.TrimSpace(options.Version) == "" {
		return nil, errors.New("kata server version is required")
	}

	scopeDescription := "startup project scope"
	if options.Scope.Mode() == ScopeBound {
		scopeDescription = "project " + options.ProjectName
	}
	server := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:        "kata",
		Title:       "Kata issue tracker",
		Description: "Scoped Kata data and administration tools for coding agents.",
		Version:     options.Version,
		WebsiteURL:  "https://katatracker.com",
		Icons: []sdkmcp.Icon{{
			Source: mcpicon.Source(), MIMEType: "image/png", Sizes: []string{"256x256"},
		}},
	}, &sdkmcp.ServerOptions{
		Instructions: "Use returned web_url values when linking to issues. Use Kata to search before creating work, claim actionable issues with ttl_seconds and renew before expiry by claiming again without if_unowned, comment with findings, and close only with evidence. All tools are fixed to " + scopeDescription + " and actor " + options.Actor + `. Call kata_skills with {"name":"workflow"} before your first write; call it with no arguments to list the other guides.`,
		Capabilities: &sdkmcp.ServerCapabilities{
			Tools: &sdkmcp.ToolCapabilities{ListChanged: true},
		},
	})
	if options.Admission == nil {
		options.Admission = NewToolAdmission()
	}
	server.AddReceivingMiddleware(toolAdmissionMiddleware(
		options.Admission.limiter,
		options.Admission.concurrent,
		options.ObserveToolCall,
	))
	server.AddReceivingMiddleware(cacheHintsMiddleware)
	server.AddReceivingMiddleware(projectSchemaMiddleware(options))
	if options.Events {
		if err := registerNativeEvents(server, options.Client, options.LongRunningClient, options.Scope); err != nil {
			return nil, err
		}
	}
	if err := registerSectionLoaders(server, options); err != nil {
		return nil, err
	}
	registerSkillsTool(server)
	registerToolSearch(server, options)
	return server, nil
}

// These tools can operate across the startup scope without a project argument.
var optionalProjectTools = []string{
	"kata_search", "kata_list", "kata_ready", "kata_next", "kata_labels",
	"kata_digest", "kata_events", "kata_inbox", "kata_projects", "kata_storage_export",
	"kata_cron_jobs", "kata_cron_runs", "kata_cron_new_uid",
}

func projectSchemaMiddleware(options Options) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
			result, err := next(ctx, method, request)
			if err != nil || options.Scope.Mode() == ScopeBound {
				return result, err
			}
			listed, ok := result.(*sdkmcp.ListToolsResult)
			if !ok {
				return result, nil
			}
			copyResult := *listed
			copyResult.Tools = slices.Clone(listed.Tools)
			for i, tool := range listed.Tools {
				schema, ok := tool.InputSchema.(*jsonschema.Schema)
				if !ok || schema.Properties["project"] == nil || slices.Contains(optionalProjectTools, tool.Name) || slices.Contains(schema.Required, "project") || (tool.Name == "kata_create" && options.ResolveCreateProject != nil) {
					continue
				}
				copyTool := *tool
				copySchema := *schema
				if tool.Name == "kata_audit_closes" {
					// A qualified issue selects its project within the startup scope.
					copySchema.If = &jsonschema.Schema{
						Required:   []string{"issue"},
						Properties: map[string]*jsonschema.Schema{"issue": {Pattern: `^.+#.+$`}},
					}
					copySchema.Else = &jsonschema.Schema{Required: []string{"project"}}
				} else {
					copySchema.Required = append(slices.Clone(schema.Required), "project")
				}
				copyTool.InputSchema = &copySchema
				copyResult.Tools[i] = &copyTool
			}
			return &copyResult, nil
		}
	}
}

func publicToolName(name string) string {
	if suffix, ok := strings.CutPrefix(name, "kata."); ok {
		return "kata_" + suffix
	}
	return name
}

func internalToolName(name string) string {
	if suffix, ok := strings.CutPrefix(name, "kata_"); ok {
		return "kata." + suffix
	}
	return name
}

func toolAdmissionMiddleware(limiter *rate.Limiter, concurrent chan struct{}, observe func()) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
			if method != "tools/call" {
				return next(ctx, method, request)
			}
			select {
			case concurrent <- struct{}{}:
				defer func() { <-concurrent }()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if err := limiter.Wait(ctx); err != nil {
				return nil, err
			}
			if observe != nil {
				observe()
			}
			return next(ctx, method, request)
		}
	}
}

func cacheHintsMiddleware(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
		result, err := next(ctx, method, request)
		if err != nil {
			return nil, err
		}
		switch result := result.(type) {
		case *sdkmcp.DiscoverResult:
			result.TTLMs = int(catalogTTL.Milliseconds())
			result.CacheScope = "private"
		case *sdkmcp.ListToolsResult:
			result.TTLMs = int(catalogTTL.Milliseconds())
			result.CacheScope = "private"
		}
		return result, nil
	}
}

func registerIssueDiscoveryTools(server *sdkmcp.Server, handlers toolHandlers) {
	read := toolHints(true, false, false)
	searchRead := toolHints(true, false, true)
	addTool(server, "kata.graph", "Issue graph", "Read the bounded reachable relationship graph for one issue.", read, handlers.graph)
	addTool(server, "kata.labels", "List labels", "List labels already used in the selected project scope with issue counts.", read, handlers.labels)
	addTool(server, "kata.list", "List issues", "List compact issue summaries in the selected project scope with bounded filters.", read, handlers.list)
	addTool(server, "kata.next", "Next issue", "Select the highest-priority ready issue without claiming it. Use kata_claim_next to select and claim atomically.", read, handlers.next)
	addTool(server, "kata.ready", "List ready issues", "List open issues with no open blocking predecessor in the selected project scope.", read, handlers.ready)
	addTool(server, "kata.search", "Search issues", "Search titles, bodies, comments, and close messages before creating duplicate work. Lexical results contain every query word, so use one or two distinctive words. Set all=true with mode=lexical for oldest-first pages across projects.", searchRead, handlers.search)
	addTool(server, "kata.brief", "Brief issue", "Read an issue with parent, blockers, related issues and handoff guidance.", read, handlers.brief)
	addTool(server, "kata.show", "Show issue", "Read one issue with its body, metadata, relationships, and a bounded comment history.", read, handlers.show)
}

func registerIssueMutationTools(server *sdkmcp.Server, handlers toolHandlers) {
	additive := toolHints(false, false, false)
	mutating := toolHints(false, true, false)
	addContributionTool(server, handlers, "kata.checklist", "Edit checklist item", "Add, mark done or undone, rename, or remove one step inside an issue. Use item IDs from kata_show. Each add creates a new ID. On revision conflict, review the issue before retrying.", nonIdempotent(toolHints(false, true, false)), handlers.checklist)
	addContributionTool(server, handlers, "kata.claim", "Claim issue", "Claim an issue for the bound actor. Without force the call fails when another owner already holds it; force replaces that owner. Pass ttl_seconds to expire the claim, and renew it before expiry by claiming again with ttl_seconds, without if_unowned.", mutating, handlers.claim)
	addContributionTool(server, handlers, "kata.claim_next", "Claim next ready issue", "Atomically select and claim the highest-priority ready unowned issue for the bound actor. Requires ttl_seconds (60-86400). Pass idempotency_key so retries return the same issue; without it, calling again can claim another issue. Start work only when held is true.", nonIdempotent(toolHints(false, false, false)), handlers.claimNext)
	addTool(server, "kata.comment", "Add comment", "Append a finding a later reader needs using a required idempotency key. Keep live status in work.attention_msg.", additive, handlers.comment)
	addTool(server, "kata.create", "Create issue", "Create project work after searching for duplicates. A stable idempotency key is required.", additive, handlers.create)
	addContributionTool(server, handlers, "kata.edit", "Edit issue", "Edit issue fields, ownership, priority, and relationship deltas atomically.", mutating, handlers.edit)
	addContributionTool(server, handlers, "kata.edit_comment", "Edit comment", "Replace one comment body as the startup actor. Use it to correct your own comment.", mutating, handlers.editComment)
	addContributionTool(server, handlers, "kata.move", "Move issue", "Move an issue and its active descendants to another in-scope project while preserving UIDs and relationships. Pass single to move one issue or dry_run to preview.", mutating, handlers.move)
	addContributionTool(server, handlers, "kata.set_deadline", "Set deadline", "Set or clear an issue deadline. Dates and local date-times accept [IANA/Zone]; otherwise Kata uses the issue timezone, daemon timezone, or UTC when resolving it. UTC instants end in Z.", mutating, handlers.setDeadline)
	addContributionTool(server, handlers, "kata.set_label", "Set label presence", "Ensure that a label is present or absent on an issue.", mutating, handlers.setLabel)
	addContributionTool(server, handlers, "kata.set_metadata", "Patch metadata", "Patch issue metadata; JSON null removes a key. An optional revision makes the write conditional.", mutating, handlers.setMetadata)
	addContributionTool(server, handlers, "kata.set_schedule", "Set schedule", "Set or clear an issue schedule gate. Dates and local date-times accept [IANA/Zone]; otherwise Kata uses the issue timezone, daemon timezone, or UTC when resolving it. UTC instants end in Z.", mutating, handlers.setSchedule)
}

func registerIssueLifecycleTools(server *sdkmcp.Server, handlers toolHandlers) {
	read := toolHints(true, false, false)
	additive := toolHints(false, false, false)
	mutating := toolHints(false, true, false)
	addTool(server, "kata.file_evidence", "Read file evidence", "Retrieve or verify bytes referenced by a visible close event. Select a zero-based file-only index.", read, handlers.fileEvidence)
	addTool(server, "kata.audit_closes", "Audit closes", "List closes and recorded session details. Filter by issue or session with daemon API "+api.AuditClosesFiltersAPIVersion+" or newer.", read, handlers.auditCloses)
	registerCloseTool(server, handlers)
	addContributionTool(server, handlers, "kata.delete", "Delete issue", "Soft-delete an issue after exact confirmation.", mutating, handlers.deleteIssue)
	addTool(server, "kata.purge", "Purge issue", "Irreversibly purge a soft-deleted issue after exact confirmation.", mutating, handlers.purgeIssue)
	addContributionTool(server, handlers, "kata.reopen", "Reopen issue", "Reopen a closed issue when new work is required.", mutating, handlers.reopen)
	addContributionTool(server, handlers, "kata.restore", "Restore issue", "Restore a soft-deleted issue.", additive, handlers.restoreIssue)
	addTool(server, "kata.wait", "Wait for issues", "Wait up to 300 seconds for status, delegated work.attention, or an exact recipient's notification change after the first poll. until modes also finish on closure; requests are never consumed. Use any to match one issue; status waits collect a snapshot or return at the deadline.", read, handlers.wait)
}

// TranscriptOverrideInput supplies optional per-call session provenance.
type TranscriptOverrideInput struct {
	Transcript *TranscriptInput `json:"transcript,omitempty" jsonschema:"Optional agent session provenance"`
}

// TranscriptInput names an agent session.
type TranscriptInput struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
}

func (in TranscriptOverrideInput) transcriptOverride() *transcript.Transcript {
	if in.Transcript == nil {
		return nil
	}
	return &transcript.Transcript{Agent: in.Transcript.Agent, SessionID: in.Transcript.SessionID}
}

// contributionInput marks MCP tool inputs that accept an optional per-call
// teammate display contribution override.
type contributionInput interface {
	teammateOverride() *string
}

// ContributionInput adds the optional per-call teammate display contribution
// override to native issue mutation tool inputs.
type ContributionInput struct {
	Teammate *string `json:"teammate,omitempty" jsonschema:"Display contribution; empty suppresses the startup default"`
}

func (in ContributionInput) teammateOverride() *string { return in.Teammate }

func addContributionTool[In contributionInput, Out any](
	server *sdkmcp.Server,
	handlers toolHandlers,
	name string,
	title string,
	description string,
	annotations *sdkmcp.ToolAnnotations,
	handler sdkmcp.ToolHandlerFor[In, Out],
) {
	addTool(server, name, title, description, annotations, func(ctx context.Context, req *sdkmcp.CallToolRequest, in In) (*sdkmcp.CallToolResult, Out, error) {
		var err error
		ctx, err = handlers.contributionContext(ctx, in.teammateOverride())
		if err != nil {
			var zero Out
			return nil, zero, err
		}
		if input, ok := any(in).(interface{ transcriptOverride() *transcript.Transcript }); ok {
			ref := input.transcriptOverride()
			if ref == nil {
				ref = handlers.options.TranscriptDefault
			}
			cfg := handlers.options.TranscriptConfig
			ctx = selection.WithTranscriptPolicy(ctx, func(project string) string { return transcript.Encode(cfg.EventStamp(ref, project)) })
		}
		return handler(ctx, req, in)
	})
}

func registerCloseTool(server *sdkmcp.Server, handlers toolHandlers) {
	addContributionTool(server, handlers, "kata.close", "Close issue", "Close a completed issue with a reason, substantive message, and typed evidence. Work whose PR is open and not merged is not complete. Cite an independently confirmed claim with confirmed on done, or an independently refuted claim with refuted on wontfix, duplicate, or superseded; verify.required=true requires confirmed on done.", toolHints(false, true, false), handlers.close)
}

func addTool[In, Out any](
	server *sdkmcp.Server,
	name string,
	title string,
	description string,
	annotations *sdkmcp.ToolAnnotations,
	handler sdkmcp.ToolHandlerFor[In, Out],
) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:         publicToolName(name),
		Title:        title,
		Description:  description,
		Annotations:  annotations,
		InputSchema:  inputSchemaFor[In](name),
		OutputSchema: schemaFor[Out](),
	}, handler)
}

func schemaFor[T any]() *jsonschema.Schema {
	// Raw cron definitions and bundles are JSON objects, rather than byte arrays.
	schema, err := jsonschema.ForType(reflect.TypeFor[T](), &jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[jsontext.Value](): {Type: "object"},
		},
	})
	if err != nil {
		panic(fmt.Errorf("infer MCP schema for %T: %w", *new(T), err))
	}
	schema.Schema = "https://json-schema.org/draft/2020-12/schema"
	return schema
}

func inputSchemaFor[T any](toolName string) *jsonschema.Schema {
	schema := schemaFor[T]()
	property := func(name string) *jsonschema.Schema {
		return schema.Properties[name]
	}
	setStringBounds := func(name string, minimum, maximum int) {
		if field := property(name); field != nil {
			field.MinLength = &minimum
			if maximum > 0 {
				field.MaxLength = &maximum
			}
		}
	}
	setNumberBounds := func(name string, minimum, maximum float64) {
		if field := property(name); field != nil {
			field.Minimum = &minimum
			field.Maximum = &maximum
		}
	}
	setEnum := func(name string, values ...any) {
		if field := property(name); field != nil {
			field.Enum = values
		}
	}
	// Root oneOf/allOf/anyOf make Claude Code drop the tool, so root rules use
	// only not and if/then/else.
	var forbidden []*jsonschema.Schema
	forbidTogether := func(names ...string) {
		forbidden = append(forbidden, &jsonschema.Schema{Required: names})
	}
	forbidTrueWith := func(booleanName, otherName string) {
		trueValue := any(true)
		forbidden = append(forbidden, &jsonschema.Schema{
			Required: []string{booleanName, otherName},
			Properties: map[string]*jsonschema.Schema{
				booleanName: {Const: &trueValue},
			},
		})
	}
	setCondition := func(condition *jsonschema.Schema) {
		schema.If, schema.Then, schema.Else = condition.If, condition.Then, condition.Else
	}

	switch toolName {
	case "kata.search_tools":
		setStringBounds("query", 1, toolSearchQueryBytes)
		setNumberBounds("limit", 1, toolSearchMaxResults)
		property("limit").Type = "integer"
		property("limit").Types = nil
	case "kata.skills":
		setStringBounds("name", 0, 64)
		property("name").Description = "Guide name: " + strings.Join(SkillGuides(), ", ") + "; omit to list the guides"
	case "kata.connectors":
		setStringBounds("instance", 1, 128)
	case "kata.connector_fields":
		setStringBounds("instance", 1, 128)
	case "kata.cron_run_observe":
		restrictCronSessionSchema(schema)
	case "kata.connector_field_map":
		setStringBounds("instance", 1, 128)
		setStringBounds("kata_field", 1, 64)
		setStringBounds("external_field", 1, 256)
		setEnum("kata_field", "scheduled_on", "deadline_on")
	case "kata.connector_field_unmap":
		setStringBounds("instance", 1, 128)
		setStringBounds("kata_field", 1, 64)
		setEnum("kata_field", "scheduled_on", "deadline_on")
	case "kata.bridge_show", "kata.bridge_reconcile", "kata.bridge_resume", "kata.bridge_unbind":
		setStringBounds("ref", 1, 256)
	case "kata.bridge_bind":
		setStringBounds("ref", 1, 256)
		setStringBounds("connector", 1, 128)
		setStringBounds("external", 1, 4096)
	case "kata.bridge_pause":
		setStringBounds("ref", 1, 256)
		setStringBounds("reason", 1, 4096)
	case "kata.bridge_resolve_field":
		setStringBounds("ref", 1, 256)
		setStringBounds("kata_field", 1, 64)
		setEnum("kata_field", "scheduled_on", "deadline_on")
		setEnum("use", "kata", "external")
	case "kata.bridge_resolve_comment":
		setStringBounds("ref", 1, 256)
		setEnum("action", "adopt", "retry", "skip")
		setStringBounds("external_comment_id", 1, 4096)
		adopt := any("adopt")
		setCondition(&jsonschema.Schema{
			If: &jsonschema.Schema{
				Required: []string{"action"},
				Properties: map[string]*jsonschema.Schema{
					"action": {Const: &adopt},
				},
			},
			Then: &jsonschema.Schema{Required: []string{"external_comment_id"}},
			Else: &jsonschema.Schema{Not: &jsonschema.Schema{Required: []string{"external_comment_id"}}},
		})
	case "kata.wait":
		setEnum("status", "open", "closed", "deleted")
		setEnum("until", "closed", "attention", "needs-human", "stuck", "reply")
		setStringBounds("for", 1, notification.RecipientMaxBytes)
		forbidTogether("status", "until")
		setNumberBounds("timeout_seconds", 1, 300)
	case "kata.search":
		setEnum("status", "open", "closed")
		setStringBounds("query", 1, 4096)
		setNumberBounds("limit", 1, maximumResultLimit)
		setEnum("mode", "auto", "lexical", "hybrid", "semantic")
	case "kata.list":
		setEnum("sort", "created", "oldest")
		forbidTrueWith("priority_unset", "priority")
		forbidTrueWith("priority_unset", "max_priority")
		setNumberBounds("limit", 1, maximumResultLimit)
		setNumberBounds("priority", 0, 4)
		setNumberBounds("max_priority", 0, 4)
		setEnum("status", "open", "closed")
		forbidTrueWith("unowned", "owner")
	case "kata.ready":
		setNumberBounds("limit", 1, maximumResultLimit)
		forbidTrueWith("unowned", "owner")
	case "kata.cron_job_history":
		setNumberBounds("limit", 1, maximumResultLimit)
	case "kata.brief":
		setStringBounds("ref", 1, 256)
		setNumberBounds("comment_limit", 1, maximumResultLimit)
	case "kata.show":
		setEnum("kind", "reply", "confirm", "refute", "supersede")
		setStringBounds("ref", 1, 256)
		setNumberBounds("comment_limit", 1, maximumResultLimit)
	case "kata.create":
		setStringBounds("title", 1, 1024)
		setStringBounds("idempotency_key", 1, 256)
		setNumberBounds("priority", 0, 4)
		setEnum("lookalike_body", "ignore")
	case "kata.edit":
		if field := property("expected_content_revision"); field != nil {
			minimum := float64(0)
			field.Type, field.Types, field.Minimum = "integer", nil, &minimum
		}
		setStringBounds("ref", 1, 256)
		setNumberBounds("priority", 0, 4)
		forbidTrueWith("clear_owner", "owner")
		forbidTrueWith("clear_priority", "priority")
		forbidTrueWith("clear_scheduled_on", "scheduled_on")
		forbidTrueWith("clear_timezone", "timezone")
		forbidTogether("parent", "remove_parent")
	case "kata.comment":
		setEnum("kind", "reply", "confirm", "refute", "supersede")
		setStringBounds("ref", 1, 256)
		setStringBounds("body", 1, 1<<20)
		setStringBounds("idempotency_key", 1, 256)
	case "kata.claim":
		setStringBounds("ref", 1, 256)
		setNumberBounds("ttl_seconds", 60, 86400)
	case "kata.claim_next":
		setNumberBounds("ttl_seconds", 60, 86400)
		setStringBounds("idempotency_key", 1, 256)
	case "kata.set_label":
		setStringBounds("ref", 1, 256)
		setStringBounds("label", 1, 64)
		property("label").Pattern = `^[a-z0-9._:-]+$`
	case "kata.set_deadline":
		setStringBounds("ref", 1, 256)
		setStringBounds("deadline", 1, 64)
		if field := property("revision"); field != nil {
			minimum := float64(0)
			field.Minimum = &minimum
		}
		setCondition(planningDateCondition("deadline", "clear_deadline"))
	case "kata.checklist":
		setStringBounds("ref", 1, 256)
		setEnum("action", "add", "done", "undone", "rename", "remove")
		revision := property("revision")
		revision.Type, revision.Types = "integer", nil
		revision.Minimum = new(0.0)
		setCondition(checklistCondition())
	case "kata.set_metadata":
		setStringBounds("ref", 1, 256)
		if field := property("revision"); field != nil {
			minimum := float64(0)
			field.Minimum = &minimum
		}
		if field := property("patch"); field != nil {
			minimum := 1
			field.MinProperties = &minimum
		}
	case "kata.set_schedule":
		setStringBounds("ref", 1, 256)
		setStringBounds("schedule", 1, 64)
		if field := property("revision"); field != nil {
			minimum := float64(0)
			field.Minimum = &minimum
		}
		setCondition(planningDateCondition("schedule", "clear_schedule"))
	case "kata.recurrence_update":
		setEnum("action", "create", "patch")
		if field := property("revision"); field != nil {
			minimum := float64(1)
			field.Minimum = &minimum
		}
		patchAction := any("patch")
		setCondition(&jsonschema.Schema{
			If: &jsonschema.Schema{
				Required: []string{"action"},
				Properties: map[string]*jsonschema.Schema{
					"action": {Const: &patchAction},
				},
			},
			Then: &jsonschema.Schema{Required: []string{"uid", "revision"}},
		})
	case "kata.federation_leave":
		setEnum("phase", "preflight", "prepare", "abort", "commit")
		setEnum("disposition", "detach", "archive")
		commit := any("commit")
		setCondition(&jsonschema.Schema{
			If: &jsonschema.Schema{
				Required: []string{"phase"},
				Properties: map[string]*jsonschema.Schema{
					"phase": {Const: &commit},
				},
			},
			Then: &jsonschema.Schema{Required: []string{"confirm"}},
		})
	case "kata.close":
		setStringBounds("ref", 1, 256)
		setStringBounds("message", 1, 1<<20)
		setEnum("reason", "done", "wontfix", "duplicate", "superseded", "audit-no-change")
		schema.Defs = evidenceDefs()
		property("evidence").Items = evidenceSchema()
		setCondition(closeReasonCondition())
	case "kata.reopen":
		setStringBounds("ref", 1, 256)
	case "kata.audit_closes":
		setStringBounds("issue", 1, 256)
		setStringBounds("session", 1, 128)
		setNumberBounds("limit", 1, maximumResultLimit)
		setStringBounds("cursor", 1, 64)
	case "kata.assign":
		setStringBounds("ref", 1, 256)
		setStringBounds("owner", 1, 0)
	case "kata.unassign":
		setStringBounds("ref", 1, 256)
		setStringBounds("expected_owner", 1, 0)
	case "kata.status":
		setStringBounds("ref", 1, 256)
	case "kata.inbox":
		setStringBounds("for", 1, notification.RecipientMaxBytes)
		setNumberBounds("limit", 1, maximumResultLimit)
	case "kata.notify":
		if field := property("if_from"); field != nil {
			field.Type, field.Types = "string", nil
		}
		setStringBounds("ref", 1, 256)
		setStringBounds("to", 1, notification.RecipientMaxBytes)
		setStringBounds("message", 0, notification.MessageMaxBytes)
		forbidTrueWith("clear", "message")
		forbidTrueWith("clear", "re")
	case "kata.search_docs":
		setStringBounds("query", 1, maximumQueryBytes)
		setNumberBounds("limit", 1, maximumResultLimit)
	case "kata.read_doc":
		setStringBounds("id", 1, 512)
	case "kata.cron_jobs", "kata.cron_runs":
		restrictCronFleetSchema(schema)
	}
	switch len(forbidden) {
	case 0:
	case 1:
		schema.Not = forbidden[0]
	default:
		schema.Not = &jsonschema.Schema{AnyOf: forbidden}
	}
	return schema
}

// planningDateCondition accepts exactly one of a value or clearField=true.
func planningDateCondition(valueField, clearField string) *jsonschema.Schema {
	trueValue := any(true)
	return &jsonschema.Schema{
		If:   &jsonschema.Schema{Required: []string{valueField}},
		Then: &jsonschema.Schema{Not: &jsonschema.Schema{Required: []string{clearField}}},
		Else: &jsonschema.Schema{
			Required: []string{clearField},
			Properties: map[string]*jsonschema.Schema{
				clearField: {Const: &trueValue},
			},
		},
	}
}

// closeReasonCondition selects the evidence rules for the given reason. The
// last variant is the final else, so a missing or unknown reason still fails.
func closeReasonCondition() *jsonschema.Schema {
	variants := closeReasonSchemas()
	condition := variants[len(variants)-1]
	for i := len(variants) - 2; i >= 0; i-- {
		condition = &jsonschema.Schema{
			If: &jsonschema.Schema{
				Required: []string{"reason"},
				Properties: map[string]*jsonschema.Schema{
					"reason": variants[i].Properties["reason"].CloneSchemas(),
				},
			},
			Then: variants[i],
			Else: condition,
		}
	}
	return condition
}

func evidenceVariant(kind string) *jsonschema.Schema {
	stringValue := func(minimum, maximum int) *jsonschema.Schema {
		return &jsonschema.Schema{Type: "string", MinLength: &minimum, MaxLength: &maximum}
	}
	variant := func(kind, field string, fieldSchema *jsonschema.Schema) *jsonschema.Schema {
		kindValue := any(kind)
		return &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"type": {Type: "string", Const: &kindValue},
				field:  fieldSchema,
			},
			Required:             []string{"type", field},
			AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
		}
	}
	pathMinimum := 1
	paths := &jsonschema.Schema{
		Type:     "array",
		Items:    stringValue(1, 4096),
		MinItems: &pathMinimum,
	}
	switch kind {
	case "file":
		return variant(kind, "file", &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"source": stringValue(1, 64),
				"path":   stringValue(1, 4096),
			},
			Required:             []string{"source", "path"},
			AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
		})
	case "confirmed", "refuted":
		return variant(kind, "comment", stringValue(1, 256))
	case "attachment":
		return variant(kind, "attachment_id", stringValue(1, 256))
	case "commit":
		sha := stringValue(7, 40)
		sha.Pattern = `^[0-9a-fA-F]{7,40}$`
		return variant(kind, "sha", sha)
	case "pr":
		return variant(kind, "url", stringValue(1, 4096))
	case "test":
		return variant(kind, "command", stringValue(1, 1<<20))
	case "reviewed-paths":
		return variant(kind, "paths", paths)
	case "external":
		return variant(kind, "account", stringValue(1, 1<<20))
	case "no-change-audit":
		return variant(kind, "rationale", stringValue(1, 1<<20))
	case "duplicate-of", "superseded-by":
		return variant(kind, "issue_ref", stringValue(1, 256))
	default:
		panic("unknown evidence kind " + kind)
	}
}

var allEvidenceKinds = []string{
	"file", "attachment", "commit", "pr", "test", "reviewed-paths",
	"external", "no-change-audit", "duplicate-of", "superseded-by", "confirmed", "refuted",
}

func evidenceDefs() map[string]*jsonschema.Schema {
	defs := make(map[string]*jsonschema.Schema, len(allEvidenceKinds))
	for _, kind := range allEvidenceKinds {
		defs[kind] = evidenceVariant(kind)
	}
	return defs
}

func evidenceRef(kind string) *jsonschema.Schema {
	return &jsonschema.Schema{Ref: "#/$defs/" + kind}
}

func evidenceSchemaFor(kinds ...string) *jsonschema.Schema {
	variants := make([]*jsonschema.Schema, 0, len(kinds))
	for _, kind := range kinds {
		variants = append(variants, evidenceRef(kind))
	}
	return &jsonschema.Schema{OneOf: variants}
}

func evidenceSchema() *jsonschema.Schema {
	return evidenceSchemaFor(allEvidenceKinds...)
}

func closeReasonSchemas() []*jsonschema.Schema {
	variant := func(reason string, messageMinimum, evidenceMinimum, evidenceMaximum int, kinds ...string) *jsonschema.Schema {
		reasonValue := any(reason)
		messageMaximum := 1 << 20
		evidence := &jsonschema.Schema{
			Type:     "array",
			Items:    evidenceSchemaFor(kinds...),
			MinItems: &evidenceMinimum,
		}
		if evidenceMaximum >= 0 {
			evidence.MaxItems = &evidenceMaximum
		}
		return &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"reason":   {Type: "string", Const: &reasonValue},
				"message":  {Type: "string", MinLength: &messageMinimum, MaxLength: &messageMaximum},
				"evidence": evidence,
			},
			Required: []string{"reason", "message", "evidence"},
		}
	}
	done := variant("done", 40, 1, -1, "file", "attachment", "commit", "pr", "test", "reviewed-paths", "external", "confirmed")
	wontfix := variant("wontfix", 60, 0, -1, "refuted")
	duplicate := variant("duplicate", 20, 1, -1, "duplicate-of", "refuted")
	superseded := variant("superseded", 20, 1, -1, "superseded-by", "refuted")
	audit := variant("audit-no-change", 40, 1, -1, "no-change-audit", "reviewed-paths", "file")
	one := 1
	for _, item := range []struct {
		schema *jsonschema.Schema
		kind   string
	}{{duplicate, "duplicate-of"}, {superseded, "superseded-by"}} {
		evidence, ok := item.schema.Properties["evidence"]
		if !ok || evidence == nil {
			panic("retirement close schema has no evidence property")
		}
		evidence.Contains = evidenceRef(item.kind)
		evidence.MinContains = &one
		evidence.MaxContains = &one
	}
	auditEvidence, ok := audit.Properties["evidence"]
	if !ok || auditEvidence == nil {
		panic("audit close schema has no evidence property")
	}
	auditEvidence.Contains = evidenceRef("no-change-audit")
	auditEvidence.MinContains = &one
	auditEvidence.MaxContains = &one
	return []*jsonschema.Schema{done, wontfix, duplicate, superseded, audit}
}

func toolHints(readOnly, destructive, openWorld bool) *sdkmcp.ToolAnnotations {
	return &sdkmcp.ToolAnnotations{
		DestructiveHint: &destructive,
		IdempotentHint:  true,
		OpenWorldHint:   &openWorld,
		ReadOnlyHint:    readOnly,
	}
}

// nonIdempotent marks a tool whose identical retry has additional effects:
// a creation with no idempotency key or natural unique key mints a new
// record, a lease renewal extends the expiry again, and a sync pass
// re-imports from the provider.
func nonIdempotent(hints *sdkmcp.ToolAnnotations) *sdkmcp.ToolAnnotations {
	hints.IdempotentHint = false
	return hints
}

// SearchInput selects matching issues without returning large issue bodies.
type SearchInput struct {
	IncludeDeleted bool   `json:"include_deleted,omitempty" jsonschema:"Include deleted issues"`
	All            bool   `json:"all,omitempty" jsonschema:"Search all projects in scope in one oldest-first order with a cursor. Requires mode=lexical and no project in all or allowlist scope."`
	Cursor         string `json:"cursor,omitempty" jsonschema:"Opaque next_cursor from the preceding page; keep filters and scope unchanged"`

	Status        *string  `json:"status,omitempty" jsonschema:"Issue status: open or closed; omit for both"`
	Project       string   `json:"project,omitempty" jsonschema:"Project name; omit to search every project in scope"`
	Query         string   `json:"query" jsonschema:"Non-empty text to search for"`
	Mode          string   `json:"mode,omitempty" jsonschema:"Search mode: auto, lexical, hybrid, or semantic"`
	Limit         int      `json:"limit,omitempty" jsonschema:"Maximum results from 1 through 100; default 20"`
	Labels        []string `json:"labels,omitempty" jsonschema:"Labels that every result must have"`
	ExcludeLabels []string `json:"exclude_labels,omitempty" jsonschema:"Labels that results must not have"`
}

// ListInput filters project issues. Empty status means open and closed.
type ListInput struct {
	IncludeTotal  bool   `json:"include_total,omitempty" jsonschema:"Count all matching issues; optional extra SQL count"`
	PriorityUnset bool   `json:"priority_unset,omitempty" jsonschema:"Only unset priority; mutually exclusive with priority and max_priority"`
	Sort          string `json:"sort,omitempty" jsonschema:"Stable creation order: created (newest first, default) or oldest"`

	Cursor string `json:"cursor,omitempty" jsonschema:"Opaque next_cursor from the preceding page; keep filters and scope unchanged"`

	Project       string   `json:"project,omitempty" jsonschema:"Project name; omit to list every project in scope"`
	Status        string   `json:"status,omitempty" jsonschema:"Issue status: open, closed, or empty for both"`
	Limit         int      `json:"limit,omitempty" jsonschema:"Maximum results from 1 through 100; default 20"`
	Priority      *int64   `json:"priority,omitempty" jsonschema:"Exact priority from 0 through 4"`
	MaxPriority   *int64   `json:"max_priority,omitempty" jsonschema:"Highest numeric priority from 0 through 4; excludes unset priority"`
	Owner         string   `json:"owner,omitempty" jsonschema:"Only issues owned by this actor"`
	Unowned       bool     `json:"unowned,omitempty" jsonschema:"Only issues with no owner"`
	Labels        []string `json:"labels,omitempty" jsonschema:"Labels that every issue must have"`
	ExcludeLabels []string `json:"exclude_labels,omitempty" jsonschema:"Labels that issues must not have"`
	Metadata      []string `json:"metadata,omitempty" jsonschema:"Metadata filters as key or key=value"`

	// compact asks for rows without bodies and with only the filtered
	// metadata keys. It is set by callers inside this package, not by tools.
	compact bool
}

// ReadyInput filters unblocked open work.
type ReadyInput struct {
	Project       string   `json:"project,omitempty" jsonschema:"Project name; omit to list ready work in every project in scope"`
	Limit         int      `json:"limit,omitempty" jsonschema:"Maximum results from 1 through 100; default 20"`
	Owner         string   `json:"owner,omitempty" jsonschema:"Only issues owned by this actor"`
	Unowned       bool     `json:"unowned,omitempty" jsonschema:"Only issues with no owner"`
	Labels        []string `json:"labels,omitempty" jsonschema:"Labels that every issue must have"`
	ExcludeLabels []string `json:"exclude_labels,omitempty" jsonschema:"Labels that issues must not have"`
}

// LabelsInput selects one project or aggregates across the startup scope.
type LabelsInput struct {
	Project string `json:"project,omitempty" jsonschema:"Project name; omit to list labels in every project in scope"`
}

// ShowInput selects one bound-project issue.
type ShowInput struct {
	Thread       string `json:"thread,omitempty" jsonschema:"Comment reference whose transitive replies to show; maximum 50 including root"`
	Inbound      string `json:"inbound,omitempty" jsonschema:"Use a comment author_filter, optionally followed by /teammate, to find replies to that author"`
	Kind         string `json:"kind,omitempty" jsonschema:"Reply kind filter; requires thread or inbound"`
	Since        string `json:"since,omitempty" jsonschema:"Comments strictly after this comment reference"`
	Ref          string `json:"ref" jsonschema:"Bare short ID, qualified reference, or full issue UID"`
	CommentLimit int    `json:"comment_limit,omitempty" jsonschema:"Maximum newest comments from 1 through 100; omit for 20"`
}

// CreateInput creates one issue and its initial relationships.
type CreateInput struct {
	Teammate       *string        `json:"teammate,omitempty" jsonschema:"Teammate handle; empty suppresses the startup default"`
	Project        string         `json:"project,omitempty" jsonschema:"Target project; defaults to the linked repository when it is in scope on local stdio connections; otherwise required in multi-project modes"`
	Title          string         `json:"title" jsonschema:"Concise issue title"`
	Body           string         `json:"body,omitempty" jsonschema:"Issue context, reason, and acceptance details"`
	Owner          string         `json:"owner,omitempty" jsonschema:"Initial owner"`
	Priority       *int64         `json:"priority,omitempty" jsonschema:"Priority from 0 through 4"`
	Labels         []string       `json:"labels,omitempty" jsonschema:"Initial project labels"`
	Metadata       map[string]any `json:"metadata,omitempty" jsonschema:"Initial issue metadata"`
	ScheduledOn    string         `json:"scheduled_on,omitempty" jsonschema:"Schedule as YYYY-MM-DD or local YYYY-MM-DDTHH:MM[:SS] with optional [IANA/Zone], or an RFC 3339 UTC instant ending in Z"`
	Timezone       string         `json:"timezone,omitempty" jsonschema:"IANA timezone for scheduled_on values without an explicit zone"`
	ForceNew       bool           `json:"force_new,omitempty" jsonschema:"Create even when Kata finds a likely duplicate"`
	LookalikeBody  string         `json:"lookalike_body,omitempty" jsonschema:"ignore: body is fixed client text, compare titles only"`
	Parent         string         `json:"parent,omitempty" jsonschema:"Parent issue reference"`
	Blocks         []string       `json:"blocks,omitempty" jsonschema:"Issues this new issue blocks"`
	BlockedBy      []string       `json:"blocked_by,omitempty" jsonschema:"Issues that block this new issue"`
	Related        []string       `json:"related,omitempty" jsonschema:"Related issue references"`
	IdempotencyKey string         `json:"idempotency_key" jsonschema:"Stable unique key for safe retries"`
}

// EditInput applies issue field and relationship deltas atomically.
type EditInput struct {
	TranscriptOverrideInput
	ContributionInput
	Ref                     string         `json:"ref" jsonschema:"Issue ref; project#ref in multi-project mode"`
	ExpectedContentRevision *int64         `json:"expected_content_revision,omitempty" jsonschema:"Content revision read before editing; API 0.53.0+"`
	Title                   *string        `json:"title,omitempty"`
	Body                    *string        `json:"body,omitempty"`
	Owner                   *string        `json:"owner,omitempty"`
	ClearOwner              bool           `json:"clear_owner,omitempty"`
	Priority                *int64         `json:"priority,omitempty"`
	ClearPriority           bool           `json:"clear_priority,omitempty"`
	Metadata                map[string]any `json:"metadata,omitempty" jsonschema:"Merge patch; null removes a key"`
	ScheduledOn             *string        `json:"scheduled_on,omitempty" jsonschema:"YYYY-MM-DD, local YYYY-MM-DDTHH:MM[:SS] with optional [IANA/Zone], or RFC 3339 UTC (Z)"`
	Timezone                *string        `json:"timezone,omitempty" jsonschema:"IANA zone for unzoned scheduled_on"`
	ClearScheduledOn        bool           `json:"clear_scheduled_on,omitempty"`
	ClearTimezone           bool           `json:"clear_timezone,omitempty"`
	Parent                  *string        `json:"parent,omitempty"`
	RemoveParent            *string        `json:"remove_parent,omitempty" jsonschema:"Must match the current parent ref"`
	AddBlocks               []string       `json:"add_blocks,omitempty" jsonschema:"Issues this issue blocks"`
	RemoveBlocks            []string       `json:"remove_blocks,omitempty" jsonschema:"Issues this issue stops blocking"`
	AddBlockedBy            []string       `json:"add_blocked_by,omitempty" jsonschema:"Issues blocking this issue"`
	RemoveBlockedBy         []string       `json:"remove_blocked_by,omitempty" jsonschema:"Issues that stop blocking this issue"`
	AddRelated              []string       `json:"add_related,omitempty"`
	RemoveRelated           []string       `json:"remove_related,omitempty"`
}

// CommentInput appends an idempotent comment.
type CommentInput struct {
	ReplyTo        string  `json:"reply_to,omitempty" jsonschema:"Comment reference to reply to, confirm, refute, or supersede"`
	Kind           string  `json:"kind,omitempty" jsonschema:"reply, confirm, refute, or supersede; confirm asserts verification/reproduction; confirm/refute need 40 evidence characters"`
	Force          bool    `json:"force,omitempty" jsonschema:"Allow another same-kind reply by this actor and teammate"`
	Teammate       *string `json:"teammate,omitempty" jsonschema:"Teammate handle; empty suppresses the startup default"`
	Ref            string  `json:"ref" jsonschema:"Issue reference; use project#ref in multi-project mode"`
	Body           string  `json:"body" jsonschema:"Comment body"`
	IdempotencyKey string  `json:"idempotency_key" jsonschema:"Stable unique key for safe retries"`
}

// ClaimInput claims an issue, optionally replacing its current owner.
type ClaimInput struct {
	ContributionInput
	Ref        string `json:"ref" jsonschema:"Issue reference; use project#ref in multi-project mode"`
	Force      bool   `json:"force,omitempty" jsonschema:"Replace a different current owner"`
	IfUnowned  bool   `json:"if_unowned,omitempty" jsonschema:"Claim only when the issue has no active owner"`
	TTLSeconds *int64 `json:"ttl_seconds,omitempty" jsonschema:"Expire the assignment after 60 through 86400 seconds"`
}

// ClaimNextInput atomically selects and claims the highest-priority ready issue.
type ClaimNextInput struct {
	ContributionInput
	Project        string   `json:"project,omitempty" jsonschema:"Project selector; required in multi-project mode"`
	TTLSeconds     int64    `json:"ttl_seconds" jsonschema:"Expire the assignment after 60 through 86400 seconds"`
	IdempotencyKey string   `json:"idempotency_key,omitempty" jsonschema:"Stable key so retrying returns the same claimed issue"`
	Labels         []string `json:"labels,omitempty" jsonschema:"Only issues with every listed label"`
	ExcludeLabels  []string `json:"exclude_labels,omitempty" jsonschema:"Exclude issues with any listed label"`
}

// ClaimNextOutput reports the claimed ready issue, or empty when the queue has none.
type ClaimNextOutput struct {
	Project ProjectIdentity `json:"project"`
	Issue   *IssueSummary   `json:"issue,omitempty"`
	Changed bool            `json:"changed"`
	Held    bool            `json:"held" jsonschema:"True when the issue is open and held under the caller's actor; start work only when true"`
}

// SetLabelInput makes label presence explicit and naturally idempotent.
type SetLabelInput struct {
	TranscriptOverrideInput
	ContributionInput
	Ref     string `json:"ref" jsonschema:"Issue reference; use project#ref in multi-project mode"`
	Label   string `json:"label" jsonschema:"Project label"`
	Present bool   `json:"present" jsonschema:"True to add the label; false to remove it"`
}

// SetDeadlineInput sets or clears the deadline_on metadata primitive.
type SetDeadlineInput struct {
	TranscriptOverrideInput
	ContributionInput
	Ref           string  `json:"ref" jsonschema:"Issue reference in the bound project"`
	Deadline      *string `json:"deadline,omitempty" jsonschema:"Deadline date or local date-time with optional [IANA/Zone], or RFC 3339 UTC instant ending in Z"`
	ClearDeadline bool    `json:"clear_deadline,omitempty" jsonschema:"Remove the current deadline"`
	Revision      *int64  `json:"revision,omitempty" jsonschema:"Required current issue revision for a conditional write"`
}

// SetScheduleInput sets or clears the scheduled_on metadata primitive.
type SetScheduleInput struct {
	TranscriptOverrideInput
	ContributionInput
	Ref           string  `json:"ref" jsonschema:"Issue reference in the bound project"`
	Schedule      *string `json:"schedule,omitempty" jsonschema:"Schedule date or local date-time with optional [IANA/Zone], or RFC 3339 UTC instant ending in Z"`
	ClearSchedule bool    `json:"clear_schedule,omitempty" jsonschema:"Remove the current schedule gate"`
	Revision      *int64  `json:"revision,omitempty" jsonschema:"Required current issue revision for a conditional write"`
}

// SetMetadataInput patches several keys in one operation.
type SetMetadataInput struct {
	TranscriptOverrideInput
	ContributionInput
	Ref      string         `json:"ref" jsonschema:"Issue reference; use project#ref in multi-project mode"`
	Patch    map[string]any `json:"patch" jsonschema:"Metadata values to set; JSON null removes a key"`
	Revision *int64         `json:"revision,omitempty" jsonschema:"Required current issue revision for a conditional write"`
}

// Evidence is a typed completion proof accepted by Kata close.
type Evidence struct {
	File         *db.FileEvidenceRef `json:"file,omitempty" jsonschema:"Configured file source and relative path"`
	Comment      string              `json:"comment,omitempty" jsonschema:"Claim comment handle or UID for confirmed/refuted; cite the claim, not its verdict reply"`
	AttachmentID string              `json:"attachment_id,omitempty" jsonschema:"Existing attachment ID for attachment evidence"`
	Type         string              `json:"type" jsonschema:"Evidence type: file, attachment, commit, pr, test, reviewed-paths, external, no-change-audit, duplicate-of, superseded-by, confirmed, or refuted"`
	SHA          string              `json:"sha,omitempty" jsonschema:"Commit SHA for commit evidence"`
	URL          string              `json:"url,omitempty" jsonschema:"Pull request URL for pr evidence"`
	Command      string              `json:"command,omitempty" jsonschema:"Executed command for test evidence"`
	Paths        []string            `json:"paths,omitempty" jsonschema:"Reviewed paths for reviewed-paths evidence"`
	Account      string              `json:"account,omitempty" jsonschema:"Free-text account of where and how externally completed work was done"`
	Rationale    string              `json:"rationale,omitempty" jsonschema:"Rationale for no-change-audit evidence"`
	IssueRef     string              `json:"issue_ref,omitempty" jsonschema:"Target issue for duplicate-of or superseded-by evidence"`
}

// CloseInput makes the completion assertion explicit.
type CloseInput struct {
	ContributionInput
	Ref            string     `json:"ref" jsonschema:"Issue reference; use project#ref in multi-project mode"`
	Reason         string     `json:"reason" jsonschema:"Close reason: done, wontfix, duplicate, superseded, or audit-no-change"`
	Message        string     `json:"message" jsonschema:"Substantive completion message"`
	Evidence       []Evidence `json:"evidence" jsonschema:"Typed evidence that supports the close"`
	DryRun         bool       `json:"dry_run,omitempty" jsonschema:"Validate the close without changing the issue"`
	IdempotencyKey string     `json:"idempotency_key,omitempty" jsonschema:"Stable unique key for safe retries"`
	Revision       *int64     `json:"revision,omitempty" jsonschema:"Expected current issue revision for a conditional close"`
}

// ReopenInput reactivates closed work.
type ReopenInput struct {
	TranscriptOverrideInput
	ContributionInput
	Ref string `json:"ref" jsonschema:"Issue reference; use project#ref in multi-project mode"`
}

// ProjectIdentity identifies the immutable startup project.
type ProjectIdentity struct {
	ID   int64  `json:"id"`
	UID  string `json:"uid,omitempty"`
	Name string `json:"name"`
}

// IssueSummary is the compact issue form used by list-like tools.
type IssueSummary struct {
	projectUID          string
	Author              string    `json:"author,omitempty"`
	AccountableActor    *string   `json:"accountable_actor,omitempty"`
	SourceActor         *string   `json:"source_actor,omitempty"`
	AuthorityUID        *string   `json:"authority_uid,omitempty"`
	Teammate            *string   `json:"teammate,omitempty"`
	Verification        *string   `json:"verification,omitempty"`
	WebURL              *string   `json:"web_url,omitempty" jsonschema:"Browser URL for this issue; use this URL when linking to it."`
	UID                 string    `json:"uid"`
	Ref                 string    `json:"ref"`
	QualifiedRef        string    `json:"qualified_ref"`
	Title               string    `json:"title"`
	Status              string    `json:"status"`
	Owner               *string   `json:"owner,omitempty"`
	AssignmentExpiresOn *string   `json:"assignment_expires_on,omitempty" jsonschema:"Absolute UTC deadline when a temporary assignment expires"`
	Priority            *int64    `json:"priority,omitempty"`
	Labels              *[]string `json:"labels,omitempty"`
	Blocked             *bool     `json:"blocked,omitempty"`
	Revision            int64     `json:"revision"`
	ContentRevision     *int64    `json:"content_revision,omitempty"`
	UpdatedAt           string    `json:"updated_at"`
	ScheduledOn         *string   `json:"scheduled_on,omitempty"`
	Timezone            *string   `json:"timezone,omitempty"`
	ScheduledOnDate     *string   `json:"scheduled_on_date,omitempty" jsonschema:"scheduled_on as YYYY-MM-DD; date-only values keep their date; others use their saved zone, else the issue zone, the recurrence zone (occurrences only), the daemon zone, or UTC; omitted when absent, unreadable, or the daemon predates API 0.36.0"`
	DeadlineOnDate      *string   `json:"deadline_on_date,omitempty" jsonschema:"deadline_on as YYYY-MM-DD; date-only values keep their date; others use their saved zone, else the issue zone, the daemon zone, or UTC; omitted when absent, unreadable, or the daemon predates API 0.36.0"`
	updatedAt           time.Time
	metadata            map[string]any
	// oversized marks a compact row the daemon sent as identity only.
	oversized bool
}

// IssueReadSummary adds closure information to issue discovery reads.
type IssueReadSummary struct {
	IssueSummary
	ClosedReason *string          `json:"closed_reason,omitempty"`
	Successor    *LinkPeerSummary `json:"successor,omitempty"`
}

// issueListOutput is the shared envelope for bounded issue collections.
type issueListOutput[T any] struct {
	Total *int64 `json:"total,omitempty"`

	Complete   bool    `json:"complete"`
	NextCursor *string `json:"next_cursor,omitempty"`

	Project   *ProjectIdentity  `json:"project,omitempty"`
	Projects  []ProjectIdentity `json:"projects,omitempty"`
	Issues    []T               `json:"issues"`
	Truncated bool              `json:"truncated"`
}

// IssueListOutput is a bounded collection without issue bodies or comments.
type IssueListOutput = issueListOutput[IssueReadSummary]

// ReadyOutput is a bounded collection of ready issues.
type ReadyOutput = issueListOutput[IssueSummary]

// SearchHit adds relevance information to a compact issue.
type SearchHit struct {
	ProjectName    string                   `json:"project_name,omitempty"`
	ProjectUID     *string                  `json:"project_uid,omitempty"`
	Issue          IssueReadSummary         `json:"issue"`
	Score          float64                  `json:"score"`
	MatchedIn      []string                 `json:"matched_in"`
	DeletedAt      *string                  `json:"deleted_at,omitempty"`
	MatchedComment *generated.SearchComment `json:"matched_comment,omitempty"`
}

// SearchOutput reports the effective mode and any semantic fallback.
type SearchOutput struct {
	Hints      []searchhint.Hint `json:"hints,omitempty"`
	Complete   bool              `json:"complete"`
	NextCursor *string           `json:"next_cursor,omitempty"`

	Project        *ProjectIdentity  `json:"project,omitempty"`
	Projects       []ProjectIdentity `json:"projects,omitempty"`
	Query          string            `json:"query"`
	Mode           string            `json:"mode"`
	Degraded       bool              `json:"degraded"`
	DegradedReason string            `json:"degraded_reason,omitempty"`
	Results        []SearchHit       `json:"results"`
	Truncated      bool              `json:"truncated"`
}

// LabelCount reports project label reuse.
type LabelCount struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

// LabelsOutput is the project label catalog.
type LabelsOutput struct {
	Project  *ProjectIdentity  `json:"project,omitempty"`
	Projects []ProjectIdentity `json:"projects,omitempty"`
	Labels   []LabelCount      `json:"labels"`
}

// CommentSummary is a bounded comment representation.
type CommentSummary struct {
	// AttributedTeammate is the retained display contributor. An empty value
	// deliberately suppresses the label; an absent one comes from an older daemon.
	AttributedTeammate *string           `json:"attributed_teammate,omitzero"`
	AccountableActor   *string           `json:"accountable_actor,omitempty"`
	SourceActor        *string           `json:"source_actor,omitempty"`
	AuthorityUID       *string           `json:"authority_uid,omitempty"`
	Verification       *string           `json:"verification,omitempty"`
	Handle             string            `json:"handle,omitempty"`
	Reply              *commentref.Link  `json:"reply,omitempty"`
	Backlinks          []commentref.Link `json:"backlinks,omitempty"`
	BacklinksTruncated bool              `json:"backlinks_truncated,omitempty"`
	EditedAt           string            `json:"edited_at,omitempty"`
	IssueUID           string            `json:"issue_uid,omitempty"`
	IssueShortID       string            `json:"issue_short_id,omitempty"`
	Teammate           string            `json:"teammate,omitempty"`
	UID                string            `json:"uid"`
	Author             string            `json:"author"`
	AuthorFilter       string            `json:"author_filter,omitempty" jsonschema:"Exact author for the inbound filter"`
	Body               string            `json:"body"`
	CreatedAt          string            `json:"created_at"`
}

// LinkSummary identifies a relationship endpoint.
type LinkSummary struct {
	Type         string `json:"type"`
	QualifiedRef string `json:"qualified_ref"`
	Status       string `json:"status"`
}

// IssueDetail is the full bounded result for kata.show.
type IssueDetail struct {
	IssueReadSummary
	Labels   []string         `json:"labels"`
	Body     string           `json:"body"`
	Author   string           `json:"author"`
	Metadata map[string]any   `json:"metadata"`
	Links    []LinkSummary    `json:"links"`
	Comments []CommentSummary `json:"comments"`
}

// BriefInput selects a task and the number of newest comments to include.
type BriefInput struct {
	Ref           string `json:"ref" jsonschema:"Issue reference, qualified in multi-project scope"`
	CommentLimit  int    `json:"comment_limit,omitempty" jsonschema:"Newest comments, default 20"`
	CommentOffset int    `json:"comment_offset,omitempty" jsonschema:"Number of newest comments to skip; nonnegative"`
}

// BriefOutput adds task context to the existing issue read.
type BriefOutput struct {
	ShowOutput
	Context           brief.Context `json:"context"`
	NextCommentOffset *int          `json:"next_comment_offset,omitempty" jsonschema:"Offset for the next older comment window"`
}

// ShowOutput wraps one issue with its project identity.
type ShowOutput struct {
	FileEvidence      []generated.RetainedEvidence `json:"file_evidence,omitempty"`
	CloseEventUID     *string                      `json:"close_event_uid,omitempty"`
	Verification      *generated.Verification      `json:"verification,omitempty"`
	Project           ProjectIdentity              `json:"project"`
	Issue             IssueDetail                  `json:"issue"`
	CommentsTruncated bool                         `json:"comments_truncated"`
}

// EventSummary records the actual attributed event produced by a mutation.
type EventSummary struct {
	UID   string `json:"uid"`
	Type  string `json:"type"`
	Actor string `json:"actor"`
}

// LinkPeerSummary identifies a relationship change endpoint.
type LinkPeerSummary struct {
	UID          string `json:"uid"`
	Ref          string `json:"ref"`
	QualifiedRef string `json:"qualified_ref"`
	Status       string `json:"status"`
}

// LinkChangesSummary reports the relationship deltas applied by one edit.
type LinkChangesSummary struct {
	BlockedByAdded   []LinkPeerSummary `json:"blocked_by_added,omitempty"`
	BlockedByRemoved []LinkPeerSummary `json:"blocked_by_removed,omitempty"`
	BlocksAdded      []LinkPeerSummary `json:"blocks_added,omitempty"`
	BlocksRemoved    []LinkPeerSummary `json:"blocks_removed,omitempty"`
	ParentRemoved    *LinkPeerSummary  `json:"parent_removed,omitempty"`
	ParentSet        *LinkPeerSummary  `json:"parent_set,omitempty"`
	RelatedAdded     []LinkPeerSummary `json:"related_added,omitempty"`
	RelatedRemoved   []LinkPeerSummary `json:"related_removed,omitempty"`
}

// MutationOutput is the common mutation result.
type MutationOutput struct {
	Project       ProjectIdentity `json:"project"`
	Issue         IssueSummary    `json:"issue"`
	Changed       bool            `json:"changed"`
	Reused        *bool           `json:"reused,omitempty"`
	Event         *EventSummary   `json:"event,omitempty"`
	PreviousOwner *string         `json:"previous_owner,omitempty"`
}

// BlockingCycleUndo contains arguments for removing the new link.
type BlockingCycleUndo struct {
	Ref             string   `json:"ref" jsonschema:"Issue to edit"`
	RemoveBlocks    []string `json:"remove_blocks,omitempty" jsonschema:"Issues this issue stops blocking"`
	RemoveBlockedBy []string `json:"remove_blocked_by,omitempty" jsonschema:"Issues that stop blocking this issue"`
}

// BlockingCycleSummary starts with the added edge. The last issue blocks the first.
type BlockingCycleSummary struct {
	Path []LinkPeerSummary `json:"path"`
	Undo BlockingCycleUndo `json:"undo" jsonschema:"Arguments for kata_edit to remove the new link"`
}

// EditOutput preserves every ordered event and applied relationship change.
type EditOutput struct {
	Project        ProjectIdentity        `json:"project"`
	Issue          IssueSummary           `json:"issue"`
	Changed        bool                   `json:"changed"`
	Reused         *bool                  `json:"reused,omitempty"`
	Event          *EventSummary          `json:"event,omitempty"`
	Events         []EventSummary         `json:"events"`
	Changes        *LinkChangesSummary    `json:"changes,omitempty"`
	BlockingCycles []BlockingCycleSummary `json:"blocking_cycles,omitempty"`
}

// CommentOutput reports the appended or reused comment.
type CommentOutput struct {
	Project ProjectIdentity `json:"project"`
	Issue   IssueSummary    `json:"issue"`
	Comment CommentSummary  `json:"comment"`
	Changed bool            `json:"changed"`
	Reused  *bool           `json:"reused,omitempty"`
	Event   *EventSummary   `json:"event,omitempty"`
}
