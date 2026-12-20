package vpn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// OpenConnectConfig holds configuration for starting an OpenConnect VPN session.
type OpenConnectConfig struct {
	BinaryPath        string   `json:"binary_path"`
	Server            string   `json:"server"`
	Port              int      `json:"port"`
	Username          string   `json:"username"`
	Password          string   `json:"-"` // Never logged or exposed in JSON/CLI
	Protocol          string   `json:"protocol"`
	Script            string   `json:"script"`
	InterfaceName     string   `json:"interface_name,omitempty"`
	PhysicalGateway   string   `json:"physical_gateway,omitempty"`
	CamouflageSecret  string   `json:"camouflage_secret,omitempty"`
	ConnectURL        string   `json:"connect_url,omitempty"`
	Group             string   `json:"group,omitempty"`
	NoDTLS            bool     `json:"no_dtls,omitempty"`
	WSBypass          bool     `json:"ws_bypass,omitempty"`
	WSURL             string   `json:"ws_url,omitempty"`
	WSAuthSecret      string   `json:"-"` // Never logged or exposed in JSON/CLI
	WSMode            string   `json:"ws_mode,omitempty"`
	WSPingIntervalSec int      `json:"ws_ping_interval_sec,omitempty"`
	ExtraArgs         []string `json:"extra_args,omitempty"`
}

// OpenConnectSupervisor manages the OpenConnect process lifecycle.
type OpenConnectSupervisor struct {
	binaryPath       string
	jobObject        *JobObject
	listeners        []EventListener
	mu               sync.Mutex
	cmd              *exec.Cmd
	stdinPipe        io.WriteCloser
	state            State
	exitCh           chan struct{}
	startMu          sync.Mutex
	stopCh           chan struct{}
	worker, rejected bool
	readySince       time.Time
	retryDelays      []time.Duration
	cmdFactory       func(ctx context.Context, name string, args ...string) *exec.Cmd
}

// isWorkerBinary checks if the binary is the pure-Go openconnect-worker.
func isWorkerBinary(binPath string) bool {
	base := strings.ToLower(filepath.Base(binPath))
	return strings.Contains(base, "worker") || (!strings.HasPrefix(base, "openconnect.") && base != "openconnect")
}

// resolveDefaultBinary searches for openconnect-worker.exe first, falling back to openconnect.exe.
func resolveDefaultBinary() string {
	candidates := []string{
		"openconnect-worker.exe",
		"openconnect-worker",
		"bin/openconnect-worker.exe",
		"bin/windows/openconnect-worker.exe",
		"openconnect.exe",
		"openconnect",
	}
	for _, c := range candidates {
		if path, err := exec.LookPath(c); err == nil {
			return path
		}
		if _, err := os.Stat(c); err == nil {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	return "openconnect-worker.exe"
}

// NewOpenConnectSupervisor creates a new OpenConnect supervisor.
func NewOpenConnectSupervisor(binaryPath string, job *JobObject) *OpenConnectSupervisor {
	if binaryPath == "" {
		binaryPath = resolveDefaultBinary()
	}
	return &OpenConnectSupervisor{
		binaryPath:  binaryPath,
		jobObject:   job,
		state:       StateDisconnected,
		cmdFactory:  exec.CommandContext,
		retryDelays: []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second},
	}
}

// SetCmdFactory allows mocking subprocess execution for unit tests.
func (s *OpenConnectSupervisor) SetCmdFactory(fn func(ctx context.Context, name string, args ...string) *exec.Cmd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cmdFactory = fn
}

// AddListener registers an event listener.
func (s *OpenConnectSupervisor) AddListener(l EventListener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listeners = append(s.listeners, l)
}

// State returns the current connection state.
func (s *OpenConnectSupervisor) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// IsRunning returns true if the daemon process is active.
func (s *OpenConnectSupervisor) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCh != nil
}

// PID returns the current process ID if running, or 0.
func (s *OpenConnectSupervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		return s.cmd.Process.Pid
	}
	return 0
}

func (s *OpenConnectSupervisor) emit(state State, message, channel string, details map[string]interface{}) {
	s.mu.Lock()
	if channel == "diag" || state == "" {
		state = s.state
	} else if s.exitCh != nil && s.stopCh == nil && state != StateDisconnected {
		state = StateDisconnecting
	} else if s.state == StateRecovering && channel != "sys" && state != StateConnected && !s.rejected {
		state = StateRecovering
	}
	s.state = state
	listeners := make([]EventListener, len(s.listeners))
	copy(listeners, s.listeners)
	s.mu.Unlock()

	ev := Event{
		State:     state,
		Message:   message,
		Channel:   channel,
		Timestamp: time.Now(),
		Details:   details,
	}

	for _, l := range listeners {
		l(ev)
	}
}

