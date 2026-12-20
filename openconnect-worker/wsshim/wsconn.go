package wsshim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	opContinuation byte = 0x0
	opText         byte = 0x1
	opBinary       byte = 0x2
	opClose        byte = 0x8
	opPing         byte = 0x9
	opPong         byte = 0xA

	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	// MaxWSMessageSize is the hard upper bound for a reassembled incoming WebSocket message (128 KiB).
	MaxWSMessageSize = 128 * 1024
)

// HandshakeError is returned when the server rejects the WebSocket upgrade request.
type HandshakeError struct {
	StatusCode int
	Reason     string // allowlisted bridge error, never the HTTP reason phrase or body
}

func (e *HandshakeError) Error() string {
	msg := fmt.Sprintf("websocket upgrade rejected: HTTP %d", e.StatusCode)
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	return msg
}

func upgradeError(status int, body io.Reader) *HandshakeError {
	err := &HandshakeError{StatusCode: status}
	if status != 400 && status != 409 {
		return err
	}
	const limit = 1024
	b, readErr := io.ReadAll(io.LimitReader(body, limit+1))
	var reply struct {
		Error string `json:"error"`
	}
	if readErr == nil && len(b) <= limit && json.Unmarshal(b, &reply) == nil {
		if status == 400 && reply.Error == "invalid_ack" || status == 409 && reply.Error == "replay_unavailable" {
			err.Reason = reply.Error
		}
	}
	return err
}

// CloseError is returned when the peer sends an RFC 6455 close frame.
type CloseError struct {
	Code uint16
}

func (e *CloseError) Error() string {
	return fmt.Sprintf("websocket closed by peer (code=%d)", e.Code)
}

// DialOptions controls low-level TCP/TLS/RFC 6455 dialing.
type DialOptions struct {
	TargetURL          *url.URL
	RawURL             string
	ResolvedIP         string
	ProtectFn          func(socketFd int) bool
	InsecureSkipVerify bool
	TLSConfig          *tls.Config
	HandshakeTimeout   time.Duration
	MinWriteGap        time.Duration
}

type wsConn struct {
	conn        net.Conn
	br          *bufio.Reader
	wmu         sync.Mutex
	minWriteGap time.Duration
	lastWriteAt time.Time
	tlsVersion  string
	alpn        string
}

