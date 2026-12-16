package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"nook/internal/llm"
)

type boundTool struct {
	serverName string
	remoteName string
	def        llm.ToolDef
}

// Manager owns a set of connected MCP clients and routes tool calls to them.
type Manager struct {
	mu      sync.RWMutex
	closed  bool
	workDir string
	configs map[string]ServerConfig
	clients map[string]*Client
	tools   map[string]boundTool
	order   []string
	errs    []error
}

func connectServer(ctx context.Context, serverName string, sc ServerConfig, workDir string, listTools bool) (*Client, []Tool, error) {
	timeout := DefaultCallTimeout
	if sc.TimeoutSeconds > 0 {
		timeout = time.Duration(sc.TimeoutSeconds) * time.Second
	}
	var (
		transport Transport
		err       error
	)
	switch {
	case strings.TrimSpace(sc.URL) != "":
		transport, err = NewHTTPTransport(sc.URL, sc.Headers, &http.Client{Timeout: timeout})
	case strings.TrimSpace(sc.Command) != "":
		transport, err = StartStdio(sc.Command, sc.Args, sc.Env, workDir)
	default:
		err = errors.New("must specify either command (stdio) or url (http)")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("mcp server %q: %w", serverName, err)
	}
	client := NewClient(transport, timeout)
	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, nil, fmt.Errorf("mcp server %q: %w", serverName, err)
	}
	var toolList []Tool
	if listTools {
		toolList, err = client.ListTools(ctx)
		if err != nil {
			_ = client.Close()
			return nil, nil, fmt.Errorf("mcp server %q: %w", serverName, err)
		}
	}
	return client, toolList, nil
}

// Connect starts and initializes all enabled MCP servers in configs.
// Individual server failures are recorded in Errors() rather than aborting
// startup so healthy servers and built-in tools remain usable.
func Connect(ctx context.Context, configs map[string]ServerConfig, workDir string) *Manager {
	cfgCopy := make(map[string]ServerConfig, len(configs))
	for k, v := range configs {
		cfgCopy[k] = v
	}
	m := &Manager{
		workDir: workDir,
		configs: cfgCopy,
		clients: make(map[string]*Client),
		tools:   make(map[string]boundTool),
	}
	if len(configs) == 0 {
		return m
	}
	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	sort.Strings(names)

	type connectResult struct {
		name     string
		client   *Client
		toolList []Tool
		err      error
		skipped  bool
	}
	results := make([]connectResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		cfg := configs[name]
		if cfg.Disabled {
			results[i].skipped = true
			continue
		}
		wg.Add(1)
		go func(idx int, serverName string, sc ServerConfig) {
			defer wg.Done()
			client, toolList, err := connectServer(ctx, serverName, sc, workDir, true)
			results[idx] = connectResult{name: serverName, client: client, toolList: toolList, err: err}
		}(i, name, cfg)
	}
	wg.Wait()

	for _, r := range results {
		if r.skipped {
			continue
		}
		if r.err != nil {
			m.errs = append(m.errs, r.err)
			continue
		}
		m.clients[r.name] = r.client
		m.registerServerTools(r.name, r.toolList)
	}
	return m
}

type preparedTool struct {
	tool      Tool
	localName string
	schema    json.RawMessage
}