// Start launches openconnect-worker (or openconnect fallback) with credentials passed via stdin pipe.
// The stdin pipe is kept open during tunnel lifetime to enable graceful CSTP BYE termination upon closure.
func (s *OpenConnectSupervisor) Start(ctx context.Context, cfg OpenConnectConfig) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if err := s.Stop(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop, done := make(chan struct{}), make(chan struct{})
	s.mu.Lock()
	s.stopCh, s.exitCh = stop, done
	s.mu.Unlock()
	if err := s.launch(cfg, stop, done, 0); err != nil {
		s.finish(done)
		return err
	}
	return nil
}

func (s *OpenConnectSupervisor) launch(cfg OpenConnectConfig, stop, done chan struct{}, attempt int) error {
	s.mu.Lock()
	if s.stopCh != stop {
		s.mu.Unlock()
		return context.Canceled
	}

	server := strings.TrimSpace(cfg.Server)
	if server == "" {
		s.mu.Unlock()
		return errors.New("server address is required")
	}

	bin := cfg.BinaryPath
	if bin == "" {
		bin = s.binaryPath
	}
	if bin == "" {
		bin = resolveDefaultBinary()
	}

	// Build target URL
	port := cfg.Port
	if port <= 0 {
		port = 443
	}

	targetURL := server
	if !strings.HasPrefix(targetURL, "https://") && !strings.HasPrefix(targetURL, "http://") {
		if port != 443 {
			targetURL = fmt.Sprintf("https://%s:%d", server, port)
		} else {
			targetURL = fmt.Sprintf("https://%s", server)
		}
	}

	if cfg.CamouflageSecret != "" {
		camo := strings.TrimLeft(cfg.CamouflageSecret, "/?")
		if !strings.Contains(targetURL, "?") {
			targetURL = fmt.Sprintf("%s/?%s", strings.TrimRight(targetURL, "/"), camo)
		}
	}

	// Prepare arguments according to worker vs legacy binary
	isWorker := isWorkerBinary(bin)
	var args []string
	if isWorker {
		args = []string{
			"--stdin-control",
			"--passwd-on-stdin",
		}

		if cfg.Username != "" {
			args = append(args, "--user", cfg.Username)
		}

		if cfg.Group != "" {
			args = append(args, "--authgroup", cfg.Group)
		}

		if cfg.InterfaceName != "" {
			args = append(args, "--interface", cfg.InterfaceName)
		}

		if cfg.NoDTLS || cfg.WSBypass {
			args = append(args, "--no-dtls")
		}

		if cfg.WSBypass && cfg.WSURL != "" {
			args = append(args, "--ws-bypass", "--ws-url", cfg.WSURL)
			if cfg.WSMode != "" {
				args = append(args, "--ws-mode", cfg.WSMode)
			}
			if cfg.WSPingIntervalSec > 0 {
				args = append(args, "--ws-ping-interval", fmt.Sprintf("%d", cfg.WSPingIntervalSec))
			}
		}

		if len(cfg.ExtraArgs) > 0 {
			args = append(args, cfg.ExtraArgs...)
		}

		args = append(args, targetURL)
	} else {
		// Legacy openconnect.exe fallback
		args = []string{
			"--non-inter",
			"--passwd-on-stdin",
			"-v",
		}

		proto := strings.ToLower(strings.TrimSpace(cfg.Protocol))
		if proto != "" && proto != "anyconnect" {
			args = append(args, "--protocol", proto)
		}

		if cfg.Username != "" {
			args = append(args, "--user", cfg.Username)
		}

		if cfg.Group != "" {
			args = append(args, "--authgroup", cfg.Group)
		}

		if cfg.InterfaceName != "" {
			args = append(args, "--interface", cfg.InterfaceName)
		}

		if cfg.Script != "" {
			scriptArg := strings.Trim(strings.TrimSpace(cfg.Script), `"`)
			args = append(args, "--script", scriptArg)
		}

		if len(cfg.ExtraArgs) > 0 {
			args = append(args, cfg.ExtraArgs...)
		}

		args = append(args, targetURL)
	}

	cmd := s.cmdFactory(context.Background(), bin, args...)
	configureOpenConnectProcAttr(cmd)

	binDir := filepath.Dir(bin)
	cmd.Dir = binDir

	// Ensure binary's directory is in PATH for dependencies
	env := os.Environ()
	pathUpdated := false
	for i, e := range env {
		if strings.HasPrefix(strings.ToUpper(e), "PATH=") {
			env[i] = fmt.Sprintf("PATH=%s;%s", binDir, e[5:])
			pathUpdated = true
			break
		}
	}
	if !pathUpdated {
		env = append(env, fmt.Sprintf("PATH=%s", binDir))
	}
	if cfg.PhysicalGateway != "" {
		env = append(env, fmt.Sprintf("PHYSICAL_GW=%s", cfg.PhysicalGateway))
	}
	if cfg.WSBypass && cfg.WSAuthSecret != "" {
		env = append(env, fmt.Sprintf("BOBR_WS_AUTH_SECRET=%s", cfg.WSAuthSecret))
	}
	if isWorker && attempt > 0 {
		env = append(env, "BOBR_VERIFY_RECOVERY=1")
	}
	cmd.Env = env

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("failed to open stdin pipe: %w", err)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		s.mu.Unlock()
		_ = stdinPipe.Close()
		return fmt.Errorf("failed to open stdout pipe: %w", err)
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		s.mu.Unlock()
		_ = stdinPipe.Close()
		return fmt.Errorf("failed to open stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		s.mu.Unlock()
		_ = stdinPipe.Close()
		return fmt.Errorf("failed to start openconnect (%s): %w", bin, err)
	}

	s.cmd = cmd
	s.stdinPipe = stdinPipe
	s.worker, s.rejected = isWorker, false
	s.readySince = time.Time{}
	pid := cmd.Process.Pid
	s.mu.Unlock()

	// Assign to JobObject to ensure zero process leak
	if s.jobObject != nil {
		_ = s.jobObject.AssignProcessPID(pid)
	}

	// Write password to stdin pipe and KEEP PIPE OPEN!
	// Closing s.stdinPipe in Stop() signals graceful termination (CSTP BYE packet).
	if cfg.Password != "" {
		_, _ = io.WriteString(stdinPipe, cfg.Password+"\n")
	} else {
		_, _ = io.WriteString(stdinPipe, "\n")
	}

	endpoint := safeEndpoint(targetURL)
	state := StateConnecting
	if attempt > 0 {
		state = StateRecovering
	}
	s.emit(state, fmt.Sprintf("OpenConnect started (PID: %d, server: %s)", pid, endpoint), "sys", map[string]interface{}{
		"pid":      pid,
		"server":   endpoint,
		"protocol": cfg.Protocol,
	})

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		s.scanPipe(stdoutPipe, "stdout")
	}()

	go func() {
		defer wg.Done()
		s.scanPipe(stderrPipe, "stderr")
	}()

	go func() {
		wg.Wait()
		_ = cmd.Wait()

		s.mu.Lock()
		if s.stdinPipe != nil {
			_ = s.stdinPipe.Close()
			s.stdinPipe = nil
		}
		s.cmd = nil
		ready, rejected := s.readySince, s.rejected
		s.mu.Unlock()
		code := cmd.ProcessState.ExitCode()
		if !ready.IsZero() && time.Since(ready) >= time.Minute {
			attempt = 0
		}
		// 75 is reserved for a lost, established worker session. Only retry
		// startup failures when already recovering, never an explicit BYE.
		if isWorker && !rejected && code != 77 && (code == 75 || (attempt > 0 && code != 0 && ready.IsZero())) {
			for attempt < len(s.retryDelays) {
				delay := s.retryDelays[attempt]
				attempt++
				s.emit(StateRecovering, fmt.Sprintf("Восстановление соединения: попытка %d/%d через %s", attempt, len(s.retryDelays), delay), "sys", nil)
				select {
				case <-stop:
					s.finish(done)
					return
				case <-time.After(delay):
				}
				if err := s.launch(cfg, stop, done, attempt); err == nil {
					return
				} else if errors.Is(err, context.Canceled) {
					break
				}
			}
		}
		s.finish(done)
	}()

	return nil
}

