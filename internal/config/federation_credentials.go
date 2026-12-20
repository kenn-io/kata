package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kata/pkg/federationprovider"
	"go.kenn.io/kit/atomicfile"
)

// FederationCredentials is the local secret-bearing credentials.toml shape.
type FederationCredentials struct {
	Projects map[string]FederationCredential `toml:"projects"`
}

// FederationCredential stores the hub secret material for one local project
// UID. Tokens intentionally live outside SQLite and outside committed
// workspace config.
type FederationCredential struct {
	Signing          *signingpolicy.Source `toml:"signing,omitempty"`
	HubURL           string                `toml:"hub_url"`
	HubProjectID     int64                 `toml:"hub_project_id"`
	Token            string                `toml:"token"`
	Capabilities     string                `toml:"capabilities,omitempty"`
	Actor            string                `toml:"actor,omitempty"`
	AllowInsecure    bool                  `toml:"allow_insecure,omitempty"`
	ManagedByConfig  bool                  `toml:"managed_by_config,omitempty"`
	HubCatalog       string                `toml:"hub_catalog,omitempty"`
	HubProjectName   string                `toml:"hub_project_name,omitempty"`
	RequestedActor   string                `toml:"requested_actor,omitempty"`
	SpokeProjectName string                `toml:"spoke_project_name,omitempty"`
	LeavePending     bool                  `toml:"leave_pending,omitempty"`
	// Retain a candidate token for exact enrollment retry before activating
	// transport. PendingEnrollmentID below tracks leave cleanup instead.
	RelayEnrollmentPending bool                          `toml:"relay_enrollment_pending,omitempty"`
	PendingEnrollmentID    int64                         `toml:"pending_enrollment_id,omitempty"`
	Provider               *FederationProviderCredential `toml:"provider,omitempty"`
	NativeLeave            *FederationNativeLeaveState   `toml:"native_leave,omitempty"`
}

// FederationNativeLeaveState preserves the native binding fence needed to
// abort a leave after a daemon restart. It lives beside the credential because
// it is temporary local recovery state, not federated project data.
type FederationNativeLeaveState struct {
	Enabled           bool                               `toml:"enabled"`
	PushEnabled       bool                               `toml:"push_enabled"`
	CreatedCredential bool                               `toml:"created_credential,omitempty"`
	Preparations      []FederationNativeLeavePreparation `toml:"preparations"`
}

// FederationNativeLeavePreparation identifies the transition keys held by
// one client leave preparation. Keys are retained because a project may be
// renamed before the client aborts its request.
type FederationNativeLeavePreparation struct {
	ID   string   `toml:"id"`
	Keys []string `toml:"keys"`
}

// FederationTransportCredential combines secret-bearing credential metadata
// with the durable binding target used for outbound transport. A legacy
// credential-only plaintext opt-in is retained only when that credential
// already identifies the same endpoint and hub project as the binding.
func FederationTransportCredential(
	hubURL string,
	hubProjectID int64,
	allowInsecure bool,
	credential FederationCredential,
) FederationCredential {
	legacyAllowInsecure := credential.AllowInsecure && FederationEndpointMatches(credential.HubURL, credential.HubProjectID, hubURL, hubProjectID)

	credential.HubURL = hubURL
	credential.HubProjectID = hubProjectID
	credential.AllowInsecure = allowInsecure || legacyAllowInsecure
	return credential
}

// FederationEndpointMatches compares a recorded endpoint and project with a binding.
func FederationEndpointMatches(recordedURL string, recordedProjectID int64, bindingURL string, bindingProjectID int64) bool {
	recorded, recordedErr := httpurl.CanonicalHTTPBaseURL(recordedURL)
	binding, bindingErr := httpurl.CanonicalHTTPBaseURL(bindingURL)
	return recordedProjectID == bindingProjectID && recordedErr == nil && bindingErr == nil && recorded == binding
}

// FederationCredentialMetadata is the redacted credential information safe
// to expose in daemon status responses.
type FederationCredentialMetadata struct {
	TokenPresent       bool
	LeavePending       bool
	ProviderEnrollment bool
	ProviderStatus     string
	ExpiresAt          *time.Time
	Status             string
	HubURL             string
	HubProjectID       int64
	Capabilities       string
	Actor              string
	AllowInsecure      bool
	ManagedByConfig    bool
	HubCatalog         string
	HubProjectName     string
	RequestedActor     string
	SpokeProjectName   string
}

