package pgstore

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// DefaultSchema is the isolated schema used by standalone Postgres opens.
const DefaultSchema = "kata"

var schemaNamePattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
})

// SchemaMode controls whether OpenWithConfig may install missing migration
// assets or must only validate an installation prepared by another role.
type SchemaMode string

const (
	// SchemaModeBootstrap installs missing migrations before serving.
	SchemaModeBootstrap SchemaMode = "bootstrap"
	// SchemaModeValidate performs no DDL and requires an exact installed version.
	SchemaModeValidate SchemaMode = "validate"
)

// Config selects the exact Postgres schema, startup policy, and optional
// connection pool caps. Schema is deliberately a single restricted identifier
// rather than a raw search_path: callers cannot add fallback schemas or inject
// startup SQL. Zero pool caps keep the built-in defaults.
type Config struct {
	Schema                     string
	SchemaMode                 SchemaMode
	SchemaOwner                string
	AllowInsecure              bool
	MaxOpenConns               int
	MaxIdleConns               int
	FederationLockMaxOpenConns int
	IdempotencyMaxOpenConns    int
}

type resolvedPoolSizes struct {
	maxOpen               int
	maxIdle               int
	federationLockMaxOpen int
	federationLockMaxIdle int
	idempotencyMaxOpen    int
	idempotencyMaxIdle    int
}

func (c Config) resolvePoolSizes() resolvedPoolSizes {
	maxOpen := c.MaxOpenConns
	if maxOpen == 0 {
		maxOpen = defaultMaxOpenConns
	}
	maxIdle := c.MaxIdleConns
	if maxIdle == 0 {
		maxIdle = min(defaultMaxIdleConns, maxOpen)
	}
	fedLockMaxOpen := c.FederationLockMaxOpenConns
	if fedLockMaxOpen == 0 {
		fedLockMaxOpen = federationLockMaxOpenConns
	}
	idempotencyMaxOpen := c.IdempotencyMaxOpenConns
	if idempotencyMaxOpen == 0 {
		idempotencyMaxOpen = idempotencyMaxOpenConns
	}
	return resolvedPoolSizes{
		maxOpen:               maxOpen,
		maxIdle:               maxIdle,
		federationLockMaxOpen: fedLockMaxOpen,
		federationLockMaxIdle: min(federationLockMaxIdleConns, fedLockMaxOpen),
		idempotencyMaxOpen:    idempotencyMaxOpen,
		idempotencyMaxIdle:    min(idempotencyMaxIdleConns, idempotencyMaxOpen),
	}
}

// DefaultConfig is the standalone profile: a dedicated kata schema that is
// installed on first open.
func DefaultConfig() Config {
	return Config{Schema: DefaultSchema, SchemaMode: SchemaModeBootstrap}
}

// ConfigFromValues converts operator-facing string settings into a complete
// config. Empty values retain the standalone defaults.
func ConfigFromValues(schema, mode, schemaOwner string, allowInsecure bool) Config {
	cfg := DefaultConfig()
	if schema = strings.TrimSpace(schema); schema != "" {
		cfg.Schema = schema
	}
	if mode = strings.TrimSpace(mode); mode != "" {
		cfg.SchemaMode = SchemaMode(mode)
	}
	cfg.SchemaOwner = schemaOwner
	cfg.AllowInsecure = allowInsecure
	return cfg
}

// Validate rejects ambiguous, ambient, and system schema names as well as
// invalid pool caps before a DSN is parsed or a network connection is attempted.
func (c Config) Validate() error {
	if !schemaNamePattern().MatchString(c.Schema) {
		return fmt.Errorf("invalid postgres schema %q: require a lowercase identifier of at most 63 bytes", c.Schema)
	}
	if c.Schema == "public" || c.Schema == "information_schema" || strings.HasPrefix(c.Schema, "pg_") {
		return fmt.Errorf("invalid postgres schema %q: system and ambient schemas are not allowed", c.Schema)
	}
	if len(c.SchemaOwner) > 63 {
		return fmt.Errorf("invalid postgres schema owner %q: role identifier exceeds 63 bytes", c.SchemaOwner)
	}
	switch c.SchemaMode {
	case SchemaModeBootstrap, SchemaModeValidate:
	default:
		return fmt.Errorf("invalid postgres schema mode %q", c.SchemaMode)
	}
	if c.MaxOpenConns < 0 {
		return fmt.Errorf("invalid postgres max_open_conns %d: must be non-negative", c.MaxOpenConns)
	}
	if c.MaxIdleConns < 0 {
		return fmt.Errorf("invalid postgres max_idle_conns %d: must be non-negative", c.MaxIdleConns)
	}
	if c.FederationLockMaxOpenConns < 0 {
		return fmt.Errorf(
			"invalid postgres federation_lock_max_open_conns %d: must be non-negative",
			c.FederationLockMaxOpenConns,
		)
	}
	if c.IdempotencyMaxOpenConns < 0 {
		return fmt.Errorf(
			"invalid postgres idempotency_max_open_conns %d: must be non-negative",
			c.IdempotencyMaxOpenConns,
		)
	}
	effectiveMaxOpen := c.MaxOpenConns
	if effectiveMaxOpen == 0 {
		effectiveMaxOpen = defaultMaxOpenConns
	}
	if c.MaxIdleConns > effectiveMaxOpen {
		return fmt.Errorf(
			"invalid postgres max_idle_conns %d: exceeds max_open_conns %d",
			c.MaxIdleConns, effectiveMaxOpen,
		)
	}
	return nil
}

func quoteIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}
