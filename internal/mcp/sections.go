package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"sync"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ServeStartupSections returns the sections published by kata mcp serve.
func ServeStartupSections() []string {
	return []string{"issue_discovery", "issue_mutation"}
}

// LoadedSections retains section selections across servers with the same
// principal and options. Its zero value is ready to use; it holds no servers.
type LoadedSections struct {
	mu  sync.Mutex
	ids map[string]bool
}

func (s *LoadedSections) selectSection(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = make(map[string]bool)
	}
	s.ids[id] = true
}

func (s *LoadedSections) snapshot() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.ids))
	for id := range s.ids {
		ids = append(ids, id)
	}
	return ids
}

// ToolSectionInput loads one section's typed tools into the MCP catalog.
type ToolSectionInput struct{}

// ToolSectionOutput reports the tools available through one section.
type ToolSectionOutput struct {
	Section   string   `json:"section"`
	Available bool     `json:"available"`
	Loaded    bool     `json:"loaded"`
	Tools     []string `json:"tools"`
}

type toolSection struct {
	loader      string
	section     string
	title       string
	description string
	tools       []string
	available   bool
	register    func(*sdkmcp.Server, toolHandlers)
}

func registerSectionLoaders(server *sdkmcp.Server, options Options) error {
	handlers := toolHandlers{options: options}
	sections := options.toolSections()
	if options.Events {
		for i := range sections {
			if sections[i].section == "coordination" {
				sections[i].tools = []string{"kata.assign", "kata.event_subscriptions", "kata.inbox", "kata.notify", "kata.status", "kata.unassign"}
				sections[i].description += " Native Events can signal exact-recipient inbox changes. Includes the principal's webhook delivery health from the daemon."
				sections[i].register = func(server *sdkmcp.Server, h toolHandlers) {
					registerCoordinationTools(server, h)
					registerEventDeliveryTools(server, h)
				}
			}
		}
	}
	byID := make(map[string]toolSection, len(sections))
	for _, definition := range sections {
		byID[definition.section] = definition
	}
	loaded := make(map[string]bool, len(sections))
	load := func(definition toolSection) {
		if definition.available && !loaded[definition.section] {
			definition.register(server, handlers)
			loaded[definition.section] = true
		}
	}
	var mutex sync.Mutex
	state := options.cronUsageState
	if options.RefreshCronUsage != nil {
		state.refreshLocked = func(ctx context.Context) {
			enabled := options.RefreshCronUsage(ctx)
			mutex.Lock()
			defer mutex.Unlock()
			if enabled == state.enabled.Load() {
				return
			}
			state.enabled.Store(enabled)
			if loaded["cron"] {
				if enabled {
					registerCronUsageTool(server, handlers)
				} else {
					server.RemoveTools("kata_cron_run_usage")
				}
			}
		}
	}
	for _, definition := range sections {
		addTool(server, definition.loader, definition.title, definition.description,
			toolHints(true, false, false),
			func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ ToolSectionInput) (*sdkmcp.CallToolResult, ToolSectionOutput, error) {
				if definition.section == "cron" && options.RefreshCronUsage != nil {
					state.refresh(ctx)
				}
				mutex.Lock()
				defer mutex.Unlock()
				if definition.section == "cron" {
					handlers.options.CronUsage = state.enabled.Load()
				}
				load(definition)
				if loaded[definition.section] {
					options.LoadedSections.selectSection(definition.section)
				}
				names := definition.tools
				if definition.section == "cron" && options.RefreshCronUsage != nil {
					names = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == "kata.cron_run_usage" })
					if state.enabled.Load() {
						names = append(names, "kata.cron_run_usage")
					}
				}
				tools := make([]string, len(names))
				for i, name := range names {
					tools[i] = publicToolName(name)
				}
				return successResult(), ToolSectionOutput{
					Section: definition.section, Available: definition.available,
					Loaded: loaded[definition.section], Tools: tools,
				}, nil
			})
	}
	for _, id := range options.StartupSections {
		definition, ok := byID[id]
		if !ok {
			return fmt.Errorf("unknown MCP startup section %q", id)
		}
		if loaded[id] {
			return fmt.Errorf("duplicate MCP startup section %q", id)
		}
		if !definition.available {
			return fmt.Errorf("MCP startup section %q is unavailable", id)
		}
		load(definition)
	}
	for _, id := range options.LoadedSections.snapshot() {
		if definition, ok := byID[id]; ok {
			load(definition)
		}
	}
	if options.ServeStartup {
		registerCloseTool(server, handlers)
		registerProjectsTool(server, handlers)
		if options.Scope.Mode() == ScopeAll {
			registerProjectCreateTool(server, handlers)
		}
	}
	return nil
}

