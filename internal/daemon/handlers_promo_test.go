package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/promo"
)

func TestPromoClaim(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, home)
	}
	t.Setenv(promo.OptOutEnv, "")
	t.Setenv("KATA_HOME", t.TempDir())
	claim := func(kind httpd.PrincipalKind, disabled bool) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		registerPromoHandler(mux, httpd.Config{DisablePromo: disabled})
		ctx := httpd.WithWebSession(t.Context(), httpd.Principal{Kind: kind})
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodPost, httpd.PromoClaimPath, nil))
		return recorder
	}

	assert.Equal(t, http.StatusNoContent, claim(httpd.PrincipalDBToken, false).Code, "account on a shared daemon")
	assert.Equal(t, http.StatusNoContent, claim(httpd.PrincipalWebLocal, true).Code, "opted out")
	first := claim(httpd.PrincipalWebLocal, false)
	assert.Equal(t, http.StatusOK, first.Code)
	assert.JSONEq(t, `{"text":"`+promo.Text+`","url":"`+promo.URL+`"}`, first.Body.String())
	assert.Equal(t, http.StatusNoContent, claim(httpd.PrincipalWebLocal, false).Code, "already seen")
}