func dialWS(ctx context.Context, opts DialOptions) (*wsConn, error) {
	u := opts.TargetURL
	if u == nil {
		return nil, errors.New("target url is nil")
	}
	timeout := opts.HandshakeTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hostname := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "wss" {
			port = "443"
		} else {
			port = "80"
		}
	}

	dialer := &net.Dialer{
		Timeout: timeout,
		Control: func(network, address string, c syscall.RawConn) error {
			if opts.ProtectFn == nil {
				return nil
			}
			var protectErr error
			if err := c.Control(func(fd uintptr) {
				if !opts.ProtectFn(int(fd)) {
					protectErr = fmt.Errorf("protect_callback failed for ws socket fd %d", fd)
				}
			}); err != nil {
				return err
			}
			return protectErr
		},
	}

	var tcpConn net.Conn
	var err error
	// A fresh DNS result has no guaranteed physical /32 while Wintun is up.
	target := hostname
	if opts.ResolvedIP != "" {
		if net.ParseIP(opts.ResolvedIP) == nil {
			return nil, errors.New("invalid pinned WS address")
		}
		target = opts.ResolvedIP
	}
	tcpConn, err = dialer.DialContext(dialCtx, "tcp", net.JoinHostPort(target, port))
	if err != nil {
		return nil, fmt.Errorf("ws tcp dial to %s failed: %w", RedactURL(u), err)
	}

	// HandshakeContext does not cover the HTTP upgrade or error body read.
	stopClose := context.AfterFunc(dialCtx, func() { _ = tcpConn.Close() })
	defer stopClose()
	if tc, ok := tcpConn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	var transport net.Conn = tcpConn
	tlsVer := "plain"
	alpnProto := ""
	if u.Scheme == "wss" {
		var tlsCfg *tls.Config
		if opts.TLSConfig != nil {
			tlsCfg = opts.TLSConfig.Clone()
		} else {
			tlsCfg = &tls.Config{}
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = hostname
		}
		if opts.TLSConfig == nil {
			tlsCfg.InsecureSkipVerify = opts.InsecureSkipVerify
		}
		tlsCfg.NextProtos = []string{"http/1.1"}

		tlsConn := tls.Client(tcpConn, tlsCfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = tcpConn.Close()
			return nil, fmt.Errorf("ws tls handshake with %s failed: %w", RedactURL(u), err)
		}
		cs := tlsConn.ConnectionState()
		switch cs.Version {
		case tls.VersionTLS13:
			tlsVer = "TLSv1.3"
		case tls.VersionTLS12:
			tlsVer = "TLSv1.2"
		default:
			tlsVer = fmt.Sprintf("0x%x", cs.Version)
		}
		alpnProto = cs.NegotiatedProtocol
		transport = tlsConn
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = transport.Close()
		return nil, fmt.Errorf("failed to generate ws key: %w", err)
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	fullURL, err := url.Parse(opts.RawURL)
	if err != nil {
		_ = transport.Close()
		return nil, errors.New("invalid ws connect url")
	}
	reqURI := fullURL.RequestURI()
	hostHeader := u.Host
	if (u.Scheme == "wss" && port == "443") || (u.Scheme == "ws" && port == "80") {
		hostHeader = hostname
	}

	upgradeReq := fmt.Sprintf(
		"GET %s HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Key: %s\r\n"+
			"Sec-WebSocket-Version: 13\r\n"+
			"\r\n",
		reqURI,
		hostHeader,
		wsKey,
	)

	if dl, ok := dialCtx.Deadline(); ok {
		_ = transport.SetDeadline(dl)
	}
	if _, err := io.WriteString(transport, upgradeReq); err != nil {
		_ = transport.Close()
		return nil, fmt.Errorf("ws upgrade write failed: %w", err)
	}

	br := bufio.NewReaderSize(transport, 32*1024)
	dummyReq := &http.Request{Method: http.MethodGet, URL: u}
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		_ = transport.Close()
		return nil, errors.New("ws upgrade read failed")
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		failure := upgradeError(resp.StatusCode, resp.Body)
		_ = transport.Close()
		_ = resp.Body.Close()
		return nil, failure
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}

	expectedAccept := computeAcceptKey(wsKey)
	gotAccept := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept"))
	if gotAccept != expectedAccept {
		_ = transport.Close()
		return nil, fmt.Errorf("invalid Sec-WebSocket-Accept in upgrade response (present=%t, len=%d)", gotAccept != "", len(gotAccept))
	}

	_ = transport.SetDeadline(time.Time{})
	return &wsConn{conn: transport, br: br, minWriteGap: opts.MinWriteGap, tlsVersion: tlsVer, alpn: alpnProto}, nil
}

