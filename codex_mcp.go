package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// One-click Codex setup, for people who use ChatGPT's Codex (app or CLI)
// instead of Claude Code: register the MCP server in ~/.codex/config.toml
// with the codex CLI and install the hopline skill where Codex finds user
// skills (~/.agents/skills).

func codexHome() string {
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

func codexSkillFile() string {
	if h := os.Getenv("HOPLINE_AGENTS_HOME"); h != "" { // tests
		return filepath.Join(h, "skills", "hopline", "SKILL.md")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents", "skills", "hopline", "SKILL.md")
}

// codexMCPConfig is the config.toml entry for Hopline's server.
func codexMCPConfig(url, token string) string {
	return fmt.Sprintf("[mcp_servers.hopline]\nurl = %q\n\n[mcp_servers.hopline.http_headers]\nAuthorization = %q\n", url, "Bearer "+token)
}

// CodexSetup reports what ConnectCodex did.
type CodexSetup struct {
	CLIFound   bool   `json:"cliFound"`
	Registered bool   `json:"registered"`
	SkillPath  string `json:"skillPath"`
	SkillKept  bool   `json:"skillKept"`
	Output     string `json:"output,omitempty"`
}

// ConnectCodex turns the MCP server on if needed, installs the skill and
// registers the server with Codex, replacing an old entry. The codex CLI
// writes the entry (so the file stays valid for Codex); it has no flag for a
// fixed header, so the Authorization header is added to that entry after.
func (a *App) ConnectCodex() (CodexSetup, error) {
	var res CodexSetup
	info := a.GetMCPInfo()
	if !info.Running {
		var err error
		if info, err = a.SetMCPEnabled(true, 0); err != nil {
			return res, err
		}
	}
	p, err := installSkillAt(codexSkillFile(), false)
	res.SkillPath = p
	if errors.Is(err, errSkillCustomized) {
		res.SkillKept = true
	} else if err != nil {
		return res, err
	}
	exe := codexExe()
	if exe == "" {
		return res, nil
	}
	res.CLIFound = true
	_, _ = runHidden(exe, "mcp", "remove", "hopline")
	if out, err := runHidden(exe, "mcp", "add", "hopline", "--url", info.URL); err != nil {
		res.Output = out
		return res, fmt.Errorf("codex mcp add: %v %s", err, out)
	}
	cfg := filepath.Join(codexHome(), "config.toml")
	b, err := os.ReadFile(cfg)
	if err != nil {
		return res, err
	}
	s := string(b)
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	s += fmt.Sprintf("\n[mcp_servers.hopline.http_headers]\nAuthorization = %q\n", "Bearer "+info.Token)
	if err := os.WriteFile(cfg, []byte(s), 0o600); err != nil {
		return res, err
	}
	// Check that Codex reads the entry back with the header.
	out, err := runHidden(exe, "mcp", "get", "hopline", "--json")
	var got struct {
		Transport struct {
			URL         string            `json:"url"`
			HTTPHeaders map[string]string `json:"http_headers"`
		} `json:"transport"`
	}
	if i := strings.IndexByte(out, '{'); i >= 0 {
		out = out[i:] // codex may print warnings first
	}
	if err != nil || json.Unmarshal([]byte(out), &got) != nil ||
		got.Transport.URL != info.URL || got.Transport.HTTPHeaders["Authorization"] != "Bearer "+info.Token {
		res.Output = out
		return res, fmt.Errorf("codex did not accept the hopline entry: %s", firstLine(out, fmt.Sprint(err)))
	}
	res.Registered = true
	return res, nil
}

// GetCodexSetupText is the config.toml block to add by hand (another PC, or
// no codex CLI).
func (a *App) GetCodexSetupText() string {
	info := a.GetMCPInfo()
	if info.Token == "" {
		return ""
	}
	return codexMCPConfig(info.URL, info.Token)
}
