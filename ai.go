package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The AI helper runs the user's own Claude Code CLI in print mode (no tools,
// no MCP servers), or the Codex CLI (codex.go), so it needs no API key: it
// uses whatever account the CLI is signed in with. Output streams to the UI as "ai:delta:<id>" events.

type AIInfo struct {
	CLI   bool   `json:"cli"` // the selected provider's CLI is installed
	Path  string `json:"path"`
	Model string `json:"model"`
	// Provider is "claude" or "codex"; Claude/Codex report each CLI.
	Provider   string `json:"provider"`
	ClaudePath string `json:"claudePath"`
	CodexPath  string `json:"codexPath"`
	CodexModel string `json:"codexModel"`
}

type AIMsg struct {
	Role string `json:"role"` // user | assistant
	Text string `json:"text"`
}

type AIRequest struct {
	Kind     string  `json:"kind"` // ask | explain
	Question string  `json:"question"`
	Context  string  `json:"context"` // recent terminal text or the selection
	Session  string  `json:"session"`
	Target   string  `json:"target"`
	History  []AIMsg `json:"history"`
	// Conversation is the Claude Code session id the panel keeps per tab
	// conversation; Resume is set once a question in it got an answer, so
	// the CLI continues that session instead of starting a new one.
	Conversation string `json:"conversation"`
	Resume       bool   `json:"resume"`
}

type AIResult struct {
	Text     string `json:"text"`
	Error    string `json:"error,omitempty"`    // NO_CLI, AI_AUTH, AI_BLOCKED, CANCELED or a message
	Session  string `json:"session,omitempty"`  // CLI session/thread id of this run (see OpenInClaudeDesktop)
	Provider string `json:"provider,omitempty"` // which CLI answered
}

// aiSessionKey carries a *string through the context so runClaude can report
// the CLI's session id without changing every caller.
type aiSessionKey struct{}

// aiConvKey carries an aiConv: which CLI session runClaude should use.
type aiConvKey struct{}

type aiConv struct {
	ID     string
	Resume bool
}

var aiJobs sync.Map // request id -> context.CancelFunc

func claudeExe() string {
	if p := os.Getenv("HOPLINE_CLAUDE"); p != "" { // tests point this at a stub
		return p
	}
	return findClaude()
}

// aiProvider is the CLI the helper runs. Until the user picks one, it is
// Claude Code, or Codex when only Codex is installed (ChatGPT-only users).
func (a *App) aiProvider() string {
	switch a.store.Settings().AIProvider {
	case "codex":
		return "codex"
	case "claude":
		return "claude"
	}
	if claudeExe() == "" && codexExe() != "" {
		return "codex"
	}
	return "claude"
}

func (a *App) AIStatus() AIInfo {
	st := a.store.Settings()
	info := AIInfo{Provider: a.aiProvider(), ClaudePath: claudeExe(), CodexPath: codexExe(), Model: st.AIModel, CodexModel: st.AICodexModel}
	info.Path = info.ClaudePath
	if info.Provider == "codex" {
		info.Path = info.CodexPath
	}
	info.CLI = info.Path != ""
	return info
}

// SetAIProvider picks the CLI the AI helper runs: "claude" or "codex".
func (a *App) SetAIProvider(provider string) error {
	st := a.store.Settings()
	switch provider {
	case "codex", "claude", "":
		st.AIProvider = provider
	default:
		return fmt.Errorf("unknown AI provider %q", provider)
	}
	return a.store.PutSettings(st)
}

func (a *App) SetAICodexModel(model string) error {
	st := a.store.Settings()
	st.AICodexModel = strings.TrimSpace(model)
	return a.store.PutSettings(st)
}

// runAI streams one answer from the selected provider.
func (a *App) runAI(ctx context.Context, system, prompt string, onDelta func(string)) (string, error) {
	if a.aiProvider() == "codex" {
		return a.runCodex(ctx, system, prompt, onDelta)
	}
	return a.runClaude(ctx, system, prompt, onDelta)
}

func (a *App) SetAIModel(model string) error {
	st := a.store.Settings()
	st.AIModel = strings.TrimSpace(model)
	return a.store.PutSettings(st)
}

func aiLang() string {
	if lang, _ := curLang.Load().(string); lang == "ko" {
		return "Korean"
	}
	return "English"
}

const aiBase = `You are the assistant built into Hopline, a terminal app network engineers use to work on switches, routers, firewalls (Cisco, Juniper, Arista, Fortinet, Palo Alto, Check Point Gaia) and Linux servers over SSH, Telnet and serial consoles.
Reply in %s. Be brief and practical: short paragraphs or bullets, no filler.
Put every command the user could run in its own fenced code block tagged "cli", one command per line, exactly as it should be typed on that device (no prompts, no comments inside the block).
Prefer read-only commands (show, display, get, diagnose, ping, traceroute). If a step changes configuration or could interrupt traffic (configure, set, delete, reload, clear, shutdown, write, commit), say so plainly in a line starting with "⚠" right above that block.
Work out the platform from the prompt and output in the terminal text. If something is unclear, say what you'd check instead of guessing.`

