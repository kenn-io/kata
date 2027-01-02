package mcpserver

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

const (
	currentProtocolVersion = "2026-07-28"
	legacyProtocolVersion  = "2025-11-25"
)

func TestStdioConnectionAdmitsLegacyRequests(t *testing.T) {
	tests := []struct {
		name   string
		id     any
		method string
		params map[string]any
	}{
		{
			name:   "initialize",
			id:     1,
			method: "initialize",
			params: map[string]any{
				"protocolVersion": legacyProtocolVersion,
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "legacy-client", "version": "1"},
			},
		},
		{
			name:   "initialized notification",
			method: "notifications/initialized",
			params: map[string]any{},
		},
		{
			name:   "post-handshake request",
			id:     2,
			method: "tools/list",
			params: map[string]any{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			conn := connectStdio(t, requestLine(t, tt.id, tt.method, tt.params), &output)

			message, err := conn.Read(t.Context())
			require.NoError(t, err)
			request := message.(*jsonrpc.Request)
			require.Equal(t, tt.method, request.Method)
			require.Empty(t, output.String())
		})
	}
}

func TestStdioConnectionAdmitsCurrentRequests(t *testing.T) {
	input := requestLine(t, 1, "tools/list", map[string]any{
		"_meta": currentMeta(),
	})
	var output bytes.Buffer
	conn := connectStdio(t, input, &output)

	message, err := conn.Read(t.Context())
	require.NoError(t, err)
	request, ok := message.(*jsonrpc.Request)
	require.True(t, ok)
	require.Equal(t, "tools/list", request.Method)
	require.Empty(t, output.String())
}

func TestStdioConnectionAcceptsWindowsLineEndings(t *testing.T) {
	input := strings.ReplaceAll(requestLine(t, 1, "tools/list", map[string]any{
		"_meta": currentMeta(),
	}), "\n", "\r\n")
	conn := connectStdio(t, input, io.Discard)

	message, err := conn.Read(t.Context())
	require.NoError(t, err)
	require.Equal(t, "tools/list", message.(*jsonrpc.Request).Method)
}

func TestStdioConnectionBoundsInputMessages(t *testing.T) {
	transport := NewStdioTransport(io.NopCloser(strings.NewReader(strings.Repeat("x", 256)+"\n")), io.Discard)
	transport.maxMessageBytes = 64
	conn, err := transport.Connect(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.Read(t.Context())
	require.ErrorContains(t, err, "token too long")
}

func TestStdioConnectionForwardsCancellationWithoutRequestMetadata(t *testing.T) {
	input := requestLine(t, nil, "notifications/cancelled", map[string]any{"requestId": 7})
	conn := connectStdio(t, input, io.Discard)

	message, err := conn.Read(t.Context())
	require.NoError(t, err)
	request := message.(*jsonrpc.Request)
	require.Equal(t, "notifications/cancelled", request.Method)
	require.False(t, request.IsCall())
}

func TestStdioConnectionRejectsBatches(t *testing.T) {
	input := `[{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{}}]` + "\n"
	var output bytes.Buffer
	conn := connectStdio(t, input, &output)

	_, err := conn.Read(t.Context())
	require.ErrorIs(t, err, io.EOF)
	response := decodeResponse(t, output.String())
	require.NotNil(t, response.Error)
	require.Equal(t, int64(jsonrpc.CodeInvalidRequest), response.Error.Code)
	var envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(output.String())), &envelope))
	id, present := envelope["id"]
	require.True(t, present, "JSON-RPC errors without a request ID must carry id:null")
	require.Nil(t, id)
}

func TestStdioConnectionRejectsCancellationCall(t *testing.T) {
	input := requestLine(t, 10, "notifications/cancelled", map[string]any{"requestId": 1})
	var output bytes.Buffer
	conn := connectStdio(t, input, &output)

	_, err := conn.Read(t.Context())
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, int64(jsonrpc.CodeInvalidRequest), decodeResponse(t, output.String()).Error.Code)
}

func TestStdioConnectionDistinguishesParseAndInvalidRequest(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantCode int64
	}{
		{name: "invalid JSON", input: "{\n", wantCode: jsonrpc.CodeParseError},
		{name: "malformed array", input: "[\n", wantCode: jsonrpc.CodeParseError},
		{name: "invalid JSON-RPC envelope", input: "{}\n", wantCode: jsonrpc.CodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			conn := connectStdio(t, tt.input, &output)
			_, err := conn.Read(t.Context())
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, tt.wantCode, decodeResponse(t, output.String()).Error.Code)
		})
	}
}

func TestStdioConnectionDropsForbiddenClientResponses(t *testing.T) {
	var output bytes.Buffer
	conn := connectStdio(t, `{"jsonrpc":"2.0","id":1,"result":{}}`+"\n", &output)

	_, err := conn.Read(t.Context())
	require.ErrorIs(t, err, io.EOF)
	require.Empty(t, output.String())
}

