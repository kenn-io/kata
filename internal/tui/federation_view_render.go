package tui

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"go.kenn.io/kata/internal/api"
	hubfederation "go.kenn.io/kata/internal/federation"
	"go.kenn.io/kit/tui/termtext"
)

const (
	federationViewChromeRows = 11
	federationFirstRowY      = 7
)

func renderFederation(m Model) string {
	rows := federationSpokeStatuses(m.federation.statuses)
	cursor := clampFederationCursor(m.federation.cursor, rows)
	switch m.federation.mode {
	case federationModeSpokes, federationModeSpokeDetail:
		return renderFederationSpokes(m)
	case federationModeSpokeName:
		return renderFederationSpokeName(m)
	case federationModeDetail:
		return renderFederationDetail(m, rows, cursor)
	case federationModeSelectLocalProject:
		return renderFederationSelectLocalProject(m)
	case federationModeSelectHub:
		return renderFederationSelectHub(m)
	case federationModeSelectHubProject:
		return renderFederationSelectHubProject(m)
	case federationModeBrowseHubs:
		return renderFederationBrowseHubs(m)
	case federationModePreview:
		return renderFederationPreview(m)
	case federationModeAdoptConfirm:
		return renderFederationAdoptConfirm(m)
	case federationModeLeavePreview:
		return renderFederationLeavePreview(m)
	case federationModeResult:
		return renderFederationResult(m)
	case federationModeRecovery:
		return renderFederationRecovery(m)
	}
	rowBudget := len(rows)
	if m.height > 0 {
		rowBudget = max(m.height-federationViewChromeRows, 1)
	}
	visible := clipFederationRows(rows, cursor, rowBudget)
	body := []string{
		titleStyle.Render("kata / federation"),
		subtleStyle.Render(fmt.Sprintf("%d spoke federations", len(rows))),
		"",
		subtleStyle.Render(federationHeaderLine(m)),
		subtleStyle.Render(federationSelectedProjectLine(m)),
		"",
		renderFederationHeader(m.width),
	}
	if m.federation.loading {
		body = append(body, subtleStyle.Render("  loading federation status..."))
	} else if m.federation.err != nil {
		body = append(body, errorStyle.Render("  failed to load federation: "+sanitizeForLine(m.federation.err.Error())))
	} else if len(rows) == 0 {
		body = append(body, subtleStyle.Render("  no spoke federation enrollments"))
	} else {
		for _, vr := range visible {
			body = append(body, renderFederationRow(vr.row, vr.index == cursor, m.width))
		}
	}
	body = append(body, "")
	if cursor >= 0 && cursor < len(rows) {
		body = append(body, subtleStyle.Render(federationFooter(rows[cursor], m.width)))
	}
	body = append(body, "")
	body = append(body, renderAuxiliaryFooter(m,
		"[↑/↓ k/j] move  [enter] detail  [esc] back  [r] refresh  [n] enroll  [x] leave  [s] hub spokes  [b] browse hubs  [C] credentials  [?] help"))
	return strings.Join(body, "\n")
}

func renderFederationSelectLocalProject(m Model) string {
	rows := federationLocalProjectRows(m)
	cursor := clampFederationIndex(m.federation.localProjectCursor, len(rows), 0)
	body := federationModeHeader(m, "Select local spoke project")
	for i, row := range rows {
		label := "create new local replica from hub project"
		if !row.createReplica {
			label = row.project.Name
		}
		body = append(body, renderFederationChoice(label, i == cursor))
	}
	body = appendFederationOpErr(body, m)
	body = append(body, "", renderAuxiliaryFooter(m, "[↑/↓ k/j] move  [enter] select  [esc] back"))
	return strings.Join(body, "\n")
}

func renderFederationSelectHub(m Model) string {
	rows := federationHubRows(m)
	cursor := clampFederationIndex(m.federation.hubCursor, len(rows), 0)
	body := federationModeHeader(m, "Select hub daemon")
	if m.federation.draft.SpokeProjectName != "" {
		body = append(body, "local spoke project: "+sanitizeForLine(m.federation.draft.SpokeProjectName))
	}
	if m.federation.draft.CreateReplica {
		body = append(body, "local spoke project: create after selecting hub project")
	}
	body = append(body, "")
	for i, row := range rows {
		label := daemonName(row.target) + " " + federationDaemonEndpoint(row.target) +
			" auth " + daemonAuth(row.target)
		if row.target.resolved.AllowInsecure {
			label += " allow_insecure"
		}
		if daemonTargetsMatch(row.target, m.activeDaemon) {
			label += " (active spoke)"
		}
		body = append(body, renderFederationChoice(label, i == cursor))
	}
	body = appendFederationOpErr(body, m)
	body = append(body, "", renderAuxiliaryFooter(m, "[↑/↓ k/j] move  [enter] select  [esc] back"))
	return strings.Join(body, "\n")
}

