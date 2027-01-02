package federation

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/jsonl"
)

// RejoinPhase tracks durable progress across crash/retry boundaries during rejoin.
type RejoinPhase string

// Ordered rejoin phases persisted across crash/retry boundaries.
const (
	RejoinPhasePaused            RejoinPhase = "paused"
	RejoinPhaseBackedUp          RejoinPhase = "backed_up"
	RejoinPhasePrepared          RejoinPhase = "prepared"
	RejoinPhaseRevokedDownstream RejoinPhase = "revoked_downstream"
	RejoinPhaseReplaced          RejoinPhase = "replaced"
	RejoinPhaseCompleted         RejoinPhase = "completed"
)

var rejoinPhaseOrder = map[RejoinPhase]int{
	RejoinPhasePaused: 1, RejoinPhaseBackedUp: 2, RejoinPhasePrepared: 3,
	RejoinPhaseRevokedDownstream: 4, RejoinPhaseReplaced: 5, RejoinPhaseCompleted: 6,
}

// RejoinState persists rejoin progress outside the database across retries.
type RejoinState struct {
	ProjectUID        string      `json:"project_uid"`
	Phase             RejoinPhase `json:"phase"`
	BackupPath        string      `json:"backup_path"`
	BackupSHA256      string      `json:"backup_sha256,omitempty"`
	BackupVerified    bool        `json:"backup_verified"`
	RevokedDownstream int         `json:"revoked_downstream,omitempty"`
}

// RejoinKnownChange describes one known local unaccepted change (incomplete).
type RejoinKnownChange struct {
	EventUID string `json:"event_uid"`
	Type     string `json:"type,omitempty"`
	IssueUID string `json:"issue_uid,omitempty"`
}

// RejoinPreview summarizes known pending work before confirming a rejoin.
type RejoinPreview struct {
	Project                     db.Project
	IsRelay                     bool
	Resuming                    *RejoinState
	KnownPendingChanges         []RejoinKnownChange
	KnownPendingTruncated       bool
	ActiveDownstreamEnrollments int
}

// RejoinOptions configures a crash-safe federation rejoin.
type RejoinOptions struct {
	ProjectName, HubURL, Token, Actor, LocalActor, Capabilities string
	HubProjectID                                                int64
	PushEnabled, ServeDownstream, AllowInsecure                 bool
	Certificate                                                 string
	Signing                                                     *signingpolicy.Source
	BackupPath, StateDir                                        string
	ClientOpts                                                  clientpkg.Opts
	OnBeforePhase                                               func(RejoinPhase) error
}

// RejoinResult summarizes a completed federation rejoin.
type RejoinResult struct {
	ProjectUID        string `json:"project_uid"`
	ProjectName       string `json:"project_name"`
	BackupPath        string `json:"backup_path"`
	BackupSHA256      string `json:"backup_sha256"`
	RevokedDownstream int    `json:"revoked_downstream"`
	IsRelay           bool   `json:"is_relay"`
}

// RevokeAllActiveEnrollments revokes every active enrollment in store and drops
// queued relay deliveries for each revoked relay grant.
func RevokeAllActiveEnrollments(ctx context.Context, store db.Storage) (int, error) {
	return revokeActiveEnrollments(ctx, store, nil)
}

func activeEnrollments(ctx context.Context, store db.Storage, projectID *int64) ([]db.FederationEnrollment, error) {
	all, err := store.ListFederationEnrollments(ctx)
	if err != nil {
		return nil, fmt.Errorf("list federation enrollments: %w", err)
	}
	var out []db.FederationEnrollment
	for _, e := range all {
		if e.RevokedAt == nil && (projectID == nil || (e.ProjectID != nil && *e.ProjectID == *projectID)) {
			out = append(out, e)
		}
	}
	return out, nil
}

func revokeActiveEnrollments(ctx context.Context, store db.Storage, projectID *int64) (int, error) {
	list, err := activeEnrollments(ctx, store, projectID)
	if err != nil {
		return 0, err
	}
	for i, e := range list {
		if err := store.RevokeFederationEnrollment(ctx, e.ID); err != nil {
			return i, fmt.Errorf("revoke federation enrollment %d: %w", e.ID, err)
		}
	}
	return len(list), nil
}

