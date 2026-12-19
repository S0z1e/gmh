// Package config loads the harness JSON configuration file:
// a global file plus a project file that overrides it. The model setup
// follows the models.json shape:
// each provider carries a models array; a model entry's only required
// field is id, the rest have defaults or are unset.
//
// Files:
//   - global:  ~/.nook/config.json
//   - project: <root>/.nook.json (wins where it sets a value)
//
// A provider must be configured by the user: there is no built-in
// default provider. A config with no providers is a setup error.
// A project file's models array replaces the provider's whole list;
// a baseUrl/headers-only override keeps the models.
//
// Example:
//
//	{
//	  "defaultProvider": "discovery",
//	  "defaultModel": "Agents-A1",
//	  "providers": {
//	    "openconsole": {
//	      "baseUrl": "https://www.openconsole.cn/v1",
//	      "api": "openai-completions",
//	      "apiKey": "$OPENAI_API_KEY",
//	      "models": [
//	        {"id": "deepseek-v4.1-flash", "contextWindow": 1000000,
//	         "maxTokens": 16384, "input": ["text", "image"],
//	         "cost": {"input": 0.2, "output": 0.8, "cacheRead": 0.05, "cacheWrite": 0.2},
//	         "samplingParams": {"temperature": 0.7}}
//	      ]
//	    },
//	    "discovery": {
//	      "baseUrl": "https://discovery-api.intern-ai.org.cn/v1",
//	      "api": "anthropic-messages",
//	      "apiKey": "$DISCOVERY_API_KEY",
//	      "models": [
//	        {"id": "Agents-A1", "reasoning": true, "contextWindow": 1000000, "maxTokens": 16384}
//	      ]
//	    }
//	  }
//	}
//
// The top-level baseUrl/api/model fields are a shorthand for a single
// provider without the providers map. Precedence everywhere is:
// flag > environment variable > project file > global file > default
// (contextWindow 128000, maxTokens 16384, timeoutSeconds 600,
// idleTimeoutSeconds 60). Provider apiKey accepts a literal key or a
// "$NAME" / "${NAME}" environment reference.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"nook/internal/approvalmode"
	"nook/internal/hooks"
	"nook/internal/lsp"
	"nook/internal/mcp"
	"nook/internal/tools"
	"nook/internal/verification"
)

// Defaults and bounds for optional config fields. A model that omits contextWindow/maxTokens gets these.
const (
	DefaultContextWindow          = 128000
	DefaultMaxTokens              = 16384
	DefaultApprovalTimeoutSeconds = 300
	MaxApprovalTimeoutSeconds     = math.MaxInt64 / int64(time.Second)
)

// GlobalFileName is the config file name under ~/.nook/.
// ProjectFileName is the config file name under the workspace root.
const (
	GlobalFileName  = "config.json"
	ProjectFileName = ".nook.json"
)

// PluginsConfig is the optional plugins section of the config file:
// which discovered plugins are not loaded at all. A disabled plugin
// is skipped entirely at load (its entry is never compiled, no
// runtime is created); it still shows in /plugins and list_plugins
// as disabled. A name that matches no plugin warns at load.
type PluginsConfig struct {
	Disabled []string `json:"disabled"`
}

// validPluginName reports whether a plugin name uses the plugin name
// pattern: lowercase letters, digits and underscores, starting with
// a letter. This must match plugins.validToolName: the plugin name
// is the same namespace as the tool names a plugin registers.
var validPluginNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func validPluginName(name string) bool {
	return validPluginNameRe.MatchString(name)
}

// The four rates are required when a cost object is present; a rate of 0 is a
// free tier, not an absent one. Configured model costs drive cost estimates and
// dollar budgets unless overridden by OPENAI_PRICE_* environment variables.
type ModelCost struct {
	Input      *float64   `json:"input"`
	Output     *float64   `json:"output"`
	CacheRead  *float64   `json:"cacheRead"`
	CacheWrite *float64   `json:"cacheWrite"`
	Tiers      []CostTier `json:"tiers"`
}

// CostTier is one request-wide pricing tier: when total request input
// exceeds InputTokensAbove, this tier's rates apply to the full request.
type CostTier struct {
	InputTokensAbove *float64 `json:"inputTokensAbove"`
	Input            *float64 `json:"input"`
	Output           *float64 `json:"output"`
	CacheRead        *float64 `json:"cacheRead"`
	CacheWrite       *float64 `json:"cacheWrite"`
}

