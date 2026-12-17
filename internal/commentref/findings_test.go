package commentref

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func findingRecord(n int, issue, severity string) Record {
	r := graphRecord(n, issue, "", "")
	r.FindingSeverity = severity
	return r
}

func TestSelectFindingsOrdersAndResolves(t *testing.T) {
	nitOpen := findingRecord(1, "ab12", db.FindingSeverityNit)
	blockerConfirmed := findingRecord(2, "ab12", db.FindingSeverityBlocker)
	majorOpen := findingRecord(3, "ab12", db.FindingSeverityMajor)
	blockerOpen := findingRecord(4, "ab12", db.FindingSeverityBlocker)
	majorAccepted := findingRecord(5, "ab12", db.FindingSeverityMajor)
	majorRefuted := findingRecord(6, "ab12", db.FindingSeverityMajor)
	nitSuperseded := findingRecord(7, "ab12", db.FindingSeverityNit)
	otherIssue := findingRecord(8, "cd34", db.FindingSeverityBlocker)
	plain := graphRecord(9, "ab12", "", "")
	accepted := graphRecord(14, "ab12", majorAccepted.UID, "reply")
	accepted.FindingDisposition = db.FindingDispositionAcceptedRisk
	records := []Record{
		nitOpen, blockerConfirmed, majorOpen, blockerOpen, majorAccepted, majorRefuted, nitSuperseded, otherIssue, plain,
		graphRecord(10, "cd34", blockerConfirmed.UID, "confirm"), // resolution from another issue in the project
		graphRecord(11, "ab12", blockerOpen.UID, "reply"),        // a plain reply leaves the finding open
		graphRecord(12, "ab12", majorRefuted.UID, "refute"),
		graphRecord(13, "ab12", nitSuperseded.UID, "supersede"),
		accepted,
	}

	open, err := Select(records, "ab12", Options{Findings: FindingsOpen})
	require.NoError(t, err)
	require.Equal(t, []string{blockerOpen.UID, majorOpen.UID, nitOpen.UID}, uids(open.Comments))
	for _, r := range open.Comments {
		require.Equal(t, FindingStatusOpen, r.FindingStatus)
	}

	all, err := Select(records, "ab12", Options{Findings: FindingsAll})
	require.NoError(t, err)
	require.Equal(t, []string{blockerConfirmed.UID, blockerOpen.UID, majorOpen.UID, majorAccepted.UID, majorRefuted.UID, nitOpen.UID, nitSuperseded.UID}, uids(all.Comments))
	status := map[string]string{}
	for _, r := range all.Comments {
		status[r.UID] = r.FindingStatus
	}
	require.Equal(t, FindingStatusResolved, status[blockerConfirmed.UID])
	require.Equal(t, FindingStatusResolved, status[majorAccepted.UID])
	require.Equal(t, FindingStatusResolved, status[majorRefuted.UID])
	require.Equal(t, FindingStatusResolved, status[nitSuperseded.UID])
	require.Equal(t, FindingStatusOpen, status[blockerOpen.UID])

	require.Equal(t, []string{blockerOpen.UID}, OpenFindings(records, "ab12", db.FindingSeverityBlocker))

	plainView, err := Select(records, "ab12", Options{})
	require.NoError(t, err)
	plainStatus := map[string]string{}
	for _, r := range plainView.Comments {
		plainStatus[r.UID] = r.FindingStatus
	}
	require.Contains(t, plainStatus, blockerConfirmed.UID)
	require.Contains(t, plainStatus, plain.UID)
	require.Equal(t, FindingStatusResolved, plainStatus[blockerConfirmed.UID], "the default view annotates findings too")
	require.Empty(t, plainStatus[plain.UID])

	for _, bad := range []Options{
		{Findings: "closed"},
		{Findings: FindingsOpen, Thread: "c:aaaaaa"},
		{Findings: FindingsOpen, Inbound: "worker"},
		{Findings: FindingsOpen, Since: "c:aaaaaa"},
	} {
		_, err := Select(records, "ab12", bad)
		require.Error(t, err, bad)
	}
}

func uids(records []Record) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.UID
	}
	return out
}

func TestRefutedResolutionReopensFinding(t *testing.T) {
	finding := findingRecord(1, "ab12", db.FindingSeverityBlocker)
	confirm := graphRecord(2, "ab12", finding.UID, "confirm")
	records := []Record{finding, confirm}
	require.Empty(t, OpenFindings(records, "ab12", db.FindingSeverityBlocker), "a confirm resolves")

	records = append(records, graphRecord(3, "ab12", confirm.UID, "refute"))
	require.Equal(t, []string{finding.UID}, OpenFindings(records, "ab12", db.FindingSeverityBlocker), "a refuted confirm no longer resolves")

	withdrawal := records[2]
	refutedWithdrawal := append(records[:3:3], graphRecord(8, "ab12", withdrawal.UID, "refute"))
	require.Empty(t, OpenFindings(refutedWithdrawal, "ab12", db.FindingSeverityBlocker), "a refuted withdrawal restores the confirm")

	records = append(records, graphRecord(4, "ab12", finding.UID, "confirm"))
	require.Empty(t, OpenFindings(records, "ab12", db.FindingSeverityBlocker), "a new confirm resolves again")

	contested := findingRecord(5, "ab12", db.FindingSeverityMajor)
	contest := graphRecord(6, "ab12", contested.UID, "refute")
	reopened := []Record{contested, contest, graphRecord(7, "ab12", contest.UID, "refute")}
	all, err := Select(reopened, "ab12", Options{Findings: FindingsAll})
	require.NoError(t, err)
	require.Equal(t, FindingStatusOpen, all.Comments[0].FindingStatus, "a refuted contest leaves the finding open")
}