func (s *OpenConnectSupervisor) finish(done chan struct{}) {
	s.emit(StateDisconnected, "OpenConnect process terminated", "sys", nil)
	s.mu.Lock()
	s.exitCh, s.stopCh = nil, nil
	close(done)
	s.mu.Unlock()
}

var logURL = regexp.MustCompile(`(?i)(?:https?|wss?)://[^\s]+`)

func safeEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[hidden]"
	}
	return u.Scheme + "://" + u.Host
}

func (s *OpenConnectSupervisor) scanPipe(r io.Reader, channel string) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		s.ParseLine(line, channel)
	}
}

// ParseLine inspects stdout/stderr lines and emits state events.
func (s *OpenConnectSupervisor) ParseLine(line, channel string) {
	line = logURL.ReplaceAllStringFunc(line, safeEndpoint)
	lower := strings.ToLower(line)
	for _, key := range []string{"sessiontoken:", "set-cookie:", "cookie:", "<session-token>", "<password>"} {
		if strings.Contains(lower, key) {
			return
		}
	}
	if strings.Contains(lower, "[wsshim]") {
		s.emit("", line, "diag", map[string]interface{}{"diagnostic": true})
		return
	}
	s.mu.Lock()
	worker := s.worker
	ready := !s.readySince.IsZero()
	for _, marker := range []string{"authentication failed", "invalid credentials", "certificate validation failed", "x509:", "http 403", "http 401", "401 unauthorized", "403 forbidden", "auth error 40", "available user groups are:"} {
		if strings.Contains(lower, marker) {
			s.rejected = true
			break
		}
	}
	s.mu.Unlock()

	switch {
	case strings.Contains(lower, "[health] checking"):
		s.emit(StateChecking, line, channel, nil)
		return
	case strings.Contains(lower, "[health] restored"):
		if worker && !ready {
			s.emit("", line, "diag", nil)
			return
		}
		s.emit(StateConnected, line, channel, nil)
		return
	case strings.Contains(lower, "[health] stalled:"):
		s.emit(StateRecovering, line, channel, nil)
		return
	case strings.Contains(lower, "[health]"):
		s.emit("", line, "diag", nil)
		return
	case strings.Contains(lower, "tunnel interface closed"):
		s.emit(StateDisconnecting, line, channel, nil)
		return
	case strings.Contains(lower, "[openconnect-worker] cstp tunnel established and ready"):
		s.mu.Lock()
		s.readySince = time.Now()
		s.mu.Unlock()
		s.emit(StateConnected, line, channel, nil)
		return
	}

	// Connected states
	connectedKeywords := []string{
		"established dtls connection",
		"esp session established",
		"connected as",
		"configured as",
		"session established",
		"dtls-negotiation: done",
		"cstp tunnel established",
	}

	for _, kw := range connectedKeywords {
		if !worker && strings.Contains(lower, kw) {
			s.emit(StateConnected, line, channel, map[string]interface{}{"keyword": kw})
			return
		}
	}

	// Disconnecting / Graceful termination states
	disconnectingKeywords := []string{
		"user cancelled",
		"user detached",
		"logout of session completed",
		"session terminated",
		"bye packet",
	}

	for _, kw := range disconnectingKeywords {
		if strings.Contains(lower, kw) {
			s.emit(StateDisconnecting, line, channel, map[string]interface{}{"keyword": kw})
			return
		}
	}

	// Connecting states
	connectingKeywords := []string{
		"attempting to connect",
		"connected to https",
		"got http response",
		"post https://",
	}

	for _, kw := range connectingKeywords {
		if strings.Contains(lower, kw) {
			s.emit(StateConnecting, line, channel, map[string]interface{}{"keyword": kw})
			return
		}
	}

	// Error states
	errorKeywords := []string{
		"authentication failed",
		"failed to connect",
		"certificate validation failed",
		"ssl connection failure",
		"unknown host",
	}

	for _, kw := range errorKeywords {
		if strings.Contains(lower, kw) {
			s.emit(StateError, line, channel, map[string]interface{}{"keyword": kw})
			return
		}
	}

	// General log forwarding
	s.emit("", line, channel, nil)
}