// Model is one model on a provider, in the models-entry shape. Only ID
// is required. ContextWindow/MaxTokens are pointers so "unset" (the
// default) is distinguishable from an explicit value.
type Model struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	API     string `json:"api"`
	BaseURL string `json:"baseUrl"`
	// Reasoning reports whether the model supports thinking
	// (default false). The harness already handles reasoning
	// content generically; this is metadata for now.
	Reasoning bool `json:"reasoning"`
	// Effort is how hard a reasoning model thinks: low, medium or
	// high ("": the provider default). It is sent per API shape —
	// chat: reasoning_effort, responses: reasoning.effort,
	// anthropic: thinking with a budget of maxTokens/16, /4 or /2
	// (at least 1024 tokens, always below maxTokens). A model that
	// does not reason ignores it; a non-reasoning model should
	// leave it unset.
	Thinking      string `json:"thinking"` // anthropic: "", "adaptive", or "enabled"
	Effort        string `json:"effort"`
	ContextWindow *int   `json:"contextWindow"`
	MaxTokens     *int   `json:"maxTokens"`
	// TimeoutSeconds is the total per-request cap in seconds (nil =
	// 600): a backstop for a request that never finishes at all.
	// IdleTimeoutSeconds is the silence cap in seconds while
	// streaming (nil = 60): if no SSE line arrives for this long,
	// the stream is treated as stalled — the partial reply is
	// discarded and the call retried as a cut-off. Any line counts
	// as activity, including thinking deltas.
	TimeoutSeconds     *int              `json:"timeoutSeconds"`
	IdleTimeoutSeconds *int              `json:"idleTimeoutSeconds"`
	SamplingParams     map[string]any    `json:"samplingParams"`
	Headers            map[string]string `json:"headers"`
	// PromptCacheRetention is an optional retention policy hint for
	// prefix caching ("in_memory", "5m", "1h", or "24h"; "" = provider
	// default). Inherits from Provider and top-level File when unset.
	PromptCacheRetention string `json:"promptCacheRetention,omitempty"`
	// DisablePromptCache opts out of explicit prompt-caching breakpoints
	// (such as Anthropic cache_control). Pointer so an explicit false on
	// a model overrides true on its provider or top-level config.
	DisablePromptCache *bool `json:"disablePromptCache,omitempty"`
	// Input lists the modalities the model accepts ("text", "image").
	// Default ["text"]. The harness is text-only for now; the
	// field is parsed and stored so a vision-capable model can be
	// declared.
	Input []string   `json:"input"`
	Cost  *ModelCost `json:"cost"`
}

// Provider is one model provider: where to reach it, which API shape
// to speak, how to authenticate, and which models it offers. The flat
// Model/API/BaseURL fields are the provider default; a Models entry
// overrides them where it sets a value. A provider needs a baseUrl
// and an api at provider or model level.
type Provider struct {
	credentials credentialBindings
	BaseURL     string `json:"baseUrl"`
	API         string `json:"api"`
	Model       string `json:"model"`
	// InvestigationModel is an optional model ID for a foreground read-only
	// investigation. Empty inherits the active parent model. Background
	// delegation keeps the parent model. The ID must be this provider's model
	// or a models entry, and it must resolve to the parent's effective base URL.
	InvestigationModel string `json:"investigationModel,omitempty"`
	// APIKey is a literal key or a "$NAME" / "${NAME}" environment reference.
	// "!command" is not supported.
	APIKey               string            `json:"apiKey"`
	Headers              map[string]string `json:"headers"`
	PromptCacheRetention string            `json:"promptCacheRetention,omitempty"`
	DisablePromptCache   *bool             `json:"disablePromptCache,omitempty"`
	Models               []Model           `json:"models"`
}

