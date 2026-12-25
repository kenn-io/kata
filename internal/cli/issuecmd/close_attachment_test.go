package issuecmd

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

const (
	attachmentCloseMessage = "Delivered the final report and checked its complete contents carefully."
	fakeAttachmentID       = "01K7E222222222222222222222"
)

var (
	closeAttachmentArgs = []string{"--as", "worker", "close", "abc4", "--done", "-m", attachmentCloseMessage}
	attachmentLinkPath  = fakeIssuePath("abc4", "/attachments/links")
	fakeAttachment      = metadata.Attachment{Name: "report.pdf", MediaType: "application/pdf", Size: 12, DocbankVersion: uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222222")}
)

func respondAttachmentLink(d *clitest.FakeDaemon) {
	d.Respond("POST "+attachmentLinkPath, api.AddAttachmentResponse{Body: api.AddAttachmentResponseBody{ID: fakeAttachmentID, Attachment: fakeAttachment}})
}

func sentLinks(t *testing.T, d *clitest.FakeDaemon) []api.LinkAttachmentInput {
	t.Helper()
	var out []api.LinkAttachmentInput
	for _, r := range d.Requests(http.MethodPost, attachmentLinkPath) {
		var in api.LinkAttachmentInput
		r.Decode(t, &in)
		out = append(out, in)
	}
	return out
}

// Two selectors can name one file. The close must cite it once.
func TestCloseDocbankLinksThenCitesEachFileOnce(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondAttachmentLink(d)
	cited := api.Evidence{Type: api.EvidenceAttachment, AttachmentID: fakeAttachmentID}
	d.Respond("POST "+closePath, fakeClosed(t, cited))
	out := d.Output(append(closeAttachmentArgs, "--docbank", "42", "--docbank", "/reports/report.pdf", "--test", "document check", "--agent")...)
	require.Contains(t, out, "\nEvidence: attachment:"+fakeAttachmentID+"\n")
	require.Equal(t, []api.LinkAttachmentInput{
		{NodeID: new(int64(42)), Actor: "worker", ReuseExisting: true},
		{Path: new("/reports/report.pdf"), Actor: "worker", ReuseExisting: true},
	}, sentLinks(t, d))
	require.Equal(t, []api.Evidence{{Type: api.EvidenceTest, Command: "document check"}, cited}, sentClose(t, d).Evidence)
}

// The link happens before the close, so the notice must not call the file lost.
func TestCloseDocbankOfAClosedIssueSaysTheFilesStayAttached(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondAttachmentLink(d)
	repeat := fakeClosed(t)
	repeat.Body.Changed, repeat.Body.Event = false, nil
	d.Respond("POST "+closePath, repeat)

	_, stderr, err := d.Run(append(closeAttachmentArgs, "--docbank", "42")...)

	require.NoError(t, err)
	require.Contains(t, stderr, "were not saved. Files linked with --docbank stay attached. ")
}

func TestCloseResolvesAnAttachmentSuffix(t *testing.T) {
	d := newBoundFakeDaemon(t)
	descriptor, err := json.Marshal(map[string]any{metadata.AttachmentPrefix + fakeAttachmentID: fakeAttachment})
	require.NoError(t, err)
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "test issue", func(i *api.IssueOut) { i.Metadata = db.JSONBlob(descriptor) })))
	d.Respond("POST "+closePath, fakeClosed(t))
	d.Output(append(closeAttachmentArgs, "--evidence", "attachment:"+fakeAttachmentID[18:])...)
	require.Equal(t, []api.Evidence{{Type: api.EvidenceAttachment, AttachmentID: fakeAttachmentID}}, sentClose(t, d).Evidence)
}

// A retry must send the ID exactly as before, and must work after the attachment
// was removed. So a full ID is neither changed nor looked up. The fake daemon
// fails the test if the command reads the issue.
func TestCloseSendsAFullAttachmentIDUnchanged(t *testing.T) {
	for _, id := range []string{fakeAttachmentID, strings.ToLower(fakeAttachmentID)} {
		d := newBoundFakeDaemon(t)
		d.Respond("POST "+closePath, fakeClosed(t))
		d.Output(append(closeAttachmentArgs, "--evidence", "attachment:"+id, "--idempotency-key", "document-close")...)
		require.Equal(t, []api.Evidence{{Type: api.EvidenceAttachment, AttachmentID: id}}, sentClose(t, d).Evidence)
	}
}

func TestShowNamesARemovedAttachment(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "test issue"), func(b *api.ShowIssueResponseBody) {
		b.CloseEvidence = []api.RetainedEvidence{{Type: "attachment", AttachmentID: fakeAttachmentID, Attachment: &fakeAttachment}}
	}))
	for _, mode := range []string{"--agent", "--quiet"} {
		require.Contains(t, d.Output("show", "abc4", mode), "Evidence: attachment "+fakeAttachmentID+": report.pdf · 12 bytes (removed)\n")
	}
}

// A linked file stays on the issue, so every local check must come first. The
// daemon fails the test on any request, even a project lookup.
func TestCloseDocbankPreflight(t *testing.T) {
	const combine = "--docbank requires done and cannot combine"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--done", "--dry"}, combine},
		{[]string{"--done", "--dry-run"}, combine},
		{[]string{"--done", "--if-match", "1"}, combine},
		{[]string{"--done", "--idempotency-key", "key"}, combine},
		{[]string{"--wontfix"}, combine},
		{[]string{"--done", "--docbank", "bad"}, "must be a positive node ID or an absolute path"},
		{[]string{"--done", "--commit", "invalid"}, "is not a valid git SHA"},
		{[]string{"--done", "-m", "short"}, "message too short"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"close", "abc4", "-m", attachmentCloseMessage, "--docbank", "42"}, tc.args...)...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCloseDocbankPartialFailureNamesTheLinkedFiles(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Handle("POST "+attachmentLinkPath, func(w http.ResponseWriter, _ *http.Request) {
		if len(d.Requests(http.MethodPost, attachmentLinkPath)) == 2 {
			clitest.WriteJSON(w, http.StatusNotFound, fakeErrorHint("docbank_node_not_found", "node not found", ""))
			return
		}
		clitest.WriteJSON(w, http.StatusOK, api.AddAttachmentResponseBody{ID: fakeAttachmentID, Attachment: fakeAttachment})
	})
	d.Respond("POST "+closePath, fakeClosed(t))
	_, _, err := d.Run(append(closeAttachmentArgs, "--docbank", "42", "--docbank", "99")...)
	require.ErrorContains(t, err, `docbank selector "99" failed; already linked attachment IDs: [`+fakeAttachmentID+`]; issue was not closed`)
	require.Empty(t, d.Requests(http.MethodPost, closePath))

	d.Output(append(closeAttachmentArgs, "--docbank", "42")...)
	require.True(t, sentLinks(t, d)[2].ReuseExisting, "a retry must reuse the link of the first attempt")
	require.Equal(t, []api.Evidence{{Type: api.EvidenceAttachment, AttachmentID: fakeAttachmentID}}, sentClose(t, d).Evidence)
}

func TestCloseAttachmentOldDaemon(t *testing.T) {
	for _, args := range [][]string{{"--docbank", "42"}, {"--evidence", "attachment:" + fakeAttachmentID}} {
		_, _, err := newTwoProjectFakeDaemon(t, withAPIVersion("0.38.0")).Run(append(closeAttachmentArgs, args...)...)
		require.ErrorContains(t, err, "requires daemon API 0.39.0")
	}
}