func renderFederationSelectHubProject(m Model) string {
	body := federationModeHeader(m, "Select hub project")
	body = append(body,
		"hub daemon: "+sanitizeForLine(daemonName(m.federation.draft.HubTarget))+
			" "+sanitizeForLine(federationDaemonEndpoint(m.federation.draft.HubTarget)),
		"hub auth: "+sanitizeForLine(federationAuthDisplay(
			m.federation.draft.HubTarget,
			m.federation.draft.HubInstance.Auth,
		)),
		fmt.Sprintf("allow_insecure: %t", m.federation.draft.HubTarget.resolved.AllowInsecure),
		"",
	)
	if m.federation.hubProjectsLoading {
		body = append(body, subtleStyle.Render("  loading hub projects..."))
	} else if rows := federationHubProjectRows(m); len(rows) == 0 {
		// Non-selectable placeholder: the key router has no rows to move
		// over, so this line must not render as a highlightable row.
		// Matches renderFederationBrowseHubs' empty case.
		body = append(body, subtleStyle.Render("  no hub projects"))
	} else {
		cursor := clampFederationIndex(m.federation.hubProjectCursor, len(rows), 0)
		for i, row := range rows {
			body = append(body, renderFederationChoice(row.label, i == cursor))
		}
	}
	body = appendFederationOpErr(body, m)
	body = append(body, "", renderAuxiliaryFooter(m, "[↑/↓ k/j] move  [enter] preview  [esc] back"))
	return strings.Join(body, "\n")
}

func renderFederationBrowseHubs(m Model) string {
	target := m.federation.draft.HubTarget
	body := federationModeHeader(m, "Browse catalog hub projects")
	body = append(body,
		"catalog hub: "+sanitizeForLine(daemonName(target))+
			" "+sanitizeForLine(federationDaemonEndpoint(target)),
		"hub auth: "+sanitizeForLine(federationAuthDisplay(target, m.federation.draft.HubInstance.Auth)),
		fmt.Sprintf("allow_insecure: %t", target.resolved.AllowInsecure),
		"mode: read-only",
		"",
	)
	if m.federation.hubProjectsLoading {
		body = append(body, subtleStyle.Render("  loading hub projects..."))
	} else if m.federation.op.err != nil {
		body = append(body, errorStyle.Render("  failed to load hub projects: "+
			sanitizeForLine(m.federation.op.err.Error())))
	} else if rows := federationBrowseHubProjectRows(m); len(rows) == 0 {
		body = append(body, subtleStyle.Render("  no hub projects"))
	} else {
		cursor := clampFederationIndex(m.federation.hubProjectCursor, len(rows), 0)
		for i, row := range rows {
			body = append(body, renderFederationChoice(row.label, i == cursor))
		}
	}
	body = append(body, "", renderAuxiliaryFooter(m, "[↑/↓ k/j] move  [esc] back"))
	return strings.Join(body, "\n")
}

func renderFederationPreview(m Model) string {
	draft := m.federation.draft
	body := federationModeHeader(m, "Enrollment Preview")
	body = append(body,
		"Operation: "+federationOperationLabel(draft.Operation),
		"local spoke project: "+sanitizeForLine(emptyDash(draft.SpokeProjectName)),
		"hub daemon: "+sanitizeForLine(daemonName(draft.HubTarget))+
			" "+sanitizeForLine(federationDaemonEndpoint(draft.HubTarget)),
		"hub auth: "+sanitizeForLine(federationAuthDisplay(draft.HubTarget, draft.HubInstance.Auth)),
		"hub project: "+sanitizeForLine(federationHubProjectBehavior(draft)),
		"requested actor: "+sanitizeForLine(emptyDash(draft.RequestedActor)),
		"spoke name: "+sanitizeForLine(emptyDash(draft.SpokeName)),
		"capabilities: "+sanitizeForLine(draft.DisplayCapabilities),
		fmt.Sprintf("push enabled: %t", draft.PushEnabled),
		fmt.Sprintf("allow_insecure: %t", draft.AllowInsecure),
	)
	if draft.AdoptExisting {
		body = append(body,
			"",
			fmt.Sprintf("this federates local project %q INTO hub project %q",
				sanitizeForLine(emptyDash(draft.SpokeProjectName)),
				sanitizeForLine(emptyDash(draft.HubProjectName))),
			"adoption warning: pre-adoption event history is replaced by snapshot events for federation",
		)
	}
	if draft.Operation == federationOperationRejoin {
		body = append(body,
			"",
			fmt.Sprintf("local project %q previously left this federation and still shares the hub project's identity;",
				sanitizeForLine(draft.SpokeProjectName)),
			fmt.Sprintf("rejoining resumes syncing with hub project %q (edits made while standalone sync to the hub)",
				sanitizeForLine(draft.HubProjectName)),
		)
		if draft.SpokeProjectName != draft.HubProjectName {
			body = append(body,
				"the local project keeps its name; spoke and hub project names do not need to match",
			)
		}
	}
	if draft.BlockedReason != "" {
		body = append(body, "", errorStyle.Render("Blocked: "+sanitizeForLine(draft.BlockedReason)))
	}
	body = appendFederationOpErr(body, m)
	body = append(body, "", renderAuxiliaryFooter(m, "[enter] confirm  [N] spoke name  [esc] back"))
	return strings.Join(body, "\n")
}