// FederationCredentialRekey describes one compare-and-rekey transition from a
// local project UID to the stable hub project UID.
type FederationCredentialRekey struct {
	FromProjectUID string
	ToProjectUID   string
	Expected       FederationCredential
	Replacement    FederationCredential
}

// FederationManagedCredentialReservation is one config-managed credential
// reserved under its stable hub project UID.
type FederationManagedCredentialReservation struct {
	ProjectUID string
	Credential FederationCredential
}

// ErrFederationCredentialConflict classifies a rekey whose source or target
// changed after the caller inspected the credential file.
var ErrFederationCredentialConflict = errors.New("federation credential conflict")

var federationCredentialsMu sync.Mutex

// writeFederationCredentialsTempFile writes the encoded credentials to the
// staged replacement. Tests replace it to inject write failures.
var writeFederationCredentialsTempFile = func(file io.Writer, data []byte) error {
	_, err := file.Write(data)
	return err
}

// FederationCredentialStore isolates secret-bearing federation credentials
// from the database and from other service instances in the same process.
type FederationCredentialStore interface {
	FederationCredential(context.Context, string) (FederationCredential, bool, error)
	StoreFederationCredential(context.Context, string, FederationCredential) error
	DeleteFederationCredential(context.Context, string) error
}

// FederationCredentialReplacement describes one exact in-place credential
// transition under an unchanged project UID.
type FederationCredentialReplacement struct {
	ProjectUID  string
	Expected    FederationCredential
	Replacement FederationCredential
}

// FederationCredentialReplacer is the optional exact-replacement boundary
// used by local operations that must not overwrite concurrent credential
// changes.
type FederationCredentialReplacer interface {
	ReplaceFederationCredential(context.Context, FederationCredentialReplacement) error
}

// FederationManagedCredentialStore is the managed credential boundary used by
// config-driven federation. Managed credentials have one durable hub UID key.
type FederationManagedCredentialStore interface {
	FederationCredentialStore
	ListManagedFederationCredentials(context.Context) ([]FederationManagedCredentialReservation, error)
	ReserveManagedFederationCredential(
		context.Context, FederationManagedCredentialReservation,
	) error
	FindManagedFederationCredential(
		context.Context, string,
	) (FederationManagedCredentialReservation, bool, error)
	RekeyFederationCredential(context.Context, FederationCredentialRekey) error
	DeleteManagedFederationCredential(
		context.Context, FederationManagedCredentialReservation,
	) error
	ReplaceManagedFederationCredential(
		context.Context,
		FederationManagedCredentialReservation,
		FederationManagedCredentialReservation,
	) error
}

// homeFederationCredentialStore uses the standalone daemon's
// <KATA_HOME>/credentials.toml file.
type homeFederationCredentialStore struct{}

func (homeFederationCredentialStore) ListManagedFederationCredentials(_ context.Context) ([]FederationManagedCredentialReservation, error) {
	credentials, err := ReadFederationCredentials()
	if err != nil {
		return nil, err
	}
	return managedCredentialReservations(credentials), nil
}

func managedCredentialReservations(credentials *FederationCredentials) []FederationManagedCredentialReservation {
	var result []FederationManagedCredentialReservation
	for uid, credential := range credentials.Projects {
		if credential.ManagedByConfig {
			result = append(result, FederationManagedCredentialReservation{ProjectUID: uid, Credential: credential})
		}
	}
	return result
}

// FindProjectManagedCredential follows a provider's stable project identity
// after a local rename. Ordinary catalog reservations retain name lookup.
func FindProjectManagedCredential(ctx context.Context, store FederationManagedCredentialStore, projectUID, projectName string) (FederationManagedCredentialReservation, bool, error) {
	reservations, err := store.ListManagedFederationCredentials(ctx)
	if err != nil {
		return FederationManagedCredentialReservation{}, false, err
	}
	return selectManagedReservation(reservations, projectUID, func() (FederationManagedCredentialReservation, bool, error) {
		return store.FindManagedFederationCredential(ctx, projectName)
	})
}

func selectManagedReservation(reservations []FederationManagedCredentialReservation, uid string, byName func() (FederationManagedCredentialReservation, bool, error)) (FederationManagedCredentialReservation, bool, error) {
	match, found, err := findProviderProjectCredential(reservations, uid)
	if err != nil || found {
		return match, found, err
	}
	match, found, err = byName()
	if err != nil || !found || match.Credential.Provider != nil {
		return FederationManagedCredentialReservation{}, false, err
	}
	return match, true, nil
}

