package web

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
)

//go:embed all:dist
var embeddedDistribution embed.FS

// NewEmbeddedHandler serves the distribution compiled into the Kata binary.
func NewEmbeddedHandler() (http.Handler, error) {
	files, err := embeddedFiles()
	if err != nil {
		return nil, err
	}
	return NewHandler(files)
}

// NewEmbeddedHandlerWithReleaseStatus also reports whether the embedded assets are a release distribution.
func NewEmbeddedHandlerWithReleaseStatus() (http.Handler, bool, error) {
	files, err := embeddedFiles()
	if err != nil {
		return nil, false, err
	}
	return newHandlerWithReleaseStatus(files)
}

func newHandlerWithReleaseStatus(files fs.FS) (http.Handler, bool, error) {
	h, err := newHandler(files)
	if err != nil {
		return nil, false, err
	}
	return h, validateReleaseCatalog(files, h.index, h.assets) == nil, nil
}

func embeddedFiles() (fs.FS, error) {
	files, err := fs.Sub(embeddedDistribution, "dist")
	if err != nil {
		return nil, fmt.Errorf("open embedded web distribution: %w", err)
	}
	return files, nil
}

// ValidateEmbeddedRelease rejects the compilation stub and incomplete release
// distributions. Installers and release smoke tests call this through the
// hidden CLI verifier after the final binary has been assembled.
func ValidateEmbeddedRelease() error {
	files, err := embeddedFiles()
	if err != nil {
		return err
	}
	if err := validateReleaseDistribution(files); err != nil {
		return err
	}
	return validateReleaseResponses(files)
}

func validateReleaseResponses(files fs.FS) error {
	handler, err := NewHandler(files)
	if err != nil {
		return err
	}
	for _, name := range []string{"favicon.ico", "icon.svg", "apple-touch-icon.png"} {
		want, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("read release icon %s: %w", name, err)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequestWithContext(context.Background(), method, "/"+name, nil))
			if response.Code != http.StatusOK || response.Header().Get("Content-Type") != contentTypeFor(name) || response.Header().Get("X-Content-Type-Options") != "nosniff" {
				return fmt.Errorf("invalid release icon response for %s %s", method, name)
			}
			if method == http.MethodGet && !bytes.Equal(response.Body.Bytes(), want) || method == http.MethodHead && response.Body.Len() != 0 {
				return fmt.Errorf("invalid release icon body for %s %s", method, name)
			}
		}
	}
	return nil
}