// renderFederationAdoptConfirm is the typed-confirmation gate for adoption:
// the consequence is stated in full and the operator must type the local
// project's name before Enter executes.
func renderFederationAdoptConfirm(m Model) string {
	draft := m.federation.draft
	body := federationModeHeader(m, "Confirm Adoption")
	body = append(body,
		fmt.Sprintf("federate local project %q INTO hub project %q?",
			sanitizeForLine(emptyDash(draft.SpokeProjectName)),
			sanitizeForLine(emptyDash(draft.HubProjectName))),
		fmt.Sprintf("%q's issues will be adopted into the hub project; its local event history will be replaced by a record of its current state",
			sanitizeForLine(emptyDash(draft.SpokeProjectName))),
		"",
		fmt.Sprintf("type %q to confirm: %s",
			sanitizeForLine(draft.SpokeProjectName),
			sanitizeForLine(m.federation.adoptConfirmInput)),
	)
	body = appendFederationOpErr(body, m)
	body = append(body, "", renderAuxiliaryFooter(m, "[enter] confirm  [esc] back"))
	return strings.Join(body, "\n")
}

func renderFederationLeavePreview(m Model) string {
	draft := m.federation.leaveDraft
	disposition := draft.Disposition
	if disposition == "" {
		disposition = "detach"
	}
	body := federationModeHeader(m, "Leave Federation")
	body = append(body,
		"local spoke project: "+sanitizeForLine(emptyDash(draft.ProjectName)),
		"hub: "+sanitizeForLine(federationHubDisplay(draft.HubURL)),
		fmt.Sprintf("hub project ID: %d", draft.HubProjectID),
		"local project: "+federationLeaveDispositionLabel(disposition),
		fmt.Sprintf("local-only: %t", draft.LocalOnly),
		"",
	)
	if draft.LocalOnly {
		body = append(body,
			errorStyle.Render("local-only: skipping hub revoke; the enrollment token stays valid until manually revoked"),
			"local teardown only: "+federationLeaveTeardownLabel(disposition),
		)
	} else {
		body = append(body,
			"will revoke the enrollment(s) on the hub, then "+federationLeaveTeardownLabel(disposition),
		)
	}
	if draft.BlockedReason != "" {
		body = append(body, "", errorStyle.Render("Blocked: "+sanitizeForLine(draft.BlockedReason)))
	}
	body = appendFederationOpErr(body, m)
	body = append(body, "",
		renderAuxiliaryFooter(m, "[enter] confirm  [d] keep / archive  [l] local-only  [esc] back"))
	return strings.Join(body, "\n")
}

func federationLeaveDispositionLabel(disposition string) string {
	if disposition == "archive" {
		return "archive — remove the replica (reversible via kata projects restore)"
	}
	return "keep (detach) — standalone with all issues"
}

func federationLeaveTeardownLabel(disposition string) string {
	if disposition == "archive" {
		return "archive the local replica"
	}
	return "detach locally (keep the project standalone)"
}

func renderFederationResult(m Model) string {
	if m.federation.op.kind == federationOpLeave {
		return renderFederationLeaveResult(m)
	}
	result := m.federation.op.enroll
	body := federationModeHeader(m, "Enrollment Result")
	status := "joined"
	if result.Replica.Adopted {
		status = "adopted"
	}
	body = append(body,
		"status: "+status,
		"actor: "+sanitizeForLine(emptyDash(result.Enrollment.Actor)),
		fmt.Sprintf("snapshot count: %d", result.Replica.AdoptionSnapshotCount),
		"hub URL: "+sanitizeForLine(result.HubURL),
		fmt.Sprintf("hub project ID: %d", result.Metadata.ProjectID),
		"hub project UID: "+sanitizeForLine(emptyDash(result.Metadata.ProjectUID)),
		"",
		renderAuxiliaryFooter(m, "[enter] list  [esc] list"),
	)
	return strings.Join(body, "\n")
}