func findProviderProjectCredential(reservations []FederationManagedCredentialReservation, projectUID string) (FederationManagedCredentialReservation, bool, error) {
	var match FederationManagedCredentialReservation
	found := false
	for _, saved := range reservations {
		provider := saved.Credential.Provider
		// Attachment rekeys the credential before changing the local row.
		if provider == nil || (saved.ProjectUID != projectUID && provider.LocalProjectUID != projectUID) {
			continue
		}
		if found {
			return FederationManagedCredentialReservation{}, false, ErrFederationCredentialConflict
		}
		match, found = saved, true
	}
	return match, found, nil
}

// WorkspaceFederationCredential selects the credential needed for a workspace
// summary. The local store reads one snapshot; other stores keep their normal lookup behavior.
func WorkspaceFederationCredential(ctx context.Context, store FederationCredentialStore, uid, name string, bound bool) (FederationCredential, string, bool, error) {
	if local, ok := store.(homeFederationCredentialStore); ok {
		return local.workspaceCredential(uid, name, bound)
	}
	if managed, ok := store.(FederationManagedCredentialStore); !bound && ok {
		reservation, found, err := FindProjectManagedCredential(ctx, managed, uid, name)
		if err != nil {
			return FederationCredential{}, "", false, err
		}
		if found {
			return reservation.Credential, reservation.ProjectUID, true, nil
		}
	}
	credential, found, err := store.FederationCredential(ctx, uid)
	if !bound && !found && err == nil {
		if _, ok := store.(FederationManagedCredentialStore); !ok {
			return FederationCredential{}, "", false, errors.ErrUnsupported
		}
	}
	return credential, "", found, err
}

func (homeFederationCredentialStore) workspaceCredential(uid, name string, bound bool) (FederationCredential, string, bool, error) {
	creds, err := ReadFederationCredentials()
	if err != nil {
		return FederationCredential{}, "", false, err
	}
	if !bound {
		match, found, err := selectManagedReservation(managedCredentialReservations(creds), uid, func() (FederationManagedCredentialReservation, bool, error) {
			return findManagedReservation(creds, name)
		})
		if err != nil {
			return FederationCredential{}, "", false, err
		}
		if found {
			return match.Credential, match.ProjectUID, true, nil
		}
	}
	credential, found := creds.Projects[uid]
	return credential, "", found, nil
}

func (homeFederationCredentialStore) FederationCredential(
	_ context.Context, projectUID string,
) (FederationCredential, bool, error) {
	credentials, err := ReadFederationCredentials()
	if err != nil {
		return FederationCredential{}, false, err
	}
	credential, ok := credentials.Projects[projectUID]
	return credential, ok, nil
}

func (homeFederationCredentialStore) StoreFederationCredential(
	_ context.Context, projectUID string, credential FederationCredential,
) error {
	return WriteFederationCredential(projectUID, credential)
}

func (homeFederationCredentialStore) DeleteFederationCredential(
	_ context.Context, projectUID string,
) error {
	return DeleteFederationCredential(projectUID)
}

func (homeFederationCredentialStore) RekeyFederationCredential(
	_ context.Context, rekey FederationCredentialRekey,
) error {
	return RekeyFederationCredential(rekey)
}

func (homeFederationCredentialStore) ReserveManagedFederationCredential(
	_ context.Context, reservation FederationManagedCredentialReservation,
) error {
	return ReserveManagedFederationCredential(reservation)
}

func (homeFederationCredentialStore) FindManagedFederationCredential(
	_ context.Context, projectName string,
) (FederationManagedCredentialReservation, bool, error) {
	return FindManagedFederationCredential(projectName)
}

func (homeFederationCredentialStore) DeleteManagedFederationCredential(
	_ context.Context, reservation FederationManagedCredentialReservation,
) error {
	return DeleteManagedFederationCredential(reservation)
}

func (homeFederationCredentialStore) ReplaceManagedFederationCredential(
	_ context.Context,
	expected FederationManagedCredentialReservation,
	replacement FederationManagedCredentialReservation,
) error {
	return ReplaceManagedFederationCredential(expected, replacement)
}

func (homeFederationCredentialStore) ReplaceFederationCredential(
	_ context.Context,
	replacement FederationCredentialReplacement,
) error {
	return ReplaceFederationCredential(replacement)
}

// DefaultFederationCredentialStore returns the standalone daemon credential
// store. Embedded services supply their own isolated store.
func DefaultFederationCredentialStore() FederationManagedCredentialStore {
	return homeFederationCredentialStore{}
}

