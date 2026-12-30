package cli

import (
	"fmt"
	"io"

	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/pkg/client/generated"
)

// PrintSkippedImportParents warns about each parent link an import left out.
func PrintSkippedImportParents(w io.Writer, items []generated.ImportItemResult) error {
	for _, item := range items {
		if item.Reason == nil || *item.Reason == "" {
			continue
		}
		var err error
		if CurrentOutputMode() == OutputAgent {
			err = WriteAgentKVRow(w, AgentRowField("issue", item.IssueShortID), AgentRowField("warning", *item.Reason))
		} else {
			_, err = fmt.Fprintf(w, "Warning: %s: %s\n", textsafe.Line(item.IssueShortID), textsafe.Line(*item.Reason))
		}
		if err != nil {
			return err
		}
	}
	return nil
}