// Stop gracefully terminates OpenConnect by closing the standard input pipe.
// The pure-Go worker intercepts EOF on stdin, sends AnyConnect CSTP BYE packet
// to the server, resets network routes, closes Wintun and exits in ~100-300ms.
func (s *OpenConnectSupervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	cmd := s.cmd
	stdinPipe := s.stdinPipe
	exitCh := s.exitCh
	if exitCh == nil {
		s.mu.Unlock()
		return nil
	}
	if s.stopCh != nil {
		close(s.stopCh)
		s.stopCh = nil
	}
	if cmd == nil {
		s.mu.Unlock()
		select {
		case <-exitCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	pid := cmd.Process.Pid

	// 1. Close stdin pipe to signal graceful shutdown (worker sends AnyConnect CSTP BYE packet)
	if stdinPipe != nil {
		_ = stdinPipe.Close()
		s.stdinPipe = nil
	}
	s.mu.Unlock()

	s.emit(StateDisconnecting, fmt.Sprintf("Stopping OpenConnect session (PID: %d)...", pid), "sys", map[string]interface{}{"pid": pid})

	// 2. Wait up to 3.5s for graceful exit to allow sending BYE packet
	select {
	case <-exitCh:
		return nil
	case <-time.After(3500 * time.Millisecond):
	case <-ctx.Done():
	}

	// 3. Fallback to SIGKILL if still running
	s.mu.Lock()
	if s.cmd == cmd {
		_ = cmd.Process.Kill()
	}
	s.mu.Unlock()

	// 4. Wait for exitCh to close after Kill
	select {
	case <-exitCh:
		return nil
	case <-time.After(1000 * time.Millisecond):
		return errors.New("OpenConnect has not exited")
	}
}