// File is the on-disk shape. Pointer fields distinguish "not set"
// (inherit from the other file, the environment, or the default)
// from an explicitly set value, including 0 and false.
type File struct {
	shorthandCredentials credentialBindings
	// Schema is accepted and ignored: config files may carry
	// "$schema": "https://example.com/schemas/models.schema.json"
	// for editor validation.
	Schema          string              `json:"$schema"`
	DefaultProvider string              `json:"defaultProvider"`
	DefaultModel    string              `json:"defaultModel"`
	Providers       map[string]Provider `json:"providers"`
	// Shorthand for a single provider without the providers map.
	// A selected provider entry wins over these.
	BaseURL string `json:"baseUrl"`
	API     string `json:"api"`
	Model   string `json:"model"`

	Mode                         string               `json:"mode"`
	MaxSteps                     *int                 `json:"maxSteps"`
	MaxFailedFixAttempts         *int                 `json:"maxFailedFixAttempts"`
	BashTimeoutSeconds           *int                 `json:"bashTimeoutSeconds"`
	ApprovalTimeoutSeconds       *int                 `json:"approvalTimeoutSeconds"`
	BashEnv                      []string             `json:"bashEnv"`
	Verification                 *verification.Policy `json:"verification"`
	BgThresholdSeconds           *int                 `json:"bgThresholdSeconds"`
	BackgroundMaxLifetimeSeconds *int                 `json:"backgroundMaxLifetimeSeconds"`
	DenyInsteadOfPrompt          *bool                `json:"denyInsteadOfPrompt"`
	Sandbox                      *bool                `json:"sandbox"`
	ContextLimit                 *int                 `json:"contextLimit"`
	AnthropicMaxTokens           *int                 `json:"anthropicMaxTokens"`
	PromptCacheRetention         string               `json:"promptCacheRetention,omitempty"`
	DisablePromptCache           *bool                `json:"disablePromptCache,omitempty"`
	TUITheme                     string               `json:"tuiTheme"`
	// Plugins is the optional plugins section (nil = unset: nothing
	// is disabled). A project file's section replaces the global
	// one, like a provider's models list.
	Plugins *PluginsConfig `json:"plugins"`
	// MCPServers configures external Model Context Protocol servers
	// (stdio subprocesses or Streamable HTTP endpoints).
	MCPServers map[string]mcp.ServerConfig `json:"mcpServers"`
	// LSPServers configures or overrides Language Server Protocol servers
	// used by the lsp tool.
	LSPServers map[string]lsp.ServerConfig `json:"lspServers"`
	// Hooks configures optional declarative shell hooks (PreToolUse,
	// PostToolUse, Stop, SessionStart) that coexist with JS plugins.
	Hooks hooks.Config `json:"hooks"`
	// WebSearch configures the optional websearch tool backend (brave, tavily, searxng).
	WebSearch *tools.WebSearchConfig `json:"webSearch"`
	// DisabledTools omits matching tools (exact name or prefix ending with "*")
	// from wire registration and execution.
	DisabledTools []string `json:"disabledTools,omitempty"`
	// DeferredTools moves non-core built-in tools and external MCP tools into a
	// static deferred registry accessed via tool_search and tool_call.
	DeferredTools *bool `json:"deferredTools,omitempty"`
	// EagerTools keeps matching tools (exact name or prefix ending with "*")
	// registered directly on the wire even when deferredTools is enabled.
	EagerTools []string `json:"eagerTools,omitempty"`
	// CoreTools overrides the default eager built-in tool set when deferredTools
	// is enabled (e.g. ["read", "bash", "load_skill"] for minimal chat roles).
	CoreTools []string `json:"coreTools,omitempty"`
	// DisableSkillListing omits the auto-injected skills listing from the system
	// prompt (useful when a host app injects its own skill list).
	DisableSkillListing *bool `json:"disableSkillListing,omitempty"`
}

// GlobalPath returns ~/.nook/config.json.
func GlobalPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".nook", GlobalFileName), nil
}

// ProjectPath returns <root>/.nook.json.
func ProjectPath(root string) string {
	return filepath.Join(root, ProjectFileName)
}

// Load reads one config file. A missing file is not an error: it
// yields an empty File, so a fresh install needs no config at all.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &File{}, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &File{}, nil
	}
	if err := checkAPIKeyForms(data); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	var f File
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	// Values are validated by the caller on the merged result
	// (LoadFor) or the single file (LoadExplicit): a project file
	// may legitimately name a provider only the global file defines.
	return &f, nil
}

// LoadExplicit reads exactly the file named by path. Unlike Load, a
// missing file is an error: the user asked for this file by name.
// The file's values are validated.
func LoadExplicit(path string) (*File, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	f, err := Load(path)
	if err != nil {
		return nil, err
	}
	if err := Validate(f); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	f.bindInitialCredentials()
	return f, nil
}

// LoadForTrust merges project settings only after an explicit trust decision.
// Untrusted project files are not parsed, including malformed or hostile files.
func LoadForTrust(root string, trusted bool) (*File, error) {
	global, err := GlobalPath()
	if err != nil {
		return nil, err
	}
	f, err := Load(global)
	if err != nil {
		return nil, err
	}
	f.bindInitialCredentials()
	if trusted {
		project, err := Load(ProjectPath(root))
		if err != nil {
			return nil, err
		}
		Merge(f, project)
	}
	if err := Validate(f); err != nil {
		return nil, err
	}
	return f, nil
}

func overrideString(dst *string, src string) {
	if src != "" {
		*dst = src
	}
}

func overridePtr[T any](dst **T, src *T) {
	if src != nil {
		*dst = src
	}
}

func mergeMap[K comparable, V any](dst *map[K]V, src map[K]V) {
	if len(src) == 0 {
		return
	}
	if *dst == nil {
		*dst = make(map[K]V, len(src))
	}
	for k, v := range src {
		(*dst)[k] = v
	}
}

