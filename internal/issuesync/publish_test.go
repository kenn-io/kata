package issuesync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

type publishFake struct {
	preflight             func(context.Context, db.Issue)
	creates, reads, opens int
	lastRead              db.IssuePublicationRemote
	create                func(context.Context, func(context.Context) error) (db.IssuePublicationRemote, error)
	read                  func(context.Context, string) (db.IssuePublicationRemote, error)
}

func (f *publishFake) OpenPublish(context.Context, db.IssueSyncBinding) (PublishSession, error) {
	f.opens++
	return f, nil
}
func (f *publishFake) Create(ctx context.Context, issue db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
	if f.preflight != nil {
		f.preflight(ctx, issue)
	}
	f.creates++
	return f.create(ctx, admit)
}
func (f *publishFake) ReadCreated(ctx context.Context, identity db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	f.reads++
	f.lastRead = identity
	id := identity.ExternalID
	if f.read != nil {
		return f.read(ctx, id)
	}
	return publishRemote(), nil
}
func publishRemote() db.IssuePublicationRemote {
	return db.IssuePublicationRemote{ExternalID: "page:remote", Status: "open", Version: time.Now().UTC()}
}

func TestPublishCreateAndMappedReplay(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "example-project", "notion")
	i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		pending, e := s.PendingIssuePublication(ctx, b.ProjectID)
		require.NoError(t, e)
		require.Equal(t, "dispatching", pending.Phase)
		return publishRemote(), nil
	}}
	p := NewPublisher(PublisherConfig{Store: s, Adapter: f})
	req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
	result, err := p.Publish(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "created", result.Result)
	require.Equal(t, i.UID, result.IssueUID)
	result, err = p.Publish(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "already_published", result.Result)
	require.Equal(t, 1, f.creates)
	require.Equal(t, 1, f.opens)
	pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
	require.NoError(t, err)
	require.Nil(t, pending)
}