func computeAcceptKey(clientKey string) string {
	h := sha1.New()
	h.Write([]byte(clientKey))
	h.Write([]byte(wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// WriteFrame writes a masked RFC 6455 frame atomically in a single socket write.
func (c *wsConn) WriteFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()

	n := len(payload)
	headerLen := 2
	switch {
	case n <= 125:
		headerLen += 4
	case n <= 65535:
		headerLen += 2 + 4
	default:
		headerLen += 8 + 4
	}

	frame := make([]byte, headerLen+n)
	frame[0] = 0x80 | (opcode & 0x0F)

	off := 2
	switch {
	case n <= 125:
		frame[1] = 0x80 | byte(n)
	case n <= 65535:
		frame[1] = 0x80 | 126
		binary.BigEndian.PutUint16(frame[2:4], uint16(n))
		off = 4
	default:
		frame[1] = 0x80 | 127
		binary.BigEndian.PutUint64(frame[2:10], uint64(n))
		off = 10
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return fmt.Errorf("failed to generate ws mask key: %w", err)
	}
	copy(frame[off:off+4], mask[:])
	off += 4

	for i := 0; i < n; i++ {
		frame[off+i] = payload[i] ^ mask[i&3]
	}

	if c.minWriteGap > 0 && opcode != opClose && !c.lastWriteAt.IsZero() {
		if elapsed := time.Since(c.lastWriteAt); elapsed < c.minWriteGap {
			time.Sleep(c.minWriteGap - elapsed)
		}
	}

	writeTimeout := 15 * time.Second
	if opcode == opClose {
		writeTimeout = 500 * time.Millisecond
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.conn.Write(frame)
	if err == nil && opcode != opClose {
		c.lastWriteAt = time.Now()
	}
	return err
}

func (c *wsConn) WriteText(payload []byte) error {
	return c.WriteFrame(opText, payload)
}

func (c *wsConn) WriteBinary(payload []byte) error {
	return c.WriteFrame(opBinary, payload)
}

func (c *wsConn) WritePing(payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return c.WriteFrame(opPing, payload)
}

func (c *wsConn) WritePong(payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return c.WriteFrame(opPong, payload)
}

func (c *wsConn) WriteClose(code uint16) error {
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], code)
	return c.WriteFrame(opClose, p[:])
}

// ReadMessage reads a complete WebSocket data message, reassembling RFC 6455 fragments
// (FIN=0 + opcode 0x0 continuations) and transparently handling interleaved PING/PONG/CLOSE.
func (c *wsConn) ReadMessage(readTimeout time.Duration) (byte, []byte, error) {
	var (
		inFrag     bool
		fragOpcode byte
		fragBuf    bytes.Buffer
	)

	for {
		if readTimeout > 0 {
			_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout))
		} else {
			_ = c.conn.SetReadDeadline(time.Time{})
		}

		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return 0, nil, err
		}

		fin := (hdr[0] & 0x80) != 0
		rsv := hdr[0] & 0x70
		opcode := hdr[0] & 0x0F
		masked := (hdr[1] & 0x80) != 0
		payloadLen := uint64(hdr[1] & 0x7F)

		if rsv != 0 {
			return 0, nil, errors.New("unexpected non-zero rsv bits in ws frame")
		}
		if masked {
			return 0, nil, errors.New("server sent masked ws frame")
		}

		switch payloadLen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			payloadLen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			payloadLen = binary.BigEndian.Uint64(ext[:])
			if payloadLen&(1<<63) != 0 {
				return 0, nil, errors.New("invalid ws 64-bit length")
			}
		}

		isControl := (opcode & 0x08) != 0
		if isControl {
			if !fin || payloadLen > 125 {
				return 0, nil, errors.New("invalid ws control frame")
			}
			var ctrl []byte
			if payloadLen > 0 {
				ctrl = make([]byte, payloadLen)
				if _, err := io.ReadFull(c.br, ctrl); err != nil {
					return 0, nil, err
				}
			}
			switch opcode {
			case opPing:
				if err := c.WritePong(ctrl); err != nil {
					return 0, nil, err
				}
			case opPong:
				// Keepalive acknowledged.
			case opClose:
				var code uint16 = 1000
				if len(ctrl) >= 2 {
					code = binary.BigEndian.Uint16(ctrl[:2])
				}
				_ = c.WriteClose(code)
				return 0, nil, &CloseError{Code: code}
			default:
				return 0, nil, fmt.Errorf("unsupported ws control opcode: 0x%x", opcode)
			}
			continue
		}

		if payloadLen > MaxWSMessageSize {
			return 0, nil, fmt.Errorf("ws frame exceeds max size (%d > %d)", payloadLen, MaxWSMessageSize)
		}
		if inFrag && uint64(fragBuf.Len())+payloadLen > MaxWSMessageSize {
			return 0, nil, fmt.Errorf("fragmented ws message exceeds max size (%d)", MaxWSMessageSize)
		}

		var payload []byte
		if payloadLen > 0 {
			payload = make([]byte, payloadLen)
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return 0, nil, err
			}
		}

		switch opcode {
		case opText, opBinary:
			if inFrag {
				return 0, nil, errors.New("received new data frame before previous fragment finished")
			}
			if fin {
				return opcode, payload, nil
			}
			inFrag = true
			fragOpcode = opcode
			fragBuf.Reset()
			fragBuf.Write(payload)

		case opContinuation:
			if !inFrag {
				return 0, nil, errors.New("received unexpected ws continuation frame")
			}
			fragBuf.Write(payload)
			if fin {
				out := make([]byte, fragBuf.Len())
				copy(out, fragBuf.Bytes())
				op := fragOpcode
				inFrag = false
				fragBuf.Reset()
				return op, out, nil
			}

		default:
			return 0, nil, fmt.Errorf("unsupported ws data opcode: 0x%x", opcode)
		}
	}
}

func (c *wsConn) Close() error {
	// Close must interrupt a blocked write during Stop.
	if tlsConn, ok := c.conn.(*tls.Conn); ok {
		return tlsConn.NetConn().Close()
	}
	return c.conn.Close()
}
