package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// The AI helper can also run OpenAI's Codex CLI (signed in with a ChatGPT
// account, so again no API key). It runs `codex exec --json` with the user's
// config, rules, MCP servers and every tool turned off, in a read-only sandbox.

// codexExe finds codex: PATH, an npm install, or the copy the Codex desktop
// app keeps under %LOCALAPPDATA%\OpenAI\Codex\bin\<build>\codex.exe.
func codexExe() string {
	if p := os.Getenv("HOPLINE_CODEX"); p != "" { // tests point this at a stub
		return p
	}
	if p, err := exec.LookPath("codex"); err == nil {
		return p
	}
	if p := filepath.Join(os.Getenv("APPDATA"), "npm", "codex.cmd"); fileExists(p) {
		return p
	}
	return desktopCodex(os.Getenv("LOCALAPPDATA"))
}

// desktopCodex returns the newest codex.exe of the Codex desktop app.
func desktopCodex(localAppData string) string {
	if localAppData == "" {
		return ""
	}
	found, _ := filepath.Glob(filepath.Join(localAppData, "OpenAI", "Codex", "bin", "*", "codex.exe"))
	best, bestT := "", int64(0)
	for _, p := range found {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().UnixNano() > bestT {
			best, bestT = p, fi.ModTime().UnixNano()
		}
	}
	return best
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// Codex features that give the model tools; all off for the helper.
var codexToolFeatures = []string{
	"shell_tool", "apps", "plugins", "remote_plugin", "browser_use", "browser_use_external",
	"in_app_browser", "computer_use", "image_generation", "multi_agent", "multi_agent_v2",
	"hooks", "goals", "sleep_tool", "tool_suggest", "skill_search", "memories",
}

// codexThreads maps a panel conversation id to the Codex thread it started,
// so later questions resume that thread. Lost on restart: the panel then
// sends the conversation history instead.
var codexThreads sync.Map

// codexResumeKey carries the Codex thread id runCodex should resume.
type codexResumeKey struct{}

func codexInstructionsFile() string {
	p := filepath.Join(aiWorkDir(), "codex-instructions.md")
	_ = os.WriteFile(p, []byte(aiShortSystem+"\n"), 0o644)
	return p
}

func codexArgs(model, resume string) []string {
	args := []string{"exec", "--json", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules",
		"-s", "read-only",
		"-c", "approval_policy=never",
		"-c", "web_search=disabled",
		"-c", "project_doc_max_bytes=0",
		// TOML literal string: no escaping, and no characters cmd.exe treats specially.
		"-c", "model_instructions_file='" + filepath.ToSlash(codexInstructionsFile()) + "'",
	}
	for _, f := range codexToolFeatures {
		args = append(args, "-c", "features."+f+"=false")
	}
	if model != "" {
		args = append(args, "-m", model)
	}
	if resume != "" {
		args = append(args, "resume", resume)
	}
	return append(args, "-") // the prompt comes on stdin
}

// runCodex streams one answer from Codex. Like runClaude, it reports the
// thread id through aiSessionKey.
func (a *App) runCodex(ctx context.Context, system, prompt string, onDelta func(string)) (string, error) {
	exe := codexExe()
	if exe == "" {
		return "", errors.New("NO_CLI")
	}
	resume, _ := ctx.Value(codexResumeKey{}).(string)
	input := "<instructions>\n" + system + "\n</instructions>\n\n" + prompt
	if resume != "" {
		input = prompt // the thread's first message already has the instructions
	}
	cmd := exec.CommandContext(ctx, exe, codexArgs(a.store.Settings().AICodexModel, resume)...)
	cmd.Dir = aiWorkDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	cmd.Stdin = strings.NewReader(input)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	var text strings.Builder
	sent := map[string]int{} // agent_message item id -> bytes already streamed
	failure, lastErr := "", ""
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Message  string `json:"message"`
			Error    struct {
				Message string `json:"message"`
			} `json:"error"`
			Item struct {
				ID   string `json:"id"`
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			if sid, ok := ctx.Value(aiSessionKey{}).(*string); ok && ev.ThreadID != "" {
				*sid = ev.ThreadID
			}
		case "item.started", "item.updated", "item.completed":
			if ev.Item.Type != "agent_message" {
				continue
			}
			n, seen := sent[ev.Item.ID]
			if !seen && text.Len() > 0 {
				text.WriteString("\n\n")
				onDelta("\n\n")
			}
			if len(ev.Item.Text) > n {
				d := ev.Item.Text[n:]
				text.WriteString(d)
				onDelta(d)
				n = len(ev.Item.Text)
			}
			sent[ev.Item.ID] = n
		case "error":
			lastErr = ev.Message // retries ("Reconnecting...") also come this way
		case "turn.failed":
			failure = ev.Error.Message
		}
	}
	werr := cmd.Wait()
	if ctx.Err() != nil {
		return text.String(), errors.New("CANCELED")
	}
	if failure == "" && text.Len() == 0 && werr != nil {
		failure = firstLine(lastErr, firstLine(strings.TrimSpace(stderr.String()), werr.Error()))
	}
	if failure != "" {
		return "", codexError(failure, stderr.String())
	}
	return text.String(), nil
}

// codexError turns a failed run into NO_CLI-style codes the UI explains.
func codexError(failure, stderr string) error {
	all := failure + "\n" + stderr
	switch {
	case strings.Contains(all, "451 Unavailable") || strings.Contains(all, "Access Blocked"):
		return errors.New("AI_BLOCKED") // a network filter in between
	case strings.Contains(all, "401") || strings.Contains(all, "Unauthorized") ||
		strings.Contains(all, "codex login") || strings.Contains(strings.ToLower(all), "not logged in"):
		return errors.New("AI_AUTH")
	case strings.Contains(failure, "thread not found") || strings.Contains(failure, "No conversation found") ||
		strings.Contains(failure, "no rollout found"):
		return errors.New("NO_THREAD")
	}
	return errors.New(firstLine(failure, "codex failed"))
}

// askCodex answers in the conversation's Codex thread, or starts one with
// the history when there is none yet (or Codex no longer has it).
func (a *App) askCodex(ctx context.Context, req AIRequest, system, full, short string, delta func(string)) (string, error) {
	if req.Conversation != "" && req.Resume {
		if th, ok := codexThreads.Load(req.Conversation); ok {
			out, err := a.runCodex(context.WithValue(ctx, codexResumeKey{}, th.(string)), system, short, delta)
			if err == nil || err.Error() != "NO_THREAD" {
				return out, err
			}
			codexThreads.Delete(req.Conversation)
		}
	}
	out, err := a.runCodex(ctx, system, full, delta)
	if sid, ok := ctx.Value(aiSessionKey{}).(*string); ok && err == nil && *sid != "" && req.Conversation != "" {
		codexThreads.Store(req.Conversation, *sid)
	}
	return out, err
}
