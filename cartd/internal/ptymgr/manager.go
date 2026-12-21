package ptymgr

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"

	"github.com/creack/pty"
)

// Kind enumerates the strictly workflow-scoped interactive PTY session types allowed in cartd.
type Kind string

const (
	KindPlanning        Kind = "planning"
	KindAnalysis        Kind = "analysis"
	KindVendorLogin     Kind = "vendor_login"
	KindPausedNodeShell Kind = "paused_node_shell"
	KindADRPropose      Kind = "adr_propose"
)

// DefaultReplayBytes is the per-session bounded raw output ring-buffer size (256 KB).
const DefaultReplayBytes = 256 * 1024

// StartPTYRequest configures a new workflow-scoped PTY session.
type StartPTYRequest struct {
	Kind    Kind
	Command []string
	Dir     string
	Env     []string
	Rows    uint16
	Cols    uint16
	RunID   string
	NodeID  string
	Harness string
	// OnExit is an optional cleanup hook executed at most once when the session
	// process exits or when Manager.CloseAll terminates active sessions.
	OnExit func()
}

// SessionInfo exposes read-only metadata for a PTY session.
type SessionInfo struct {
	ID      string
	Kind    Kind
	Dir     string
	RunID   string
	NodeID  string
	Harness string
}

type session struct {
	info SessionInfo
	cmd  *exec.Cmd
	ptmx *os.File

	onExit     func()
	onExitOnce sync.Once

	mu        sync.Mutex
	closed    bool
	replay    []byte
	maxReplay int
	subs      map[int]chan []byte
	nextSubID int
	done      chan struct{}
	exitCode  int
	exitErr   error
}

// Manager owns all active workflow-scoped OS PTYs inside cartd.
type Manager struct {
	maxReplay int
	mu        sync.Mutex
	sessions  map[string]*session
}

// NewManager creates a Manager with a per-session replay ring-buffer capped at maxReplayBytes.
func NewManager(maxReplayBytes int) *Manager {
	if maxReplayBytes <= 0 {
		maxReplayBytes = DefaultReplayBytes
	}
	return &Manager{
		maxReplay: maxReplayBytes,
		sessions:  make(map[string]*session),
	}
}

// StartSession launches a workflow-scoped OS PTY and begins buffering output immediately.
func (m *Manager) StartSession(_ context.Context, req StartPTYRequest) (string, error) {
	switch req.Kind {
	case KindPlanning, KindAnalysis, KindVendorLogin, KindPausedNodeShell, KindADRPropose:
	default:
		return "", fmt.Errorf("unsupported PTY kind %q (only planning, analysis, vendor_login, paused_node_shell, adr_propose allowed)", req.Kind)
	}
	if len(req.Command) == 0 {
		return "", fmt.Errorf("PTY command is empty")
	}
	rows, cols := req.Rows, req.Cols
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}

	cmd := exec.Command(req.Command[0], req.Command[1:]...)
	if req.Dir != "" {
		cmd.Dir = req.Dir
	}
	if len(req.Env) > 0 {
		cmd.Env = req.Env
	} else {
		cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	}

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: rows, Cols: cols})
	if err != nil {
		return "", fmt.Errorf("start PTY %q: %w", req.Command[0], err)
	}

	id := newSessionID()
	s := &session{
		info: SessionInfo{
			ID:      id,
			Kind:    req.Kind,
			Dir:     req.Dir,
			RunID:   req.RunID,
			NodeID:  req.NodeID,
			Harness: req.Harness,
		},
		cmd:       cmd,
		ptmx:      ptmx,
		onExit:    req.OnExit,
		maxReplay: m.maxReplay,
		subs:      make(map[int]chan []byte),
		done:      make(chan struct{}),
	}

	m.mu.Lock()
	m.sessions[id] = s
	m.mu.Unlock()

	go s.pump()
	return id, nil
}

