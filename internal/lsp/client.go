// Package lsp implements a lightweight, pure-stdlib Language Server Protocol
// (LSP) client over stdio using Content-Length JSON-RPC 2.0 framing.
package lsp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("lsp error %d: %s", e.Code, e.Message)
}

// Diagnostic represents a single LSP diagnostic reported by the server.
type Diagnostic struct {
	Range    Range  `json:"range"`
	Severity int    `json:"severity,omitempty"` // 1=Error, 2=Warning, 3=Info, 4=Hint
	Source   string `json:"source,omitempty"`
	Message  string `json:"message"`
}

type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

type locationLink struct {
	TargetURI            string `json:"targetUri"`
	TargetSelectionRange Range  `json:"targetSelectionRange"`
	TargetRange          Range  `json:"targetRange"`
}

type openDoc struct {
	version int
	digest  [32]byte
}

// Client manages one running stdio language server process.
type Client struct {
	rootDir string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan rpcMessage
	closed    bool
	closeErr  error
	doneCh    chan struct{}
	closeOnce sync.Once

	docsMu sync.Mutex
	docs   map[string]*openDoc

	diagMu      sync.Mutex
	diags       map[string][]Diagnostic
	diagVersion map[string]int
	diagNotify  chan struct{}
}

// Start launches a language server subprocess and completes the LSP initialize handshake.
func Start(ctx context.Context, command string, args []string, rootDir string, extraEnv map[string]string) (*Client, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(command, args...)
	cmd.Dir = absRoot
	if len(extraEnv) > 0 {
		env := os.Environ()
		for k, v := range extraEnv {
			env = append(env, k+"="+os.ExpandEnv(v))
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("lsp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("lsp stdout pipe: %w", err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start lsp %q: %w", command, err)
	}

	c := &Client{
		rootDir:     absRoot,
		cmd:         cmd,
		stdin:       stdin,
		stdout:      stdout,
		pending:     make(map[int64]chan rpcMessage),
		doneCh:      make(chan struct{}),
		docs:        make(map[string]*openDoc),
		diags:       make(map[string][]Diagnostic),
		diagVersion: make(map[string]int),
		diagNotify:  make(chan struct{}),
	}
	go c.readLoop()

	initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	rootURI := PathToURI(absRoot)
	initParams := map[string]any{
		"processId": os.Getpid(),
		"rootUri":   rootURI,
		"rootPath":  absRoot,
		"workspaceFolders": []map[string]any{
			{"uri": rootURI, "name": filepath.Base(absRoot)},
		},
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"synchronization": map[string]any{
					"didSave": true,
				},
				"hover": map[string]any{
					"contentFormat": []string{"markdown", "plaintext"},
				},
				"definition": map[string]any{
					"linkSupport": true,
				},
				"references": map[string]any{},
				"publishDiagnostics": map[string]any{
					"relatedInformation": false,
				},
			},
		},
	}
	if _, err := c.call(initCtx, "initialize", initParams); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("lsp initialize (%s): %w", command, err)
	}
	if err := c.notify("initialized", map[string]any{}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("lsp initialized (%s): %w", command, err)
	}
	return c, nil
}

func (c *Client) readLoop() {
	defer close(c.doneCh)
	br := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		payload, err := readFrame(br)
		if err != nil {
			c.failPending(err)
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		switch {
		case msg.Method != "" && len(msg.ID) == 0:
			c.handleNotification(msg.Method, msg.Params)
		case msg.Method != "" && len(msg.ID) > 0:
			c.handleServerRequest(msg.ID, msg.Method)
		case len(msg.ID) > 0:
			var id int64
			if err := json.Unmarshal(msg.ID, &id); err == nil {
				c.pendingMu.Lock()
				ch := c.pending[id]
				delete(c.pending, id)
				c.pendingMu.Unlock()
				if ch != nil {
					ch <- msg
				}
			}
		}
	}
}

const (
	maxLSPFrameBytes  = 32 << 20
	maxLSPHeaderLines = 64
)