func renderFederationLeaveResult(m Model) string {
	result := m.federation.op.leave
	body := federationModeHeader(m, "Leave Result")
	status := "detached"
	if result.Body.Archived {
		status = "archived"
	}
	revoke := fmt.Sprintf("revoked %d enrollment(s) on the hub", result.RevokedCount)
	if result.SkippedRevoke {
		revoke = "hub revoke skipped (local-only): the enrollment token remains valid until manually revoked"
	} else if result.ProviderReleased {
		revoke = "credential provider confirmed release"
	}
	body = append(body,
		"status: "+status,
		"local spoke project: "+sanitizeForLine(emptyDash(result.Draft.ProjectName)),
		"hub: "+sanitizeForLine(federationHubDisplay(result.Draft.HubURL)),
		revoke,
	)
	if len(result.GlobalEnrollmentIDs) > 0 {
		body = append(body, errorStyle.Render(fmt.Sprintf(
			"warning: global enrollment(s) %s for this spoke remain active and still authorize this project; revoke manually if intended",
			formatEnrollmentIDs(result.GlobalEnrollmentIDs))))
	}
	body = append(body,
		"",
		renderAuxiliaryFooter(m, "[enter] list  [esc] list"),
	)
	return strings.Join(body, "\n")
}

func formatEnrollmentIDs(ids []int64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("#%d", id))
	}
	return strings.Join(parts, ", ")
}

func renderFederationRecovery(m Model) string {
	recovery := m.federation.recovery
	body := federationModeHeader(m, "Enrollment Recovery")
	if recovery.Stage == "metadata" {
		body = append(body, fmt.Sprintf("hub %s: enrollment metadata fetch failed", sanitizeForLine(recovery.HubName)))
	} else {
		body = append(body, "hub: enrollment created", "spoke: join failed")
	}
	if recovery.Err != nil {
		body = append(body, errorStyle.Render(sanitizeForLine(recovery.Err.Error())))
	}
	body = append(body, "token: hidden")
	// The token guess is only a plausible explanation for auth failures (or
	// when no specific error was captured); blaming the token for a 409 sends
	// the operator chasing the wrong problem.
	var apiErr *APIError
	if recovery.Err == nil || (errors.As(recovery.Err, &apiErr) &&
		(apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden)) {
		body = append(body, "the hub enrollment may be single-use, expired, revoked, or invalidated")
	}
	body = append(body,
		"",
		renderAuxiliaryFooter(m, "[R] reveal recovery command  [esc] back"),
	)
	if recovery.Reveal {
		body = append(body,
			"",
			errorStyle.Render("single-use/secret-bearing recovery command"),
			"works only while the hub enrollment remains valid and not revoked",
			"spoke target: "+sanitizeForLine(recovery.SpokeName)+" "+sanitizeForLine(recovery.SpokeEndpoint),
			federationRecoveryCommandString(recovery.Command),
		)
	}
	return strings.Join(body, "\n")
}

func federationModeHeader(m Model, title string) []string {
	return []string{
		titleStyle.Render("kata / federation"),
		subtleStyle.Render(federationHeaderLine(m)),
		subtleStyle.Render(federationSelectedProjectLine(m)),
		"",
		titleStyle.Render(title),
		"",
	}
}

func renderFederationChoice(label string, highlight bool) string {
	prefix := "  "
	if highlight {
		prefix = "▶ "
	}
	line := prefix + sanitizeForLine(label)
	if highlight {
		line = lipgloss.NewStyle().Bold(true).Render(line)
	}
	return line
}

// appendFederationOpErr surfaces the last federation error under the body.
// One error slot serves the browse, enroll and leave flows — they are
// mutually exclusive by mode, and each entry point clears it.
func appendFederationOpErr(body []string, m Model) []string {
	if m.federation.op.err == nil {
		return body
	}
	return append(body, "", errorStyle.Render(sanitizeForLine(m.federation.op.err.Error())))
}

func federationDefaultHubProjectLabel(draft federationDraft, hubProjects []ProjectSummary) string {
	if _, ok := hubProjectByName(hubProjects, draft.SpokeProjectName); ok {
		return fmt.Sprintf("use existing hub project %q; enable federation if needed", draft.SpokeProjectName)
	}
	return fmt.Sprintf("create hub project %q and enable federation", draft.SpokeProjectName)
}

func federationBrowseHubProjectLabel(project ProjectSummary) string {
	return fmt.Sprintf("%d %s", project.ID, project.Name)
}

func federationOperationLabel(operation federationOperation) string {
	switch operation {
	case federationOperationAdoptSameName:
		return "adopt existing local project"
	case federationOperationAdoptSelectedHub:
		return "adopt existing local project into selected hub project"
	case federationOperationCreateReplica:
		return "create new local replica from hub project"
	case federationOperationRejoin:
		return "rejoin: resume syncing a local project that previously left this federation"
	default:
		return "-"
	}
}

func federationHubProjectBehavior(draft federationDraft) string {
	if draft.Operation == federationOperationAdoptSameName {
		if draft.HubProjectID != 0 {
			return fmt.Sprintf("use existing hub project %q; enable federation if needed", draft.HubProjectName)
		}
		return fmt.Sprintf("create hub project %q and enable federation", draft.SpokeProjectName)
	}
	if draft.HubProjectName != "" {
		return draft.HubProjectName
	}
	return "-"
}