func (s *session) pump() {
	buf := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			s.appendAndBroadcast(chunk)
		}
		if err != nil {
			break
		}
	}

	waitErr := s.cmd.Wait()
	code := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitCode()
			waitErr = nil
		}
	}
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		_ = s.ptmx.Close()
	}
	s.mu.Unlock()

	s.runOnExit()

	s.mu.Lock()
	s.exitCode = code
	s.exitErr = waitErr
	for id, ch := range s.subs {
		close(ch)
		delete(s.subs, id)
	}
	close(s.done)
	s.mu.Unlock()
}

func (s *session) runOnExit() {
	if s.onExit == nil {
		return
	}
	s.onExitOnce.Do(s.onExit)
}

func (s *session) appendAndBroadcast(chunk []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.replay = append(s.replay, chunk...)
	if len(s.replay) > s.maxReplay {
		s.replay = append([]byte(nil), s.replay[len(s.replay)-s.maxReplay:]...)
	}
	for _, ch := range s.subs {
		select {
		case ch <- chunk:
		default:
			// Drop slow subscriber frame rather than blocking the PTY reader.
		}
	}
}

// GetInfo returns metadata for sessionID.
func (m *Manager) GetInfo(sessionID string) (SessionInfo, error) {
	s, err := m.get(sessionID)
	if err != nil {
		return SessionInfo{}, err
	}
	return s.info, nil
}

// Attach returns a copy of the bounded replay buffer and a live output channel for sessionID.
func (m *Manager) Attach(sessionID string) (replay []byte, live <-chan []byte, detach func(), err error) {
	s, err := m.get(sessionID)
	if err != nil {
		return nil, nil, nil, err
	}

	s.mu.Lock()
	replay = append([]byte(nil), s.replay...)
	ch := make(chan []byte, 128)
	select {
	case <-s.done:
		close(ch)
		s.mu.Unlock()
		return replay, ch, func() {}, nil
	default:
	}
	subID := s.nextSubID
	s.nextSubID++
	s.subs[subID] = ch
	s.mu.Unlock()

	var once sync.Once
	detach = func() {
		once.Do(func() {
			s.mu.Lock()
			if c, ok := s.subs[subID]; ok {
				delete(s.subs, subID)
				close(c)
			}
			s.mu.Unlock()
		})
	}
	return replay, ch, detach, nil
}

// WriteInput delivers raw keyboard bytes to the PTY master.
func (m *Manager) WriteInput(sessionID string, data []byte) error {
	s, err := m.get(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("PTY session %q is closed", sessionID)
	}
	_, err = s.ptmx.Write(data)
	return err
}

// Resize updates the PTY window dimensions (delivering SIGWINCH to the child process).
func (m *Manager) Resize(sessionID string, rows, cols uint16) error {
	s, err := m.get(sessionID)
	if err != nil {
		return err
	}
	if rows == 0 || cols == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return pty.Setsize(s.ptmx, &pty.Winsize{Rows: rows, Cols: cols})
}

// Wait blocks until the PTY process exits and returns its exit code.
func (m *Manager) Wait(sessionID string) (int, error) {
	s, err := m.get(sessionID)
	if err != nil {
		return -1, err
	}
	<-s.done
	return s.exitCode, s.exitErr
}

// Done returns a channel closed when sessionID exits.
func (m *Manager) Done(sessionID string) (<-chan struct{}, error) {
	s, err := m.get(sessionID)
	if err != nil {
		return nil, err
	}
	return s.done, nil
}

// CloseAll terminates all active PTY sessions cleanly during daemon shutdown.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()
	for _, s := range list {
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		s.mu.Lock()
		if !s.closed {
			s.closed = true
			_ = s.ptmx.Close()
		}
		s.mu.Unlock()
	}
	for _, s := range list {
		s.runOnExit()
	}
}

func (m *Manager) get(sessionID string) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("unknown PTY session %q", sessionID)
	}
	return s, nil
}

func newSessionID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "pty-" + hex.EncodeToString(b[:])
}