// Merge applies src on top of dst, field by field. A source field
// only wins when it is set; provider entries merge per field too.
// A source models list replaces the provider's whole list:
// a baseUrl/headers-only override keeps the destination's models.
func Merge(dst, src *File) {
	dst.bindInitialCredentials()
	overrideString(&dst.Schema, src.Schema)
	overrideString(&dst.DefaultProvider, src.DefaultProvider)
	overrideString(&dst.DefaultModel, src.DefaultModel)
	overrideString(&dst.BaseURL, src.BaseURL)
	overrideString(&dst.API, src.API)
	overrideString(&dst.Model, src.Model)
	overrideString(&dst.Mode, src.Mode)
	overrideString(&dst.PromptCacheRetention, src.PromptCacheRetention)
	overrideString(&dst.TUITheme, src.TUITheme)

	overridePtr(&dst.MaxSteps, src.MaxSteps)
	overridePtr(&dst.MaxFailedFixAttempts, src.MaxFailedFixAttempts)
	overridePtr(&dst.BashTimeoutSeconds, src.BashTimeoutSeconds)
	overridePtr(&dst.ApprovalTimeoutSeconds, src.ApprovalTimeoutSeconds)
	overridePtr(&dst.BgThresholdSeconds, src.BgThresholdSeconds)
	overridePtr(&dst.BackgroundMaxLifetimeSeconds, src.BackgroundMaxLifetimeSeconds)
	overridePtr(&dst.DenyInsteadOfPrompt, src.DenyInsteadOfPrompt)
	overridePtr(&dst.Sandbox, src.Sandbox)
	overridePtr(&dst.ContextLimit, src.ContextLimit)
	overridePtr(&dst.AnthropicMaxTokens, src.AnthropicMaxTokens)
	overridePtr(&dst.DisablePromptCache, src.DisablePromptCache)
	overridePtr(&dst.WebSearch, src.WebSearch)
	overridePtr(&dst.Plugins, src.Plugins)
	overridePtr(&dst.DeferredTools, src.DeferredTools)
	overridePtr(&dst.DisableSkillListing, src.DisableSkillListing)
	if src.DisabledTools != nil {
		dst.DisabledTools = append([]string{}, src.DisabledTools...)
	}
	if src.EagerTools != nil {
		dst.EagerTools = append([]string{}, src.EagerTools...)
	}
	if src.CoreTools != nil {
		dst.CoreTools = append([]string{}, src.CoreTools...)
	}

	if src.BashEnv != nil {
		dst.BashEnv = append([]string{}, src.BashEnv...)
	}
	if src.Verification != nil {
		policy := *src.Verification
		policy.Required = append([]verification.Check(nil), policy.Required...)
		policy.Exclude = append([]string(nil), policy.Exclude...)
		dst.Verification = &policy
	}
	mergeMap(&dst.MCPServers, src.MCPServers)
	mergeMap(&dst.LSPServers, src.LSPServers)
	if len(src.Hooks) > 0 {
		if dst.Hooks == nil {
			dst.Hooks = make(hooks.Config, len(src.Hooks))
		}
		for event, rules := range src.Hooks {
			dst.Hooks[event] = append(dst.Hooks[event], rules...)
		}
	}
	for name, sp := range src.Providers {
		if dst.Providers == nil {
			dst.Providers = map[string]Provider{}
		}
		dp := dst.Providers[name]
		if dp.credentials == nil {
			dp.credentials = credentialBindings{}
		}
		overrideString(&dp.BaseURL, sp.BaseURL)
		overrideString(&dp.API, sp.API)
		overrideString(&dp.Model, sp.Model)
		overrideString(&dp.InvestigationModel, sp.InvestigationModel)
		overrideString(&dp.APIKey, sp.APIKey)
		overrideString(&dp.PromptCacheRetention, sp.PromptCacheRetention)
		overridePtr(&dp.DisablePromptCache, sp.DisablePromptCache)
		if len(sp.Headers) > 0 {
			mergedHeaders := map[string]string{}
			for k, v := range dp.Headers {
				mergedHeaders[http.CanonicalHeaderKey(k)] = v
			}
			for k, v := range sp.Headers {
				mergedHeaders[http.CanonicalHeaderKey(k)] = v
			}
			dp.Headers = mergedHeaders
		}
		if len(sp.Models) > 0 {
			dp.Models = sp.Models
		}
		dp.bindExplicit(sp)
		dst.Providers[name] = dp
	}
}

// ProviderNames returns the configured provider names, sorted.
func (f *File) ProviderNames() []string {
	names := make([]string, 0, len(f.Providers))
	for name := range f.Providers {
		names = append(names, name)
	}
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	return names
}

func (f *File) applyFileDefaults(p Provider) Provider {
	if strings.TrimSpace(p.PromptCacheRetention) == "" && strings.TrimSpace(f.PromptCacheRetention) != "" {
		p.PromptCacheRetention = f.PromptCacheRetention
	}
	if p.DisablePromptCache == nil && f.DisablePromptCache != nil {
		p.DisablePromptCache = f.DisablePromptCache
	}
	return p
}

