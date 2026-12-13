package lsp

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ServerConfig configures an LSP server binary for one or more file extensions.
type ServerConfig struct {
	Command    string            `json:"command"`
	Args       []string          `json:"args,omitempty"`
	Extensions []string          `json:"extensions,omitempty"`
	LanguageID string            `json:"languageId,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Disabled   bool              `json:"disabled,omitempty"`
}

type builtinServer struct {
	name       string
	command    string
	args       []string
	extensions []string
	languageID string
}

var defaultServers = []builtinServer{
	{name: "go", command: "gopls", extensions: []string{".go"}, languageID: "go"},
	{name: "typescript", command: "typescript-language-server", args: []string{"--stdio"}, extensions: []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"}, languageID: "typescript"},
	{name: "python", command: "pyright-langserver", args: []string{"--stdio"}, extensions: []string{".py"}, languageID: "python"},
	{name: "rust", command: "rust-analyzer", extensions: []string{".rs"}, languageID: "rust"},
	{name: "cpp", command: "clangd", extensions: []string{".c", ".h", ".cc", ".cpp", ".hpp"}, languageID: "cpp"},
}

// Manager lazily starts and caches per-language LSP clients for a workspace.
type Manager struct {
	root   string
	custom map[string]ServerConfig

	mu      sync.Mutex
	closed  bool
	clients map[string]*Client // server key -> running client
}

// NewManager creates a lazy LSP manager (zero subprocesses are started until Query is called).
func NewManager(root string, custom map[string]ServerConfig) *Manager {
	abs := root
	if a, err := filepath.Abs(root); err == nil {
		abs = a
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	cp := make(map[string]ServerConfig, len(custom))
	for k, v := range custom {
		cp[k] = v
	}
	return &Manager{
		root:    abs,
		custom:  cp,
		clients: make(map[string]*Client),
	}
}

func (m *Manager) resolveServer(absPath string) (key string, cfg ServerConfig, langID string, err error) {
	ext := strings.ToLower(filepath.Ext(absPath))
	if ext == "" {
		return "", ServerConfig{}, "", fmt.Errorf("cannot determine language for %q (no file extension)", filepath.Base(absPath))
	}

	// Custom config takes precedence over built-ins (sorted for deterministic tie-breaking).
	customNames := make([]string, 0, len(m.custom))
	for name := range m.custom {
		customNames = append(customNames, name)
	}
	sort.Strings(customNames)
	for _, name := range customNames {
		sc := m.custom[name]
		if sc.Disabled {
			continue
		}
		for _, e := range sc.Extensions {
			if strings.EqualFold(e, ext) {
				lid := sc.LanguageID
				if lid == "" {
					lid = strings.TrimPrefix(ext, ".")
				}
				return "custom:" + name, sc, lid, nil
			}
		}
	}

	for _, b := range defaultServers {
		for _, e := range b.extensions {
			if e == ext {
				if override, ok := m.custom[b.name]; ok {
					if override.Disabled {
						return "", ServerConfig{}, "", fmt.Errorf("LSP server %q is disabled in config", b.name)
					}
					if override.Command != "" {
						lid := override.LanguageID
						if lid == "" {
							lid = b.languageID
						}
						return b.name, override, lid, nil
					}
				}
				if _, err := exec.LookPath(b.command); err != nil {
					return "", ServerConfig{}, "", fmt.Errorf("no LSP server installed for %s (install %q or configure lspServers)", ext, b.command)
				}
				return b.name, ServerConfig{
					Command:    b.command,
					Args:       b.args,
					Extensions: b.extensions,
					LanguageID: b.languageID,
				}, b.languageID, nil
			}
		}
	}
	return "", ServerConfig{}, "", fmt.Errorf("no LSP server configured for %s files", ext)
}

func (m *Manager) clientFor(ctx context.Context, absPath string) (*Client, string, error) {
	key, cfg, langID, err := m.resolveServer(absPath)
	if err != nil {
		return nil, "", err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, "", fmt.Errorf("LSP manager is closed")
	}
	if c := m.clients[key]; c != nil {
		if c.Alive() {
			m.mu.Unlock()
			return c, langID, nil
		}
		delete(m.clients, key)
		m.mu.Unlock()
		_ = c.Close()
	} else {
		m.mu.Unlock()
	}

	c, err := Start(ctx, cfg.Command, cfg.Args, m.root, cfg.Env)
	if err != nil {
		return nil, "", err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = c.Close()
		return nil, "", fmt.Errorf("LSP manager is closed")
	}
	if existing := m.clients[key]; existing != nil && existing.Alive() {
		m.mu.Unlock()
		_ = c.Close()
		return existing, langID, nil
	}
	m.clients[key] = c
	m.mu.Unlock()
	return c, langID, nil
}

// Query executes one LSP action ("diagnostics", "definition", "references", "hover")
// on absPath (line and character are 1-based).
func (m *Manager) Query(ctx context.Context, action, absPath string, line, character int) (string, error) {
	if real, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = real
	}
	client, langID, err := m.clientFor(ctx, absPath)
	if err != nil {
		return "", err
	}
	switch action {
	case "diagnostics":
		diags, err := client.Diagnostics(ctx, absPath, langID)
		if err != nil {
			return "", err
		}
		if len(diags) == 0 {
			return fmt.Sprintf("No diagnostics for %s.", m.relPath(absPath)), nil
		}
		var b strings.Builder
		for _, d := range diags {
			sev := severityLabel(d.Severity)
			src := ""
			if d.Source != "" {
				src = "(" + d.Source + ") "
			}
			fmt.Fprintf(&b, "%s:%d:%d [%s] %s%s\n",
				m.relPath(absPath),
				d.Range.Start.Line+1,
				d.Range.Start.Character+1,
				sev, src, strings.TrimSpace(d.Message))
		}
		return strings.TrimSpace(b.String()), nil

	case "definition":
		if line < 1 || character < 1 {
			return "", fmt.Errorf("lsp definition requires 1-based line and character")
		}
		locs, err := client.Definition(ctx, absPath, langID, line, character)
		if err != nil {
			return "", err
		}
		if len(locs) == 0 {
			return "No definition found.", nil
		}
		return m.formatLocations(locs, 20), nil

	case "references":
		if line < 1 || character < 1 {
			return "", fmt.Errorf("lsp references requires 1-based line and character")
		}
		locs, err := client.References(ctx, absPath, langID, line, character)
		if err != nil {
			return "", err
		}
		if len(locs) == 0 {
			return "No references found.", nil
		}
		return m.formatLocations(locs, 50), nil

	case "hover":
		if line < 1 || character < 1 {
			return "", fmt.Errorf("lsp hover requires 1-based line and character")
		}
		text, err := client.Hover(ctx, absPath, langID, line, character)
		if err != nil {
			return "", err
		}
		if text == "" {
			return "No hover information.", nil
		}
		return text, nil

	default:
		return "", fmt.Errorf("unsupported lsp action %q", action)
	}
}

func (m *Manager) relPath(absPath string) string {
	if rel, err := filepath.Rel(m.root, absPath); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return absPath
}

func (m *Manager) formatLocations(locs []Location, limit int) string {
	var b strings.Builder
	shown := min(len(locs), limit)
	for i := 0; i < shown; i++ {
		loc := locs[i]
		p := m.relPath(URIToPath(loc.URI))
		fmt.Fprintf(&b, "%s:%d:%d\n", p, loc.Range.Start.Line+1, loc.Range.Start.Character+1)
	}
	if len(locs) > limit {
		fmt.Fprintf(&b, "... and %d more locations", len(locs)-limit)
	}
	return strings.TrimSpace(b.String())
}

func severityLabel(s int) string {
	switch s {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "info"
	case 4:
		return "hint"
	default:
		return "diagnostic"
	}
}

// Close shuts down all running LSP servers.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	clients := make([]*Client, 0, len(m.clients))
	for k, c := range m.clients {
		clients = append(clients, c)
		delete(m.clients, k)
	}
	m.mu.Unlock()
	for _, c := range clients {
		_ = c.Close()
	}
	return nil
}
