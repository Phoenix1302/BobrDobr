package wsshim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testSecret = "super_secret_test_key_123456"

func TestGenerateTokenAndRedactURL(t *testing.T) {
	// Official RFC 6455 section 1.3 Sec-WebSocket-Accept test vector.
	if got := computeAcceptKey("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("RFC 6455 accept key mismatch: got %q", got)
	}

	sid, err := GenerateSID()
	if err != nil {
		t.Fatalf("GenerateSID failed: %v", err)
	}
	if len(sid) != 24 {
		t.Fatalf("expected 24-char hex SID, got %d (%q)", len(sid), sid)
	}

	now := time.Unix(1700000000, 0)
	tok, err := GenerateToken(testSecret, sid, now)
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 token parts, got %d", len(parts))
	}
	if parts[0] != "1700000000" {
		t.Fatalf("unexpected ts: %s", parts[0])
	}
	if len(parts[1]) < 8 {
		t.Fatalf("nonce too short: %s", parts[1])
	}

	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(sid + "|" + parts[0] + "|" + parts[1]))
	expectedSig := hex.EncodeToString(mac.Sum(nil))
	if parts[2] != expectedSig {
		t.Fatalf("hmac mismatch: got %s want %s", parts[2], expectedSig)
	}

	u, err := NormalizeWSURL("wss://example.apigw.yandexcloud.net")
	if err != nil {
		t.Fatalf("NormalizeWSURL failed: %v", err)
	}
	if u.Path != "/ws" {
		t.Fatalf("expected default /ws path, got %q", u.Path)
	}
	full := BuildConnectURL(u, sid, tok, true, 42)
	if !strings.Contains(full, "ack=42") || !strings.Contains(full, "sid="+sid) {
		t.Fatalf("unexpected connect URL: %s", full)
	}
	redacted := RedactURL(u)
	if strings.Contains(redacted, tok) || strings.Contains(redacted, "sid=") {
		t.Fatalf("redacted URL leaked query: %s", redacted)
	}
}

func serverUpgrade(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter, error) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijack unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	accept := computeAcceptKey(key)
	resp := fmt.Sprintf("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, rw, nil
}

func serverReadMaskedFrame(r io.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	if !masked {
		return 0, nil, fmt.Errorf("expected masked client frame")
	}
	l := uint64(hdr[1] & 0x7F)
	switch l {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		l = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		l = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(r, mask[:]); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, l)
	if l > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return opcode, payload, nil
}

func serverWriteFrame(w io.Writer, fin bool, opcode byte, payload []byte) error {
	b0 := opcode & 0x0F
	if fin {
		b0 |= 0x80
	}
	n := len(payload)
	var hdr []byte
	switch {
	case n <= 125:
		hdr = []byte{b0, byte(n)}
	case n <= 65535:
		hdr = make([]byte, 4)
		hdr[0] = b0
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
	default:
		hdr = make([]byte, 10)
		hdr[0] = b0
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func verifyHMACToken(secret, sid, token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(parts[1]) < 8 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(sid + "|" + parts[0] + "|" + parts[1]))
	return hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(parts[2]))
}