// Select returns the provider entry to use: the named provider, or
// the defaultProvider, or the single configured provider, or the
// top-level shorthand as a synthetic provider, or an empty Provider
// when nothing is configured at all. ok is false when a named
// provider does not exist.
func (f *File) Select(name string) (Provider, bool) {
	if name == "" {
		name = f.DefaultProvider
	}
	if name != "" {
		p, ok := f.Providers[name]
		if !ok {
			return Provider{}, false
		}
		return f.applyFileDefaults(p), true
	}
	if len(f.Providers) == 1 {
		for _, p := range f.Providers {
			return f.applyFileDefaults(p), true
		}
	}
	if f.BaseURL != "" || f.API != "" || f.Model != "" {
		return f.applyFileDefaults(Provider{BaseURL: f.BaseURL, API: f.API, Model: f.Model, credentials: f.shorthandCredentials}), true
	}
	return Provider{}, true
}

// SelectedName returns the name of the provider Select would pick
// for the requested name: the request itself, the defaultProvider,
// the single configured provider, or "" for the shorthand.
func (f *File) SelectedName(requested string) string {
	if requested != "" {
		return requested
	}
	if f.DefaultProvider != "" {
		return f.DefaultProvider
	}
	if len(f.Providers) == 1 {
		return f.ProviderNames()[0]
	}
	return ""
}

// HasProviders reports whether any provider is configured, either
// in the providers map or via the top-level shorthand.
func (f *File) HasProviders() bool {
	return len(f.Providers) > 0 || f.BaseURL != "" || f.API != "" || f.Model != ""
}

// NormalizeAPI maps an api spelling ("openai-completions",
// "openai-responses", "anthropic-messages", "google-generative-ai") or a
// short name ("chat", "responses", "anthropic", "gemini") to the canonical
// short name. An empty value normalises to "chat".
func NormalizeAPI(api string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(api)) {
	case "", "chat", "openai-completions":
		return "chat", nil
	case "responses", "openai-responses":
		return "responses", nil
	case "anthropic", "anthropic-messages":
		return "anthropic", nil
	case "gemini", "google-generative-ai":
		return "gemini", nil
	}
	return "", fmt.Errorf("api %q is not supported: use chat/openai-completions, responses/openai-responses, anthropic/anthropic-messages, or gemini/google-generative-ai", api)
}

// normalizeEffort lowercases a reasoning-effort level and rejects
// anything outside low/medium/high ("": unset, the provider
// default).
func normalizeEffort(effort string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "":
		return "", nil
	case "low", "medium", "high":
		return strings.ToLower(strings.TrimSpace(effort)), nil
	}
	return "", fmt.Errorf("effort %q: use low, medium or high", effort)
}

// NormalizePromptCacheRetention lowercases a prompt-cache retention policy and
// rejects anything outside in_memory/5m/1h/24h ("": unset, provider default).
func NormalizePromptCacheRetention(retention string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(retention))
	switch norm {
	case "", "in_memory", "5m", "1h", "24h":
		return norm, nil
	}
	return "", fmt.Errorf("promptCacheRetention %q: use in_memory, 5m, 1h or 24h", retention)
}

// ResolveModel picks the model for a provider and merges the entry
// over the provider's flat fields. id "" means "the default": the
// provider's flat model, else the first models entry. When the
// provider declares a models list, id must match an entry or the
// flat model; ok is false otherwise. With no list, any id is fine.
// Input defaults to ["text"]; ContextWindow/MaxTokens stay nil
// when unset so the caller can fall back to the config global and
// then the defaults.
func (p Provider) ResolveModel(id string) (Model, bool) {
	// The api is stored canonically (spellings normalised):
	// validation already rejected anything unrecognised.
	api, _ := NormalizeAPI(p.API)
	retention := p.PromptCacheRetention
	if norm, err := NormalizePromptCacheRetention(p.PromptCacheRetention); err == nil {
		retention = norm
	}
	m := Model{
		API:                  api,
		BaseURL:              p.BaseURL,
		PromptCacheRetention: retention,
		DisablePromptCache:   p.DisablePromptCache,
	}
	if id == "" {
		id = p.Model
		if id == "" && len(p.Models) > 0 {
			id = p.Models[0].ID
		}
	}
	m.ID = id
	if len(p.Models) == 0 {
		m.Input = []string{"text"}
		return m, true
	}
	for _, e := range p.Models {
		if e.ID != id {
			continue
		}
		if e.Name != "" {
			m.Name = e.Name
		}
		if e.API != "" {
			if norm, err := NormalizeAPI(e.API); err == nil {
				m.API = norm
			} else {
				m.API = e.API
			}
		}
		if e.BaseURL != "" {
			m.BaseURL = e.BaseURL
		}
		m.Reasoning = e.Reasoning
		m.Thinking = e.Thinking
		if eff, err := normalizeEffort(e.Effort); err == nil {
			m.Effort = eff
		} else {
			m.Effort = e.Effort
		}
		if strings.TrimSpace(e.PromptCacheRetention) != "" {
			if norm, err := NormalizePromptCacheRetention(e.PromptCacheRetention); err == nil {
				m.PromptCacheRetention = norm
			} else {
				m.PromptCacheRetention = e.PromptCacheRetention
			}
		}
		if e.DisablePromptCache != nil {
			m.DisablePromptCache = e.DisablePromptCache
		}
		m.ContextWindow = e.ContextWindow
		m.MaxTokens = e.MaxTokens
		m.TimeoutSeconds = e.TimeoutSeconds
		m.IdleTimeoutSeconds = e.IdleTimeoutSeconds
		m.SamplingParams = e.SamplingParams
		m.Headers = e.Headers
		m.Input = e.Input
		m.Cost = e.Cost
		if len(m.Input) == 0 {
			m.Input = []string{"text"}
		}
		return m, true
	}
	if id != "" && id == p.Model {
		// The flat model is valid even when it is not in the list.
		m.Input = []string{"text"}
		return m, true
	}
	return m, false
}