func federationRecoveryCommandString(cmd federationRecoveryCommand) string {
	parts := []string{}
	if cmd.SpokeEndpoint != "" && cmd.SpokeEndpoint != "local" {
		parts = append(parts, "KATA_SERVER="+shellWord(cmd.SpokeEndpoint))
		if cmd.SpokeAllowInsecure {
			parts = append(parts, "KATA_ALLOW_INSECURE=1")
		}
		if cmd.SpokeToken != "" {
			parts = append(parts, "KATA_AUTH_TOKEN="+shellWord(cmd.SpokeToken))
		}
	}
	parts = append(parts,
		"kata",
		"federation", "join",
		"--hub-url", shellWord(cmd.HubURL),
		"--hub-project-id", fmt.Sprintf("%d", cmd.HubProjectID),
		"--project", shellWord(cmd.ProjectName),
		"--token", shellWord(cmd.Token),
		"--actor", shellWord(cmd.Actor),
		"--capabilities", shellWord(cmd.Capabilities),
	)
	if cmd.HubProjectUID != "" {
		parts = append(parts, "--hub-project-uid", shellWord(cmd.HubProjectUID))
	}
	if cmd.ReplayHorizonEventID != 0 {
		parts = append(parts, "--replay-horizon", fmt.Sprintf("%d", cmd.ReplayHorizonEventID))
	}
	if cmd.BaselineThroughEventID != 0 {
		parts = append(parts, "--baseline-through", fmt.Sprintf("%d", cmd.BaselineThroughEventID))
	}
	if cmd.PushEnabled {
		parts = append(parts, "--push")
	}
	if cmd.AllowInsecure {
		parts = append(parts, "--allow-insecure")
	}
	if cmd.AdoptExisting {
		parts = append(parts, "--adopt-existing")
	}
	return strings.Join(parts, " ")
}

func shellWord(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.ContainsRune("-_./:=,", r) {
			continue
		}
		return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
	}
	return s
}

type federationVisibleRow struct {
	row   FederationProjectStatus
	index int
}

func clipFederationRows(rows []FederationProjectStatus, cursor, budget int) []federationVisibleRow {
	if budget <= 0 || len(rows) == 0 {
		return nil
	}
	if len(rows) <= budget {
		out := make([]federationVisibleRow, 0, len(rows))
		for i, row := range rows {
			out = append(out, federationVisibleRow{row: row, index: i})
		}
		return out
	}
	start, end := windowBounds(len(rows), cursor, budget)
	out := make([]federationVisibleRow, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, federationVisibleRow{row: rows[i], index: i})
	}
	return out
}

func federationHeaderLine(m Model) string {
	return fmt.Sprintf("Federation for active daemon: %s %s instance %s auth %s",
		sanitizeForLine(daemonName(m.activeDaemon)),
		sanitizeForLine(federationDaemonEndpoint(m.activeDaemon)),
		sanitizeForLine(emptyDash(m.federation.instance.InstanceUID)),
		sanitizeForLine(federationAuthDisplay(m.activeDaemon, m.federation.instance.Auth)),
	)
}

func federationSelectedProjectLine(m Model) string {
	return "selected project: " + sanitizeForLine(federationSelectedProjectDisplay(m))
}

func federationSelectedProjectDisplay(m Model) string {
	if m.federation.draft.Operation == federationOperationRejoin {
		return m.federation.draft.SpokeProjectName + " (rejoin)"
	}
	if m.federation.draft.CreateReplica {
		if m.federation.draft.SpokeProjectName != "" {
			return m.federation.draft.SpokeProjectName + " (new local replica)"
		}
		return "create new local replica from hub project"
	}
	if m.federation.draft.SpokeProjectName != "" {
		return m.federation.draft.SpokeProjectName
	}
	if m.federation.selectedProjectSet {
		if m.federation.selectedProjectName != "" {
			return m.federation.selectedProjectName
		}
		return "none"
	}
	if _, projectName, ok := m.currentFederationProject(); ok {
		return projectName
	}
	return "none"
}

func federationDaemonEndpoint(target daemonTarget) string {
	if target.Local {
		return "local"
	}
	if target.URL != "" {
		return target.URL
	}
	return daemonEndpoint(target)
}

func federationAuthDisplay(target daemonTarget, auth AuthInfo) string {
	base := federationAuthBase(target, auth)
	actor := strings.TrimSpace(auth.Actor)
	if actor != "" {
		return base + " actor " + actor
	}
	kind := strings.TrimSpace(auth.Kind)
	if kind == "trusted_proxy_absent" {
		return "trusted-proxy missing actor"
	}
	if base != "token" || kind == "" || kind == "none" {
		return base
	}
	switch kind {
	case "static_token":
		return base + " static"
	case "bootstrap":
		return base + " bootstrap"
	default:
		return base + " " + kind
	}
}

