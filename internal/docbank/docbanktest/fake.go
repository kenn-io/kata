// Package docbanktest implements Docbank's folder, upload, and content routes for tests.
package docbanktest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"uuid"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/docbank"
)

// Fake keeps uploaded bytes in memory and records API requests.
type Fake struct {
	Server       *httptest.Server
	Fault        string
	UploadStatus int
	// Key is the API key the fake accepts, publishes, and proves knowledge of.
	Key string
	// BeforeResponse runs after request recording and before the fake handles it.
	BeforeResponse func(method, path string)
	mu             sync.Mutex
	requests       []string
	nodes          map[int64]docbank.Node
	paths          map[string]int64
	metadata       map[string]docbank.Version
	dirs           map[string]int64
	versions       map[string]string
	content        map[string][]byte
}

// New starts an isolated Docbank fake and registers its cleanup.
func New(t testing.TB) *Fake {
	f := &Fake{Key: "test-key", nodes: map[int64]docbank.Node{}, paths: map[string]int64{}, metadata: map[string]docbank.Version{}, dirs: map[string]int64{"/": 1}, versions: map[string]string{}, content: map[string][]byte{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Server.Close)
	return f
}

// Seed stores a node and its immutable content versions.
func (f *Fake) Seed(path string, node docbank.Node, versions map[uuid.UUID][]byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if current, ok := versions[node.CurrentVersionID]; ok {
		sum := sha256.Sum256(current)
		node.Size = int64(len(current))
		node.BlobHash = hex.EncodeToString(sum[:])
	} else {
		node.Size = 0
	}
	node.Path = path
	f.nodes[node.ID] = node
	f.paths[path] = node.ID
	for id, content := range versions {
		sum := sha256.Sum256(content)
		f.content[id.String()] = content
		f.metadata[id.String()] = docbank.Version{ID: id, NodeID: node.ID, Size: int64(len(content)), BlobHash: hex.EncodeToString(sum[:])}
	}
}

// Requests returns the method and path of each observed request.
func (f *Fake) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// Publish writes a runtime record for this fake into home, replacing any record
// this test process already published there.
func (f *Fake) Publish(t testing.TB, home string) {
	t.Helper()
	rec := kitdaemon.NewRuntimeRecord("docbank", "test", kitdaemon.Endpoint{Network: "tcp", Address: f.Server.Listener.Addr().String()})
	rec.Metadata = map[string]string{"api_key": f.Key}
	if _, err := (kitdaemon.RuntimeStore{Dir: home}).Write(rec); err != nil {
		t.Fatalf("publish docbank runtime record: %v", err)
	}
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == kitdaemon.DefaultPingPath {
		kitdaemon.NewPingHandler(kitdaemon.PingHandlerOptions{Service: "docbank", Version: "test"}).ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/api/daemon/key-challenge" && r.Method == "GET" {
		nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
		if err != nil {
			http.Error(w, "bad nonce", http.StatusBadRequest)
			return
		}
		mac := hmac.New(sha256.New, []byte(f.Key))
		mac.Write([]byte("docbank-api-key-proof-v1\x00"))
		mac.Write(nonce)
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]string{"proof": hex.EncodeToString(mac.Sum(nil))})
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	before := f.BeforeResponse
	f.mu.Unlock()
	if before != nil {
		before(r.Method, r.URL.Path)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("X-Api-Key") != f.Key {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if status, ok := strings.CutPrefix(f.Fault, "status:"); ok {
		n, _ := strconv.Atoi(status)
		http.Error(w, "upstream", n)
		return
	}
	send := func(v any) { w.Header().Set("Content-Type", "application/json"); _ = json.MarshalWrite(w, v) }
	switch {
	case r.URL.Path == "/api/v1/path" && r.Method == "GET":
		if id, ok := f.paths[r.URL.Query().Get("path")]; ok {
			node := f.nodes[id]
			if node.TrashedAt != "" {
				http.NotFound(w, r)
				return
			}
			send(node)
			return
		}
		id, ok := f.dirs[r.URL.Query().Get("path")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		send(map[string]any{"id": id, "kind": "dir"})
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/"), 10, 64)
		node, ok := f.nodes[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		send(node)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/versions/") && !strings.HasSuffix(r.URL.Path, "/content"):
		version, ok := f.metadata[strings.TrimPrefix(r.URL.Path, "/api/v1/versions/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		send(version)
	case r.URL.Path == "/api/v1/path/mkdir" && r.Method == "POST":
		var in struct {
			Path string `json:"path"`
		}
		if json.UnmarshalRead(r.Body, &in) != nil {
			http.Error(w, "path", 400)
			return
		}
		if _, ok := f.dirs[in.Path]; ok {
			http.Error(w, "exists", http.StatusConflict)
			return
		}
		if _, ok := f.dirs[path.Dir(in.Path)]; !ok {
			http.NotFound(w, r)
			return
		}
		id := int64(len(f.dirs) + 1)
		f.dirs[in.Path] = id
		send(map[string]any{"id": id, "kind": "dir"})
	case r.URL.Path == "/api/v1/uploads" && r.Method == "POST":
		if f.UploadStatus != 0 {
			http.Error(w, "upstream", f.UploadStatus)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, (256<<20)+(1<<20))
		if err := r.ParseMultipartForm(1 << 20); err != nil { //nolint:gosec // Bounded by MaxBytesReader above.
			http.Error(w, "multipart", 400)
			return
		}
		defer func() { _ = r.MultipartForm.RemoveAll() }()
		files := r.MultipartForm.File["file"]
		if len(files) != 1 {
			http.Error(w, "file count", 400)
			return
		}
		file, err := files[0].Open()
		if err != nil {
			http.Error(w, "file", 400)
			return
		}
		defer func() { _ = file.Close() }()
		b, _ := io.ReadAll(file)
		sum := sha256.Sum256(b)
		hash := hex.EncodeToString(sum[:])
		if hash != r.Header.Get("X-Docbank-Blob-Hash") || strconv.Itoa(len(b)) != r.Header.Get("X-Docbank-Blob-Size") {
			http.Error(w, "identity", http.StatusUnprocessableEntity)
			return
		}
		parent, _ := strconv.ParseInt(r.URL.Query().Get("parent_id"), 10, 64)
		found := false
		for _, id := range f.dirs {
			if id == parent {
				found = true
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		name := r.URL.Query().Get("name")
		if name != files[0].Filename {
			http.Error(w, "name", 400)
			return
		}
		key := fmt.Sprintf("%d/%s/%s", parent, name, hash)
		version, exists := f.versions[key]
		if !exists {
			version = fmt.Sprintf("6f1c2e8a-2222-4222-8222-%012d", len(f.versions)+1)
			f.versions[key] = version
			f.content[version] = b
		}
		var parentPath string
		for candidate, id := range f.dirs {
			if id == parent {
				parentPath = candidate
				break
			}
		}
		fullPath := path.Join(parentPath, name)
		nodeID, foundNode := f.paths[fullPath]
		if !foundNode {
			nodeID = int64(100000 + len(f.nodes))
			f.paths[fullPath] = nodeID
		}
		versionID := uuid.MustParse(version)
		f.nodes[nodeID] = docbank.Node{ID: nodeID, Path: fullPath, Name: name, Kind: "file", Size: int64(len(b)), CurrentVersionID: versionID, BlobHash: hash}
		f.metadata[version] = docbank.Version{ID: versionID, NodeID: nodeID, Size: int64(len(b)), BlobHash: hash}
		send(map[string]any{"node": map[string]string{"current_version_id": version}})
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/versions/") && strings.HasSuffix(r.URL.Path, "/content"):
		version := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/versions/"), "/content")
		b, ok := f.content[version]
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeContent(w, b)
	default:
		http.NotFound(w, r)
	}
}

func writeContent(w http.ResponseWriter, b []byte) {
	sum := sha256.Sum256(b)
	w.Header().Set("X-Docbank-Blob-Size", strconv.Itoa(len(b)))
	w.Header().Set("X-Docbank-Blob-Hash", hex.EncodeToString(sum[:]))
	w.Header().Set("Set-Cookie", "must-not-leak=1")
	_, _ = w.Write(b)
}