// ReadFederationCredentials reads <KATA_HOME>/credentials.toml. Missing files
// return an empty credential set.
func ReadFederationCredentials() (*FederationCredentials, error) {
	federationCredentialsMu.Lock()
	defer federationCredentialsMu.Unlock()

	return readFederationCredentials()
}

func readFederationCredentials() (*FederationCredentials, error) {
	path, err := FederationCredentialsPath()
	if err != nil {
		return nil, err
	}
	return readFederationCredentialsFile(path)
}

func readFederationCredentialsFile(path string) (*FederationCredentials, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is derived from a Kata home
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &FederationCredentials{Projects: map[string]FederationCredential{}}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var creds FederationCredentials
	if _, err := toml.Decode(string(data), &creds); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if creds.Projects == nil {
		creds.Projects = map[string]FederationCredential{}
	}
	return &creds, nil
}

// FederationCredentialMetadataFor returns redacted federation credential
// metadata for projectUID without exposing the stored token.
func FederationCredentialMetadataFor(projectUID string) FederationCredentialMetadata {
	return FederationCredentialMetadataFromStore(context.Background(), DefaultFederationCredentialStore(), projectUID)
}

// FederationCredentialMetadataFromStore returns redacted metadata from store.
func FederationCredentialMetadataFromStore(
	ctx context.Context, store FederationCredentialStore, projectUID string,
) FederationCredentialMetadata {
	c, ok, err := store.FederationCredential(ctx, projectUID)
	if err != nil {
		return FederationCredentialMetadata{Status: "unreadable"}
	}
	if !ok {
		return FederationCredentialMetadata{Status: "missing"}
	}
	return c.Metadata()
}

// Metadata returns status fields without exposing the token or helper command.
func (c FederationCredential) Metadata() FederationCredentialMetadata {
	metadata := FederationCredentialMetadata{
		Status: "present", TokenPresent: c.Token != "", LeavePending: c.LeavePending,
		HubURL: c.HubURL, HubProjectID: c.HubProjectID, AllowInsecure: c.AllowInsecure,
		Actor: c.Actor, RequestedActor: c.RequestedActor, Capabilities: c.Capabilities,
		ManagedByConfig: c.ManagedByConfig, HubCatalog: c.HubCatalog,
		HubProjectName: c.HubProjectName, SpokeProjectName: c.SpokeProjectName,
	}
	if c.RelayEnrollmentPending {
		metadata.Status = "enrollment_pending"
	}
	if p := c.Provider; p != nil {
		if c.ManagedByConfig {
			metadata.ProviderEnrollment = p.Status != federationprovider.StatusDenied && p.Status != federationprovider.StatusReleased
		}
		metadata.ProviderStatus = string(p.Status)
		if p.Status == "" || (p.EndedConfirmed && p.Status != federationprovider.StatusReleased) {
			metadata.ProviderStatus = "pending"
		}
		if c.LeavePending && p.Status != federationprovider.StatusReleased {
			metadata.ProviderStatus = "cleanup_pending"
		}
		if !p.ExpiresAt.IsZero() {
			metadata.ExpiresAt = &p.ExpiresAt
		}
	}
	return metadata
}

// ProviderAuthorizationPending reports whether a provider-managed credential
// is not yet ready for hub transport (unapproved or confirmed ended).
func (c FederationCredential) ProviderAuthorizationPending() bool {
	return c.Provider != nil && (c.Provider.Status != federationprovider.StatusReady || c.Provider.EndedConfirmed)
}

// DeleteFederationCredential removes one project credential from
// <KATA_HOME>/credentials.toml. It is idempotent: a missing entry or a missing
// file is not an error. Called from the daemon leave route, mirroring
// WriteFederationCredential.
func DeleteFederationCredential(projectUID string) error {
	federationCredentialsMu.Lock()
	defer federationCredentialsMu.Unlock()

	creds, err := readFederationCredentials()
	if err != nil {
		return err
	}
	if _, ok := creds.Projects[projectUID]; !ok {
		return nil
	}
	delete(creds.Projects, projectUID)
	return writeFederationCredentials(creds)
}

func writeFederationCredentials(creds *FederationCredentials) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(creds); err != nil {
		return fmt.Errorf("encode federation credentials: %w", err)
	}
	path, err := FederationCredentialsPath()
	if err != nil {
		return err
	}
	return replaceFederationCredentialsFile(path, buf.Bytes())
}