func TestStdioConnectionSuppressesCancelledRequestResponse(t *testing.T) {
	input := requestLine(t, 1, "tools/list", map[string]any{"_meta": currentMeta()}) +
		requestLine(t, nil, "notifications/cancelled", map[string]any{"requestId": 1})
	var output bytes.Buffer
	conn := connectStdio(t, input, &output)

	_, err := conn.Read(t.Context())
	require.NoError(t, err)
	message, err := conn.Read(t.Context())
	require.NoError(t, err)
	require.Equal(t, "notifications/cancelled", message.(*jsonrpc.Request).Method)
	require.NoError(t, conn.Write(t.Context(), testResponse(t, 1, map[string]any{"late": true})))
	require.Empty(t, output.String())
}

func TestStdioConnectionDoesNotSuppressResponseForMalformedCancellation(t *testing.T) {
	input := requestLine(t, 1, "tools/list", map[string]any{"_meta": currentMeta()}) +
		requestLine(t, nil, "notifications/cancelled", map[string]any{"requestId": 1, "reason": 7})
	var output bytes.Buffer
	conn := connectStdio(t, input, &output)

	_, err := conn.Read(t.Context())
	require.NoError(t, err)
	_, err = conn.Read(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Write(t.Context(), testResponse(t, 1, map[string]any{"ok": true})))
	require.NotEmpty(t, output.String())
}

func TestStdioConnectionChecksCancellationAfterWaitingForWriter(t *testing.T) {
	input := requestLine(t, 1, "tools/list", map[string]any{"_meta": currentMeta()}) +
		requestLine(t, nil, "notifications/cancelled", map[string]any{"requestId": 1})
	var output bytes.Buffer
	conn := connectStdio(t, input, &output)
	impl := conn.(*stdioConnection)

	_, err := conn.Read(t.Context())
	require.NoError(t, err)
	impl.writeMu.Lock()
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- conn.Write(t.Context(), testResponse(t, 1, map[string]any{"late": true}))
	}()
	//nolint:kennlint // sleeptest: the writer waits for a mutex, which synctest does not count as blocked; only this counter shows it.
	require.Eventually(t, func() bool {
		return impl.writeWaiting.Load() > 0
	}, time.Second, time.Millisecond)
	_, err = conn.Read(t.Context())
	require.NoError(t, err)
	impl.writeMu.Unlock()
	require.NoError(t, <-writeDone)
	require.Empty(t, output.String())
}

func TestStdioConnectionIgnoresUnsolicitedCancellationID(t *testing.T) {
	input := requestLine(t, nil, "notifications/cancelled", map[string]any{"requestId": 1})
	var output bytes.Buffer
	conn := connectStdio(t, input, &output)

	_, err := conn.Read(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Write(t.Context(), testResponse(t, 1, map[string]any{"ok": true})))
	require.NotEmpty(t, output.String())
}

func TestStdioConnectionWritesCompactNewlineDelimitedJSON(t *testing.T) {
	var output bytes.Buffer
	conn := connectStdio(t, "", &output)
	response := testResponse(t, 1, map[string]any{"ok": true})

	require.NoError(t, conn.Write(t.Context(), response))
	require.Equal(t, 1, strings.Count(output.String(), "\n"))
	require.True(t, strings.HasSuffix(output.String(), "\n"))
	require.NotContains(t, strings.TrimSuffix(output.String(), "\n"), "\n")
}

