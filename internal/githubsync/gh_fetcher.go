package githubsync

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
)

const repositoryCommentsPageLimit = 300

// ParentScan states which fetch outcome produced a ParentData value.
type ParentScan uint8

const (
	// ParentScanAbsent means no parent information was supplied. Items built
	// from such a fetch leave LinkTypesAuthoritative unset, and
	// db.ImportItemLinkTypeAuthoritative reads an unset entry as
	// authoritative. This state is therefore the opposite of
	// ParentScanUnsupported, not a cautious "unknown".
	ParentScanAbsent ParentScan = iota
	// ParentScanUnsupported means the provider does not expose the parent
	// field, so parent links from this source are not authoritative.
	ParentScanUnsupported
	// ParentScanComplete means bootstrap coverage succeeded for the full
	// repository or explicit selection. ScannedChildIDs is its coverage.
	ParentScanComplete
	// ParentScanIncremental covers only selected changed/event children.
	ParentScanIncremental
)

// ParentData carries GitHub parent relationship data plus scan coverage.
type ParentData struct {
	// Scan states which fetch outcome produced this value.
	Scan ParentScan
	// ScannedChildIDs maps every child issue number the scan covered to its
	// REST database id. Coverage and identity are the same map, so they
	// cannot disagree, and every id is non-zero.
	ScannedChildIDs map[int]int64
	// ParentByChild maps a child issue number to its parent's REST id.
	ParentByChild map[int]int64
}

// ParentID returns the parent REST ID for childNumber when GitHub reported one.
func (d ParentData) ParentID(childNumber int) (int64, bool) {
	if d.ParentByChild == nil {
		return 0, false
	}
	parentID, ok := d.ParentByChild[childNumber]
	if !ok || parentID == 0 {
		return 0, false
	}
	return parentID, true
}

// ChildScanned reports whether the parent scan included childNumber.
func (d ParentData) ChildScanned(childNumber int) bool {
	if d.ScannedChildIDs == nil {
		return false
	}
	_, ok := d.ScannedChildIDs[childNumber]
	return ok
}

// ParentRequest selects a full scan when both Since and IssueNumbers are nil.
// Non-nil IssueNumbers with nil Since selects complete bootstrap coverage of
// those children only; an empty slice makes no requests. Non-nil Since selects
// changed children plus recent parent events since the inclusive lower bound.
// ChildrenOf names issues imported for the first time; their same-repository
// sub-issues are also checked, because a link to a parent outside the cutoff
// was dropped earlier.
type ParentRequest struct {
	Since        *time.Time
	IssueNumbers []int
	ChildrenOf   []int
}

// Fetcher reads GitHub repository data needed by the sync importer.
type Fetcher interface {
	Repository(ctx context.Context, host, owner, repo string) (Repository, error)
	Issues(ctx context.Context, binding Binding, since *time.Time) ([]Issue, error)
	Comments(ctx context.Context, binding Binding, issueNumber int) ([]Comment, error)
	// RepositoryComments groups comments updated at or after since by issue
	// number, in creation order, and reports incomplete at 30,000 rows or more.
	RepositoryComments(ctx context.Context, binding Binding, since *time.Time) (map[int][]Comment, bool, error)
	// ParentData returns child issue parent REST IDs plus the child numbers
	// covered by the scan. Unsupported providers should return ParentScanUnsupported.
	ParentData(ctx context.Context, binding Binding, request ParentRequest) (ParentData, error)
}

// BindingSessionFetcher can provide a Fetcher that reuses binding-scoped
// resources such as authenticated transports for one sync run.
type BindingSessionFetcher interface {
	ForBinding(ctx context.Context, binding Binding) (Fetcher, error)
}

// CommandRunner executes a command and returns stdout, stderr, and the command error.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, []byte, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	if name != "gh" {
		return nil, nil, fmt.Errorf("unsupported command %q", name)
	}
	path, err := exec.LookPath("gh")
	if err != nil {
		// A running process keeps its old PATH after GitHub CLI is installed.
		programFiles := os.Getenv("ProgramFiles")
		if runtime.GOOS != "windows" || programFiles == "" {
			return nil, nil, err
		}
		installed, installedErr := exec.LookPath(filepath.Join(programFiles, "GitHub CLI", "gh.exe"))
		if installedErr != nil {
			return nil, nil, err
		}
		path = installed
	}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 G702 -- name is fixed to gh; path comes from PATH or the Program Files install of GitHub CLI.
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	consolewindow.Hide(cmd)
	err = cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func normalizeBinding(binding Binding) (Binding, error) {
	host := strings.ToLower(strings.TrimSpace(binding.Host))
	owner := strings.TrimSpace(binding.Owner)
	repo := strings.TrimSpace(binding.Repo)
	if !isGitHubHost(host) {
		return Binding{}, fmt.Errorf("GitHub host %q is not supported", binding.Host)
	}
	if owner == "" || repo == "" {
		return Binding{}, fmt.Errorf("GitHub owner and repo are required")
	}
	if strings.Contains(owner, "/") || strings.Contains(repo, "/") {
		return Binding{}, fmt.Errorf("GitHub owner and repo must be path segments")
	}
	return Binding{Host: host, Owner: owner, Repo: repo}, nil
}

func repositoryEndpoint(binding Binding) string {
	return "repos/" + url.PathEscape(binding.Owner) + "/" + url.PathEscape(binding.Repo)
}

func issuesEndpoint(binding Binding, since *time.Time) string {
	query := url.Values{}
	query.Set("direction", "asc")
	query.Set("per_page", "100")
	query.Set("sort", "updated")
	query.Set("state", "all")
	if since != nil {
		query.Set("since", since.Format(time.RFC3339))
	}
	return repositoryEndpoint(binding) + "/issues?" + query.Encode()
}

func commentsEndpoint(binding Binding, issueNumber int) string {
	query := url.Values{}
	query.Set("per_page", "100")
	return repositoryEndpoint(binding) + "/issues/" + strconv.Itoa(issueNumber) + "/comments?" + query.Encode()
}

func repositoryCommentsEndpoint(binding Binding, since *time.Time) string {
	query := url.Values{"per_page": {"100"}, "sort": {"created"}, "direction": {"asc"}}
	if since != nil {
		query.Set("since", since.Format(time.RFC3339))
	}
	return repositoryEndpoint(binding) + "/issues/comments?" + query.Encode()
}

var tokenRedactions = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]+`),
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9_]+`),
		regexp.MustCompile(`(?i)(authorization:\s*(?:bearer|token)\s+)\S+`),
		regexp.MustCompile(`(?i)((?:bearer|token)\s+)\S+`),
	}
})

func redactTokenMaterial(s string) string {
	for _, pattern := range tokenRedactions() {
		s = pattern.ReplaceAllString(s, "${1}[redacted]")
	}
	return s
}