func readFrame(r *bufio.Reader) ([]byte, error) {
	contentLen := -1
	for lines := 0; ; lines++ {
		if lines > maxLSPHeaderLines {
			return nil, fmt.Errorf("too many LSP headers (max %d)", maxLSPHeaderLines)
		}
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n < 0 || n > maxLSPFrameBytes {
				return nil, fmt.Errorf("invalid Content-Length %q", v)
			}
			contentLen = n
		}
	}
	if contentLen < 0 {
		return nil, errors.New("missing Content-Length header")
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (c *Client) writeFrame(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	if _, err := io.WriteString(c.stdin, header); err != nil {
		return err
	}
	_, err = c.stdin.Write(body)
	return err
}

func (c *Client) failPending(err error) {
	c.pendingMu.Lock()
	if !c.closed {
		c.closed = true
		c.closeErr = err
	}
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
}

func (c *Client) handleNotification(method string, params json.RawMessage) {
	if method != "textDocument/publishDiagnostics" {
		return
	}
	var p struct {
		URI         string       `json:"uri"`
		Diagnostics []Diagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	norm := normalizeURI(p.URI)
	c.diagMu.Lock()
	c.diags[norm] = p.Diagnostics
	c.diagVersion[norm]++
	close(c.diagNotify)
	c.diagNotify = make(chan struct{})
	c.diagMu.Unlock()
}

func (c *Client) handleServerRequest(id json.RawMessage, method string) {
	var result any
	if method == "workspace/configuration" {
		result = []any{}
	}
	rawResult, _ := json.Marshal(result)
	_ = c.writeFrame(rpcMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  rawResult,
	})
}

func (c *Client) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.writeFrame(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  raw,
	})
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := c.nextID.Add(1)
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))
	ch := make(chan rpcMessage, 1)

	c.pendingMu.Lock()
	if c.closed {
		err := c.closeErr
		c.pendingMu.Unlock()
		if err == nil {
			err = errors.New("lsp client closed")
		}
		return nil, err
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	if err := c.writeFrame(rpcMessage{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  rawParams,
	}); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	case msg, ok := <-ch:
		if !ok {
			return nil, errors.New("lsp server disconnected")
		}
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	}
}

// SyncFile ensures the server has the current on-disk content of absPath.
// Returns the document URI and whether a didOpen/didChange notification was sent.
func (c *Client) SyncFile(absPath, languageID string) (string, bool, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return "", false, err
	}
	uri := PathToURI(absPath)
	digest := sha256.Sum256(data)

	c.docsMu.Lock()
	defer c.docsMu.Unlock()
	doc, ok := c.docs[uri]
	if !ok {
		err = c.notify("textDocument/didOpen", map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": languageID,
				"version":    1,
				"text":       string(data),
			},
		})
		if err != nil {
			return "", false, err
		}
		c.docs[uri] = &openDoc{version: 1, digest: digest}
		return uri, true, nil
	}
	if doc.digest == digest {
		return uri, false, nil
	}
	nextVer := doc.version + 1
	err = c.notify("textDocument/didChange", map[string]any{
		"textDocument": map[string]any{
			"uri":     uri,
			"version": nextVer,
		},
		"contentChanges": []map[string]any{
			{"text": string(data)},
		},
	})
	if err != nil {
		return "", false, err
	}
	doc.version = nextVer
	doc.digest = digest
	return uri, true, nil
}