// ConfiguredModel reports whether id is this provider's flat model or a
// models entry. An empty models list does not accept an arbitrary id;
// ResolveModel still does, for an explicit startup or /model override.
func (p Provider) ConfiguredModel(id string) bool {
	return id != "" && p.hasModel(id)
}

// hasModel reports whether id is the provider's flat model or one
// of its models entries.
func (p Provider) hasModel(id string) bool {
	if id == p.Model {
		return true
	}
	for _, m := range p.Models {
		if m.ID == id {
			return true
		}
	}
	return false
}

// Validate checks the values a file may carry. Unknown fields are
// already rejected at decode time. Presence (a provider must define
// a baseUrl and an api, a model must be resolvable) is checked by
// the caller after flag/env overrides, not here.
func Validate(f *File) error {
	if f.DefaultProvider != "" {
		if _, ok := f.Providers[f.DefaultProvider]; !ok {
			return fmt.Errorf("defaultProvider %q is not defined in providers (%s)", f.DefaultProvider, strings.Join(f.ProviderNames(), ", "))
		}
	}
	if f.DefaultModel != "" {
		prov, ok := f.Select(f.DefaultProvider)
		if !ok {
			return fmt.Errorf("defaultModel %q: default provider %q is not defined", f.DefaultModel, f.DefaultProvider)
		}
		if len(prov.Models) > 0 && !prov.hasModel(f.DefaultModel) {
			return fmt.Errorf("defaultModel %q is not a model of provider %q", f.DefaultModel, f.SelectedName(""))
		}
	}
	for name, p := range f.Providers {
		if err := validateProvider(name, p); err != nil {
			return err
		}
	}
	if err := validateProvider("default", Provider{BaseURL: f.BaseURL, API: f.API, Model: f.Model}); err != nil {
		return err
	}
	if f.Mode != "" {
		if err := approvalmode.Validate(f.Mode); err != nil {
			return err
		}
	}
	if f.MaxSteps != nil && *f.MaxSteps < 0 {
		return fmt.Errorf("maxSteps must be >= 0 (0 disables the step cap)")
	}
	if f.MaxFailedFixAttempts != nil && *f.MaxFailedFixAttempts < 1 {
		return fmt.Errorf("maxFailedFixAttempts must be >= 1")
	}
	if f.BashTimeoutSeconds != nil && *f.BashTimeoutSeconds <= 0 {
		return fmt.Errorf("bashTimeoutSeconds must be > 0")
	}
	if f.ApprovalTimeoutSeconds != nil && (*f.ApprovalTimeoutSeconds < 0 || int64(*f.ApprovalTimeoutSeconds) > MaxApprovalTimeoutSeconds) {
		return fmt.Errorf("approvalTimeoutSeconds must be between 0 and %d (0 disables timeout)", MaxApprovalTimeoutSeconds)
	}
	if err := f.Verification.Validate(); err != nil {
		return err
	}
	for _, name := range f.BashEnv {
		if !validEnvName(name) {
			return fmt.Errorf("bashEnv entries must be environment variable names")
		}
	}
	if f.BgThresholdSeconds != nil && *f.BgThresholdSeconds < 0 {
		return fmt.Errorf("bgThresholdSeconds must be >= 0 (0 disables backgrounding)")
	}
	if f.BackgroundMaxLifetimeSeconds != nil && *f.BackgroundMaxLifetimeSeconds < 0 {
		return fmt.Errorf("backgroundMaxLifetimeSeconds must be >= 0 (0 disables the lifetime cap)")
	}
	if f.ContextLimit != nil && *f.ContextLimit <= 0 {
		return fmt.Errorf("contextLimit must be > 0")
	}
	if f.AnthropicMaxTokens != nil && *f.AnthropicMaxTokens <= 0 {
		return fmt.Errorf("anthropicMaxTokens must be > 0")
	}
	if f.PromptCacheRetention != "" {
		if _, err := NormalizePromptCacheRetention(f.PromptCacheRetention); err != nil {
			return err
		}
	}
	if f.TUITheme != "" && f.TUITheme != "default" && f.TUITheme != "terminal" && f.TUITheme != "catppuccin-mocha" {
		return fmt.Errorf("tuiTheme %q: use default, terminal or catppuccin-mocha", f.TUITheme)
	}
	if f.Plugins != nil {
		for _, name := range f.Plugins.Disabled {
			if !validPluginName(name) {
				return fmt.Errorf("plugins.disabled %q: use lowercase letters, digits and underscores, starting with a letter", name)
			}
		}
	}
	if len(f.Hooks) > 0 {
		if _, err := hooks.NewRunner("", f.Hooks); err != nil {
			return err
		}
	}
	if f.WebSearch != nil {
		if p := strings.ToLower(strings.TrimSpace(f.WebSearch.Provider)); p != "" {
			switch p {
			case "brave", "tavily", "searxng", "exa", "duckduckgo":
			default:
				return fmt.Errorf("webSearch.provider %q is not supported (use brave, tavily, searxng, exa, or duckduckgo)", f.WebSearch.Provider)
			}
		}
		if err := validateAPIKeyForm(f.WebSearch.APIKey); err != nil {
			return fmt.Errorf("webSearch: %w", err)
		}
		if raw := strings.TrimSpace(f.WebSearch.BaseURL); raw != "" {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("webSearch.baseUrl %q is not an http(s) URL", f.WebSearch.BaseURL)
			}
		}
	}
	return nil
}

