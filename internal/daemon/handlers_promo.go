package daemon

import (
	"encoding/json/v2"
	"net/http"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/promo"
)

// registerPromoHandler gives the bundled web UI the one-time Kenn app notice.
// Only the owner's own browser session on a daemon without accounts gets it, so
// shared, proxied and embedded servers never show it. The route stays out of the
// API contract because nothing else uses it.
func registerPromoHandler(mux *http.ServeMux, cfg httpd.Config) {
	mux.HandleFunc(http.MethodPost+" "+httpd.PromoClaimPath, func(w http.ResponseWriter, r *http.Request) {
		principal, _ := httpd.PrincipalFromContext(r.Context())
		home, err := config.KataHome()
		if err != nil || principal.Kind != httpd.PrincipalWebLocal || !promo.Claim(home, cfg.DisablePromo) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, struct {
			Text string `json:"text"`
			URL  string `json:"url"`
		}{promo.Text, promo.URL})
	})
}