type rejoinRunner struct {
	store             db.Storage
	credStore         config.FederationCredentialStore
	project           db.Project
	binding           db.FederationBinding
	hasBind, resuming bool
	statePath         string
	state             RejoinState
	cred              config.FederationCredential
	localActor        string
	meta              api.ProjectFederationBody
	peerFeatures      string
	client            *Client
	opts              RejoinOptions
}

func openRejoinRunner(ctx context.Context, store db.Storage, projectName, stateDir string) (*rejoinRunner, error) {
	project, err := store.ProjectByName(ctx, strings.TrimSpace(projectName))
	if err != nil {
		return nil, err
	}
	r := &rejoinRunner{store: store, project: project}
	if binding, err := store.FederationBindingByProject(ctx, project.ID); err == nil {
		if binding.Role == db.FederationRoleHub {
			return nil, fmt.Errorf("project %q is configured as a federation hub, not a spoke or relay", project.Name)
		}
		r.binding, r.hasBind = binding, true
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	if stateDir == "" {
		return r, nil
	}
	r.statePath = filepath.Join(stateDir, project.UID+".rejoin.json")
	raw, err := os.ReadFile(r.statePath) //nolint:gosec // caller-owned stateDir
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read rejoin state: %w", err)
	}
	if err := json.Unmarshal(raw, &r.state); err != nil {
		return nil, fmt.Errorf("decode rejoin state: %w", err)
	}
	if r.state.ProjectUID != project.UID {
		return nil, fmt.Errorf("rejoin state belongs to project %s, not %s", r.state.ProjectUID, project.UID)
	}
	r.resuming = true
	return r, nil
}

// InspectRejoin returns known local unaccepted changes, active downstream
// enrollments, and any resumable rejoin state for projectName.
func InspectRejoin(ctx context.Context, store db.Storage, projectName, stateDir string) (RejoinPreview, error) {
	r, err := openRejoinRunner(ctx, store, projectName, stateDir)
	if err != nil {
		return RejoinPreview{}, err
	}
	downstream, err := activeEnrollments(ctx, store, &r.project.ID)
	if err != nil {
		return RejoinPreview{}, err
	}
	p := RejoinPreview{Project: r.project, ActiveDownstreamEnrollments: len(downstream)}
	if r.resuming {
		p.Resuming = &r.state
	}
	const limit = 500
	if !r.hasBind {
		return p, nil
	}
	if r.binding.RelayConfig != nil {
		p.IsRelay = true
		for rec, iterErr := range store.ExportRelayState(ctx) {
			if iterErr != nil {
				return RejoinPreview{}, iterErr
			}
			out, ok := rec.(*db.RelayOutboxExport)
			if !ok || out.BindingUID != r.binding.RelayConfig.BindingUID || out.Stream != db.RelayStreamEvent || out.Acknowledged {
				continue
			}
			if len(p.KnownPendingChanges) >= limit {
				p.KnownPendingTruncated = true
				break
			}
			p.KnownPendingChanges = append(p.KnownPendingChanges, RejoinKnownChange{EventUID: out.SourceUID, Type: "relay.delivery"})
		}
		return p, nil
	}
	events, err := store.PendingFederationPushEvents(ctx, r.project.ID, store.InstanceUID(), r.binding.PushCursorEventID, limit+1)
	if err != nil {
		return RejoinPreview{}, err
	}
	if len(events) > limit {
		p.KnownPendingTruncated, events = true, events[:limit]
	}
	for _, ev := range events {
		issueUID := ""
		if ev.IssueUID != nil {
			issueUID = *ev.IssueUID
		}
		p.KnownPendingChanges = append(p.KnownPendingChanges, RejoinKnownChange{EventUID: ev.UID, Type: ev.Type, IssueUID: issueUID})
	}
	return p, nil
}

type rejoinStep struct {
	phase RejoinPhase
	fn    func() error
}

