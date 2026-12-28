// Package web serves the embedded Kata browser application.
package web

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

const viteManifestPath = ".vite/manifest.json"
const productionDistributionMarker = `<meta name="kata-web-distribution" content="production"`

type assetCatalog struct {
	immutable map[string]struct{}
}

type viteManifestEntry struct {
	File   string   `json:"file"`
	CSS    []string `json:"css"`
	Assets []string `json:"assets"`
}

func loadAssetCatalog(files fs.FS) (assetCatalog, error) {
	catalog := assetCatalog{immutable: make(map[string]struct{})}
	data, err := fs.ReadFile(files, viteManifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return catalog, nil
	}
	if err != nil {
		return assetCatalog{}, fmt.Errorf("read Vite manifest: %w", err)
	}
	var manifest map[string]viteManifestEntry
	if err := json.Unmarshal(data, &manifest); err != nil {
		return assetCatalog{}, fmt.Errorf("parse Vite manifest: %w", err)
	}
	for _, entry := range manifest {
		assets := append([]string{entry.File}, entry.CSS...)
		assets = append(assets, entry.Assets...)
		for _, name := range assets {
			if name == "" {
				continue
			}
			if !safeAssetName(name) {
				return assetCatalog{}, fmt.Errorf("vite manifest contains unsafe asset path %q", name)
			}
			info, err := fs.Stat(files, name)
			if err != nil {
				return assetCatalog{}, fmt.Errorf("vite manifest asset %q: %w", name, err)
			}
			if !info.Mode().IsRegular() {
				return assetCatalog{}, fmt.Errorf("vite manifest asset %q is not a regular file", name)
			}
			catalog.immutable[name] = struct{}{}
		}
	}
	return catalog, nil
}

func validateReleaseDistribution(files fs.FS) error {
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		return fmt.Errorf("read release web index: %w", err)
	}
	catalog, err := loadAssetCatalog(files)
	if err != nil {
		return err
	}
	return validateReleaseCatalog(files, index, catalog)
}

func validateReleaseCatalog(files fs.FS, index []byte, catalog assetCatalog) error {
	if !bytes.Contains(index, []byte(productionDistributionMarker)) {
		return errors.New("embedded web distribution is the compilation stub or lacks its production marker")
	}
	if _, err := fs.Stat(files, viteManifestPath); err != nil {
		return fmt.Errorf("release Vite manifest: %w", err)
	}
	if len(catalog.immutable) == 0 {
		return errors.New("release Vite manifest has no embedded assets")
	}
	return validateReleaseIcons(files, index)
}

func validateReleaseIcons(files fs.FS, index []byte) error {
	wanted := map[string]string{"./favicon.ico": "icon", "./icon.svg": "icon", "./apple-touch-icon.png": "apple-touch-icon"}
	tokens := html.NewTokenizer(bytes.NewReader(index))
	for tokens.Next() != html.ErrorToken {
		tag := tokens.Token()
		if tag.Data != "link" {
			continue
		}
		var href, rel string
		for _, attr := range tag.Attr {
			switch attr.Key {
			case "href":
				href = attr.Val
			case "rel":
				rel = attr.Val
			}
		}
		if wanted[href] == rel && rel != "" {
			delete(wanted, href)
		}
	}
	if len(wanted) != 0 {
		return fmt.Errorf("release index missing icon links: %v", wanted)
	}
	for _, name := range []string{"favicon.ico", "icon.svg", "apple-touch-icon.png"} {
		data, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("release icon %s: %w", name, err)
		}
		switch name {
		case "favicon.ico":
			if len(data) < 22 || !bytes.Equal(data[:4], []byte{0, 0, 1, 0}) {
				return fmt.Errorf("invalid %s", name)
			}
			count := int(binary.LittleEndian.Uint16(data[4:6]))
			found := false
			if count == 0 || len(data) < 6+16*count {
				return fmt.Errorf("invalid %s directory", name)
			}
			for i := range count {
				entry := data[6+16*i:][:16]
				size, offset := uint64(binary.LittleEndian.Uint32(entry[8:12])), uint64(binary.LittleEndian.Uint32(entry[12:16]))
				if size == 0 || offset < uint64(6+16*count) || offset+size > uint64(len(data)) {
					return fmt.Errorf("invalid %s image", name)
				}
				if entry[0] == 32 && entry[1] == 32 {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("%s lacks 32x32 image", name)
			}
		case "icon.svg":
			decoder := xml.NewDecoder(bytes.NewReader(data))
			for {
				token, err := decoder.Token()
				if err == io.EOF {
					return fmt.Errorf("invalid %s", name)
				}
				if err != nil {
					return fmt.Errorf("invalid %s: %w", name, err)
				}
				if start, ok := token.(xml.StartElement); ok {
					if start.Name.Local != "svg" || start.Name.Space != "http://www.w3.org/2000/svg" {
						return fmt.Errorf("invalid %s", name)
					}
					break
				}
			}
		case "apple-touch-icon.png":
			config, err := png.DecodeConfig(bytes.NewReader(data))
			if err != nil || config.Width != 180 || config.Height != 180 {
				return fmt.Errorf("invalid %s: expected 180x180 PNG", name)
			}
		}
	}
	return nil
}

func (c assetCatalog) isImmutable(name string) bool {
	_, ok := c.immutable[name]
	return ok
}

func safeAssetName(name string) bool {
	if !fs.ValidPath(name) || path.Clean(name) != name || strings.Contains(name, `\`) {
		return false
	}
	return !slices.ContainsFunc(strings.Split(name, "/"), unsafePathSegment)
}

func unsafePathSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." || strings.HasPrefix(segment, ".") {
		return true
	}
	lower := strings.ToLower(segment)
	base := strings.TrimSuffix(lower, path.Ext(lower))
	switch base {
	case "credential", "credentials", "secret", "secrets", "token", "tokens",
		"password", "passwd", "id_rsa", "id_ed25519":
		return true
	}
	switch path.Ext(lower) {
	case ".key", ".pem", ".p12", ".pfx":
		return true
	}
	return false
}