// Diagnostics synchronizes absPath and returns its current diagnostics.
func (c *Client) Diagnostics(ctx context.Context, absPath, languageID string) ([]Diagnostic, error) {
	norm := normalizeURI(PathToURI(absPath))
	c.diagMu.Lock()
	prevVer := c.diagVersion[norm]
	waitCh := c.diagNotify
	c.diagMu.Unlock()

	_, changed, err := c.SyncFile(absPath, languageID)
	if err != nil {
		return nil, err
	}

	if changed {
		// Wait briefly for the server to publish fresh diagnostics.
		deadline := time.NewTimer(1200 * time.Millisecond)
		defer deadline.Stop()
		for {
			c.diagMu.Lock()
			curVer := c.diagVersion[norm]
			waitCh = c.diagNotify
			c.diagMu.Unlock()
			if curVer > prevVer {
				break
			}
			select {
			case <-waitCh:
			case <-deadline.C:
				goto done
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
done:
	c.diagMu.Lock()
	list := append([]Diagnostic(nil), c.diags[norm]...)
	c.diagMu.Unlock()
	return list, nil
}

// Definition resolves symbol definitions at 1-based line and character.
func (c *Client) Definition(ctx context.Context, absPath, languageID string, line1, col1 int) ([]Location, error) {
	uri, _, err := c.SyncFile(absPath, languageID)
	if err != nil {
		return nil, err
	}
	raw, err := c.call(ctx, "textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     Position{Line: max(0, line1-1), Character: max(0, col1-1)},
	})
	if err != nil {
		return nil, err
	}
	return decodeLocations(raw)
}

// References finds references to the symbol at 1-based line and character.
func (c *Client) References(ctx context.Context, absPath, languageID string, line1, col1 int) ([]Location, error) {
	uri, _, err := c.SyncFile(absPath, languageID)
	if err != nil {
		return nil, err
	}
	raw, err := c.call(ctx, "textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     Position{Line: max(0, line1-1), Character: max(0, col1-1)},
		"context":      map[string]any{"includeDeclaration": true},
	})
	if err != nil {
		return nil, err
	}
	return decodeLocations(raw)
}

// Hover returns type/doc information at 1-based line and character.
func (c *Client) Hover(ctx context.Context, absPath, languageID string, line1, col1 int) (string, error) {
	uri, _, err := c.SyncFile(absPath, languageID)
	if err != nil {
		return "", err
	}
	raw, err := c.call(ctx, "textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     Position{Line: max(0, line1-1), Character: max(0, col1-1)},
	})
	if err != nil {
		return "", err
	}
	return decodeHover(raw), nil
}

// Symbol represents a normalized LSP DocumentSymbol or SymbolInformation.
type Symbol struct {
	Name          string
	Kind          int
	Detail        string
	ContainerName string
	URI           string
	Range         Range
	Children      []Symbol
}

// DocumentSymbols returns the outline of symbols defined in absPath.
func (c *Client) DocumentSymbols(ctx context.Context, absPath, languageID string) ([]Symbol, error) {
	uri, _, err := c.SyncFile(absPath, languageID)
	if err != nil {
		return nil, err
	}
	raw, err := c.call(ctx, "textDocument/documentSymbol", map[string]any{
		"textDocument": map[string]string{"uri": uri},
	})
	if err != nil {
		return nil, err
	}
	return decodeSymbols(raw, uri), nil
}

// WorkspaceSymbols searches workspace-wide symbols matching query.
func (c *Client) WorkspaceSymbols(ctx context.Context, query string) ([]Symbol, error) {
	raw, err := c.call(ctx, "workspace/symbol", map[string]any{
		"query": query,
	})
	if err != nil {
		return nil, err
	}
	return decodeSymbols(raw, ""), nil
}

// Close shuts down the language server cleanly.
// Alive reports whether the language server subprocess is still running.
func (c *Client) Alive() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.doneCh:
		return false
	default:
		return true
	}
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = c.call(ctx, "shutdown", nil)
		_ = c.notify("exit", nil)
		c.writeMu.Lock()
		_ = c.stdin.Close()
		c.writeMu.Unlock()
		select {
		case <-c.doneCh:
		case <-time.After(1 * time.Second):
			if c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
			<-c.doneCh
		}
		_ = c.cmd.Wait()
	})
	return nil
}

type rawSymbol struct {
	Name           string      `json:"name"`
	Kind           int         `json:"kind"`
	Detail         string      `json:"detail"`
	ContainerName  string      `json:"containerName"`
	Range          Range       `json:"range"`
	SelectionRange Range       `json:"selectionRange"`
	Location       *Location   `json:"location"`
	Children       []rawSymbol `json:"children"`
}

func decodeSymbols(raw json.RawMessage, defaultURI string) []Symbol {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var items []rawSymbol
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	return convertRawSymbols(items, defaultURI)
}

