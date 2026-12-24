// Package closeloop checks that closed issues cannot point at each other.
package closeloop

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// CheckOppositeCloses closes two issues at once, each in favor of the other. Both
// closes read the other issue while it was open. Only one of them may commit.
func CheckOppositeCloses(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "opposite-closes")
	require.NoError(t, err)
	for round := range 5 {
		var issues [2]db.Issue
		for i := range issues {
			issues[i], _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Round %d issue %d", round, i), Author: "worker"})
			require.NoError(t, err)
		}
		var errs [2]error
		var both sync.WaitGroup
		start := make(chan struct{})
		for i := range issues {
			target := issues[1-i]
			both.Go(func() {
				<-start
				_, _, _, errs[i] = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
					IssueID: issues[i].ID, ExpectedProjectID: project.ID, Reason: "duplicate", Actor: "worker", Message: "same work",
					Evidence:      []db.Evidence{{Type: "duplicate-of", IssueRef: target.UID}},
					EvidenceChain: []db.IssueRevision{{IssueID: target.ID, Revision: target.Revision}},
				})
			})
		}
		close(start)
		both.Wait()
		if errs[0] == nil {
			require.ErrorIs(t, errs[1], db.ErrEvidenceTargetChanged)
		} else {
			require.NoError(t, errs[1])
			require.ErrorIs(t, errs[0], db.ErrEvidenceTargetChanged)
		}
	}
	return nil
}
