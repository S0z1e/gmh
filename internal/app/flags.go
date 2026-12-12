package app

import (
	"flag"
	"strings"

	"minimalharness/internal/approvalmode"
)

// StringList is a repeatable flag.Value collecting string arguments.
type StringList []string

func (s *StringList) String() string { return strings.Join(*s, ",") }
func (s *StringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// CommonFlags registers and holds the CLI flags shared by harness and harness-tui.
type CommonFlags struct {
	Root           *string
	WorkspaceTrust *string
	Mode           *string
	Model          *string
	API            *string
	Provider       *string
	Config         *string
	MaxSteps       *MaxStepsFlag
	Resume         *string
	Steal          *bool
	RebindSession  *bool
	SessionID      *string
	CtxLimit       *int
	Deny           *bool
	Sandbox        *bool
	BashTO         *int
	BgThresh       *int
	BgMaxLifetime  *int
	Images         StringList
	Files          StringList
}

// RegisterCommonFlags binds all flags shared by harness and harness-tui on fs.
func RegisterCommonFlags(fs *flag.FlagSet, stealUsage string) *CommonFlags {
	cf := &CommonFlags{
		Root:           fs.String("root", ".", "workspace root"),
		WorkspaceTrust: fs.String("workspace-trust", "", "save workspace trust: trust or untrust (default: saved decision)"),
		Mode:           fs.String("mode", "", approvalmode.Choices+" (default ask-for-approval; legacy: suggest or auto)"),
		Model:          fs.String("model", "", "model id (default OPENAI_MODEL or config defaultModel)"),
		API:            fs.String("api", "", "chat/openai-completions, responses/openai-responses or anthropic/anthropic-messages (default OPENAI_API_MODE or config)"),
		Provider:       fs.String("provider", "", "provider from the config file (default config defaultProvider)"),
		Config:         fs.String("config", "", "config file (default: ~/.minimal-harness/config.json + <root>/.harness.json)"),
		MaxSteps:       RegisterMaxStepsFlag(fs),
		Resume:         fs.String("resume", "", "resume session id"),
		Steal:          fs.Bool("steal", false, stealUsage),
		RebindSession:  fs.Bool("rebind-session", false, "explicitly bind resumed or legacy history to this workspace"),
		SessionID:      fs.String("session", "", "session id (default: timestamp)"),
		CtxLimit:       fs.Int("context-limit", 0, "context window in tokens for the compaction trigger (default: env OPENAI_CONTEXT_LIMIT, model contextWindow, config contextLimit, or 128000)"),
		Deny:           fs.Bool("deny-instead-of-prompt", false, "refuse tool calls that need approval (also env OPENAI_DENY_INSTEAD_OF_PROMPT=1)"),
		Sandbox:        fs.Bool("sandbox", false, "run bash calls under bwrap (bubblewrap): the workspace is the only writable directory (also env HARNESS_SANDBOX=1 or config sandbox)"),
		BashTO:         fs.Int("bash-timeout", 0, "default bash timeout in seconds (default 120, or env OPENAI_BASH_TIMEOUT_SECONDS)"),
		BgThresh:       fs.Int("bg-threshold", -1, "seconds a bash call runs before it is backgrounded (-1 = env OPENAI_BG_THRESHOLD_SECONDS or 120s default, 0 = never)"),
		BgMaxLifetime:  fs.Int("bg-max-lifetime", -1, "max lifetime in seconds for background:true jobs without a per-call timeout (-1 = env OPENAI_BACKGROUND_MAX_LIFETIME_SECONDS, config, or 7200s default, 0 = unlimited)"),
	}
	fs.Var(&cf.Images, "image", "attach an image file to the first turn (repeatable; png, jpg, gif, webp; the model must declare image input)")
	fs.Var(&cf.Files, "attach", "attach a UTF-8 text file to the first turn (repeatable)")
	return cf
}

// Params builds an app.Params from the parsed shared flags.
func (cf *CommonFlags) Params() Params {
	return Params{
		Root:                         *cf.Root,
		WorkspaceTrust:               *cf.WorkspaceTrust,
		Mode:                         *cf.Mode,
		Model:                        *cf.Model,
		API:                          *cf.API,
		Provider:                     *cf.Provider,
		ConfigPath:                   *cf.Config,
		MaxSteps:                     cf.MaxSteps.Param(),
		ContextLimit:                 *cf.CtxLimit,
		Resume:                       *cf.Resume,
		Steal:                        *cf.Steal,
		RebindSession:                *cf.RebindSession,
		SessionID:                    *cf.SessionID,
		DenyInsteadOfPrompt:          *cf.Deny,
		Sandbox:                      *cf.Sandbox,
		BashTimeoutSeconds:           *cf.BashTO,
		BackgroundThresholdSeconds:   *cf.BgThresh,
		BackgroundMaxLifetimeSeconds: BackgroundMaxLifetimeSecondsFromFlag(*cf.BgMaxLifetime),
		Images:                       cf.Images,
		Files:                        cf.Files,
	}
}
