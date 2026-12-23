package clitest

import (
	"sync"

	"go.kenn.io/kata/internal/cli"
)

// ProjectInitHint is the hint that kata prints for a folder without a project.
const ProjectInitHint = `run "kata init --project <name>" in the workspace root, or pass --project <name>`

const unboundRemoteProjectMessage = `no .kata.toml ancestor and no git ancestor`

// UnboundRemoteProjectError is the error for a folder that a remote daemon
// cannot match to a project.
func UnboundRemoteProjectError() *cli.Error {
	return &cli.Error{
		Message: unboundRemoteProjectMessage, Hint: ProjectInitHint, Kind: cli.KindNotFound,
		Code: "project_not_initialized", ExitCode: cli.ExitNotFound,
	}
}

// ProjectResolutionRequest is one request that ProjectResolutionProxy saw.
type ProjectResolutionRequest struct {
	Path          string
	Authorization string
	Body          map[string]any
}

// ProjectResolutionRecorder keeps the requests that ProjectResolutionProxy
// saw.
type ProjectResolutionRecorder struct {
	Mu       sync.Mutex
	Requests []ProjectResolutionRequest
}

// Take returns the recorded requests and clears them.
func (r *ProjectResolutionRecorder) Take() []ProjectResolutionRequest {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	requests := r.Requests
	r.Requests = nil
	return requests
}