func convertRawSymbols(items []rawSymbol, defaultURI string) []Symbol {
	if len(items) == 0 {
		return nil
	}
	out := make([]Symbol, 0, len(items))
	for _, it := range items {
		if it.Name == "" {
			continue
		}
		uri := defaultURI
		rng := it.Range
		if it.Location != nil {
			if it.Location.URI != "" {
				uri = it.Location.URI
			}
			rng = it.Location.Range
		} else if rng == (Range{}) {
			rng = it.SelectionRange
		}
		out = append(out, Symbol{
			Name:          it.Name,
			Kind:          it.Kind,
			Detail:        it.Detail,
			ContainerName: it.ContainerName,
			URI:           uri,
			Range:         rng,
			Children:      convertRawSymbols(it.Children, defaultURI),
		})
	}
	return out
}

func symbolKindName(kind int) string {
	names := [...]string{
		1: "File", 2: "Module", 3: "Namespace", 4: "Package", 5: "Class",
		6: "Method", 7: "Property", 8: "Field", 9: "Constructor", 10: "Enum",
		11: "Interface", 12: "Function", 13: "Variable", 14: "Constant", 15: "String",
		16: "Number", 17: "Boolean", 18: "Array", 19: "Object", 20: "Key",
		21: "Null", 22: "EnumMember", 23: "Struct", 24: "Event", 25: "Operator",
		26: "TypeParameter",
	}
	if kind >= 1 && kind < len(names) && names[kind] != "" {
		return names[kind]
	}
	return "Symbol"
}

func decodeLocations(raw json.RawMessage) ([]Location, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var loc Location
		if err := json.Unmarshal(raw, &loc); err == nil && loc.URI != "" {
			return []Location{loc}, nil
		}
		var link locationLink
		if err := json.Unmarshal(raw, &link); err == nil && link.TargetURI != "" {
			r := link.TargetSelectionRange
			if r == (Range{}) {
				r = link.TargetRange
			}
			return []Location{{URI: link.TargetURI, Range: r}}, nil
		}
		return nil, nil
	}
	var locs []Location
	if err := json.Unmarshal(raw, &locs); err == nil {
		var valid []Location
		for _, l := range locs {
			if l.URI != "" {
				valid = append(valid, l)
			}
		}
		if len(valid) > 0 {
			return valid, nil
		}
	}
	var links []locationLink
	if err := json.Unmarshal(raw, &links); err == nil {
		var out []Location
		for _, l := range links {
			if l.TargetURI == "" {
				continue
			}
			r := l.TargetSelectionRange
			if r == (Range{}) {
				r = l.TargetRange
			}
			out = append(out, Location{URI: l.TargetURI, Range: r})
		}
		return out, nil
	}
	return nil, nil
}

func decodeHover(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var h struct {
		Contents json.RawMessage `json:"contents"`
	}
	if err := json.Unmarshal(raw, &h); err != nil || len(h.Contents) == 0 {
		return ""
	}
	var mc struct {
		Kind  string `json:"kind"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(h.Contents, &mc); err == nil && mc.Value != "" {
		return strings.TrimSpace(mc.Value)
	}
	var s string
	if err := json.Unmarshal(h.Contents, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(h.Contents, &parts); err == nil {
		var out []string
		for _, p := range parts {
			var ps string
			if err := json.Unmarshal(p, &ps); err == nil && ps != "" {
				out = append(out, ps)
				continue
			}
			var obj struct {
				Language string `json:"language"`
				Value    string `json:"value"`
			}
			if err := json.Unmarshal(p, &obj); err == nil && obj.Value != "" {
				out = append(out, obj.Value)
			}
		}
		return strings.TrimSpace(strings.Join(out, "\n\n"))
	}
	return ""
}

// PathToURI converts an absolute file path to a file:// URI.
func PathToURI(absPath string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(absPath)}
	return u.String()
}

// URIToPath converts a file:// URI back to an OS file path.
func URIToPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return uri
	}
	return filepath.FromSlash(u.Path)
}

func normalizeURI(uri string) string {
	p := URIToPath(uri)
	if abs, err := filepath.Abs(p); err == nil {
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		return PathToURI(abs)
	}
	return uri
}
