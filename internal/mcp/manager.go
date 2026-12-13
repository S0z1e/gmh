package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"velorax/internal/llm"
)

type boundTool struct {
	serverName string
	remoteName string
	client     *Client
	def        llm.ToolDef
}

// Manager owns a set of connected MCP clients and routes tool calls to them.
type Manager struct {
	mu      sync.RWMutex
	clients map[string]*Client
	tools   map[string]boundTool
	order   []string
	errs    []error
}

// Connect starts and initializes all enabled MCP servers in configs.
// Individual server failures are recorded in Errors() rather than aborting
// startup so healthy servers and built-in tools remain usable.
func Connect(ctx context.Context, configs map[string]ServerConfig, workDir string) *Manager {
	m := &Manager{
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
				results[idx] = connectResult{name: serverName, err: fmt.Errorf("mcp server %q: %w", serverName, err)}
				return
			}
			client := NewClient(transport, timeout)
			if err := client.Initialize(ctx); err != nil {
				_ = client.Close()
				results[idx] = connectResult{name: serverName, err: fmt.Errorf("mcp server %q: %w", serverName, err)}
				return
			}
			toolList, err := client.ListTools(ctx)
			if err != nil {
				_ = client.Close()
				results[idx] = connectResult{name: serverName, err: fmt.Errorf("mcp server %q: %w", serverName, err)}
				return
			}
			results[idx] = connectResult{name: serverName, client: client, toolList: toolList}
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
		for _, tool := range r.toolList {
			localName := exposedToolName(r.name, tool.Name)
			schema := normalizeSchema(tool.InputSchema)
			desc := tool.Description
			if desc == "" {
				desc = fmt.Sprintf("MCP tool %s from server %s", tool.Name, r.name)
			} else {
				desc = fmt.Sprintf("[mcp:%s] %s", r.name, desc)
			}
			def := llm.Tool(localName, desc, string(schema))
			if _, dup := m.tools[localName]; !dup {
				m.order = append(m.order, localName)
			}
			m.tools[localName] = boundTool{
				serverName: r.name,
				remoteName: tool.Name,
				client:     r.client,
				def:        def,
			}
		}
	}
	return m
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

func normalizeSchema(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || !json.Valid(raw) {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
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

// Call executes the named MCP tool.
func (m *Manager) Call(ctx context.Context, name, argsJSON string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("no MCP servers connected")
	}
	m.mu.RLock()
	bt, ok := m.tools[name]
	m.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("unknown MCP tool %q", name)
	}
	return bt.client.CallTool(ctx, bt.remoteName, argsJSON)
}

// Close shuts down every connected MCP server.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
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