func validateProvider(name string, p Provider) error {
	if p.BaseURL != "" {
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("provider %q: baseUrl %q is not an http(s) URL", name, p.BaseURL)
		}
	}
	if p.API != "" {
		if _, err := NormalizeAPI(p.API); err != nil {
			return fmt.Errorf("provider %q: %w", name, err)
		}
	}
	if err := validateAPIKeyForm(p.APIKey); err != nil {
		return fmt.Errorf("provider %q: %w", name, err)
	}
	if p.PromptCacheRetention != "" {
		if _, err := NormalizePromptCacheRetention(p.PromptCacheRetention); err != nil {
			return fmt.Errorf("provider %q: %w", name, err)
		}
	}
	seen := map[string]bool{}
	for _, m := range p.Models {
		if err := validateModel(name, m); err != nil {
			return err
		}
		if seen[m.ID] {
			return fmt.Errorf("provider %q: duplicate model id %q", name, m.ID)
		}
		seen[m.ID] = true
	}
	return nil
}

func validateModel(provider string, m Model) error {
	if m.ID == "" {
		return fmt.Errorf("provider %q: a models entry needs an id", provider)
	}
	if m.API != "" {
		if _, err := NormalizeAPI(m.API); err != nil {
			return fmt.Errorf("provider %q model %q: %w", provider, m.ID, err)
		}
	}
	if m.BaseURL != "" {
		u, err := url.Parse(m.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("provider %q model %q: baseUrl %q is not an http(s) URL", provider, m.ID, m.BaseURL)
		}
	}
	if m.ContextWindow != nil && *m.ContextWindow <= 0 {
		return fmt.Errorf("provider %q model %q: contextWindow must be > 0", provider, m.ID)
	}
	if m.Thinking != "" && m.Thinking != "adaptive" && m.Thinking != "enabled" {
		return fmt.Errorf("provider %q model %q: thinking must be adaptive or enabled", provider, m.ID)
	}
	if _, err := normalizeEffort(m.Effort); err != nil {
		return fmt.Errorf("provider %q model %q: %w", provider, m.ID, err)
	}
	if m.PromptCacheRetention != "" {
		if _, err := NormalizePromptCacheRetention(m.PromptCacheRetention); err != nil {
			return fmt.Errorf("provider %q model %q: %w", provider, m.ID, err)
		}
	}
	if m.MaxTokens != nil && *m.MaxTokens <= 0 {
		return fmt.Errorf("provider %q model %q: maxTokens must be > 0", provider, m.ID)
	}
	if m.TimeoutSeconds != nil && *m.TimeoutSeconds <= 0 {
		return fmt.Errorf("provider %q model %q: timeoutSeconds must be > 0", provider, m.ID)
	}
	if m.IdleTimeoutSeconds != nil && *m.IdleTimeoutSeconds <= 0 {
		return fmt.Errorf("provider %q model %q: idleTimeoutSeconds must be > 0", provider, m.ID)
	}
	for _, in := range m.Input {
		if in != "text" && in != "image" {
			return fmt.Errorf("provider %q model %q: input %q: use text or image", provider, m.ID, in)
		}
	}
	if m.Cost != nil {
		if err := validateCost(provider, m.ID, m.Cost); err != nil {
			return err
		}
	}
	return nil
}

