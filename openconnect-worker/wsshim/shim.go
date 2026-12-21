package wsshim

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	ModeYcApigw        = "yc-apigw"
	ModeRawWS          = "ws-rfc6455"
	MaxYcEnvelopeBytes = 32768
	// 22,528 bytes expand to 30,040 bytes before JSON framing.
	MaxRawChunkSize           = 22528
	DefaultPingInterval       = 35 * time.Second
	DefaultReconnectGrace     = time.Minute
	DefaultClientRotateAfter  = 52 * time.Minute
	DefaultCoalesceWindow     = 5 * time.Millisecond
	DefaultMinWriteGap        = 8 * time.Millisecond
	DefaultMaxRxReorderChunks = 128
	DefaultMaxRxReorderBytes  = 512 * 1024
	DefaultMaxRxLookahead     = 512 * 1024
	defaultRxLimit            = DefaultMaxRxReorderBytes // exceeds the bridge's 384 KiB unacknowledged window
	defaultAckDelay           = 50 * time.Millisecond
	defaultAckThreshold       = 64 * 1024
)

type Envelope struct {
	Type string `json:"t"`
	SID  string `json:"sid"`
	Seq  uint64 `json:"seq"`
	Ack  uint64 `json:"ack"`
	Data string `json:"d,omitempty"`
	Code int    `json:"code,omitempty"`
	SR   int    `json:"sr,omitempty"`
}

type Config struct {
	WSURL                       string
	AuthSecret                  string
	Mode                        string
	PingInterval                time.Duration
	ReconnectGrace              time.Duration
	RotateAfter                 time.Duration
	ResolvedIP                  string
	ExtraIPs                    []string
	CheckRoute                  func(ip string) error
	ProtectFn                   func(socketFd int) bool
	InsecureSkipVerify          bool
	TLSConfig                   *tls.Config
	LogFn                       func(level string, msg string)
	gapTimeout, progressTimeout time.Duration
	txLimit                     int
	timing                      *transportTiming // local comparison tests; nil selects shipped defaults
}

type transportTiming struct {
	coalesce, writeGap, ackDelay time.Duration
	ackThreshold                 uint64
}

func (c Config) timings() transportTiming {
	if c.timing != nil {
		return *c.timing
	}
	return transportTiming{DefaultCoalesceWindow, DefaultMinWriteGap, defaultAckDelay, defaultAckThreshold}
}

// Shim hosts the loopback listener shared by authentication and CSTP.
type Shim struct {
	cfg                             Config
	baseURL                         *url.URL
	listener                        net.Listener
	ctx                             context.Context
	cancel                          context.CancelFunc
	resolvedIP                      atomic.Value
	mu                              sync.Mutex
	sessions                        map[string]*wsSession
	terminal                        map[string]bool
	wg                              sync.WaitGroup
	lastErr, closeReason, lastStats atomic.Value
	startupTrace                    atomic.Pointer[startupTrace]
}

func Start(parentCtx context.Context, cfg Config) (*Shim, error) {
	baseURL, err := NormalizeWSURL(cfg.WSURL)
	if err != nil {
		return nil, err
	}
	if cfg.AuthSecret == "" {
		return nil, errors.New("ws auth_secret is empty")
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeYcApigw
	}
	if cfg.Mode != ModeYcApigw && cfg.Mode != ModeRawWS {
		return nil, fmt.Errorf("unsupported ws shim mode: %q", cfg.Mode)
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = DefaultPingInterval
	}
	if cfg.ReconnectGrace <= 0 {
		cfg.ReconnectGrace = DefaultReconnectGrace
	}
	if cfg.RotateAfter <= 0 {
		cfg.RotateAfter = DefaultClientRotateAfter
	}
	if cfg.gapTimeout <= 0 {
		cfg.gapTimeout = 1500 * time.Millisecond
	}
	if cfg.progressTimeout <= 0 {
		cfg.progressTimeout = 5 * time.Second
	}
	if cfg.txLimit <= 0 {
		cfg.txLimit = 512 * 1024 // bridge RX lookahead
	}
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) { setReuseAddr(fd) })
	}}
	ln, err := lc.Listen(parentCtx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to bind local ws shim listener: %w", err)
	}
	ctx, cancel := context.WithCancel(parentCtx)
	s := &Shim{cfg: cfg, baseURL: baseURL, listener: ln, ctx: ctx, cancel: cancel,
		sessions: make(map[string]*wsSession), terminal: make(map[string]bool)}
	s.UpdateResolvedIP(cfg.ResolvedIP)
	s.log("INFO", fmt.Sprintf("WS shim listening on %s (target=%s, mode=%s, ping=%ds)",
		ln.Addr(), RedactURL(baseURL), cfg.Mode, int(cfg.PingInterval.Seconds())))
	s.wg.Add(1)
	go s.acceptLoop()
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	return s, nil
}

func (s *Shim) Addr() string               { return s.listener.Addr().String() }
func (s *Shim) Port() int                  { return s.listener.Addr().(*net.TCPAddr).Port }
func (s *Shim) UpdateResolvedIP(ip string) { s.resolvedIP.Store(ip) }
func (s *Shim) LastError() string          { v, _ := s.lastErr.Load().(string); return v }
func (s *Shim) CloseReason() string        { v, _ := s.closeReason.Load().(string); return v }
func (s *Shim) LastStats() string          { v, _ := s.lastStats.Load().(string); return v }

func (s *Shim) Reconnecting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		if sess.reconnecting.Load() {
			return true
		}
	}
	return false
}

// ReconnectingFor isolates the established tunnel from auxiliary auth sockets.
func (s *Shim) ReconnectingFor(local string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[local]
	return sess != nil && sess.reconnecting.Load()
}

// Terminal reports an auth, certificate or protocol refusal. Before the
// inner TLS handshake returns there may be no local address available yet.
func (s *Shim) Terminal(local string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminal[local] || local == "" && len(s.terminal) != 0
}

func (s *Shim) Close() error {
	s.cancel()
	_ = s.listener.Close()
	s.wg.Wait()
	return nil
}

func (s *Shim) log(level, msg string) {
	if s.cfg.LogFn != nil {
		s.cfg.LogFn(level, msg)
	}
}

func (s *Shim) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.log("WARN", "WS shim accept failed")
			continue
		}
		sid, err := GenerateSID()
		if err != nil {
			_ = conn.Close()
			continue
		}
		local := conn.RemoteAddr().String()
		sess := newWsSession(s, conn, sid)
		s.mu.Lock()
		s.sessions[local] = sess
		delete(s.terminal, local)
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			sess.run()
			s.mu.Lock()
			if s.sessions[local] == sess {
				delete(s.sessions, local)
			}
			s.mu.Unlock()
		}()
	}
}