func TestStdioConnectionReplacesOversizeResponseWithCorrelatedError(t *testing.T) {
	const maximum = 256
	var output bytes.Buffer
	transport := NewStdioTransport(io.NopCloser(strings.NewReader("")), &output)
	transport.maxResponseBytes = maximum
	conn, err := transport.Connect(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	require.NoError(t, conn.Write(t.Context(), testResponse(t, 17, map[string]any{
		"body": strings.Repeat("x", maximum),
	})))

	response := decodeResponse(t, output.String())
	require.Equal(t, float64(17), response.ID)
	require.NotNil(t, response.Error)
	require.Equal(t, int64(jsonrpc.CodeInternalError), response.Error.Code)
	require.Equal(t, "response exceeds maximum message size", response.Error.Message)
	require.LessOrEqual(t, len(strings.TrimSuffix(output.String(), "\n")), maximum)
}

func TestStdioConnectionAllowsResponsesAboveInputCap(t *testing.T) {
	// Default response limit must accommodate two base64 copies of a full
	// 16 MiB file evidence response while input stays capped at 8 MiB.
	require.Greater(t, defaultMaxResponseBytes, 2*((db.MaxFileEvidenceBytes+2)/3)*4)
	require.Equal(t, 8<<20, defaultMaxMessageBytes)

	var output bytes.Buffer
	transport := NewStdioTransport(io.NopCloser(strings.NewReader(strings.Repeat("x", 256)+"\n")), &output)
	transport.maxMessageBytes = 128
	transport.maxResponseBytes = 512
	conn, err := transport.Connect(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	// Outbound response larger than maxMessageBytes succeeds within maxResponseBytes.
	payload := strings.Repeat("a", 256)
	require.NoError(t, conn.Write(t.Context(), testResponse(t, 19, map[string]any{"body": payload})))
	response := decodeResponse(t, output.String())
	require.Nil(t, response.Error)
	require.Contains(t, string(response.Result), payload)

	// Inbound request remains bounded by maxMessageBytes.
	_, err = conn.Read(t.Context())
	require.ErrorContains(t, err, "token too long")
}

func TestStdioConnectionReportsShortWrites(t *testing.T) {
	conn := connectStdio(t, "", shortWriter{})
	response := testResponse(t, 1, map[string]any{"ok": true})

	err := conn.Write(t.Context(), response)
	require.ErrorIs(t, err, io.ErrShortWrite)
}

func TestStdioConnectionRejectsServerCalls(t *testing.T) {
	conn := connectStdio(t, "", io.Discard)
	id, err := jsonrpc.MakeID(float64(1))
	require.NoError(t, err)
	params, err := json.Marshal(map[string]any{})
	require.NoError(t, err)
	request := &jsonrpc.Request{ID: id, Method: "ping", Params: params}

	err = conn.Write(t.Context(), request)
	require.ErrorContains(t, err, "server requests")
}

func TestStdioConnectionCloseUnblocksRead(t *testing.T) {
	reader, writer := io.Pipe()
	conn := connectStdioReader(t, reader, io.Discard)
	done := make(chan error, 1)
	go func() {
		_, err := conn.Read(t.Context())
		done <- err
	}()

	require.NoError(t, conn.Close())
	require.NoError(t, writer.Close())
	select {
	case err := <-done:
		require.True(t, errors.Is(err, sdkmcp.ErrConnectionClosed) || errors.Is(err, io.ErrClosedPipe), err)
	case <-time.After(time.Second):
		t.Fatal("Read did not unblock after Close")
	}
}

func TestStdioConnectionCloseUnblocksWrite(t *testing.T) {
	writer := newBlockingWriter()
	conn := connectStdio(t, "", writer)
	done := make(chan error, 1)
	go func() {
		done <- conn.Write(t.Context(), testResponse(t, 1, map[string]any{"ok": true}))
	}()
	<-writer.started

	require.NoError(t, conn.Close())
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("Write did not unblock after Close")
	}
	require.True(t, writer.closed.Load())
}

func TestStdioConnectionSerializesConcurrentWrites(t *testing.T) {
	var output testfix.SyncBuffer
	conn := connectStdio(t, "", &output)
	const count = 32
	var group sync.WaitGroup
	for i := range count {
		group.Go(func() {
			response := testResponse(t, i, map[string]any{"ok": true})
			require.NoError(t, conn.Write(t.Context(), response))
		})
	}
	group.Wait()

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.Len(t, lines, count)
	for _, line := range lines {
		_ = decodeResponse(t, line)
	}
}

func connectStdio(t *testing.T, input string, output io.Writer) sdkmcp.Connection {
	t.Helper()
	return connectStdioReader(t, io.NopCloser(strings.NewReader(input)), output)
}

func connectStdioReader(t *testing.T, input io.ReadCloser, output io.Writer) sdkmcp.Connection {
	t.Helper()
	transport := NewStdioTransport(input, output)
	conn, err := transport.Connect(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func requestLine(t *testing.T, id any, method string, params any) string {
	t.Helper()
	request := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id != nil {
		request["id"] = id
	}
	data, err := json.Marshal(request)
	require.NoError(t, err)
	return string(data) + "\n"
}

func currentMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    currentProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
}

type wireResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Result  jsontext.Value `json:"result,omitempty"`
	Error   *jsonrpc.Error `json:"error,omitempty"`
}

func decodeResponse(t *testing.T, line string) *wireResponse {
	t.Helper()
	var response wireResponse
	err := json.Unmarshal([]byte(strings.TrimSpace(line)), &response)
	require.NoError(t, err)
	require.Equal(t, "2.0", response.JSONRPC)
	return &response
}

func testResponse(t *testing.T, idValue int, result any) *jsonrpc.Response {
	t.Helper()
	id, err := jsonrpc.MakeID(float64(idValue))
	require.NoError(t, err)
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	return &jsonrpc.Response{ID: id, Result: encoded}
}

type shortWriter struct{}

func (shortWriter) Write(data []byte) (int, error) {
	return len(data) - 1, nil
}

type blockingWriter struct {
	started chan struct{}
	unblock chan struct{}
	once    sync.Once
	closed  atomic.Bool
}

func newBlockingWriter() *blockingWriter {
	return &blockingWriter{started: make(chan struct{}), unblock: make(chan struct{})}
}

func (w *blockingWriter) Write(_ []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.unblock
	return 0, io.ErrClosedPipe
}

func (w *blockingWriter) Close() error {
	if w.closed.CompareAndSwap(false, true) {
		close(w.unblock)
	}
	return nil
}