func replaceFederationCredentialsFile(path string, data []byte) (retErr error) {
	file, err := atomicfile.Create(path)
	if err != nil {
		return fmt.Errorf("create temporary federation credentials for %s: %w", path, err)
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, file.Abort())
		}
	}()
	if err := writeFederationCredentialsTempFile(file, data); err != nil {
		return fmt.Errorf("write temporary federation credentials %s: %w", file.TempName(), err)
	}
	if err := file.Commit(); err != nil {
		if errors.Is(err, atomicfile.ErrNotDurable) && directorySyncUnsupported(err) {
			// The replacement is visible; some file systems cannot fsync a
			// directory, and credentials are still written there.
			return nil
		}
		return fmt.Errorf("replace federation credentials %s: %w", path, err)
	}
	return nil
}

// directorySyncUnsupported reports whether a directory fsync failed because
// the file system does not support it. Kit's directory sync is a no-op on
// Windows, so this only matches on Unix.
func directorySyncUnsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP)
}

// WriteFederationCredential upserts one project credential into
// <KATA_HOME>/credentials.toml with owner-only permissions.
func WriteFederationCredential(projectUID string, c FederationCredential) error {
	return updateFederationCredentials(func(creds *FederationCredentials) error {
		creds.Projects[projectUID] = c
		return nil
	})
}

// ReserveManagedFederationCredential atomically reserves a config-managed
// credential under exactly one stable hub project UID. An exact replay is
// idempotent; a different existing credential is left unchanged and conflicts.
func ReserveManagedFederationCredential(
	reservation FederationManagedCredentialReservation,
) error {
	projectUID := strings.TrimSpace(reservation.ProjectUID)
	if projectUID == "" {
		return fmt.Errorf("%w: reservation project UID is empty", ErrFederationCredentialConflict)
	}
	return updateFederationCredentials(func(creds *FederationCredentials) error {
		existing, found := creds.Projects[projectUID]
		if found && !existing.Equal(reservation.Credential) {
			return fmt.Errorf("%w: reservation target credential differs", ErrFederationCredentialConflict)
		}
		if !found {
			creds.Projects[projectUID] = reservation.Credential
		}
		return nil
	})
}

// FindManagedFederationCredential locates the one managed reservation for a
// spoke project. Multiple marked entries are ambiguous and conflict.
func FindManagedFederationCredential(
	projectName string,
) (FederationManagedCredentialReservation, bool, error) {
	if strings.TrimSpace(projectName) == "" {
		return FederationManagedCredentialReservation{}, false, nil
	}
	creds, err := ReadFederationCredentials()
	if err != nil {
		return FederationManagedCredentialReservation{}, false, err
	}
	return findManagedReservation(creds, projectName)
}

func findManagedReservation(creds *FederationCredentials, projectName string) (FederationManagedCredentialReservation, bool, error) {
	projectName = strings.TrimSpace(projectName)
	if projectName == "" {
		return FederationManagedCredentialReservation{}, false, nil
	}
	var match FederationManagedCredentialReservation
	found := false
	for uid, credential := range creds.Projects {
		if !credential.ManagedByConfig || strings.TrimSpace(credential.SpokeProjectName) != projectName {
			continue
		}
		if found {
			return FederationManagedCredentialReservation{}, false, fmt.Errorf(
				"%w: multiple managed reservations for project %s",
				ErrFederationCredentialConflict, projectName,
			)
		}
		match, found = FederationManagedCredentialReservation{ProjectUID: uid, Credential: credential}, true
	}
	return match, found, nil
}

// DeleteManagedFederationCredential removes an observed managed reservation
// only if its durable hub UID and credential value are unchanged.
func DeleteManagedFederationCredential(
	match FederationManagedCredentialReservation,
) error {
	return updateFederationCredentials(func(creds *FederationCredentials) error {
		current, found := creds.Projects[match.ProjectUID]
		if !found {
			spokeProject := strings.TrimSpace(match.Credential.SpokeProjectName)
			for projectUID, credential := range creds.Projects {
				if projectUID != match.ProjectUID &&
					credential.ManagedByConfig &&
					strings.TrimSpace(credential.SpokeProjectName) == spokeProject {
					return fmt.Errorf(
						"%w: managed reservation moved before cleanup",
						ErrFederationCredentialConflict,
					)
				}
			}
			return nil
		}
		if !current.Equal(match.Credential) || !current.ManagedByConfig {
			return fmt.Errorf("%w: managed reservation changed before cleanup", ErrFederationCredentialConflict)
		}
		delete(creds.Projects, match.ProjectUID)
		return nil
	})
}