func federationAuthBase(target daemonTarget, auth AuthInfo) string {
	kind := strings.TrimSpace(auth.Kind)
	switch kind {
	case "db_token", "static_token", "bootstrap":
		return "token"
	case "trusted_proxy", "trusted_proxy_absent":
		return "trusted-proxy"
	default:
		return daemonAuth(target)
	}
}

func renderFederationHeader(width int) string {
	return federationRowLayout("Project", "Hub", "Actor", "Push", "Pending", "Sync", "Badges", width, false)
}

func renderFederationRow(row FederationProjectStatus, highlight bool, width int) string {
	push := "off"
	if row.PushEnabled {
		push = "push"
	}
	sync := "never"
	if row.LastSuccessfulSyncAt != nil {
		sync = humanizeRelative(*row.LastSuccessfulSyncAt)
	} else if row.LastError != nil {
		sync = "error"
	}
	return federationRowLayout(
		sanitizeForLine(row.ProjectName),
		sanitizeForLine(federationHubDisplay(row.HubURL)),
		sanitizeForLine(emptyDash(row.BoundActor)),
		push,
		fmt.Sprintf("%d", row.PendingPushCount),
		sync,
		federationBadges(row),
		width,
		highlight,
	)
}

func federationRowLayout(project, hub, actor, push, pending, sync, badges string, width int, highlight bool) string {
	const (
		hubW     = 22
		actorW   = 12
		pushW    = 6
		pendingW = 7
		syncW    = 12
		gap      = 2
	)
	badgesW := 22
	if width >= 120 {
		badgesW = 36
	}
	projectW := max(width-(hubW+actorW+pushW+pendingW+syncW+badgesW+6*gap)-2, 10)
	cursor := "  "
	if highlight {
		cursor = "▶ "
	}
	line := cursor + padToWidth(project, projectW) +
		strings.Repeat(" ", gap) + padToWidth(hub, hubW) +
		strings.Repeat(" ", gap) + padToWidth(actor, actorW) +
		strings.Repeat(" ", gap) + padToWidth(push, pushW) +
		strings.Repeat(" ", gap) + padL(pending, pendingW) +
		strings.Repeat(" ", gap) + padToWidth(sync, syncW) +
		strings.Repeat(" ", gap) + padToWidth(badges, badgesW)
	if highlight {
		line = lipgloss.NewStyle().Bold(true).Render(line)
	}
	return line
}

func federationBadges(row FederationProjectStatus) string {
	badges := []string{}
	if row.AllowInsecure {
		badges = append(badges, "insecure")
	}
	if row.ActiveQuarantineCount > 0 {
		badges = append(badges, "quarantine")
	}
	if row.ResetBlocker != "" {
		badges = append(badges, "reset")
	}
	if row.UnresolvedViolationCount > 0 {
		badges = append(badges, "violations")
	}
	if len(badges) == 0 {
		return "-"
	}
	return strings.Join(badges, ",")
}

func federationFooter(row FederationProjectStatus, width int) string {
	text := fmt.Sprintf("hub %s/project %d · actor %s · credential %s",
		sanitizeForLine(row.HubURL),
		row.HubProjectID,
		sanitizeForLine(emptyDash(row.BoundActor)),
		sanitizeForLine(emptyDash(row.CredentialStatus)),
	)
	return truncate(text, width)
}

func renderFederationDetail(m Model, rows []FederationProjectStatus, cursor int) string {
	if cursor < 0 || cursor >= len(rows) {
		body := []string{
			titleStyle.Render("kata / federation"),
			subtleStyle.Render(federationHeaderLine(m)),
			subtleStyle.Render(federationSelectedProjectLine(m)),
			"",
			subtleStyle.Render("no federation selected"),
		}
		if m.modal != modalNone {
			body = append(body, "", renderAuxiliaryFooter(m, ""))
		}
		return strings.Join(fitFederationLines(body, m.height), "\n")
	}
	header, body, footer := federationDetailLayout(m, rows[cursor])
	return renderFederationDetailWindow(header, body, footer, m.height, m.federation.detailScroll)
}

