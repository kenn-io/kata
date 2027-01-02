package mcpserver

// Helpers for tests in the external test package.
var (
	ConnectTestServerWithClient  = connectTestServerWithClient
	ConnectTestServerWithOptions = connectTestServerWithOptions
	ConnectTestServer            = connectTestServer
	ConnectMultiProjectServer    = connectMultiProjectServer
	CallWorkflowTool             = callWorkflowTool
	CallToolError                = callToolError
	DaemonResponse               = daemonResponse
	ProjectJSON                  = projectJSON
	IssueJSON                    = issueJSON
	MustJSON                     = mustJSON
	WriteJSON                    = writeJSON
)