func TestShimFragmentationChunkingPingRotateAndSecretHygiene(t *testing.T) {
	var (
		mu             sync.Mutex
		connectCount   atomic.Int32
		seenSIDs       []string
		seenAcks       []string
		maxChunkLen    atomic.Int64
		maxFrameBytes  atomic.Int64
		gotAppPing     atomic.Bool
		gotCtrlPong    atomic.Bool
		gotLogs        []string
		largeServerMsg = bytes.Repeat([]byte("S"), 5191) // matches live ServerHello+Cert > 4KB test
		rotateSent     atomic.Bool
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sid := r.URL.Query().Get("sid")
		tok := r.URL.Query().Get("token")
		ack := r.URL.Query().Get("ack")
		if !verifyHMACToken(testSecret, sid, tok) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		cNum := connectCount.Add(1)
		mu.Lock()
		seenSIDs = append(seenSIDs, sid)
		seenAcks = append(seenAcks, ack)
		mu.Unlock()

		conn, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		var wmu sync.Mutex
		write := func(fin bool, op byte, data []byte) error {
			wmu.Lock()
			defer wmu.Unlock()
			err := serverWriteFrame(rw, fin, op, data)
			if err == nil {
				err = rw.Flush()
			}
			return err
		}

		if cNum == 1 {
			// Send fragmented >4KB envelope interleaved with RFC 6455 PING control frame.
			env := Envelope{
				Type: "data",
				SID:  sid,
				Seq:  0,
				Ack:  0,
				Data: base64.StdEncoding.EncodeToString(largeServerMsg),
			}
			rawJSON, _ := json.Marshal(env)
			split := 4092
			_ = write(false, opText, rawJSON[:split])
			_ = write(true, opPing, []byte("yc-ping"))
			_ = write(true, opContinuation, rawJSON[split:])
		}

		for {
			op, payload, err := serverReadMaskedFrame(rw)
			if err != nil {
				return
			}
			switch op {
			case opPong:
				if string(payload) == "yc-ping" {
					gotCtrlPong.Store(true)
				}
			case opText:
				for {
					cur := maxFrameBytes.Load()
					if int64(len(payload)) <= cur || maxFrameBytes.CompareAndSwap(cur, int64(len(payload))) {
						break
					}
				}
				var env Envelope
				if err := json.Unmarshal(payload, &env); err != nil {
					continue
				}
				switch env.Type {
				case "ping":
					gotAppPing.Store(true)
					resp, _ := json.Marshal(Envelope{Type: "pong", SID: sid, Seq: env.Seq, Ack: env.Ack})
					_ = write(true, opText, resp)
				case "data":
					raw, err := base64.StdEncoding.DecodeString(env.Data)
					if err != nil {
						continue
					}
					for {
						cur := maxChunkLen.Load()
						if int64(len(raw)) <= cur || maxChunkLen.CompareAndSwap(cur, int64(len(raw))) {
							break
						}
					}
					// Trigger soft rotation once after receiving first outbound data on connection #1.
					if cNum == 1 && rotateSent.CompareAndSwap(false, true) {
						rot, _ := json.Marshal(Envelope{Type: "rotate", SID: sid, Seq: env.Seq, Ack: env.Ack, Code: 1000})
						_ = write(true, opText, rot)
					}
					// Echo payload back on connection #2 to prove traffic continues after rotation.
					if cNum >= 2 {
						echo, _ := json.Marshal(Envelope{
							Type: "data",
							SID:  sid,
							Seq:  uint64(len(largeServerMsg)),
							Ack:  env.Seq + uint64(len(raw)),
							Data: env.Data,
						})
						_ = write(true, opText, echo)
					}
				}
			case opClose:
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shim, err := Start(ctx, Config{
		WSURL:          wsURL,
		AuthSecret:     testSecret,
		Mode:           ModeYcApigw,
		PingInterval:   150 * time.Millisecond,
		ReconnectGrace: 5 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
		LogFn: func(level, msg string) {
			mu.Lock()
			gotLogs = append(gotLogs, msg)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("shim Start failed: %v", err)
	}
	defer shim.Close()

	localConn, err := net.Dial("tcp", shim.Addr())
	if err != nil {
		t.Fatalf("local TCP dial failed: %v", err)
	}
	defer localConn.Close()

	// 1. Read reassembled 5191-byte message sent over fragmented frames.
	_ = localConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	recv := make([]byte, len(largeServerMsg))
	if _, err := io.ReadFull(localConn, recv); err != nil {
		t.Fatalf("failed reading reassembled payload: %v", err)
	}
	if !bytes.Equal(recv, largeServerMsg) {
		t.Fatalf("reassembled payload mismatch")
	}

	// 2. Write 60,000 bytes (must be chunked strictly <= 22,528 bytes each).
	outbound := bytes.Repeat([]byte("C"), 60000)
	if _, err := localConn.Write(outbound); err != nil {
		t.Fatalf("failed writing outbound bytes: %v", err)
	}

	// Wait until rotation + ping/pong happen.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if connectCount.Load() >= 2 && gotAppPing.Load() && gotCtrlPong.Load() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if maxChunkLen.Load() <= 0 || maxChunkLen.Load() > MaxRawChunkSize {
		t.Fatalf("invalid outbound chunk size: %d (max allowed %d)", maxChunkLen.Load(), MaxRawChunkSize)
	}
	if maxFrameBytes.Load() <= 0 || maxFrameBytes.Load() > MaxYcEnvelopeBytes {
		t.Fatalf("outbound JSON frame exceeded YC limit: %d (max allowed %d)", maxFrameBytes.Load(), MaxYcEnvelopeBytes)
	}
	if !gotCtrlPong.Load() {
		t.Fatalf("expected RFC 6455 PONG reply to interleaved PING")
	}
	if !gotAppPing.Load() {
		t.Fatalf("expected application JSON ping keepalive")
	}
	if connectCount.Load() < 2 {
		t.Fatalf("expected soft rotation to open connection #2, got %d", connectCount.Load())
	}

	mu.Lock()
	if seenSIDs[0] != seenSIDs[1] {
		t.Fatalf("expected identical SID after rotation: %q vs %q", seenSIDs[0], seenSIDs[1])
	}
	if seenAcks[1] == "" {
		t.Fatalf("expected ack query parameter on rotated connection")
	}
	for _, line := range gotLogs {
		if strings.Contains(line, testSecret) || strings.Contains(line, "token=") {
			t.Fatalf("secret leaked in log line: %s", line)
		}
	}
	mu.Unlock()
}

func TestHandshake403Rejected(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	u, _ := NormalizeWSURL("wss" + strings.TrimPrefix(srv.URL, "https") + "/ws")
	sid, _ := GenerateSID()
	tok, _ := GenerateToken(testSecret, sid, time.Now())
	_, err := dialWS(context.Background(), DialOptions{
		TargetURL: u,
		RawURL:    BuildConnectURL(u, sid, tok, false, 0),
		TLSConfig: &tls.Config{InsecureSkipVerify: true},
	})
	if err == nil {
		t.Fatalf("expected 403 error, got nil")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 in error, got: %v", err)
	}
	if strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), testSecret) {
		t.Fatalf("token/secret leaked in error: %v", err)
	}
}

func TestCoalescingAndWritePacing(t *testing.T) {
	var (
		mu         sync.Mutex
		frameTimes []time.Time
		dataSizes  []int
		totalBytes atomic.Int64
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		for {
			op, payload, err := serverReadMaskedFrame(rw)
			if err != nil {
				return
			}
			if op == opText {
				var env Envelope
				if err := json.Unmarshal(payload, &env); err == nil && env.Type == "data" {
					raw, err := base64.StdEncoding.DecodeString(env.Data)
					if err == nil {
						mu.Lock()
						frameTimes = append(frameTimes, time.Now())
						dataSizes = append(dataSizes, len(raw))
						mu.Unlock()
						totalBytes.Add(int64(len(raw)))
					}
				}
			}
			if op == opClose {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shim, err := Start(ctx, Config{
		WSURL:          wsURL,
		AuthSecret:     testSecret,
		Mode:           ModeYcApigw,
		PingInterval:   10 * time.Second,
		ReconnectGrace: 5 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
	})
	if err != nil {
		t.Fatalf("shim Start failed: %v", err)
	}
	defer shim.Close()

	localConn, err := net.Dial("tcp", shim.Addr())
	if err != nil {
		t.Fatalf("local TCP dial failed: %v", err)
	}
	defer localConn.Close()

	// Send 10 tiny writes rapidly (total 1,000 bytes) -> should coalesce into far fewer than 10 frames.
	for i := 0; i < 10; i++ {
		if _, err := localConn.Write(bytes.Repeat([]byte{byte('a' + i)}, 100)); err != nil {
			t.Fatalf("write failed: %v", err)
		}
	}
	// Also send 50,000 bytes to force multiple consecutive full chunks and verify >= 8ms spacing.
	if _, err := localConn.Write(bytes.Repeat([]byte("X"), 50000)); err != nil {
		t.Fatalf("large write failed: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && totalBytes.Load() < 51000 {
		time.Sleep(10 * time.Millisecond)
	}
	if totalBytes.Load() != 51000 {
		t.Fatalf("expected 51000 bytes received, got %d", totalBytes.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dataSizes) >= 10 {
		t.Fatalf("expected coalescing to reduce frame count below 10+3, got %d frames: %v", len(dataSizes), dataSizes)
	}
	for _, sz := range dataSizes {
		if sz <= 0 || sz > MaxRawChunkSize {
			t.Fatalf("chunk size out of bounds: %d", sz)
		}
	}
	if len(frameTimes) > 1 {
		totalSpan := frameTimes[len(frameTimes)-1].Sub(frameTimes[0])
		// Receiver-side timestamps can absorb slight scheduling jitter on the first frame;
		// allow a 2ms tolerance below the nominal (N-1)*8ms spacing.
		minExpected := time.Duration(len(frameTimes)-1)*DefaultMinWriteGap - 3*time.Millisecond
		if totalSpan < minExpected {
			t.Fatalf("consecutive WS frames sent too fast overall: %d frames in %v (expected >= %v)", len(frameTimes), totalSpan, minExpected)
		}
	}
}

func TestFragmentedMessageOver32KB(t *testing.T) {
	largePayload := bytes.Repeat([]byte("Z"), 40000)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		env := Envelope{
			Type: "data",
			SID:  r.URL.Query().Get("sid"),
			Seq:  0,
			Ack:  0,
			Data: base64.StdEncoding.EncodeToString(largePayload),
		}
		rawJSON, _ := json.Marshal(env)

		// Slice into 4KB chunks (YC API GW behavior) with an interleaved PING.
		const frag = 4092
		first := true
		for off := 0; off < len(rawJSON); off += frag {
			end := off + frag
			fin := false
			if end >= len(rawJSON) {
				end = len(rawJSON)
				fin = true
			}
			op := opContinuation
			if first {
				op = opText
				first = false
			}
			_ = serverWriteFrame(rw, fin, op, rawJSON[off:end])
			if off == frag {
				_ = serverWriteFrame(rw, true, opPing, []byte("mid-32k"))
			}
			_ = rw.Flush()
		}

		// Keep socket open until client reads everything.
		for {
			op, _, err := serverReadMaskedFrame(rw)
			if err != nil || op == opClose {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shim, err := Start(ctx, Config{
		WSURL:          wsURL,
		AuthSecret:     testSecret,
		Mode:           ModeYcApigw,
		PingInterval:   10 * time.Second,
		ReconnectGrace: 5 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
	})
	if err != nil {
		t.Fatalf("shim Start failed: %v", err)
	}
	defer shim.Close()

	localConn, err := net.Dial("tcp", shim.Addr())
	if err != nil {
		t.Fatalf("local TCP dial failed: %v", err)
	}
	defer localConn.Close()

	_ = localConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(largePayload))
	if _, err := io.ReadFull(localConn, got); err != nil {
		t.Fatalf("failed reading 40KB fragmented payload: %v", err)
	}
	if !bytes.Equal(got, largePayload) {
		t.Fatalf("40KB fragmented payload mismatch")
	}
}

func TestMissingChunkWhilePongContinues(t *testing.T) {
	s := newWsSession(&Shim{ctx: context.Background(), cfg: Config{gapTimeout: 1500 * time.Millisecond}}, nil, "test")
	defer s.cancel()
	if err := s.handleRxData(10, []byte("later")); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.lastPong = now
	if expired(s.gapDeadline(), now) || !expired(s.gapDeadline(), now.Add(2*time.Second)) {
		t.Fatal("gap timeout or retry interval incorrect")
	}
	if s.rxAck != 0 {
		t.Fatal("ack crossed missing chunk")
	}
}

func TestRxReorderAndDedup(t *testing.T) {
	// Distinct chunks so any duplication, drop, or misordering is caught immediately.
	c0 := []byte("0000-AAAA-") // [0, 10)
	c1 := []byte("1111-BBBB-") // [10, 20)
	c2 := []byte("2222-CCCC-") // [20, 30)
	c3 := []byte("3333-DDDD!") // [30, 40)
	expected := bytes.Join([][]byte{c0, c1, c2, c3}, nil)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		sid := r.URL.Query().Get("sid")
		sendData := func(seq uint64, data []byte) {
			env := Envelope{
				Type: "data",
				SID:  sid,
				Seq:  seq,
				Data: base64.StdEncoding.EncodeToString(data),
			}
			raw, _ := json.Marshal(env)
			_ = serverWriteFrame(rw, true, opText, raw)
			_ = rw.Flush()
		}

		// Deliver out-of-order, duplicated, and partially overlapping chunks.
		sendData(20, c2)                   // OOO future chunk
		sendData(30, c3)                   // OOO future chunk
		sendData(20, c2)                   // duplicate of buffered chunk
		sendData(0, c0)                    // contiguous start
		sendData(0, c0)                    // full duplicate behind expected
		sendData(5, append(c0[5:], c1...)) // partial overlap [5, 20) -> drains c1, c2, c3!
		sendData(15, c1[5:])               // duplicate completely behind expected

		for {
			op, _, err := serverReadMaskedFrame(rw)
			if err != nil || op == opClose {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logMu sync.Mutex
	var logs []string
	shim, err := Start(ctx, Config{
		WSURL:          wsURL,
		AuthSecret:     testSecret,
		Mode:           ModeYcApigw,
		PingInterval:   10 * time.Second,
		ReconnectGrace: 5 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
		LogFn: func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+":"+msg)
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("shim Start failed: %v", err)
	}
	defer shim.Close()

	localConn, err := net.Dial("tcp", shim.Addr())
	if err != nil {
		t.Fatalf("local TCP dial failed: %v", err)
	}
	defer localConn.Close()

	_ = localConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(expected))
	if _, err := io.ReadFull(localConn, got); err != nil {
		t.Fatalf("failed reading reordered payload: %v", err)
	}
	if !bytes.Equal(got, expected) {
		t.Fatalf("reordered payload mismatch: got %q want %q", got, expected)
	}

	// Ensure trailing duplicate is dropped and does not leak extra bytes onto TCP.
	_ = localConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	extra := make([]byte, 16)
	if n, err := localConn.Read(extra); n > 0 {
		t.Fatalf("unexpected trailing duplicate bytes on TCP: %q (err=%v)", extra[:n], err)
	}

	_ = localConn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && shim.LastStats() == "" {
		time.Sleep(15 * time.Millisecond)
	}
	stats := shim.LastStats()
	if !strings.Contains(stats, "rx_bytes=40") || !strings.Contains(stats, "pending_chunks=0") || !strings.Contains(stats, "pending_bytes=0") {
		t.Fatalf("unexpected stats after reorder/dedup: %q", stats)
	}
	if strings.Contains(stats, "ooo=0") || strings.Contains(stats, "dup=0") {
		t.Fatalf("expected non-zero ooo and dup counters in stats: %q", stats)
	}
}

func TestRxReorderBoundsExceeded(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		env := Envelope{
			Type: "data",
			SID:  r.URL.Query().Get("sid"),
			Seq:  DefaultMaxRxLookahead + 1024,
			Data: base64.StdEncoding.EncodeToString([]byte("too-far-ahead")),
		}
		raw, _ := json.Marshal(env)
		_ = serverWriteFrame(rw, true, opText, raw)
		_ = rw.Flush()
		time.Sleep(500 * time.Millisecond)
	}))
	defer srv.Close()

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shim, err := Start(ctx, Config{
		WSURL:          wsURL,
		AuthSecret:     testSecret,
		Mode:           ModeYcApigw,
		PingInterval:   10 * time.Second,
		ReconnectGrace: 5 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
	})
	if err != nil {
		t.Fatalf("shim Start failed: %v", err)
	}
	defer shim.Close()

	localConn, err := net.Dial("tcp", shim.Addr())
	if err != nil {
		t.Fatalf("local TCP dial failed: %v", err)
	}
	defer localConn.Close()

	_ = localConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 32)
	n, _ := localConn.Read(buf)
	if n != 0 {
		t.Fatalf("expected 0 bytes forwarded on lookahead overflow, got %d", n)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(shim.LastError(), "lookahead") {
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(shim.LastError(), "lookahead") {
		t.Fatalf("expected lookahead error in LastError, got %q", shim.LastError())
	}
}

func TestHandshakeErrorParsesReasonWithoutKeepingResponseBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"replay_unavailable","detail":"private-body"}`))
	}))
	defer srv.Close()

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	u, err := NormalizeWSURL(wsURL)
	if err != nil {
		t.Fatalf("NormalizeWSURL failed: %v", err)
	}
	_, err = dialWS(context.Background(), DialOptions{
		TargetURL: u,
		RawURL:    wsURL,
		TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
	})
	if err == nil {
		t.Fatalf("expected handshake error for HTTP 403")
	}
	var hsErr *HandshakeError
	if !errors.As(err, &hsErr) {
		t.Fatalf("expected *HandshakeError, got %T: %v", err, err)
	}
	if hsErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected status 409, got %d", hsErr.StatusCode)
	}
	if hsErr.Reason != "replay_unavailable" || strings.Contains(hsErr.Error(), "private-body") {
		t.Fatal("unsafe or unclassified handshake error")
	}
}

func TestCloseWithoutDeadlockAndLockFreeLogFn(t *testing.T) {
	// Simulates engine stop_tunnel() grabbing and clearing the shim pointer under engineMu,
	// releasing engineMu BEFORE calling shim.Close(), while LogFn reads engineState atomically
	// and never deadlocks under concurrent stop + session teardown.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			op, _, err := serverReadMaskedFrame(rw)
			if err != nil || op == opClose {
				return
			}
		}
	}))
	defer srv.Close()

	var (
		engineMu    sync.Mutex
		engineState atomic.Int32
		activeShim  *Shim
		logCount    atomic.Int64
	)

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	engineState.Store(1) // connecting
	shim, err := Start(ctx, Config{
		WSURL:          wsURL,
		AuthSecret:     testSecret,
		Mode:           ModeYcApigw,
		PingInterval:   50 * time.Millisecond,
		ReconnectGrace: 2 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
		LogFn: func(level, msg string) {
			// Lock-free state read (never takes engineMu).
			_ = engineState.Load()
			logCount.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("shim Start failed: %v", err)
	}

	engineMu.Lock()
	activeShim = shim
	engineState.Store(2) // connected
	engineMu.Unlock()

	localConn, err := net.Dial("tcp", shim.Addr())
	if err != nil {
		t.Fatalf("local TCP dial failed: %v", err)
	}
	defer localConn.Close()
	_, _ = localConn.Write([]byte("hello-before-stop"))
	time.Sleep(80 * time.Millisecond)

	// Perform stop_tunnel() pattern: detach under lock, close OUTSIDE lock.
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		engineMu.Lock()
		engineState.Store(3) // disconnecting
		s := activeShim
		activeShim = nil
		engineMu.Unlock()
		if s != nil {
			_ = s.Close()
		}
		engineState.Store(0) // disconnected
	}()

	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("deadlock or slow close detected while stopping shim")
	}

	if logCount.Load() == 0 {
		t.Fatalf("expected LogFn to receive lifecycle logs")
	}
}