func validateCost(provider, model string, c *ModelCost) error {
	for _, field := range []struct {
		name string
		v    *float64
	}{
		{"input", c.Input}, {"output", c.Output},
		{"cacheRead", c.CacheRead}, {"cacheWrite", c.CacheWrite},
	} {
		if field.v == nil {
			return fmt.Errorf("provider %q model %q: cost.%s is required when cost is set", provider, model, field.name)
		}
		if *field.v < 0 {
			return fmt.Errorf("provider %q model %q: cost.%s must be >= 0", provider, model, field.name)
		}
	}
	for i, t := range c.Tiers {
		if t.InputTokensAbove == nil || *t.InputTokensAbove < 0 {
			return fmt.Errorf("provider %q model %q: cost.tiers[%d].inputTokensAbove is required and must be >= 0", provider, model, i)
		}
		for _, field := range []struct {
			name string
			v    *float64
		}{
			{"input", t.Input}, {"output", t.Output},
			{"cacheRead", t.CacheRead}, {"cacheWrite", t.CacheWrite},
		} {
			if field.v == nil {
				return fmt.Errorf("provider %q model %q: cost.tiers[%d].%s is required", provider, model, i, field.name)
			}
			if *field.v < 0 {
				return fmt.Errorf("provider %q model %q: cost.tiers[%d].%s must be >= 0", provider, model, i, field.name)
			}
		}
	}
	return nil
}

// validateAPIKeyForm accepts a literal key or an environment reference.
// Never include the value in errors: it may be a credential.
func validateAPIKeyForm(ref string) error {
	if ref == "" {
		return nil
	}
	if _, ok := envRefName(ref); ok {
		return nil
	}
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || strings.HasPrefix(trimmed, "$") || strings.HasPrefix(trimmed, "!") {
		return fmt.Errorf("apiKey must be a literal key or a valid \"$NAME\" / \"${NAME}\" environment reference; \"!command\" is not supported")
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("apiKey must not contain control characters")
		}
	}
	return nil
}

// ResolveAPIKey returns a literal key unchanged or reads its environment
// reference. An unset variable is an error rather than an empty key.
func ResolveAPIKey(ref string) (string, error) {
	if err := validateAPIKeyForm(ref); err != nil {
		return "", err
	}
	name, ok := envRefName(ref)
	if !ok {
		return ref, nil
	}
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("apiKey: environment variable %s is not set", name)
	}
	return v, nil
}

// ResolveValue resolves one header value: a "$NAME" reference reads
// the environment (unset is an error); any other value is used as-is.
func ResolveValue(v string) (string, error) {
	name, ok := envRefName(v)
	if !ok {
		return v, nil
	}
	if got := os.Getenv(name); got != "" {
		return got, nil
	}
	return "", fmt.Errorf("header value %q: environment variable %s is not set", v, name)
}

// envRefName parses "$NAME" / "${NAME}" and reports the name.
// Anything else is not an environment reference.
func envRefName(ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "${") && strings.HasSuffix(ref, "}") && len(ref) > 3 {
		name := ref[2 : len(ref)-1]
		if validEnvName(name) {
			return name, true
		}
		return "", false
	}
	if strings.HasPrefix(ref, "$") && len(ref) > 1 {
		name := ref[1:]
		if validEnvName(name) {
			return name, true
		}
	}
	return "", false
}

func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		ok := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// checkAPIKeyForms checks apiKey values before strict decoding, without
// echoing credentials in errors. Misplaced fields (top level, inside a
// model) are rejected later as unknown fields by the strict decoder.
func checkAPIKeyForms(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err // the strict decode below reports the real error
	}
	return walkKeys(v)
}

func walkKeys(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if strings.EqualFold(k, "apiKey") || strings.EqualFold(k, "api_key") {
				s, isStr := child.(string)
				if !isStr || validateAPIKeyForm(s) != nil {
					return fmt.Errorf("apiKey must be a literal key or a valid \"$NAME\" / \"${NAME}\" environment reference; \"!command\" and control characters are not supported")
				}
			}
			if err := walkKeys(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range t {
			if err := walkKeys(child); err != nil {
				return err
			}
		}
	}
	return nil
}
