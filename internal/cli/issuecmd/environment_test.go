package issuecmd

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// testCommands are the commands that this package's tests run.
func testCommands() []*cobra.Command {
	return []*cobra.Command{NewCreateCmd(), NewShowCmd(), NewBriefCmd(), NewStatusCmd(), NewListCmd(), NewEditCmd(), NewScheduleCmd(), NewDeadlineCmd(), NewMetaCmd(), NewChecklistCmd(), NewNotifyCmd(), NewInboxCmd(), NewMoveCmd(), NewCommentCmd(), NewCloseCmd(), NewEvidenceCmd(), NewReopenCmd(), NewDeleteCmd(), NewRestoreCmd(), NewPurgeCmd(), NewSearchCmd(), NewLabelCmd(), NewLabelsCmd(), NewAssignCmd(), NewUnassignCmd(), NewClaimCmd(), NewReadyCmd(), NewNextCmd(), NewWaitCmd(), NewAttachmentCmd(&cobra.Command{Use: "setup"}), NewEventsCmd(), NewDigestCmd(), NewAuditCmd()}
}

func init() {
	clitest.NewRootCmd = func() *cobra.Command { return cli.NewRootCmd(testCommands) }
}

func TestMain(m *testing.M) {
	clitest.PrepareEnvironment()
	os.Exit(clitest.RunTests(m))
}