// federationDetailLayout splits the detail screen into the rows that stay at
// the top, the rows that scroll, and the footer. The renderer and the scroll
// keys share it so both count the same rows.
func federationDetailLayout(m Model, row FederationProjectStatus) (header, body, footer []string) {
	header = []string{titleStyle.Render("kata / federation")}
	hubError, decoded := federationLastHubError(row)
	if decoded {
		for _, line := range termtext.Wrap("error: "+sanitizeForLine(hubError.Code), m.width) {
			header = append(header, errorStyle.Render(line))
		}
	}
	add := func(style lipgloss.Style, lines ...string) {
		for _, line := range lines {
			for _, wrapped := range termtext.Wrap(line, m.width) {
				body = append(body, style.Render(wrapped))
			}
		}
	}
	plain := lipgloss.NewStyle()
	add(subtleStyle, federationHeaderLine(m), federationSelectedProjectLine(m))
	body = append(body, "")
	if row.LastError != nil {
		if decoded {
			for i, part := range strings.Split(*row.LastError, "\n") {
				partRow := row
				partRow.LastError = &part
				if i > 0 {
					partRow.LastErrorAt = nil
					body = append(body, "")
				}
				if partError, ok := hubfederation.ParseHubError(part); ok {
					if partError.Code != "federation_cursor_ahead" {
						partError.Message = partError.Code + ": " + partError.Message
					}
					body = append(body, federationHubErrorLines(m.width, partRow, partError)...)
				} else {
					add(plain, formatOptionalError(partRow))
				}
			}
		} else {
			add(plain, "last error: "+formatOptionalError(row))
		}
		body = append(body, "")
	}
	if row.Embedding != nil {
		body = append(body, federationEmbeddingLines(row.Embedding, m.width)...)
		body = append(body, "")
	}
	add(titleStyle, sanitizeForLine(row.ProjectName))
	add(plain,
		"hub URL: "+sanitizeForLine(row.HubURL),
		fmt.Sprintf("hub project ID: %d", row.HubProjectID),
		"hub project UID: "+sanitizeForLine(emptyDash(row.HubProjectUID)),
		"actor: "+sanitizeForLine(emptyDash(row.BoundActor)),
		"capabilities: "+sanitizeForLine(hubfederation.DisplayCapabilities(row.Capabilities)),
		fmt.Sprintf("push enabled: %t", row.PushEnabled),
		"credential: "+sanitizeForLine(emptyDash(row.CredentialStatus)),
		fmt.Sprintf("allow_insecure: %t", row.AllowInsecure),
	)
	body = append(body, "")
	add(plain,
		fmt.Sprintf("pull cursor: %d", row.PullCursorEventID),
		fmt.Sprintf("push cursor: %d", row.PushCursorEventID),
		fmt.Sprintf("pending push: %d", row.PendingPushCount),
		fmt.Sprintf("pending push high water: %d", row.PendingPushHighWaterEventID),
		fmt.Sprintf("pending claims: %d", row.PendingClaimCount),
		fmt.Sprintf("live claims: %d", row.LiveClaimCount),
		fmt.Sprintf("quarantine count: %d", row.ActiveQuarantineCount),
	)
	for _, quarantine := range row.ActiveQuarantines {
		add(plain, fmt.Sprintf(
			"quarantine #%d: %s events %d-%d at %s: %s",
			quarantine.ID,
			sanitizeForLine(quarantine.Direction),
			quarantine.FirstEventID,
			quarantine.LastEventID,
			quarantine.CreatedAt.UTC().Format("2006-01-02 15:04:05Z"),
			sanitizeForLine(quarantine.Error),
		))
	}
	add(plain,
		"reset blocker: "+sanitizeForLine(emptyDash(row.ResetBlocker)),
		fmt.Sprintf("claim violations: %d unresolved, %d recent", row.UnresolvedViolationCount, row.RecentViolationCount),
		"last pull success: "+formatOptionalTime(row.LastPullSuccessAt),
		"last push success: "+formatOptionalTime(row.LastPushSuccessAt),
		"last sync success: "+formatOptionalTime(row.LastSuccessfulSyncAt),
	)
	if row.LastError == nil {
		add(plain, "last error: "+formatOptionalError(row))
	}
	body = append(body, "")
	footerText := "[↑↓] scroll  [esc] back  [r] refresh  [q] quit  [?] help"
	if m.width > 0 && m.width < 60 {
		footerText = "[↑↓] scroll  [esc] back\n[r] refresh  [q] quit  [?] help"
	}
	footer = strings.Split(renderAuxiliaryFooter(m, footerText), "\n")
	// A header that leaves no body row scrolls with the body instead.
	if m.height > 0 && federationDetailBodyRows(header, footer, m.height) == 0 {
		header, body = nil, slices.Concat(header, body)
	}
	return header, body, footer
}

// federationLastHubError decodes a restored hub's error envelope from the
// stored last error. Other errors display as stored.
func federationLastHubError(row FederationProjectStatus) (api.ErrorBody, bool) {
	if row.LastError == nil {
		return api.ErrorBody{}, false
	}
	for _, part := range strings.Split(*row.LastError, "\n") {
		if hubError, ok := hubfederation.ParseHubError(part); ok && hubError.Code == "federation_cursor_ahead" {
			return hubError, true
		}
	}
	return api.ErrorBody{}, false
}