func (r *rejoinRunner) runSteps(steps ...rejoinStep) error {
	for _, step := range steps {
		if rejoinPhaseOrder[r.state.Phase] >= rejoinPhaseOrder[step.phase] && step.phase != RejoinPhaseCompleted {
			continue
		}
		if r.opts.OnBeforePhase != nil {
			if err := r.opts.OnBeforePhase(step.phase); err != nil {
				return err
			}
		}
		if err := step.fn(); err != nil {
			return fmt.Errorf("rejoin phase %s: %w", step.phase, err)
		}
		if step.phase == RejoinPhaseCompleted {
			continue
		}
		r.state.Phase = step.phase
		raw, err := json.Marshal(r.state)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(r.statePath), 0o700)
		}
		if err == nil {
			err = atomicfile.WriteFile(r.statePath, raw, atomicfile.WithPrivate())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Rejoin pauses sync, exports and verifies a full local database backup,
// checks the restored server's data in a staging store, revokes downstream
// enrollments on relays, replaces the local project without publishing old
// history, and pulls the restored project state.
func Rejoin(ctx context.Context, store db.Storage, credStore config.FederationCredentialStore, opts RejoinOptions) (RejoinResult, error) {
	if strings.TrimSpace(opts.ProjectName) == "" || strings.TrimSpace(opts.HubURL) == "" || opts.HubProjectID <= 0 || strings.TrimSpace(opts.Token) == "" || strings.TrimSpace(opts.StateDir) == "" {
		return RejoinResult{}, errors.New("rejoin requires project name, hub URL, hub project ID, token, and state directory")
	}
	if credStore == nil {
		credStore = config.DefaultFederationCredentialStore()
	}
	resetter, ok := store.(db.FederationRejoinResetter)
	if !ok {
		return RejoinResult{}, errors.New("storage backend does not support federation rejoin reset")
	}
	r, err := openRejoinRunner(ctx, store, opts.ProjectName, opts.StateDir)
	if err != nil {
		return RejoinResult{}, err
	}
	opts.ClientOpts = clientOptsWithDefault(opts.ClientOpts)
	r.credStore, r.opts = credStore, opts
	if !r.resuming {
		r.state = RejoinState{
			ProjectUID: r.project.UID,
			BackupPath: cmp.Or(strings.TrimSpace(opts.BackupPath), filepath.Join(opts.StateDir, fmt.Sprintf("kata-backup-%s-%s.jsonl", r.project.UID, time.Now().UTC().Format("20060102T150405Z")))),
		}
	}
	// Offline phases: pause sync and guarantee a verified full backup before contacting the server.
	if err := r.runSteps(
		rejoinStep{RejoinPhasePaused, func() error {
			if !r.hasBind || (!r.binding.Enabled && !r.binding.PushEnabled) {
				return nil
			}
			paused := r.binding
			paused.Enabled, paused.PushEnabled = false, false
			_, err := store.UpsertFederationBinding(ctx, paused)
			return err
		}},
		rejoinStep{RejoinPhaseBackedUp, func() error {
			sum, err := createAndVerifyBackup(ctx, store, r.state.BackupPath)
			if err == nil {
				r.state.BackupSHA256, r.state.BackupVerified = sum, true
			}
			return err
		}},
	); err != nil {
		return RejoinResult{}, err
	}
	if sum, err := verifyBackupFile(ctx, r.state.BackupPath, "", false); err != nil || sum != r.state.BackupSHA256 {
		return RejoinResult{}, fmt.Errorf("verified backup %s invalid or unavailable: %w", r.state.BackupPath, err)
	}
	priorCred, _, _ := credStore.FederationCredential(ctx, r.project.UID)
	prevLocal := ""
	if r.hasBind && r.binding.RelayConfig != nil {
		prevLocal = r.binding.RelayConfig.LocalActor
	}
	actor := cmp.Or(strings.TrimSpace(opts.Actor), strings.TrimSpace(r.binding.Actor), strings.TrimSpace(priorCred.Actor))
	r.localActor = cmp.Or(strings.TrimSpace(opts.LocalActor), strings.TrimSpace(prevLocal), actor)
	r.cred = config.FederationCredential{
		HubURL: strings.TrimRight(strings.TrimSpace(opts.HubURL), "/"), HubProjectID: opts.HubProjectID,
		Token: opts.Token, Actor: actor, Capabilities: cmp.Or(strings.TrimSpace(opts.Capabilities), strings.TrimSpace(priorCred.Capabilities)),
		AllowInsecure: opts.AllowInsecure || priorCred.AllowInsecure,
		Certificate:   cmp.Or(strings.TrimSpace(opts.Certificate), strings.TrimSpace(priorCred.Certificate)),
		Signing:       cmp.Or(opts.Signing, priorCred.Signing),
	}
	if r.client, err = NewClient(ctx, r.cred.HubURL, r.cred.Token, clientOptsForCredential(r.opts.ClientOpts, r.cred)); err != nil {
		return RejoinResult{}, fmt.Errorf("create federation client: %w", err)
	}
	if r.meta, r.peerFeatures, err = r.client.projectFederationFeatures(ctx, opts.HubProjectID); err != nil {
		return RejoinResult{}, fmt.Errorf("read restored server metadata: %w", err)
	}
	if r.meta.ProjectUID != r.project.UID {
		return RejoinResult{}, fmt.Errorf("restored server project UID %s does not match local project %s", r.meta.ProjectUID, r.project.UID)
	}
	pushEnabled := opts.PushEnabled || r.meta.Relay != nil
	if pushEnabled && actor == "" {
		return RejoinResult{}, errors.New("rejoin requires --actor for push or relay bindings")
	}
	// Online phases: stage-verify, revoke downstream, replace local project, and pull restored state.
	if err := r.runSteps(
		rejoinStep{RejoinPhasePrepared, func() error { return r.stageVerify(ctx) }},
		rejoinStep{RejoinPhaseRevokedDownstream, func() error {
			n, err := revokeActiveEnrollments(ctx, store, &r.project.ID)
			r.state.RevokedDownstream += n
			return err
		}},
		rejoinStep{RejoinPhaseReplaced, func() error {
			if err := resetter.ResetProjectForRejoin(ctx, r.project.ID); err != nil {
				return err
			}
			if err := credStore.StoreFederationCredential(ctx, r.project.UID, r.cred); err != nil {
				return err
			}
			return r.installBinding(ctx, store, r.project)
		}},
		rejoinStep{RejoinPhaseCompleted, func() error { return r.finishSync(ctx, pushEnabled) }},
	); err != nil {
		return RejoinResult{}, err
	}
	if err := os.Remove(r.statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return RejoinResult{}, fmt.Errorf("remove rejoin state: %w", err)
	}
	return RejoinResult{
		ProjectUID: r.project.UID, ProjectName: r.project.Name, BackupPath: r.state.BackupPath,
		BackupSHA256: r.state.BackupSHA256, RevokedDownstream: r.state.RevokedDownstream, IsRelay: r.meta.Relay != nil,
	}, nil
}

func (r *rejoinRunner) finishSync(ctx context.Context, pushEnabled bool) error {
	binding, err := r.store.FederationBindingByProject(ctx, r.project.ID)
	if err != nil {
		return err
	}
	if r.meta.Relay == nil {
		err = SyncFederationPullOnlyOnceWithPulledEvents(ctx, r.store, binding, r.cred, r.opts.ClientOpts, nil, r.credStore)
	} else {
		err = SyncFederationOnceWithPulledEvents(ctx, r.store, binding, r.cred, r.opts.ClientOpts, nil, r.credStore)
	}
	if err != nil || (r.meta.Relay == nil && !pushEnabled) || (r.meta.Relay != nil && !r.opts.ServeDownstream) {
		return err
	}
	if binding, err = r.store.FederationBindingByProject(ctx, r.project.ID); err != nil {
		return err
	}
	if r.meta.Relay == nil {
		binding.PushEnabled = true
		_, err = r.store.UpsertFederationBinding(ctx, binding)
		return err
	}
	if binding.RelayConfig != nil && !binding.RelayConfig.ServeDownstream {
		next := *binding.RelayConfig
		next.ServeDownstream = true
		_, err = r.store.SetRelayBindingConfig(ctx, r.project.ID, next, *binding.RelayConfig)
	}
	return err
}

func (r *rejoinRunner) installBinding(ctx context.Context, dst db.Storage, project db.Project) error {
	if r.meta.Relay != nil {
		if err := PinRelayRootAuthority(ctx, dst, *r.meta.Relay); err != nil {
			return err
		}
	}
	if _, err := dst.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: r.cred.HubURL,
		HubProjectID: r.cred.HubProjectID, HubProjectUID: project.UID, ReplayHorizonEventID: r.meta.ReplayHorizonEventID,
		Actor: r.cred.Actor, AllowInsecure: r.cred.AllowInsecure, Enabled: true, PushEnabled: r.meta.Relay != nil,
	}); err != nil || r.meta.Relay == nil {
		return err
	}
	_, err := dst.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion: r.meta.Relay.ProtocolVersion, BindingUID: r.meta.Relay.BindingUID,
		UpstreamInstanceUID: r.meta.Relay.UpstreamInstanceUID, AuthorityUID: r.meta.Relay.Root.AuthorityUID,
		HubPath: r.meta.Relay.HubPath, LocalActor: r.localActor, ResetEpoch: r.meta.Relay.ResetEpoch,
	})
	return err
}