func aiSystem(kind string) string {
	s := fmt.Sprintf(aiBase, aiLang())
	switch kind {
	case "explain":
		s += "\nThe user selected part of the terminal output. Explain what it means, point out anything abnormal (errors, down links, drops, high counters, failovers) and suggest the next command to check."
	case "summary":
		s = fmt.Sprintf(`You write work reports from Hopline terminal session logs. Reply in %s, in Markdown.
Sections: "## 요약 / Summary" (2-4 lines: device, what was done, outcome), "## 실행한 명령 / Commands" (the meaningful ones, grouped), "## 변경 사항 / Changes" (configuration that was changed, or "없음/None"), "## 이상 징후 / Issues" (errors, down interfaces, alarms seen in the output, or "없음/None"), "## 후속 조치 / Follow-up" (only if something needs attention).
Use the section names in the reply language only. Quote exact values (interface names, IPs, versions) from the log. Never invent output that is not in the log.`, aiLang())
	}
	return s
}

func aiPrompt(r AIRequest) string {
	var b strings.Builder
	if r.Session != "" || r.Target != "" {
		fmt.Fprintf(&b, "Device/session: %s (%s)\n\n", r.Session, r.Target)
	}
	if strings.TrimSpace(r.Context) != "" {
		label := "Recent terminal output"
		if r.Kind == "explain" {
			label = "Selected terminal text"
		}
		fmt.Fprintf(&b, "%s:\n<terminal>\n%s\n</terminal>\n\n", label, strings.TrimRight(r.Context, "\n "))
	}
	if len(r.History) > 0 {
		b.WriteString("Conversation so far:\n")
		for _, m := range r.History {
			fmt.Fprintf(&b, "[%s] %s\n", m.Role, m.Text)
		}
		b.WriteString("\n")
	}
	q := strings.TrimSpace(r.Question)
	if q == "" && r.Kind == "explain" {
		q = "Explain this output."
	}
	b.WriteString("User: " + q)
	return b.String()
}

var aiTemp struct {
	once sync.Once
	dir  string
}

// aiWorkDir is an empty folder so the CLI doesn't pick up a project's CLAUDE.md.
func aiWorkDir() string {
	aiTemp.once.Do(func() {
		aiTemp.dir = filepath.Join(os.TempDir(), "hopline-ai")
		_ = os.MkdirAll(aiTemp.dir, 0o755)
	})
	return aiTemp.dir
}

const aiShortSystem = "You are the assistant built into the Hopline terminal app. Follow the <instructions> block at the start of the user message exactly."

// runClaude streams one answer. onDelta gets text as it arrives.
func (a *App) runClaude(ctx context.Context, system, prompt string, onDelta func(string)) (string, error) {
	exe := claudeExe()
	if exe == "" {
		return "", errors.New("NO_CLI")
	}
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--strict-mcp-config", "--tools", "", "--disable-slash-commands", "--system-prompt", aiShortSystem}
	if m := a.store.Settings().AIModel; m != "" {
		args = append(args, "--model", m)
	}
	input := "<instructions>\n" + system + "\n</instructions>\n\n" + prompt
	if conv, ok := ctx.Value(aiConvKey{}).(aiConv); ok && sessionIDRe.MatchString(conv.ID) {
		if conv.Resume {
			// The instructions are already in the session's first message.
			args = append(args, "--resume", conv.ID)
			input = prompt
		} else {
			args = append(args, "--session-id", conv.ID)
		}
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = aiWorkDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	// The real instructions travel on stdin: npm installs run claude.cmd through
	// cmd.exe, which mangles multi-line arguments.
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
	final, failure := "", ""
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var ev struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			SessionID string `json:"session_id"`
			Error     string `json:"error"`
			Result    string `json:"result"`
			IsError   bool   `json:"is_error"`
			Event     struct {
				Type  string `json:"type"`
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"delta"`
			} `json:"event"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		if sid, ok := ctx.Value(aiSessionKey{}).(*string); ok && ev.SessionID != "" {
			*sid = ev.SessionID
		}
		switch ev.Type {
		case "stream_event":
			if ev.Event.Type == "content_block_delta" && ev.Event.Delta.Type == "text_delta" {
				text.WriteString(ev.Event.Delta.Text)
				onDelta(ev.Event.Delta.Text)
			}
		case "assistant":
			if ev.Error != "" {
				failure = ev.Error
			}
		case "result":
			final = ev.Result
			if ev.IsError && failure == "" {
				failure = ev.Result
			}
		}
	}
	werr := cmd.Wait()
	if ctx.Err() != nil {
		return text.String(), errors.New("CANCELED")
	}
	if failure != "" {
		if strings.Contains(failure, "authentication") || strings.Contains(final, "401") || strings.Contains(final, "/login") {
			return "", errors.New("AI_AUTH")
		}
		return "", errors.New(firstLine(final, failure))
	}
	if final == "" {
		final = text.String()
	}
	if final == "" && werr != nil {
		return "", errors.New(firstLine(strings.TrimSpace(stderr.String()), werr.Error()))
	}
	return final, nil
}

func firstLine(s, fallback string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// startAI runs job in the background and reports through ai:delta/ai:done events.
func (a *App) startAI(reqID string, timeout time.Duration, job func(ctx context.Context, delta func(string)) (string, error)) {
	var sid string
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), aiSessionKey{}, &sid), timeout)
	aiJobs.Store(reqID, cancel)
	go func() {
		defer func() {
			aiJobs.Delete(reqID)
			cancel()
		}()
		text, err := job(ctx, func(d string) { a.emit("ai:delta:"+reqID, d) })
		res := AIResult{Text: text, Session: sid, Provider: a.aiProvider()}
		if err != nil {
			res.Error = err.Error()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				res.Error = "timeout"
			}
		}
		a.emit("ai:done:"+reqID, res)
	}()
}

