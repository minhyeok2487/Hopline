package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Session is a saved connection profile.
type Session struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Folder string `json:"folder"`
	Kind   string `json:"kind"` // "ssh" | "serial"

	// SSH
	Host        string `json:"host"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	KeyPath     string `json:"keyPath"`
	Legacy      bool   `json:"legacy"` // allow old kex/ciphers for network gear
	Password    string `json:"-"`      // DPAPI-encrypted, base64; never sent to the UI
	HasPassword bool   `json:"hasPassword"`

	// Serial
	ComPort  string `json:"comPort"`
	Baud     int    `json:"baud"`
	DataBits int    `json:"dataBits"`
	Parity   string `json:"parity"`   // N | E | O
	StopBits string `json:"stopBits"` // 1 | 2

	// Logon actions: after connecting, wait for each Expect text and answer with Send.
	AutoLogon  bool        `json:"autoLogon"`
	LogonCR    bool        `json:"logonCR"` // send Enter first (wakes serial consoles)
	LogonSteps []LogonStep `json:"logonSteps"`

	Log string `json:"log,omitempty"` // "" = follow the app setting, "on" = always record, "off" = never
}

// LogonStep is one expect/send pair. Hidden sends (passwords) are stored
// DPAPI-encrypted in Secret and never sent to the UI.
type LogonStep struct {
	ID        string `json:"id"`
	Expect    string `json:"expect"` // "" = send right away
	Send      string `json:"send"`   // Enter is appended
	Hide      bool   `json:"hide"`
	Secret    string `json:"secret,omitempty"`
	HasSecret bool   `json:"hasSecret"`
}

// Macro is a named list of commands sent line by line.
type Macro struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Body    string `json:"body"`
	DelayMs int    `json:"delayMs"`
	Bar     bool   `json:"bar,omitempty"`     // show as a button on the command bar
	Confirm bool   `json:"confirm,omitempty"` // ask before sending
}

type storedSession struct {
	Session
	EncPassword string `json:"encPassword,omitempty"`
}

// Settings holds app-wide options.
type Settings struct {
	MCPEnabled bool   `json:"mcpEnabled"`
	MCPPort    int    `json:"mcpPort"`
	MCPToken   string `json:"mcpToken"`
	UIPrefs    string `json:"uiPrefs,omitempty"`

	CloseToTray     *bool `json:"closeToTray,omitempty"` // nil = default (on)
	TrayNoticeShown bool  `json:"trayNoticeShown,omitempty"`

	UpdateCheck *bool  `json:"updateCheck,omitempty"` // nil = default (on)
	SkipVersion string `json:"skipVersion,omitempty"`

	TFTPRoot  string `json:"tftpRoot,omitempty"`
	TFTPPort  int    `json:"tftpPort,omitempty"`
	TFTPWrite bool   `json:"tftpWrite,omitempty"`

	LogAuto   bool   `json:"logAuto,omitempty"`   // record every session from the start
	LogDir    string `json:"logDir,omitempty"`    // "" = Documents\Hopline\logs
	LogStamps *bool  `json:"logStamps,omitempty"` // nil = default (on)

	AIModel      string `json:"aiModel,omitempty"`      // "" = Claude Code's default
	AIProvider   string `json:"aiProvider,omitempty"`   // "" = claude, or "codex"
	AICodexModel string `json:"aiCodexModel,omitempty"` // "" = Codex's default
}

type storeFile struct {
	Sessions []storedSession `json:"sessions"`
	Macros   []Macro         `json:"macros"`
	Folders  []string        `json:"folders,omitempty"` // folders that may hold no sessions
	Checks   []Check         `json:"checks,omitempty"`
	Settings Settings        `json:"settings"`
}

// Store persists sessions and macros to %APPDATA%\Hopline\data.json.
type Store struct {
	mu       sync.Mutex
	dir      string
	sessions []Session
	macros   []Macro
	folders  []string
	checks   []Check
	settings Settings
}

func appDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	dir := filepath.Join(base, "Hopline")
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

// logsDir is Documents\Hopline\logs.
func logsDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Documents", "Hopline", "logs")
}

func NewStore() *Store {
	s := &Store{dir: appDir()}
	s.load()
	return s
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) path() string { return filepath.Join(s.dir, "data.json") }

func (s *Store) load() {
	raw, err := os.ReadFile(s.path())
	if err != nil {
		return
	}
	var f storeFile
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	for _, ss := range f.Sessions {
		ss.Session.Password = ss.EncPassword
		ss.Session.HasPassword = ss.EncPassword != ""
		s.sessions = append(s.sessions, ss.Session)
	}
	s.macros = f.Macros
	s.folders = f.Folders
	s.checks = f.Checks
	s.settings = f.Settings
}

// saveLocked writes atomically; caller holds s.mu.
func (s *Store) saveLocked() error {
	f := storeFile{Macros: s.macros, Folders: s.folders, Checks: s.checks, Settings: s.settings}
	for _, ss := range s.sessions {
		f.Sessions = append(f.Sessions, storedSession{Session: ss, EncPassword: ss.Password})
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path())
}

func (s *Store) Sessions() []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Session, len(s.sessions))
	copy(out, s.sessions)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Folder != out[j].Folder {
			return out[i].Folder < out[j].Folder
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (s *Store) Get(id string) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.ID == id {
			return ss, true
		}
	}
	return Session{}, false
}

// Put inserts or updates a session. password: "" keeps the stored one when
// savePassword is true; savePassword=false clears it.
func (s *Store) Put(in Session, password string, savePassword bool) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, ss := range s.sessions {
		if in.ID != "" && ss.ID == in.ID {
			idx = i
		}
	}
	if idx >= 0 {
		s.keepFolderLocked(s.sessions[idx].Folder)
		in.Password = s.sessions[idx].Password
	} else {
		in.ID = newID()
		in.Password = ""
	}
	if !savePassword {
		in.Password = ""
	} else if password != "" {
		enc, err := protect([]byte(password))
		if err != nil {
			return Session{}, err
		}
		in.Password = base64.StdEncoding.EncodeToString(enc)
	}
	in.HasPassword = in.Password != ""
	var old []LogonStep
	if idx >= 0 {
		old = s.sessions[idx].LogonSteps
	}
	steps, err := mergeSteps(in.LogonSteps, old)
	if err != nil {
		return Session{}, err
	}
	in.LogonSteps = steps
	if idx >= 0 {
		s.sessions[idx] = in
	} else {
		s.sessions = append(s.sessions, in)
	}
	return in, s.saveLocked()
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, ss := range s.sessions {
		if ss.ID == id {
			s.keepFolderLocked(ss.Folder)
			s.sessions = append(s.sessions[:i], s.sessions[i+1:]...)
			return s.saveLocked()
		}
	}
	return errors.New("session not found")
}

// mergeSteps encrypts newly typed hidden sends and keeps the stored secret of a
// hidden step whose send was left empty (the UI never sees it).
func mergeSteps(in, old []LogonStep) ([]LogonStep, error) {
	out := make([]LogonStep, 0, len(in))
	for _, st := range in {
		if st.ID == "" {
			st.ID = newID()
		}
		if !st.Hide {
			st.Secret = ""
		} else if st.Send != "" {
			enc, err := protect([]byte(st.Send))
			if err != nil {
				return nil, err
			}
			st.Secret, st.Send = base64.StdEncoding.EncodeToString(enc), ""
		} else {
			st.Secret = ""
			for _, o := range old {
				if o.ID == st.ID {
					st.Secret = o.Secret
				}
			}
		}
		st.HasSecret = st.Secret != ""
		out = append(out, st)
	}
	return out, nil
}

// forUI drops encrypted logon secrets from a copy of the sessions.
func forUI(list []Session) []Session {
	for i := range list {
		steps := make([]LogonStep, len(list[i].LogonSteps))
		for j, st := range list[i].LogonSteps {
			st.Secret = ""
			steps[j] = st
		}
		list[i].LogonSteps = steps
	}
	return list
}

func decryptString(b64 string) (string, error) {
	enc, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", err
	}
	pw, err := unprotect(enc)
	return string(pw), err
}

// Password returns the decrypted stored password ("" if none).
func (s *Store) Password(id string) (string, error) {
	ss, ok := s.Get(id)
	if !ok || ss.Password == "" {
		return "", nil
	}
	enc, err := base64.StdEncoding.DecodeString(ss.Password)
	if err != nil {
		return "", err
	}
	pw, err := unprotect(enc)
	return string(pw), err
}

func (s *Store) Macros() []Macro {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Macro, len(s.macros))
	copy(out, s.macros)
	return out
}

func (s *Store) PutMacro(m Macro) (Macro, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ID == "" {
		m.ID = newID()
		s.macros = append(s.macros, m)
	} else {
		found := false
		for i := range s.macros {
			if s.macros[i].ID == m.ID {
				s.macros[i] = m
				found = true
			}
		}
		if !found {
			s.macros = append(s.macros, m)
		}
	}
	return m, s.saveLocked()
}

func (s *Store) DeleteMacro(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.macros {
		if m.ID == id {
			s.macros = append(s.macros[:i], s.macros[i+1:]...)
			return s.saveLocked()
		}
	}
	return nil
}

// ReorderMacros puts the macros in the given id order; unknown ids are ignored
// and macros missing from the list keep their place at the end.
func (s *Store) ReorderMacros(ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	pos := map[string]int{}
	for i, id := range ids {
		pos[id] = i
	}
	sort.SliceStable(s.macros, func(i, j int) bool {
		pi, iok := pos[s.macros[i].ID]
		pj, jok := pos[s.macros[j].ID]
		if iok != jok {
			return iok
		}
		return iok && pi < pj
	})
	return s.saveLocked()
}

func (s *Store) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

func (s *Store) PutSettings(v Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings = v
	return s.saveLocked()
}