func (r *rejoinRunner) stageVerify(ctx context.Context) error {
	tmpDir, err := os.MkdirTemp("", "kata-rejoin-stage-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	stagingPath := filepath.Join(tmpDir, "staging.db")
	s, err := sqlitestore.Open(ctx, stagingPath)
	if err != nil {
		return err
	}
	if err = errors.Join(s.ImportReplay(ctx, []db.ImportRecord{&db.MetaKV{Key: "instance_uid", Value: r.store.InstanceUID()}}, db.ImportOptions{RequireFreshTarget: true}), s.Close()); err != nil {
		return err
	}
	staging, err := sqlitestore.Open(ctx, stagingPath)
	if err != nil {
		return err
	}
	defer func() { _ = staging.Close() }()
	stageProj, err := staging.CreateProjectWithUID(ctx, r.project.Name, r.project.UID)
	if err != nil {
		return err
	}
	if err := r.installBinding(ctx, staging, stageProj); err != nil {
		return err
	}
	if r.meta.Relay == nil {
		binding, err := staging.FederationBindingByProject(ctx, stageProj.ID)
		if err != nil {
			return err
		}
		return SyncFederationPullOnlyOnceWithPulledEvents(ctx, staging, binding, r.cred, r.opts.ClientOpts, nil)
	}
	if r.meta.Relay.ResetRequired {
		cp, err := r.client.RelayReset(ctx, r.cred.HubProjectID, 0)
		if err != nil {
			return err
		}
		return staging.InstallRelayReset(ctx, r.meta.Relay.BindingUID, cp.Manifest, cp.Snapshot, cp.Translation)
	}
	stageCtx := db.WithRelayPeerEventFeatures(ctx, r.peerFeatures)
	for _, stream := range []string{db.RelayStreamEvent, db.RelayStreamReceipt} {
		batch, err := r.client.OfferRelayDeliveries(ctx, r.cred.HubProjectID, stream, relaySyncBatchLimit, r.meta.Relay.ResetEpoch)
		if err != nil {
			return err
		}
		if len(batch.Envelopes) > 0 {
			if _, err := staging.AcceptRelayDeliveries(stageCtx, r.meta.Relay.BindingUID, batch); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyBackupFile(ctx context.Context, path, instanceUID string, validate bool) (string, error) {
	f, err := os.Open(path) //nolint:gosec // explicit backup path
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if validate {
		err = jsonl.ValidateBackup(ctx, io.TeeReader(f, h), instanceUID)
	} else {
		_, err = io.Copy(h, f)
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

func createAndVerifyBackup(ctx context.Context, store db.Storage, path string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	af, err := atomicfile.Create(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = af.Abort() }()
	bw := bufio.NewWriter(af)
	if err := jsonl.Export(ctx, store, bw, jsonl.ExportOptions{IncludeDeleted: true}); err != nil {
		return "", err
	}
	if err := cmp.Or(bw.Flush(), af.Commit()); err != nil {
		return "", err
	}
	return verifyBackupFile(ctx, path, store.InstanceUID(), true)
}
