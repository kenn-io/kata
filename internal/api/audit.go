package api //nolint:revive // wire-types package

import (
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// Resolve distinguishes omitted selectors from explicitly blank ones.
func (*AuditClosesRequest) Resolve(ctx huma.Context) []error {
	u := ctx.URL()
	q := u.Query()
	for _, name := range []string{"issue", "session"} {
		for _, value := range q[name] {
			if strings.TrimSpace(value) == "" {
				return []error{NewError(400, "validation", name+" must not be blank", "", nil)}
			}
		}
	}
	return nil
}