func TestPublishRetainsPartialIdentityForRecovery(t *testing.T) {
	for _, scenario := range []string{"adopt", "cancellation", "read_404"} {
		t.Run(scenario, func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "example-project", "notion")
			i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
			require.NoError(t, err)
			now := time.Now().UTC().Truncate(time.Millisecond)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
				require.NoError(t, admit(ctx))
				if scenario == "cancellation" {
					cancel()
					return db.IssuePublicationRemote{ExternalID: "page:remote", Locator: "7"}, context.Canceled
				}
				return db.IssuePublicationRemote{ExternalID: "page:remote", Status: "open", Version: now}, errors.New("incomplete observation")
			}}
			p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }})
			req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
			_, err = p.Publish(ctx, req)
			require.Error(t, err)
			pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
			require.NoError(t, err)
			require.Equal(t, "created", pending.Phase)
			require.Equal(t, "page:remote", pending.Remote.ExternalID)
			now = now.Add(time.Hour)
			if scenario == "read_404" {
				f.read = func(context.Context, string) (db.IssuePublicationRemote, error) {
					return db.IssuePublicationRemote{}, errors.New("404 secret")
				}
				_, err = p.Publish(t.Context(), req)
				require.ErrorContains(t, err, "publication_recovery_read_failed")
				require.NotContains(t, err.Error(), "secret")
				adopt := req
				adopt.Adopt = "page:remote"
				_, err = p.Publish(t.Context(), adopt)
				require.ErrorContains(t, err, "publication_recovery_read_failed")
				saved, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
				require.NoError(t, err)
				require.Equal(t, pending.AttemptUID, saved.AttemptUID)
			} else {
				if scenario == "adopt" {
					req.Adopt = "page:remote"
				}
				result, err := p.Publish(t.Context(), req)
				require.NoError(t, err)
				require.Equal(t, "recovered", result.Result)
				if scenario == "cancellation" {
					require.Equal(t, "7", f.lastRead.Locator, "resumption reads the saved identity, including its locator")
				}
			}
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestPublishAmbiguousNeverRetriesAndAdopts(t *testing.T) {
	for _, resolve := range []bool{false, true} {
		t.Run(map[bool]string{false: "adopt", true: "resolve"}[resolve], func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "example-project", "notion")
			i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
			require.NoError(t, err)
			now := time.Now().UTC()
			f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
				require.NoError(t, admit(ctx))
				return db.IssuePublicationRemote{}, errors.New("secret provider diagnostics")
			}}
			delivered := 0
			p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }, EventSink: func(_ context.Context, _ int64, ev []db.Event) error { delivered += len(ev); return nil }})
			req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
			_, err = p.Publish(t.Context(), req)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
			pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
			require.NoError(t, err)
			require.Equal(t, "dispatching", pending.Phase)
			req.ResolveNotCreated = true
			req.AttemptUID = pending.AttemptUID
			req.Message = "Inspected remote source"
			_, err = p.Publish(t.Context(), req)
			require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
			now = now.Add(time.Hour)
			req.ResolveNotCreated = false
			req.AttemptUID = ""
			req.Message = ""
			_, err = p.Publish(t.Context(), req)
			require.Error(t, err)
			require.Equal(t, 1, f.creates)
			if resolve {
				req.ResolveNotCreated = true
				req.AttemptUID = "wrong"
				req.Message = "Inspected source"
				_, err = p.Publish(t.Context(), req)
				require.ErrorContains(t, err, "publication_attempt_mismatch")
				req.AttemptUID = pending.AttemptUID
				result, err := p.Publish(t.Context(), req)
				require.NoError(t, err)
				require.Equal(t, "resolved_not_created", result.Result)
				require.Equal(t, 1, delivered)
				saved, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
				require.NoError(t, err)
				require.Nil(t, saved)
				require.Equal(t, 1, f.creates)
				return
			}
			req.Adopt = "remote"
			result, err := p.Publish(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, "recovered", result.Result)
			require.Equal(t, 1, delivered)
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestPublishRecoveryAndDispatchFences(t *testing.T) {
	for _, scenario := range []string{"disabled_before_send", "disabled_during_send", "restore", "wrong_scope", "validation"} {
		t.Run(scenario, func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "example-project", "notion")
			i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
			require.NoError(t, err)
			now := time.Now().UTC()
			dispatched := 0
			disable := func() {
				_, err := s.DisableIssueSyncBindingByID(t.Context(), b.ID)
				require.NoError(t, err)
			}
			f := &publishFake{}
			f.create = func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
				if scenario == "disabled_before_send" {
					disable()
				}
				if err := admit(ctx); err != nil {
					return db.IssuePublicationRemote{}, err
				}
				dispatched++
				if scenario == "validation" {
					return db.IssuePublicationRemote{}, &DefinitiveCreateError{Cause: NewPublicationValidationError(PublicationDestinationUnavailable)}
				}
				if scenario == "disabled_during_send" {
					disable()
				}
				return publishRemote(), nil
			}
			p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }})
			req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
			if scenario == "restore" || scenario == "wrong_scope" {
				req.Adopt = "remote"
				_, err = p.Publish(t.Context(), req)
				require.Error(t, err)
				require.Zero(t, f.opens)
				disable()
				if scenario == "wrong_scope" {
					f.read = func(context.Context, string) (db.IssuePublicationRemote, error) {
						return db.IssuePublicationRemote{}, fmt.Errorf("wrong source secret: %w", NewPublicationValidationError(PublicationDestinationUnavailable))
					}
				}
			}
			result, err := p.Publish(t.Context(), req)
			if scenario == "restore" {
				require.NoError(t, err)
				require.Equal(t, "recovered", result.Result)
				require.Zero(t, f.creates)
				return
			}
			require.Error(t, err)
			publishErr := err
			pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
			require.NoError(t, err)
			if scenario == "wrong_scope" {
				require.ErrorContains(t, publishErr, string(PublicationDestinationUnavailable))
				require.NotContains(t, publishErr.Error(), "secret")
				require.Nil(t, pending)
				return
			}
			if scenario == "disabled_before_send" || scenario == "validation" {
				if scenario == "validation" {
					require.ErrorContains(t, publishErr, string(PublicationDestinationUnavailable))
				}
				if scenario == "validation" {
					require.Equal(t, 1, dispatched)
				} else {
					require.Zero(t, dispatched)
				}
				require.Nil(t, pending)
				return
			}
			require.NotNil(t, pending)
			require.Equal(t, "created", pending.Phase)
			now = now.Add(time.Hour)
			_, err = p.Publish(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestPublishInvalidRecoveryNeverOpensProvider(t *testing.T) {
	for _, req := range []PublishRequest{
		{Adopt: "remote", ResolveNotCreated: true, AttemptUID: "attempt", Message: "inspected"},
		{ResolveNotCreated: true, AttemptUID: "attempt", Message: "  "},
		{ResolveNotCreated: true, Message: "inspected"},
		{AttemptUID: "attempt"},
	} {
		s := testStore(t)
		b := testBinding(t, s, "example-project", "notion")
		i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
		require.NoError(t, err)
		req.ProjectID = b.ProjectID
		req.IssueID = i.ID
		req.Provider = "notion"
		req.Actor = "worker"
		f := &publishFake{}
		_, err = NewPublisher(PublisherConfig{Store: s, Adapter: f}).Publish(t.Context(), req)
		failure, ok := errors.AsType[*PublishError](err)
		require.True(t, ok, "invalid recovery must return a typed publication error")
		require.Equal(t, "invalid_publish_request", failure.Code)
		require.Zero(t, f.opens)
	}
}

func TestPublishRejectsContentEditedDuringPreflight(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "example-project", "notion")
	i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	sent := 0
	f := &publishFake{preflight: func(ctx context.Context, issue db.Issue) {
		edit := db.EditIssueParams{IssueID: issue.ID, Actor: "worker"}
		edit.Title = new("New title")
		_, _, _, err := s.EditIssue(ctx, edit)
		require.NoError(t, err)
	}, create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		if err := admit(ctx); err != nil {
			return db.IssuePublicationRemote{}, err
		}
		sent++
		return publishRemote(), nil
	}}
	_, err = NewPublisher(PublisherConfig{Store: s, Adapter: f}).Publish(t.Context(), PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"})
	require.ErrorIs(t, err, db.ErrImportValidation, "the edited title was never sent")
	require.Zero(t, sent)
	pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
	require.NoError(t, err)
	require.Nil(t, pending, "an attempt that sent nothing leaves nothing to recover")
	status, err := s.IssueSyncStatusByBinding(t.Context(), b.ID)
	require.NoError(t, err)
	require.Nil(t, status.SyncStartedAt)
}

