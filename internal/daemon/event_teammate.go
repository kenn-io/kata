package daemon

import (
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/transcript"
)

// withEventTeammate runs after general authentication. Self-authenticating
// claim routes validate contribution when they resolve their principal.
// Contribution never supplies a principal or any comment/routing identity.
func withEventTeammate(next http.Handler, selfAuthenticated selfAuthenticatedRouteMatcher) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle := ""
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if _, present := r.Header[http.CanonicalHeaderKey(selection.Header)]; present {
				handle = r.Header.Get(selection.Header)
				if !selfAuthenticated.matches(r) {
					if err := teammate.Validate(handle); err != nil {
						api.WriteEnvelope(w, http.StatusBadRequest, "invalid_teammate", err.Error())
						return
					}
				}
			}
		}
		// Each request owns its contribution, even if the daemon's parent
		// context inherited a selection when it was launched.
		stamp := transcript.Stamp{}
		if (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete) && !strings.HasSuffix(r.URL.Path, "/actions/close") {
			values := r.Header.Values(transcript.Header)
			if len(values) == 1 {
				stamp = transcript.Decode(values[0])
			}
		}
		r = r.WithContext(db.WithEventTranscript(selection.WithRequest(r.Context(), handle), stamp))
		next.ServeHTTP(w, r)
	})
}