// federationHubErrorLines shows a decoded hub error as the request that
// failed, the message, and each hint paragraph. A trailing https:// address
// gets its own rows, broken only after slashes, each linked to the full
// address it displays.
func federationHubErrorLines(width int, row FederationProjectStatus, hubError api.ErrorBody) []string {
	label := "last error:"
	if row.LastErrorAt != nil {
		label += " " + formatOptionalTime(row.LastErrorAt)
	}
	lines := termtext.Wrap(label, width)
	wrapAt := func(text string, breakpoints string) []string {
		if width <= 0 {
			return []string{text}
		}
		return strings.Split(ansi.Wrap(text, width, breakpoints), "\n")
	}
	request, _, _ := strings.Cut(*row.LastError, "{")
	if request = strings.TrimSuffix(strings.TrimSpace(sanitizeForLine(request)), ":"); request != "" {
		for _, line := range wrapAt(request, "/") {
			lines = append(lines, subtleStyle.Render(strings.TrimRight(line, " ")))
		}
	}
	paragraphs := append([]string{hubError.Message}, strings.Split(hubError.Hint, "\n\n")...)
	for _, paragraph := range paragraphs {
		paragraph = sanitizeForLine(paragraph)
		if strings.TrimSpace(paragraph) == "" {
			continue
		}
		lines = append(lines, "")
		text, link := paragraph, ""
		if i := strings.LastIndexByte(paragraph, ' '); strings.HasPrefix(paragraph[i+1:], "https://") {
			text, link = strings.TrimSpace(paragraph[:i+1]), paragraph[i+1:]
		}
		if text != "" {
			lines = append(lines, termtext.Wrap(text, width)...)
		}
		if link == "" {
			continue
		}
		// Each row gets its own link id: Bubble Tea's renderer resets a link
		// at a row's end without forgetting it, so a row whose link equals
		// the row above would be drawn unlinked.
		for i, line := range wrapAt(link, "/") {
			lines = append(lines, ansi.SetHyperlink(link, fmt.Sprintf("id=guide-%d", i))+lipgloss.NewStyle().Underline(true).Render(line)+ansi.ResetHyperlink())
		}
	}
	return lines
}

// federationDetailBodyRows is how many scrolling rows fit between the fixed
// header and the footer, leaving one row for the "..." marker. Zero means the
// header, footer, and one body row don't fit.
func federationDetailBodyRows(header, footer []string, height int) int {
	return max(0, height-len(header)-len(footer)-1)
}

// federationDetailScrollLimit is the last offset that still fills the body
// rows. Zero when the detail fits or no spoke is selected.
func federationDetailScrollLimit(m Model) int {
	rows := federationSpokeStatuses(m.federation.statuses)
	cursor := clampFederationCursor(m.federation.cursor, rows)
	if m.height <= 0 || cursor < 0 || cursor >= len(rows) {
		return 0
	}
	header, body, footer := federationDetailLayout(m, rows[cursor])
	if len(header)+len(body)+len(footer) <= m.height {
		return 0
	}
	return max(0, len(body)-federationDetailBodyRows(header, footer, m.height))
}

func renderFederationDetailWindow(header, body, footer []string, height, offset int) string {
	if height <= 0 || len(header)+len(body)+len(footer) <= height {
		return strings.Join(slices.Concat(header, body, footer), "\n")
	}
	budget := federationDetailBodyRows(header, footer, height)
	if budget == 0 {
		return strings.Join(footer[max(0, len(footer)-height):], "\n")
	}
	start := min(max(0, offset), len(body)-budget)
	marker := ""
	if start+budget < len(body) {
		marker = subtleStyle.Render("...")
	}
	return strings.Join(slices.Concat(header, body[start:start+budget], []string{marker}, footer), "\n")
}

func federationEmbeddingLines(status *api.FederationEmbeddingStatus, width int) []string {
	var lines []string
	for _, field := range status.DisplayFields() {
		lines = append(lines, termtext.Wrap(sanitizeForLine(field), width)...)
	}
	return lines
}

func fitFederationLines(lines []string, height int) []string {
	if height <= 0 || len(lines) <= height {
		return lines
	}
	if height == 1 {
		return []string{lines[len(lines)-1]}
	}
	out := make([]string, 0, height)
	out = append(out, lines[:height-2]...)
	out = append(out, subtleStyle.Render("..."))
	out = append(out, lines[len(lines)-1])
	return out
}

func federationHubDisplay(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && u.Host != "" {
		return u.Host
	}
	if raw != "" {
		return raw
	}
	return "-"
}

func emptyDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func formatOptionalTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05Z")
}

func formatOptionalError(row FederationProjectStatus) string {
	if row.LastError == nil {
		return "-"
	}
	if row.LastErrorAt == nil {
		return sanitizeForLine(*row.LastError)
	}
	return row.LastErrorAt.UTC().Format("2006-01-02 15:04:05Z") + " " + sanitizeForLine(*row.LastError)
}
