package daemon

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
)

type uiLocalSessionRequest = api.UILocalSessionRequest
type uiLoginRequest = api.UILoginRequest
type uiSessionResponse = api.UISessionResponse

func registerUISessionHandlers(mux *http.ServeMux, manager *httpd.WebSessionManager) {
	mux.HandleFunc(http.MethodPost+" /api/v1/ui/session/login", func(w http.ResponseWriter, r *http.Request) {
		var input uiLoginRequest
		if err := decodeUIJSON(r, &input); err != nil {
			api.WriteEnvelope(w, http.StatusBadRequest, "validation", "invalid login request")
			return
		}
		issued, err := manager.Login(r.Context(), input.Token, input.ReturnPath)
		if err != nil {
			api.WriteEnvelope(w, http.StatusUnauthorized, "login_invalid", "login token invalid")
			return
		}
		issueHTTPSession(w, manager, issued)
	})

	mux.HandleFunc(http.MethodPost+" /api/v1/ui/session/local", func(w http.ResponseWriter, r *http.Request) {
		var input uiLocalSessionRequest
		if err := decodeUIJSON(r, &input); err != nil {
			api.WriteEnvelope(w, http.StatusBadRequest, "validation", "invalid local session request")
			return
		}
		issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, input.ReturnPath)
		if err != nil {
			api.WriteEnvelope(w, http.StatusBadRequest, "validation", "invalid local session request")
			return
		}
		issueHTTPSession(w, manager, issued)
	})

	mux.HandleFunc(http.MethodPost+" /api/v1/ui/session/proxy", func(w http.ResponseWriter, r *http.Request) {
		var input uiLocalSessionRequest
		if err := decodeUIJSON(r, &input); err != nil {
			api.WriteEnvelope(w, http.StatusBadRequest, "validation", "invalid proxy session request")
			return
		}
		principal, ok := httpd.PrincipalFromContext(r.Context())
		if !ok || principal.Kind != httpd.PrincipalTrustedProxy {
			api.WriteEnvelope(w, http.StatusUnauthorized, "proxy_auth_required", "trusted proxy principal required")
			return
		}
		issued, err := manager.IssueSession(principal, input.ReturnPath)
		if err != nil {
			api.WriteEnvelope(w, http.StatusBadRequest, "validation", "invalid proxy session request")
			return
		}
		issueHTTPSession(w, manager, issued)
	})

	mux.HandleFunc(http.MethodDelete+" /api/v1/ui/session", func(w http.ResponseWriter, r *http.Request) {
		manager.Logout(r.Header.Get(httpd.WebSessionHeader))
		w.WriteHeader(http.StatusNoContent)
	})
}

func issueHTTPSession(w http.ResponseWriter, manager *httpd.WebSessionManager, issued httpd.IssuedWebSession) {
	http.SetCookie(w, manager.Cookie(issued.Cookie))
	actorPolicy := "request"
	if issued.Principal.Actor != "" {
		actorPolicy = "identity"
	}
	var allowedActions []string
	if issued.Principal.Scope != nil {
		allowedActions = httpd.IssueScopedAllowedActions(issued.Writable)
	}
	writeUIJSON(w, http.StatusOK, uiSessionResponse{
		Session: issued.Session, CSRF: issued.CSRF, ReturnPath: issued.ReturnPath,
		Writable: issued.Writable, Updates: issued.Updates, ActorPolicy: actorPolicy,
		Scope: httpd.TokenScopeOut(issued.Principal.Scope), ExpiresAt: issued.Principal.ExpiresAt,
		AllowedActions:        allowedActions,
		CloseRequiresEvidence: issued.Principal.Kind == httpd.PrincipalDBToken,
		TokenAuditRead:        httpd.PrincipalTokenAuditReadAllowed(issued.Principal),
	})
}

func decodeUIJSON(r *http.Request, target any) error {
	defer func() { _ = r.Body.Close() }()
	decoder := jsontext.NewDecoder(io.LimitReader(r.Body, 16<<10))
	if err := json.UnmarshalDecode(decoder, target, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain one JSON value")
	}
	return nil
}

func writeUIJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, value)
}
