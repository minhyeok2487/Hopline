package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubCodex writes a .cmd that records its arguments and prints JSONL lines.
func stubCodex(t *testing.T, lines ...string) (argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args.txt")
	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("echo %* >> \"" + argsFile + "\"\r\n")
	for _, ln := range lines {
		b.WriteString("echo " + ln + "\r\n")
	}
	p := filepath.Join(dir, "codex.cmd")
	if err := os.WriteFile(p, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOPLINE_CODEX", p)
	return argsFile
}

func codexApp(t *testing.T) *App {
	a := &App{store: &Store{dir: t.TempDir()}, noEvents: true}
	if err := a.SetAIProvider("codex"); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestRunCodexStreams(t *testing.T) {
	stubCodex(t,
		`{"type":"thread.started","thread_id":"01a22b5a-3101-7a41-a0b3-da4d9b938292"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.updated","item":{"id":"item_1","type":"agent_message","text":"Gi0/2 "}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"Gi0/2 is down"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`)
	a := codexApp(t)
	var got strings.Builder
	var sid string
	ctx := context.WithValue(context.Background(), aiSessionKey{}, &sid)
	out, err := a.runAI(ctx, "sys", "q", func(d string) { got.WriteString(d) })
	if err != nil || out != "Gi0/2 is down" || got.String() != "Gi0/2 is down" {
		t.Fatalf("out=%q deltas=%q err=%v", out, got.String(), err)
	}
	if sid != "01a22b5a-3101-7a41-a0b3-da4d9b938292" {
		t.Fatalf("thread = %q", sid)
	}
}

func TestRunCodexIgnoresWarnings(t *testing.T) {
	stubCodex(t,
		`{"type":"item.completed","item":{"id":"item_0","type":"error","message":"legacy setting"}}`,
		`{"type":"error","message":"Reconnecting... 1/5"}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"reasoning","text":"thinking"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"ok"}}`,
		`{"type":"turn.completed"}`)
	out, err := codexApp(t).runAI(context.Background(), "s", "q", func(string) {})
	if err != nil || out != "ok" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestCodexErrors(t *testing.T) {
	cases := map[string]string{
		"unexpected status 451 Unavailable For Legal Reasons": "AI_BLOCKED",
		"unexpected status 401 Unauthorized":                  "AI_AUTH",
		"Not logged in. Run codex login":                      "AI_AUTH",
		"thread not found: 0199":                              "NO_THREAD",
		"You've hit your usage limit":                         "You've hit your usage limit",
	}
	for in, want := range cases {
		if got := codexError(in, "").Error(); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	// The filter's block page shows up only on stderr; the turn just fails.
	if got := codexError("workspace routing discovery failed", "status 451 Unavailable For Legal Reasons: <html>").Error(); got != "AI_BLOCKED" {
		t.Errorf("stderr 451 -> %q", got)
	}
	stubCodex(t, `{"type":"turn.failed","error":{"message":"unexpected status 401 Unauthorized"}}`)
	if _, err := codexApp(t).runAI(context.Background(), "s", "q", func(string) {}); err == nil || err.Error() != "AI_AUTH" {
		t.Fatalf("err=%v", err)
	}
}

func TestCodexArgsTurnToolsOff(t *testing.T) {
	args := strings.Join(codexArgs("gpt-5.5", "01a22b5a-3101-7a41-a0b3-da4d9b938292"), " ")
	for _, want := range []string{"exec --json", "--ignore-user-config", "-s read-only", "approval_policy=never",
		"features.shell_tool=false", "-m gpt-5.5", "resume 01a22b5a-3101-7a41-a0b3-da4d9b938292 -"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q: %s", want, args)
		}
	}
	if !strings.HasSuffix(args, " -") {
		t.Errorf("prompt must come on stdin: %s", args)
	}
}

func TestAskCodexResumesThread(t *testing.T) {
	argsFile := stubCodex(t,
		`{"type":"thread.started","thread_id":"01a22b5a-3101-7a41-a0b3-da4d9b938292"}`,
		`{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"ok"}}`)
	a := codexApp(t)
	conv := "3e0f96d9-8028-4c8a-8396-ac9348177154"
	codexThreads.Delete(conv)
	t.Cleanup(func() { codexThreads.Delete(conv) })
	ask := func(resume bool) {
		var sid string
		ctx := context.WithValue(context.Background(), aiSessionKey{}, &sid)
		if _, err := a.askCodex(ctx, AIRequest{Conversation: conv, Resume: resume}, "s", "full", "short", func(string) {}); err != nil {
			t.Fatal(err)
		}
	}
	ask(false)
	ask(true)
	b, _ := os.ReadFile(argsFile)
	runs := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(runs) != 2 || strings.Contains(runs[0], "resume") || !strings.Contains(runs[1], "resume 01a22b5a-3101-7a41-a0b3-da4d9b938292") {
		t.Fatalf("runs:\n%s", b)
	}
}

func TestAskCodexWithoutThreadStartsOver(t *testing.T) {
	argsFile := stubCodex(t, `{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"ok"}}`)
	a := codexApp(t)
	// Resume=true but Hopline restarted, so there is no thread to resume.
	if _, err := a.askCodex(context.Background(), AIRequest{Conversation: "11111111-2222-3333-4444-555555555555", Resume: true}, "s", "full", "short", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(argsFile); strings.Contains(string(b), "resume") {
		t.Fatalf("must start a new thread: %s", b)
	}
}

func TestAIStatusProvider(t *testing.T) {
	stubCodex(t)
	a := &App{store: &Store{dir: t.TempDir()}, noEvents: true}
	if a.AIStatus().Provider != "claude" {
		t.Fatal("claude is the default")
	}
	_ = a.SetAIProvider("codex")
	if st := a.AIStatus(); st.Provider != "codex" || !st.CLI || st.Path != st.CodexPath {
		t.Fatalf("status = %+v", st)
	}
	if a.SetAIProvider("gemini") == nil {
		t.Fatal("unknown providers are refused")
	}
}

func TestDesktopCodexPicksNewest(t *testing.T) {
	root := t.TempDir()
	if desktopCodex(root) != "" {
		t.Fatal("nothing installed")
	}
	old := filepath.Join(root, "OpenAI", "Codex", "bin", "aaa", "codex.exe")
	_ = os.MkdirAll(filepath.Dir(old), 0o755)
	_ = os.WriteFile(old, nil, 0o755)
	newer := filepath.Join(root, "OpenAI", "Codex", "bin", "bbb", "codex.exe")
	_ = os.MkdirAll(filepath.Dir(newer), 0o755)
	_ = os.WriteFile(newer, nil, 0o755)
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(old, past, past)
	if got := desktopCodex(root); got != newer {
		t.Fatalf("got %q", got)
	}
}

// TestCodexLive runs the real Codex CLI: HOPLINE_LIVE=1 go test -run CodexLive -v
func TestCodexLive(t *testing.T) {
	if os.Getenv("HOPLINE_LIVE") == "" {
		t.Skip("set HOPLINE_LIVE=1 to run the installed Codex CLI")
	}
	a := codexApp(t)
	var got strings.Builder
	out, err := a.runAI(context.Background(), aiSystem("ask"), "User: Reply with the single word pong.", func(d string) { got.WriteString(d) })
	t.Logf("exe=%s out=%q streamed=%q err=%v", codexExe(), out, got.String(), err)
	if err != nil {
		t.Fatal(err)
	}
}