// AIAsk answers a question about the terminal (ask) or a selection (explain).
func (a *App) AIAsk(reqID string, req AIRequest) {
	a.startAI(reqID, 3*time.Minute, func(ctx context.Context, delta func(string)) (string, error) {
		// The panel always sends the recent history; a resumed CLI session
		// already has it, so it only gets the new question.
		system, full := aiSystem(req.Kind), aiPrompt(req)
		bare := req
		bare.History = nil
		short := aiPrompt(bare)
		if a.aiProvider() == "codex" {
			return a.askCodex(ctx, req, system, full, short, delta)
		}
		if req.Conversation == "" {
			return a.runClaude(ctx, system, full, delta)
		}
		prompt := full
		if req.Resume {
			prompt = short
		}
		out, err := a.runClaude(context.WithValue(ctx, aiConvKey{}, aiConv{req.Conversation, req.Resume}), system, prompt, delta)
		switch {
		case err != nil && req.Resume && strings.Contains(err.Error(), "No conversation found"):
			// The CLI lost the session (cleaned up): start it again under the same id.
			out, err = a.runClaude(context.WithValue(ctx, aiConvKey{}, aiConv{req.Conversation, false}), system, full, delta)
		case err != nil && !req.Resume && strings.Contains(err.Error(), "already in use"):
			// An earlier question started the session but failed before reporting it.
			out, err = a.runClaude(context.WithValue(ctx, aiConvKey{}, aiConv{req.Conversation, true}), system, short, delta)
		}
		return out, err
	})
}

func (a *App) AICancel(reqID string) {
	if c, ok := aiJobs.Load(reqID); ok {
		c.(context.CancelFunc)()
	}
}

const maxSummaryInput = 180 << 10

// logForAI keeps the start and the end of a long log.
func logForAI(text string) string {
	if len(text) <= maxSummaryInput {
		return text
	}
	head := text[:maxSummaryInput/3]
	tail := text[len(text)-maxSummaryInput*2/3:]
	return head + fmt.Sprintf("\n\n[... %d bytes omitted ...]\n\n", len(text)-len(head)-len(tail)) + tail
}

// AISummarizeLog writes a work report for a saved log and keeps it next to
// the log as <name>.summary.md.
func (a *App) AISummarizeLog(reqID, rel string) {
	a.startAI(reqID, 5*time.Minute, func(ctx context.Context, delta func(string)) (string, error) {
		p, err := a.logAbs(rel)
		if err != nil {
			return "", err
		}
		a.flushLog(p)
		text, _, err := readTail(p, 16<<20)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(text) == "" {
			return "", errors.New(T("ai.emptyLog"))
		}
		prompt := "Session log (" + filepath.ToSlash(rel) + "):\n<log>\n" + logForAI(text) + "\n</log>\n\nWrite the work report."
		out, err := a.runAI(ctx, aiSystem("summary"), prompt, delta)
		if err == nil && strings.TrimSpace(out) != "" {
			_ = os.WriteFile(summaryPath(p), []byte(out), 0o644)
		}
		return out, err
	})
}

// AISummarizeText reports on a tab that isn't being logged (its scrollback).
func (a *App) AISummarizeText(reqID, name, text string) {
	a.startAI(reqID, 5*time.Minute, func(ctx context.Context, delta func(string)) (string, error) {
		if strings.TrimSpace(text) == "" {
			return "", errors.New(T("ai.emptyLog"))
		}
		prompt := "Terminal scrollback of " + name + ":\n<log>\n" + logForAI(text) + "\n</log>\n\nWrite the work report."
		return a.runAI(ctx, aiSystem("summary"), prompt, delta)
	})
}