func (o Options) toolSections() []toolSection {
	sections := toolSections(o.StorageAdmin != nil, o.EnableTokenAdmin && o.Scope.Mode() == ScopeAll)
	if o.CronUsage {
		for i := range sections {
			if sections[i].section == "cron" {
				sections[i].tools = append(sections[i].tools, "kata.cron_run_usage")
			}
		}
	}
	return sections
}

func toolSections(storageAvailable, tokenAdminAvailable bool) []toolSection {
	return []toolSection{
		{
			loader: "kata.load_activity", section: "activity", title: "Load activity tools",
			description: "Load typed digest and event-stream tools, then refresh the MCP tool list.",
			tools:       []string{"kata.digest", "kata.events"}, available: true, register: registerActivityTools,
		},
		{
			loader: "kata.load_coordination", section: "coordination", title: "Load coordination tools",
			description: "Load assign, unassign, notify, paginated inbox, and issue-status tools, then refresh the MCP tool list.",
			tools:       []string{"kata.assign", "kata.inbox", "kata.notify", "kata.status", "kata.unassign"}, available: true, register: registerCoordinationTools,
		},
		{
			loader: "kata.load_cron", section: "cron", title: "Load cron tools",
			description: "Load native recurring notification jobs and external-adapter execution definitions. Run evidence does not launch work. Distinct from RRULE recurrence tools; refresh the MCP tool list. Read kata_skills {\"name\":\"cron\"} first.",
			tools:       []string{"kata.cron_export", "kata.cron_import", "kata.cron_job_request_run", "kata.cron_run_request_cancel", "kata.cron_request_list", "kata.cron_capabilities", "kata.cron_runtimes", "kata.cron_project_pause", "kata.cron_project_resume", "kata.cron_new_uid", "kata.cron_jobs", "kata.cron_job", "kata.cron_job_dispatch", "kata.cron_job_history", "kata.cron_job_inputs", "kata.cron_job_create", "kata.cron_job_update", "kata.cron_job_delete", "kata.cron_job_restore", "kata.cron_job_validate", "kata.cron_job_pause", "kata.cron_job_resume", "kata.cron_workflows", "kata.cron_workflow", "kata.cron_workflow_create", "kata.cron_workflow_update", "kata.cron_workflow_delete", "kata.cron_workflow_restore", "kata.cron_workflow_validate", "kata.cron_runs", "kata.cron_run_stats", "kata.cron_run", "kata.cron_run_observe"},
			available:   true, register: registerCronTools,
		},
		{
			loader: "kata.load_docs", section: "docs", title: "Load documentation tools",
			description: "Load typed tools that search and read Kata's bundled user documentation, then refresh the MCP tool list.",
			tools:       []string{"kata.read_doc", "kata.search_docs"}, available: true, register: registerDocsTools,
		},
		{
			loader: "kata.load_external_roots", section: "external_roots", title: "Load external-root tools",
			description: "Load typed connector discovery, field mapping, and issue bridge tools, then refresh the MCP tool list.",
			tools: []string{
				"kata.bridge_bind", "kata.bridge_pause", "kata.bridge_reconcile",
				"kata.bridge_resolve_comment", "kata.bridge_resolve_field", "kata.bridge_resume",
				"kata.bridge_show", "kata.bridge_unbind", "kata.connector_field_map",
				"kata.connector_field_unmap", "kata.connector_fields", "kata.connectors",
			},
			available: true, register: registerExternalRootTools,
		},
		{
			loader: "kata.load_federation", section: "federation", title: "Load federation tools",
			description: "Load typed project bridge connect/status/disconnect, federation status, enrollment revocation, rebind, leave, quarantine, and root key repin tools, then refresh the MCP tool list.",
			tools:       []string{"kata.federation_bridge_connect", "kata.federation_bridge_disconnect", "kata.federation_bridge_status", "kata.federation_enrollment_revoke", "kata.federation_leave", "kata.federation_quarantine", "kata.federation_rebind", "kata.federation_root_key_repin", "kata.federation_spoke_name", "kata.federation_status"},
			available:   true, register: registerFederationTools,
		},
		{
			loader: "kata.load_import", section: "import", title: "Load import tools",
			description: "Load the typed structured issue-import tool, then refresh the MCP tool list.",
			tools:       []string{"kata.import_issues"}, available: true, register: registerImportTools,
		},
		{
			loader: "kata.load_issue_discovery", section: "issue_discovery", title: "Load issue discovery tools",
			description: "Load typed issue search, list, show, brief, ready, next, label, and graph tools, then refresh the MCP tool list.",
			tools:       []string{"kata.brief", "kata.graph", "kata.labels", "kata.list", "kata.next", "kata.ready", "kata.search", "kata.show"},
			available:   true, register: registerIssueDiscoveryTools,
		},
		{
			loader: "kata.load_issue_lifecycle", section: "issue_lifecycle", title: "Load issue lifecycle tools",
			description: "Load typed close, file-evidence, reopen, delete, restore, purge, wait, and close-audit tools, then refresh the MCP tool list.",
			tools:       []string{"kata.audit_closes", "kata.close", "kata.delete", "kata.file_evidence", "kata.purge", "kata.reopen", "kata.restore", "kata.wait"},
			available:   true, register: registerIssueLifecycleTools,
		},
		{
			loader: "kata.load_issue_mutation", section: "issue_mutation", title: "Load issue mutation tools",
			description: "Load typed issue creation, edit, comment, claim, label, metadata, planning-date, and move tools, then refresh the MCP tool list.",
			tools:       []string{"kata.claim", "kata.comment", "kata.create", "kata.edit", "kata.edit_comment", "kata.move", "kata.set_deadline", "kata.set_label", "kata.set_metadata", "kata.set_schedule"},
			available:   true, register: registerIssueMutationTools,
		},
		{
			loader: "kata.load_leases", section: "leases", title: "Load lease tools",
			description: "Load typed federation lease status and mutation tools, then refresh the MCP tool list.",
			tools:       []string{"kata.lease", "kata.lease_force_release", "kata.lease_status", "kata.lease_steal"},
			available:   true, register: registerLeaseTools,
		},
		{
			loader: "kata.load_projects", section: "projects", title: "Load project tools",
			description: "Load typed project discovery, detail, and administration tools, then refresh the MCP tool list.",
			tools:       []string{"kata.project_create", "kata.project_merge", "kata.project_purge", "kata.project_remove", "kata.project_restore", "kata.project_show", "kata.project_update", "kata.projects"},
			available:   true, register: registerProjectTools,
		},
		{
			loader: "kata.load_recurrence", section: "recurrence", title: "Load recurrence tools",
			description: "Load typed recurrence discovery and administration tools, then refresh the MCP tool list.",
			tools:       []string{"kata.recurrence_delete", "kata.recurrence_update", "kata.recurrences"},
			available:   true, register: registerRecurrenceTools,
		},
		{
			loader: "kata.load_storage", section: "storage", title: "Load storage tools",
			description: "Load typed JSONL storage tools when host storage was enabled at startup, then refresh the MCP tool list.",
			tools:       []string{"kata.storage_export", "kata.storage_import"}, available: storageAvailable, register: registerStorageTools,
		},
		{
			loader: "kata.load_sync", section: "sync", title: "Load synchronization tools",
			description: "Load typed GitHub synchronization tools, then refresh the MCP tool list.",
			tools:       []string{"kata.sync_once", "kata.sync_status", "kata.sync_update"}, available: true, register: registerSyncTools,
		},
		{
			loader: "kata.load_system", section: "system", title: "Load system tools",
			description: "Load the typed redacted daemon system-information tool, then refresh the MCP tool list.",
			tools:       []string{"kata.system"}, available: true, register: registerSystemTools,
		},
		{
			loader: "kata.load_teams", section: "teams", title: "Load team access tools",
			description: "Load owner team membership and project access tools when token administration is explicitly enabled with daemon-wide scope.",
			tools:       []string{"kata.project_access_set", "kata.project_access_show", "kata.team_create", "kata.team_delete", "kata.team_member_set", "kata.team_show", "kata.teams"},
			available:   tokenAdminAvailable, register: registerTeamTools,
		},
		{
			loader: "kata.load_tokens", section: "tokens", title: "Load token tools",
			description: "Load typed token administration tools when explicitly enabled at startup, then refresh the MCP tool list.",
			tools:       []string{"kata.token_create", "kata.token_revoke", "kata.tokens"}, available: tokenAdminAvailable, register: registerTokenTools,
		},
	}
}