// ReplaceFederationCredential replaces one exact credential under an
// unchanged project UID. Exact target replay is a no-op that avoids touching
// the credential file.
func ReplaceFederationCredential(replacement FederationCredentialReplacement) error {
	projectUID := strings.TrimSpace(replacement.ProjectUID)
	if projectUID == "" {
		return fmt.Errorf("%w: project UID is required", ErrFederationCredentialConflict)
	}

	federationCredentialsMu.Lock()
	defer federationCredentialsMu.Unlock()

	creds, err := readFederationCredentials()
	if err != nil {
		return err
	}
	before := maps.Clone(creds.Projects)
	current, found := creds.Projects[projectUID]
	if found && current.Equal(replacement.Replacement) {
		return nil
	}
	if !found || !current.Equal(replacement.Expected) {
		return fmt.Errorf(
			"%w: credential changed before replacement",
			ErrFederationCredentialConflict,
		)
	}
	creds.Projects[projectUID] = replacement.Replacement
	if err := federationCredentialLeaveConflict(before, creds); err != nil {
		return err
	}
	return writeFederationCredentials(creds)
}

// ReplaceManagedFederationCredential replaces one exact managed reservation
// without changing its UID key. Repeating an already-completed replacement
// succeeds without rewriting the credential file.
func ReplaceManagedFederationCredential(
	expected FederationManagedCredentialReservation,
	replacement FederationManagedCredentialReservation,
) error {
	if expected.ProjectUID == "" || replacement.ProjectUID != expected.ProjectUID ||
		!expected.Credential.ManagedByConfig || !replacement.Credential.ManagedByConfig {
		return fmt.Errorf("%w: invalid managed reservation replacement", ErrFederationCredentialConflict)
	}
	return ReplaceFederationCredential(FederationCredentialReplacement{
		ProjectUID: expected.ProjectUID, Expected: expected.Credential,
		Replacement: replacement.Credential,
	})
}

// RekeyFederationCredential atomically replaces FromProjectUID with
// ToProjectUID inside one serialized credentials-file read-modify-write.
func RekeyFederationCredential(rekey FederationCredentialRekey) error {
	if rekey.FromProjectUID == "" ||
		rekey.ToProjectUID == "" ||
		rekey.FromProjectUID == rekey.ToProjectUID {
		return fmt.Errorf("%w: invalid rekey project UIDs", ErrFederationCredentialConflict)
	}
	return updateFederationCredentials(func(creds *FederationCredentials) error {
		source, sourceFound := creds.Projects[rekey.FromProjectUID]
		target, targetFound := creds.Projects[rekey.ToProjectUID]
		if !sourceFound {
			if targetFound && target.Equal(rekey.Replacement) {
				return nil
			}
			return fmt.Errorf("%w: source credential is missing", ErrFederationCredentialConflict)
		}
		if !source.Equal(rekey.Expected) {
			return fmt.Errorf("%w: source credential changed", ErrFederationCredentialConflict)
		}
		if targetFound && !target.Equal(rekey.Expected) && !target.Equal(rekey.Replacement) {
			return fmt.Errorf("%w: target credential differs", ErrFederationCredentialConflict)
		}
		creds.Projects[rekey.ToProjectUID] = rekey.Replacement
		delete(creds.Projects, rekey.FromProjectUID)
		return nil
	})
}

// federationCredentialLeaveConflict rejects persisting a credential that names
// a hub enrollment to revoke while recording no leave in progress. Entries this
// update did not change are left alone so a contradictory pair from an older
// build cannot block an unrelated write.
func federationCredentialLeaveConflict(
	before map[string]FederationCredential,
	after *FederationCredentials,
) error {
	for projectUID, credential := range after.Projects {
		if credential.PendingEnrollmentID == 0 || credential.LeavePending {
			continue
		}
		if previous, found := before[projectUID]; found && previous.Equal(credential) {
			continue
		}
		return fmt.Errorf(
			"%w: %s records pending enrollment %d without a pending leave",
			ErrFederationCredentialConflict, projectUID, credential.PendingEnrollmentID,
		)
	}
	return nil
}

func updateFederationCredentials(update func(*FederationCredentials) error) error {
	federationCredentialsMu.Lock()
	defer federationCredentialsMu.Unlock()

	creds, err := readFederationCredentials()
	if err != nil {
		return err
	}
	before := maps.Clone(creds.Projects)
	if err := update(creds); err != nil {
		return err
	}
	if err := federationCredentialLeaveConflict(before, creds); err != nil {
		return err
	}
	return writeFederationCredentials(creds)
}
