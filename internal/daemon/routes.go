package daemon

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
)

// NewServer builds a daemon server that serves every route.
func NewServer(cfg ServerConfig) *Server {
	return New(cfg, registerRoutes)
}

// registerRoutes installs the per-resource handler groups onto humaAPI. Each
// group lives in its own file (handlers_health.go, handlers_projects.go, etc.)
// and replaces the matching stub below as it lands. The events handler also
// receives mux so it can preserve the SSE endpoint's method-not-allowed
// contract around the Huma streaming route.
func registerRoutes(humaAPI huma.API, mux *http.ServeMux, cfg ServerConfig) {
	cfg = withDefaultSyncFetchers(cfg)
	registerHealth(humaAPI, cfg)
	registerLocalEmbeddingsHandlers(humaAPI, cfg)
	registerDaemonSettingsHandlers(humaAPI, cfg)
	registerDoctorHandlers(humaAPI, cfg)
	registerInstanceHandlers(humaAPI, cfg)
	registerTokenHandlers(humaAPI, cfg)
	registerProjectAccessHandlers(humaAPI, cfg)
	registerProjects(humaAPI, cfg)
	registerIssues(humaAPI, cfg)
	registerImportsHandlers(humaAPI, cfg)
	registerComments(humaAPI, cfg)
	registerActions(humaAPI, cfg)
	registerLinks(humaAPI, cfg)
	registerLabels(humaAPI, cfg)
	registerOwnership(humaAPI, cfg)
	registerPriority(humaAPI, cfg)
	registerReady(humaAPI, cfg)
	registerSearch(humaAPI, cfg)
	registerDestructive(humaAPI, cfg)
	registerRecurrences(humaAPI, cfg)
	registerMetadata(humaAPI, cfg)
	registerAttachmentHandlers(humaAPI, cfg)
	registerFileEvidenceHandlers(humaAPI, cfg)
	registerMove(humaAPI, cfg)
	registerEventsHandlers(humaAPI, mux, cfg)
	registerMCPEventsHandlers(humaAPI, cfg)
	registerFederationHandlers(humaAPI, cfg)
	registerIssueSyncHandlers(humaAPI, cfg)
	registerIssuePublishHandlers(humaAPI, cfg)
	registerExternalRootHandlers(humaAPI, cfg)
	registerClaimHandlers(humaAPI, cfg)
	registerDigestHandlers(humaAPI, cfg)
	registerAuditHandlers(humaAPI, cfg)
	registerUIHandlers(humaAPI, cfg)
	registerUILaunchHandler(humaAPI, cfg)
	registerTelemetryHandlers(humaAPI, cfg)
	if cfg.WebSessions != nil {
		registerUISessionHandlers(mux, cfg.WebSessions)
	}
	registerWebDaemonHandlers(mux, cfg)
	registerOpenAPIYAML(mux, cfg.HostAccess)
}

// registerHealth registers /api/v1/ping and /api/v1/health.
func registerHealth(humaAPI huma.API, cfg ServerConfig) {
	registerHealthHandlers(humaAPI, cfg)
}

// registerProjects registers project-scoped routes (resolve, init, list, show).
func registerProjects(humaAPI huma.API, cfg ServerConfig) {
	registerProjectsHandlers(humaAPI, cfg)
	registerAuthorRewriteHandlers(humaAPI, cfg)
}

// registerIssues registers issue CRUD routes (create/list/show/edit).
func registerIssues(humaAPI huma.API, cfg ServerConfig) {
	registerIssuesHandlers(humaAPI, cfg)
}

// registerComments registers issue-comment routes.
func registerComments(humaAPI huma.API, cfg ServerConfig) {
	registerCommentsHandlers(humaAPI, cfg)
}

// registerActions registers close/reopen action routes.
func registerActions(humaAPI huma.API, cfg ServerConfig) {
	registerActionsHandlers(humaAPI, cfg)
}

// registerLinks registers POST/DELETE /links routes.
func registerLinks(humaAPI huma.API, cfg ServerConfig) {
	registerLinksHandlers(humaAPI, cfg)
}

// registerLabels registers POST/PATCH/DELETE /labels and GET /labels (counts) routes.
func registerLabels(humaAPI huma.API, cfg ServerConfig) {
	registerLabelsHandlers(humaAPI, cfg)
}

// registerOwnership registers POST /actions/assign and /actions/unassign routes.
func registerOwnership(humaAPI huma.API, cfg ServerConfig) {
	registerOwnershipHandlers(humaAPI, cfg)
}

// registerPriority registers POST /actions/priority.
func registerPriority(humaAPI huma.API, cfg ServerConfig) {
	registerPriorityHandlers(humaAPI, cfg)
}

// registerReady registers GET /projects/{id}/ready.
func registerReady(humaAPI huma.API, cfg ServerConfig) {
	registerReadyHandlers(humaAPI, cfg)
}

// registerSearch registers GET /projects/{id}/search.
func registerSearch(humaAPI huma.API, cfg ServerConfig) {
	registerSearchHandlers(humaAPI, cfg)
}

// registerDestructive registers /actions/delete, /actions/restore, /actions/purge.
func registerDestructive(humaAPI huma.API, cfg ServerConfig) {
	registerDestructiveHandlers(humaAPI, cfg)
}

// registerRecurrences registers the recurrence CRUD routes.
func registerRecurrences(humaAPI huma.API, cfg ServerConfig) {
	registerRecurrencesHandlers(humaAPI, cfg)
	registerCronDefinitionHandlers(humaAPI, cfg)
	registerCronRunHandlers(humaAPI, cfg)
	registerCronRuntimeHandlers(humaAPI, cfg)
}

// registerMetadata registers metadata patch routes.
func registerMetadata(humaAPI huma.API, cfg ServerConfig) {
	registerMetadataHandlers(humaAPI, cfg)
	registerNotificationHandlers(humaAPI, cfg)
}

// registerMove registers the cross-project issue move action route.
func registerMove(humaAPI huma.API, cfg ServerConfig) {
	registerMoveHandlers(humaAPI, cfg)
}

func registerOpenAPIYAML(mux *http.ServeMux, hostAccess HostAccessController) {
	mux.HandleFunc(http.MethodGet+" /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		if !authorizeHostHTTP(w, r, hostAccess, HostOperation{
			ID: "openAPI", Method: http.MethodGet, Path: "/openapi.yaml",
			PathParams: map[string]string{},
		}) {
			return
		}
		out, err := OpenAPIYAML()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/openapi+yaml")
		_, _ = w.Write(out)
	})
}
