// Package signingpolicy holds federation request-signing configuration:
// secret sources, enrollment keys, and policy validation. It is separate from
// federationsigning so configuration readers and clients do not link the
// RFC 9421 signer and verifier.
package signingpolicy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go.kenn.io/kata/internal/credentialfile"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kit/safefileio"
)

// Policy validation and request admission share these errors. They never
// include secret or body contents.
var (
	ErrInvalid      = errors.New("invalid federation request signature")
	ErrKey          = errors.New("federation signing key unavailable")
	ErrKeyRejected  = errors.New("federation signing key rejected")
	ErrSharedSecret = errors.New("federation signing keys share one secret")
)

const maxKeyFileBytes = 64 << 10

// Source references a separate secret; it never contains the secret itself.
// HubURL pins spoke credentials to the exact configured base, including prefix.
type Source struct {
	KeyID   string `toml:"key_id"`
	KeyFile string `toml:"key_file,omitempty"`
	KeyEnv  string `toml:"key_env,omitempty"`
	HubURL  string `toml:"hub_url,omitempty"`
}

// Validate requires a public key ID and exactly one secret reference.
func (s Source) Validate() error {
	if s.KeyID == "" || len(s.KeyID) > 128 || strings.ContainsAny(s.KeyID, "\"\\\r\n\t ") ||
		(s.KeyFile == "") == (s.KeyEnv == "") {
		return ErrKey
	}
	return nil
}

// Load rereads sources on every request so source removal revokes keys.
func (s Source) Load() ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	var b []byte
	if s.KeyEnv != "" {
		value := os.Getenv(s.KeyEnv)
		if strings.TrimSpace(value) == "" {
			return nil, ErrKeyRejected
		}
		b = []byte(value)
	} else {
		var err error
		if b, err = readKeyFile(s.KeyFile); err != nil {
			return nil, err
		}
	}
	b = bytes.TrimSpace(b)
	if len(b) < 64 || len(b) > 4096 {
		return nil, ErrKey
	}
	return b, nil
}

// AbsKeyFile expands ~/ with this process's home and makes a relative path
// absolute against its working directory. On Unix it keeps ".." components:
// cleaning "link/.." before the OS follows link would name another file.
// Windows drops ".." lexically, so filepath.Abs matches it there.
func AbsKeyFile(name string) (string, error) {
	if name == "~" || strings.HasPrefix(name, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		// Joining would clean ".." before the path checks see it.
		name = home + name[1:]
	}
	if filepath.IsAbs(name) {
		return name, nil
	}
	if runtime.GOOS == "windows" {
		return filepath.Abs(name)
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + string(os.PathSeparator) + name, nil
}

// readKeyFile returns the file's exact bytes: a signing key may be binary, so
// it cannot go through secretref, which refuses NUL bytes. Errors never name
// the path.
func readKeyFile(name string) ([]byte, error) {
	// Relative paths are resolved against the daemon's working directory.
	name, err := AbsKeyFile(name)
	if err != nil {
		return nil, ErrKey
	}
	f, err := safefileio.OpenSecretFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrKeyRejected
	}
	if err != nil {
		// The open error can name the path, so report a fixed reason.
		reason := "file must be a regular file with trusted ownership, permissions and parents"
		switch {
		case errors.Is(err, fs.ErrPermission):
			reason = "file is unreadable"
		case errors.Is(err, safefileio.ErrWritableParent):
			reason = "parent directory is writable by group or others"
		}
		return nil, fmt.Errorf("%w: %s", ErrKey, reason)
	}
	defer func() { _ = f.Close() }()
	if err := credentialfile.CheckRootExposure(f, name); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrKey, err)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes+1))
	if err != nil || len(b) > maxKeyFileBytes {
		return nil, ErrKey
	}
	return b, nil
}

// Key binds signing authority to one native enrollment, never an actor override.
// Retiring keys must have a hard deadline; the last deadline ends overlap.
type Key struct {
	Source       `toml:",inline"`
	EnrollmentID int64 `toml:"enrollment_id"`
	NotAfter     int64 `toml:"not_after,omitempty"`
}

// ExternalBaseRequirement states the rule ExternalBase enforces, for errors
// that name a configuration field or flag without echoing its value.
const ExternalBaseRequirement = "must be an https URL with a host, an optional valid port, " +
	"an optional normalized path, and no user info, query or fragment"

// ExternalBase parses the HTTPS base URL a signing policy is pinned to.
func ExternalBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || !Unambiguous(u) {
		return nil, ErrInvalid
	}
	canonical, err := httpurl.CanonicalHTTPBaseURL(raw)
	if err != nil {
		return nil, ErrInvalid
	}
	return url.Parse(canonical)
}

// Unambiguous reports whether u's path has exactly one routing interpretation.
func Unambiguous(u *url.URL) bool {
	p := u.Path
	// Federation identifiers are ASCII. Reject encoded path aliases rather than
	// letting a proxy, ServeMux and the verifier disagree about routing.
	return u.RawPath == "" && !strings.ContainsAny(p, "%\\\x00\r\n") &&
		!strings.Contains(p, "//") && (p == "" || path.Clean(p) == p) && !u.ForceQuery
}

// ValidatePolicyShape checks the public policy and source references without
// loading signing secrets or acquiring replay state.
func ValidatePolicyShape(base string, keys []Key) error {
	if _, err := ExternalBase(base); err != nil {
		return err
	}
	if len(keys) == 0 {
		return ErrKey
	}
	ids := map[string]bool{}
	for _, k := range keys {
		if k.EnrollmentID <= 0 || ids[k.KeyID] {
			return ErrKey
		}
		ids[k.KeyID] = true
		if err := k.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePolicy checks configured sources without acquiring or modifying replay state.
func ValidatePolicy(base string, keys []Key) error {
	if err := ValidatePolicyShape(base, keys); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := k.Load(); err != nil {
			return err
		}
	}
	return CheckDistinctSecrets(keys, time.Now())
}

// CheckDistinctSecrets rejects equal available secrets among unexpired keys.
// Unavailable sources remain non-fatal at daemon startup.
func CheckDistinctSecrets(keys []Key, now time.Time) error {
	secrets := map[string]string{}
	for _, k := range keys {
		if k.NotAfter != 0 && now.Unix() >= k.NotAfter {
			continue
		}
		secret, err := k.Load()
		if err != nil {
			continue
		}
		if first, ok := secrets[string(secret)]; ok {
			return fmt.Errorf("%w: keys %q and %q; give each key its own key_file or key_env secret", ErrSharedSecret, first, k.KeyID)
		}
		secrets[string(secret)] = k.KeyID
	}
	return nil
}
