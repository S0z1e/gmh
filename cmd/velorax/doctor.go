package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"

	"velorax/internal/config"
	"velorax/internal/tools"
	"velorax/internal/workspace"
)

func runDoctor(w io.Writer, root, explicitConfig string) error {
	fmt.Fprintf(w, "%s (%s/%s, %s)\n", versionString(), runtime.GOOS, runtime.GOARCH, runtime.Version())

	id, err := workspace.Identify(root)
	if err != nil {
		return fmt.Errorf("workspace: %w", err)
	}
	trusted, trustErr := workspace.Trusted(id)
	trustLabel := "untrusted"
	if trustErr != nil {
		trustLabel = "error: " + trustErr.Error()
	} else if trusted {
		trustLabel = "trusted"
	}
	fmt.Fprintf(w, "workspace: %s (%s)\n", id.Path, trustLabel)

	globalPath, _ := config.GlobalPath()
	projectPath := config.ProjectPath(id.Path)
	fmt.Fprintf(w, "config global:  %s (%s)\n", globalPath, filePresence(globalPath))
	fmt.Fprintf(w, "config project: %s (%s)\n", projectPath, filePresence(projectPath))

	var cfg *config.File
	if explicitConfig != "" {
		fmt.Fprintf(w, "config explicit: %s\n", explicitConfig)
		cfg, err = config.LoadExplicit(explicitConfig)
	} else {
		cfg, err = config.LoadForTrust(id.Path, trusted)
	}
	if err != nil {
		fmt.Fprintf(w, "config status:  FAIL (%v)\n", err)
		return err
	}
	fmt.Fprintln(w, "config status:  OK")

	usableProviders := 0
	names := cfg.ProviderNames()
	sort.Strings(names)
	if len(names) == 0 {
		fmt.Fprintln(w, "providers:      none configured")
	} else {
		fmt.Fprintf(w, "providers (%d):\n", len(names))
		for _, name := range names {
			prov, _ := cfg.Select(name)
			mdl, _ := prov.ResolveModel("")
			api, apiErr := config.NormalizeAPI(mdl.API)
			if apiErr != nil {
				fmt.Fprintf(w, "  - %s: FAIL (%v)\n", name, apiErr)
				continue
			}
			_, _, credErr := prov.ResolveCredentials(mdl, mdl.BaseURL, false)
			if credErr != nil {
				fmt.Fprintf(w, "  - %s (api=%s model=%s): credentials FAIL (%v)\n", name, api, mdl.ID, credErr)
				continue
			}
			usableProviders++
			fmt.Fprintf(w, "  - %s (api=%s model=%s): OK\n", name, api, mdl.ID)
		}
	}

	hookCount := 0
	for _, list := range cfg.Hooks {
		hookCount += len(list)
	}
	fmt.Fprintf(w, "hooks:          %d rule(s)\n", hookCount)
	fmt.Fprintf(w, "mcp servers:    %d configured\n", len(cfg.MCPServers))
	if cfg.WebSearch != nil && cfg.WebSearch.Provider != "" {
		fmt.Fprintf(w, "webSearch:      %s\n", cfg.WebSearch.Provider)
	} else {
		fmt.Fprintln(w, "webSearch:      not configured (or env)")
	}

	// Local dependencies.
	fmt.Fprintf(w, "git:            %s\n", binaryStatus("git"))
	fmt.Fprintf(w, "ripgrep (rg):   %s\n", binaryStatus("rg"))
	if bin, sbErr := tools.LocateAndProbeSandbox(); sbErr != nil {
		fmt.Fprintf(w, "sandbox:        unavailable (%v)\n", sbErr)
	} else {
		fmt.Fprintf(w, "sandbox:        OK (%s)\n", bin)
	}

	var lspFound []string
	for _, bin := range []string{"gopls", "typescript-language-server", "pyright-langserver", "rust-analyzer", "clangd"} {
		if _, err := exec.LookPath(bin); err == nil {
			lspFound = append(lspFound, bin)
		}
	}
	if len(lspFound) == 0 {
		fmt.Fprintln(w, "lsp binaries:   none in PATH")
	} else {
		fmt.Fprintf(w, "lsp binaries:   %s\n", strings.Join(lspFound, ", "))
	}

	if usableProviders == 0 {
		return fmt.Errorf("no usable providers configured")
	}
	return nil
}

func filePresence(path string) string {
	if path == "" {
		return "unknown"
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return "absent"
		}
		return err.Error()
	}
	return "present"
}

func binaryStatus(name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		return "not found"
	}
	return "OK (" + path + ")"
}
