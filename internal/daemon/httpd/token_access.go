package httpd

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
)

const (
	tokenReadOnlyCode    = "token_read_only"
	tokenReadOnlyMessage = "this token is read-only; use a token with write access"
)

func errTokenReadOnly() error {
	return api.NewError(http.StatusForbidden, tokenReadOnlyCode, tokenReadOnlyMessage, "", nil)
}

// readOnlyTokenOperationAllowed reports whether a read-only token may call
// operationID. Read operations are allowed; they include the MCP event
// subscription routes, which store only a subscription whose inbox-change
// pings carry no issue or project content. Three other operations change
// nothing a reader can see:
//   - getIssueSyncStatus: a status read tagged manage with the other issue-sync
//     routes; its handler admits every identity token.
//   - resolveProject: resolves by name, alias, or start_path with attach
//     disabled so it never attaches an alias or repairs .kata.toml.
//   - captureTelemetryEvent: anonymous usage capture with no project data. The
//     CLI, TUI and MCP send it with the caller's token, and the issue-scoped
//     allowlist admits it for the same reason.
//
// Unknown operations are refused.
func readOnlyTokenOperationAllowed(operationID string) bool {
	switch operationID {
	case "getIssueSyncStatus", "resolveProject", "captureTelemetryEvent":
		return true
	}
	policy, ok := LookupHostOperationPolicy(operationID)
	return ok && policy.Capability == hostCapabilityRead
}

// withReadOnlyTokens refuses every other operation for a read-only principal
// with 403 token_read_only. It runs before project authorization, so the
// refusal depends only on the operation and reveals nothing about projects.
func withReadOnlyTokens(humaAPI huma.API) {
	humaAPI.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		principal, ok := PrincipalFromContext(ctx.Context())
		if ok && principal.ReadOnly() {
			op := ctx.Operation()
			if op == nil || !readOnlyTokenOperationAllowed(op.OperationID) {
				writeHostAccessError(ctx, http.StatusForbidden, tokenReadOnlyCode, tokenReadOnlyMessage)
				return
			}
		}
		next(ctx)
	})
}
