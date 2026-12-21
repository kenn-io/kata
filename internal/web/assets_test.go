package web

import (
	"maps"
	"os"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandlerReleaseStatusRejectsCompilationStub(t *testing.T) {
	stub := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("Kata UI assets are not built")},
	}
	_, release, err := newHandlerWithReleaseStatus(stub)
	require.NoError(t, err)
	assert.False(t, release)
	assert.Error(t, validateReleaseDistribution(stub))
}

func TestHandlerReleaseStatusAcceptsProductionMarkerAndManifest(t *testing.T) {
	files := fstest.MapFS{
		"index.html":             &fstest.MapFile{Data: []byte(`<meta name="kata-web-distribution" content="production"><link rel="icon" href="./favicon.ico"><link rel="icon" href="./icon.svg"><link rel="apple-touch-icon" href="./apple-touch-icon.png"><script src="/assets/app-a1b2c3d4.js"></script>`)},
		".vite/manifest.json":    &fstest.MapFile{Data: []byte(`{"entry":{"file":"assets/app-a1b2c3d4.js","isEntry":true}}`)},
		"assets/app-a1b2c3d4.js": &fstest.MapFile{Data: []byte("export const ready = true")},
	}
	addTestReleaseIcons(t, files)
	_, release, err := newHandlerWithReleaseStatus(files)
	require.NoError(t, err)
	assert.True(t, release)
	assert.NoError(t, validateReleaseDistribution(files))
}

func TestReleaseDistributionRequiresLinkedIcons(t *testing.T) {
	files := fstest.MapFS{
		"index.html":             {Data: []byte(`<meta name="kata-web-distribution" content="production"><link rel="icon" href="./favicon.ico"><link rel="icon" href="./icon.svg"><link rel="apple-touch-icon" href="./apple-touch-icon.png">`)},
		".vite/manifest.json":    {Data: []byte(`{"entry":{"file":"assets/app-a1b2c3d4.js","isEntry":true}}`)},
		"assets/app-a1b2c3d4.js": {Data: []byte("export {}")},
	}
	addTestReleaseIcons(t, files)
	for _, name := range []string{"favicon.ico", "icon.svg", "apple-touch-icon.png"} {
		t.Run(name, func(t *testing.T) {
			missing := make(fstest.MapFS, len(files))
			for key, file := range files {
				if key != name {
					missing[key] = file
				}
			}
			require.ErrorContains(t, validateReleaseDistribution(missing), name)
		})
	}
	t.Run("missing link", func(t *testing.T) {
		withoutLink := maps.Clone(files)
		withoutLink["index.html"] = &fstest.MapFile{Data: []byte(`<meta name="kata-web-distribution" content="production">`)}
		require.ErrorContains(t, validateReleaseDistribution(withoutLink), "missing icon links")
	})
	t.Run("invalid png", func(t *testing.T) {
		invalid := maps.Clone(files)
		invalid["apple-touch-icon.png"] = &fstest.MapFile{Data: []byte("not a png")}
		require.ErrorContains(t, validateReleaseDistribution(invalid), "apple-touch-icon.png")
	})
}

func addTestReleaseIcons(t *testing.T, files fstest.MapFS) {
	t.Helper()
	for name, source := range map[string]string{
		"favicon.ico":          "../../assets/icons/favicon.ico",
		"icon.svg":             "../../docs/website/favicon.svg",
		"apple-touch-icon.png": "../../assets/icons/apple-touch-icon.png",
	} {
		data, err := os.ReadFile(source) //nolint:gosec // Paths are fixed repository fixtures.
		require.NoError(t, err)
		files[name] = &fstest.MapFile{Data: data}
	}
}

func TestWebHandlerRejectsUnsafeManifestAssetPaths(t *testing.T) {
	unsafeManifests := map[string]string{ //nolint:gosec // Deliberately credential-like filenames exercise rejection.
		"escape":     `{"entry":{"file":"../outside.js"}}`,
		"absolute":   `{"entry":{"file":"/assets/app.js"}}`,
		"hidden":     `{"entry":{"file":"assets/.hidden.js"}}`,
		"credential": `{"entry":{"file":"assets/client.pem"}}`,
	}
	for name, manifest := range unsafeManifests {
		t.Run(name, func(t *testing.T) {
			_, err := NewHandler(fstest.MapFS{
				"index.html":          &fstest.MapFile{Data: []byte("stub")},
				".vite/manifest.json": &fstest.MapFile{Data: []byte(manifest)},
			})
			assert.Error(t, err)
		})
	}
}

func TestWebHandlerRejectsMalformedManifest(t *testing.T) {
	_, err := NewHandler(fstest.MapFS{
		"index.html":          &fstest.MapFile{Data: []byte("stub")},
		".vite/manifest.json": &fstest.MapFile{Data: []byte(`{"entry":`)},
	})
	assert.Error(t, err)
}