func (m *Manager) registerServerTools(serverName string, toolList []Tool) {
	prepared := make([]preparedTool, 0, len(toolList))
	for _, tool := range toolList {
		prepared = append(prepared, preparedTool{
			tool:      tool,
			localName: exposedToolName(serverName, tool.Name),
			schema:    normalizeSchema(tool.InputSchema),
		})
	}
	sort.Slice(prepared, func(i, j int) bool {
		if prepared[i].tool.Name != prepared[j].tool.Name {
			return prepared[i].tool.Name < prepared[j].tool.Name
		}
		if prepared[i].tool.Description != prepared[j].tool.Description {
			return prepared[i].tool.Description < prepared[j].tool.Description
		}
		return bytes.Compare(prepared[i].schema, prepared[j].schema) < 0
	})
	for _, pt := range prepared {
		tool := pt.tool
		desc := tool.Description
		if desc == "" {
			desc = fmt.Sprintf("MCP tool %s from server %s", tool.Name, serverName)
		} else {
			desc = fmt.Sprintf("[mcp:%s] %s", serverName, desc)
		}
		def := llm.Tool(pt.localName, desc, string(pt.schema))
		if _, dup := m.tools[pt.localName]; !dup {
			m.order = append(m.order, pt.localName)
		}
		m.tools[pt.localName] = boundTool{
			serverName: serverName,
			remoteName: tool.Name,
			def:        def,
		}
	}
}

func exposedToolName(server, tool string) string {
	return "mcp__" + sanitizeName(server) + "__" + sanitizeName(tool)
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "tool"
	}
	return b.String()
}

const defaultToolSchema = `{"properties":{},"type":"object"}`

func normalizeSchema(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || !json.Valid(raw) {
		return json.RawMessage(defaultToolSchema)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil || parsed == nil {
		return json.RawMessage(defaultToolSchema)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(parsed); err != nil {
		return json.RawMessage(defaultToolSchema)
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}

// Errors returns non-fatal connection errors encountered during Connect.
func (m *Manager) Errors() []error {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]error(nil), m.errs...)
}

// Has reports whether name is a registered MCP tool.
func (m *Manager) Has(name string) bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.tools[name]
	return ok
}

// ToolDefs returns the LLM tool definitions for all discovered MCP tools.
func (m *Manager) ToolDefs() []llm.ToolDef {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	defs := make([]llm.ToolDef, 0, len(m.order))
	for _, name := range m.order {
		defs = append(defs, m.tools[name].def)
	}
	return defs
}

// Call executes the named MCP tool, transparently reconnecting once if a stdio
// server subprocess exited unexpectedly.
func (m *Manager) Call(ctx context.Context, name, argsJSON string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("no MCP servers connected")
	}
	m.mu.RLock()
	closed := m.closed
	bt, ok := m.tools[name]
	client := m.clients[bt.serverName]
	m.mu.RUnlock()
	if closed {
		return "", fmt.Errorf("MCP manager is closed")
	}
	if !ok {
		return "", fmt.Errorf("unknown MCP tool %q", name)
	}
	if client == nil || !client.Alive() {
		var err error
		client, err = m.reconnect(ctx, bt.serverName, client)
		if err != nil {
			return "", err
		}
	}
	out, err := client.CallTool(ctx, bt.remoteName, argsJSON)
	if err != nil && ctx.Err() == nil && !client.Alive() {
		reconnected, rerr := m.reconnect(ctx, bt.serverName, client)
		if rerr != nil {
			return "", err
		}
		return reconnected.CallTool(ctx, bt.remoteName, argsJSON)
	}
	return out, err
}

func (m *Manager) reconnect(ctx context.Context, serverName string, failed *Client) (*Client, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, fmt.Errorf("MCP manager is closed")
	}
	sc, ok := m.configs[serverName]
	workDir := m.workDir
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("mcp server %q has no config for reconnect", serverName)
	}
	if failed != nil {
		_ = failed.Close()
	}
	fresh, _, err := connectServer(ctx, serverName, sc, workDir, false)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = fresh.Close()
		return nil, fmt.Errorf("MCP manager is closed")
	}
	if current := m.clients[serverName]; current != nil && current != failed && current.Alive() {
		m.mu.Unlock()
		_ = fresh.Close()
		return current, nil
	}
	if m.clients == nil {
		m.clients = make(map[string]*Client)
	}
	m.clients[serverName] = fresh
	m.mu.Unlock()
	return fresh, nil
}

// Close shuts down every connected MCP server.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	clients := m.clients
	m.clients = nil
	m.mu.Unlock()
	var errs []error
	for _, c := range clients {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
