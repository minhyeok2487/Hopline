package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexMCPConfig(t *testing.T) {
	got := codexMCPConfig("http://127.0.0.1:7781/mcp", "abc123")
	want := "[mcp_servers.hopline]\nurl = \"http://127.0.0.1:7781/mcp\"\n\n[mcp_servers.hopline.http_headers]\nAuthorization = \"Bearer abc123\"\n"
	if got != want {
		t.Fatalf("got:\n%s", got)
	}
}

func TestAIProviderFallsBackToCodex(t *testing.T) {
	stubCodex(t)
	t.Setenv("HOPLINE_CLAUDE", "")
	t.Setenv("PATH", t.TempDir()) // no claude anywhere on PATH
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	a := &App{store: &Store{dir: t.TempDir()}, noEvents: true}
	if claudeExe() != "" {
		t.Skip("claude is still found on this machine")
	}
	if a.aiProvider() != "codex" {
		t.Fatal("with only Codex installed the helper uses it")
	}
	_ = a.SetAIProvider("claude")
	if a.aiProvider() != "claude" {
		t.Fatal("an explicit choice wins")
	}
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestConnectCodexLive registers with the installed codex CLI in a scratch
// CODEX_HOME: HOPLINE_LIVE=1 go test -run ConnectCodexLive -v
func TestConnectCodexLive(t *testing.T) {
	if os.Getenv("HOPLINE_LIVE") == "" {
		t.Skip("set HOPLINE_LIVE=1 to run the installed Codex CLI")
	}
	if codexExe() == "" {
		t.Skip("codex not installed")
	}
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("HOPLINE_AGENTS_HOME", t.TempDir())
	// An existing config with other settings must survive.
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"gpt-5.5\"\n\n[mcp_servers.other]\ncommand = \"node\""), 0o600)
	a := &App{store: &Store{dir: t.TempDir()}, noEvents: true}
	if _, err := a.SetMCPEnabled(false, freePort(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.stopMCP)
	for i := 0; i < 2; i++ { // connecting again replaces the entry
		res, err := a.ConnectCodex()
		if err != nil || !res.Registered {
			t.Fatalf("run %d: res=%+v err=%v", i, res, err)
		}
	}
	cfg, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	if strings.Count(string(cfg), "[mcp_servers.hopline.http_headers]") != 1 || !strings.Contains(string(cfg), `model = "gpt-5.5"`) || !strings.Contains(string(cfg), "[mcp_servers.other]") {
		t.Fatalf("config.toml:\n%s", cfg)
	}
	if _, err := os.Stat(codexSkillFile()); err != nil {
		t.Fatal("skill not installed:", err)
	}
	t.Logf("config.toml:\n%s", strings.ReplaceAll(string(cfg), a.store.Settings().MCPToken, "<token>"))
}

func TestAIConnections(t *testing.T) {
	a := &App{store: &Store{dir: t.TempDir()}, noEvents: true}
	if _, err := a.SetMCPEnabled(false, freePort(t)); err != nil {
		t.Fatal(err)
	}
	info := a.GetMCPInfo()
	cj := filepath.Join(t.TempDir(), ".claude.json")
	t.Setenv("HOPLINE_CLAUDE_JSON", cj)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if c := a.GetAIConnections(); c.Claude || c.Codex {
		t.Fatalf("nothing registered yet: %+v", c)
	}
	_ = os.WriteFile(cj, []byte(`{"mcpServers":{"hopline":{"type":"http","url":"`+info.URL+`","headers":{"Authorization":"Bearer `+info.Token+`"}}}}`), 0o600)
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"x\"\r\n\r\n"+strings.ReplaceAll(codexMCPConfig(info.URL, info.Token), "\n", "\r\n")), 0o600)
	if c := a.GetAIConnections(); !c.Claude || !c.Codex {
		t.Fatalf("both registered: %+v", c)
	}
	if _, err := a.RegenerateMCPToken(); err != nil {
		t.Fatal(err)
	}
	if c := a.GetAIConnections(); c.Claude || c.Codex {
		t.Fatalf("a new token needs connecting again: %+v", c)
	}
}