func TestPublishMappedRecoveryArguments(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "example-project", "notion")
	i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		return publishRemote(), nil
	}, read: func(_ context.Context, id string) (db.IssuePublicationRemote, error) {
		return db.IssuePublicationRemote{ExternalID: id}, nil
	}}
	p := NewPublisher(PublisherConfig{Store: s, Adapter: f})
	req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
	_, err = p.Publish(t.Context(), req)
	require.NoError(t, err)
	t.Run("different adoption", func(t *testing.T) {
		r := req
		r.Adopt = "other"
		_, err := p.Publish(t.Context(), r)
		require.ErrorContains(t, err, "publication_adoption_mismatch")
	})
	t.Run("stale resolution", func(t *testing.T) {
		r := req
		r.ResolveNotCreated = true
		r.AttemptUID = "stale"
		r.Message = "inspected"
		_, err := p.Publish(t.Context(), r)
		require.ErrorContains(t, err, "publication_attempt_mismatch")
	})
}

func TestLinkReadsWithoutCreatingAndReleasesAfterFailure(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	project, err := s.CreateProject(ctx, "link-project")
	require.NoError(t, err)
	b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"link_only":true,"status_sync":"two-way"}`), IntervalSeconds: 300})
	require.NoError(t, err)
	i, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	f := &publishFake{read: func(context.Context, string) (db.IssuePublicationRemote, error) {
		return db.IssuePublicationRemote{}, errors.New("missing")
	}}
	p := NewPublisher(PublisherConfig{Store: s, Adapter: f})
	req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker", Link: true, Adopt: "remote"}
	_, err = p.Publish(ctx, req)
	require.ErrorContains(t, err, "remote_read_failed")
	require.NotContains(t, err.Error(), "publication")
	require.NotContains(t, err.Error(), "recovery")
	f.read = nil
	for _, want := range []string{"linked", "already_linked"} {
		result, err := p.Publish(ctx, req)
		require.NoError(t, err)
		require.Equal(t, want, result.Result)
	}
	require.Zero(t, f.creates)
	require.Equal(t, 3, f.reads)
	f.read = func(context.Context, string) (db.IssuePublicationRemote, error) {
		remote := publishRemote()
		remote.ExternalID = "page:other"
		return remote, nil
	}
	req.Adopt = "other"
	_, err = p.Publish(ctx, req)
	require.ErrorContains(t, err, "already linked")
}
