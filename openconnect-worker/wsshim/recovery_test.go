package wsshim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type gateway struct {
	*Shim
	local    net.Conn
	connects atomic.Int32
}

func startGateway(t *testing.T, cfg Config, handler func(int, http.ResponseWriter, *http.Request)) *gateway {
	t.Helper()
	g := new(gateway)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(int(g.connects.Add(1)), w, r)
	}))
	t.Cleanup(srv.Close)
	cfg.WSURL = "wss" + strings.TrimPrefix(srv.URL, "https")
	cfg.AuthSecret = testSecret
	cfg.TLSConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	if cfg.ReconnectGrace == 0 {
		cfg.ReconnectGrace = 2 * time.Second
	}
	var err error
	g.Shim, err = Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	g.local, err = net.Dial("tcp", g.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.local.Close() })
	g.local.SetDeadline(time.Now().Add(4 * time.Second))
	return g
}

func (g *gateway) expect(t *testing.T, want string) {
	t.Helper()
	b := make([]byte, len(want))
	if _, err := io.ReadFull(g.local, b); err != nil || string(b) != want {
		t.Fatalf("unexpected byte stream: %v, shim=%s", err, g.LastError())
	}
}

func (g *gateway) expectClosed(t *testing.T, n int) {
	t.Helper()
	var b [1]byte
	_, err := g.local.Read(b[:])
	if err == nil || errors.Is(err, context.DeadlineExceeded) || g.connects.Load() != int32(n) {
		t.Fatalf("expected close after %d CONNECTs, got %d: %v", n, g.connects.Load(), err)
	}
	if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("local TCP hung")
	}
}

func send(rw *bufio.ReadWriter, env any) {
	b, _ := json.Marshal(env)
	serverWriteFrame(rw, true, opText, b)
	rw.Flush()
}

func data(seq uint64, str string) Envelope {
	return Envelope{Type: "data", Seq: seq, Data: base64.StdEncoding.EncodeToString([]byte(str))}
}

// Legacy gateway scenarios ignore the optional capability ping. Tests
// that use it for zero-offset continuity read it explicitly.
func receive(rw *bufio.ReadWriter) Envelope {
	e := receiveMessage(rw)
	if e.Type == "ping" && e.SR == 1 {
		return receiveMessage(rw)
	}
	return e
}

func receiveMessage(rw *bufio.ReadWriter) Envelope {
	_, b, _ := serverReadMaskedFrame(rw)
	var env Envelope
	json.Unmarshal(b, &env)
	return env
}

func TestGapReplayWhilePongContinues(t *testing.T) {
	for _, mode := range []string{"reorder", "replay", "silent"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{gapTimeout: 100 * time.Millisecond, progressTimeout: 150 * time.Millisecond, PingInterval: 20 * time.Millisecond}
			g := startGateway(t, cfg, func(n int, w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				if n == 1 {
					send(rw, data(0, "ab"))
					send(rw, data(4, "ef"))
					send(rw, data(4, "ef"))
					if mode == "reorder" {
						send(rw, data(1, "bcde"))
					}
				} else {
					if r.URL.Query().Get("ack") != "2" {
						t.Error("CONNECT crossed RX gap")
					}
					if mode == "replay" {
						send(rw, data(2, "cdef"))
						send(rw, data(6, "gh"))
					}
				}
				for {
					e := receive(rw)
					switch e.Type {
					case "", "close":
						return
					case "ping":
						send(rw, Envelope{Type: "pong", Seq: 90000})
						if n == 1 {
							send(rw, data(4, "ef"))
						}
					case "data":
						send(rw, data(8, "ij"))
					}
				}
			})
			g.expect(t, "ab")
			switch mode {
			case "silent":
				g.expectClosed(t, 2)
			case "reorder":
				g.expect(t, "cdef")
				g.local.SetReadDeadline(time.Now().Add(180 * time.Millisecond))
				if n, _ := g.local.Read(make([]byte, 1)); n != 0 || g.connects.Load() != 1 {
					t.Fatal("duplicate or idle reconnect")
				}
			case "replay":
				g.expect(t, "cdefgh")
				g.local.Write([]byte("test"))
				g.expect(t, "ij")
				if g.connects.Load() != 2 {
					t.Fatal("unexpected reconnect count")
				}
			}
		})
	}
}

func TestTXReplay(t *testing.T) {
	for _, mode := range []string{"lost-data", "lost-ack", "partial", "interrupted", "rotate"} {
		t.Run(mode, func(t *testing.T) {
			const payload = "abcdefghij"
			var accepted atomic.Int64
			g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				if n == 1 {
					send(rw, data(0, "1"))
				}
				for {
					e := receive(rw)
					if e.Type == "" || e.Type == "close" {
						return
					}
					if e.Type != "data" {
						continue
					}
					b, _ := base64.StdEncoding.DecodeString(e.Data)
					if n == 1 {
						if string(b) != payload || e.Seq != 0 {
							t.Error("bad initial TX")
						}
						switch mode {
						case "lost-ack":
							accepted.Store(int64(len(b)))
						case "partial":
							accepted.Store(4)
							send(rw, Envelope{Type: "ack", Ack: 4})
							send(rw, Envelope{Type: "ack", Ack: 100})
							send(rw, Envelope{Type: "ack", Ack: 2})
						case "rotate":
							send(rw, Envelope{Type: "rotate", Code: 1012})
							send(rw, Envelope{Type: "close", Code: 1012})
							receive(rw)
						}
						return
					}
					if n == 2 && mode == "interrupted" {
						return
					}
					start := 0
					if mode == "partial" {
						start = 4
					}
					if e.Seq != uint64(start) || string(b) != payload[start:] {
						t.Error("wrong replay range")
					}
					// Simulate bridge duplicate/overlap trimming.
					skip := accepted.Load() - int64(e.Seq)
					if skip < 0 || skip > int64(len(b)) || accepted.Add(int64(len(b))-skip) != int64(len(payload)) {
						t.Error("upstream sequence changed")
					}
					resp := data(1, "2")
					resp.Ack = uint64(len(payload))
					send(rw, resp)
				}
			})
			g.expect(t, "1")
			g.local.Write([]byte(payload))
			g.expect(t, "2")
			want := int32(2)
			if mode == "interrupted" {
				want = 3
			}
			if g.connects.Load() != want {
				t.Fatal("unexpected CONNECT count")
			}
		})
	}
}

func TestACKWindowBeforeWriteCompletion(t *testing.T) {
	s := newWsSession(&Shim{ctx: context.Background()}, nil, "test")
	defer s.cancel()
	b := []byte("abcde")
	s.enqueue(b)
	b[0] = 'z'
	s.acknowledge(5)
	if string(s.pending) != "abcde" {
		t.Fatal("retained caller memory or trusted unsent ACK")
	}
	msg := s.nextData()
	s.enqueue([]byte("fg"))
	s.acknowledge(3)
	s.acknowledge(7)
	s.acknowledge(1)
	s.apply(event{written: &msg})
	if s.peerAck != 3 || s.cursor != 5 || string(s.pending) != "defg" {
		t.Fatal("invalid partial ACK state")
	}
	s.txSeq = ^uint64(0)
	if s.enqueue([]byte{1}) == nil || s.handleRxData(^uint64(0), []byte{1}) == nil {
		t.Fatal("overflow accepted")
	}
}

func TestFinalACKAndCloseCodes(t *testing.T) {
	for _, code := range []int{1000, 1002, 1009, 1011, 1012} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				start := time.Now()
				send(rw, data(0, "a"))
				send(rw, data(1, "bc"))
				e := receive(rw)
				if e.Type != "ack" || e.Ack != 3 || time.Since(start) > 250*time.Millisecond {
					t.Error("missing or late final ACK")
				}
				send(rw, Envelope{Type: "close", Code: code})
			})
			g.expect(t, "abc")
			g.expectClosed(t, 1)
			if g.Terminal(g.local.LocalAddr().String()) != (code == 1002 || code == 1009) {
				t.Fatal("incorrect retry policy")
			}
		})
	}
}

func TestHandshakeClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		retry  bool
	}{
		{409, `{"error":"replay_unavailable"}`, false}, {400, `{"error":"invalid_ack"}`, false}, {403, "", false},
		{409, `{"error":"seq_gap"}`, true}, {409, "", true}, {503, `{"error":"invalid_ack"}`, true}, {409, strings.Repeat("x", 2048), true},
	} {
		if retryDial(upgradeError(tc.status, strings.NewReader(tc.body))) != tc.retry {
			t.Errorf("misclassified status %d", tc.status)
		}
	}
	if retryDial(&tls.CertificateVerificationError{}) {
		t.Fatal("certificate failure retried")
	}
}

func TestFullWindowAndLegacyGateway(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		g := startGateway(t, Config{txLimit: 4, progressTimeout: 70 * time.Millisecond}, func(n int, w http.ResponseWriter, r *http.Request) {
			c, rw, err := serverUpgrade(w, r)
			if err != nil {
				return
			}
			defer c.Close()
			var out []byte
			for {
				e := receive(rw)
				switch e.Type {
				case "", "close":
					return
				case "data":
					b, _ := base64.StdEncoding.DecodeString(e.Data)
					if e.Seq != uint64(len(out)) || len(b) > 4 {
						t.Error("invalid window")
					}
					out = append(out, b...)
					if len(out) >= 12 {
						if !bytes.Equal(out, []byte("abcdefghijkl")) {
							t.Error("TX stream mismatch")
						}
						send(rw, data(0, "ok"))
					}
				case "ping":
					if legacy {
						send(rw, map[string]string{"t": "pong"})
					} else {
						send(rw, Envelope{Type: "pong", Ack: uint64(len(out))})
					}
				}
			}
		})
		g.local.Write([]byte("abcdefghijkl"))
		g.expect(t, "ok")
		if g.connects.Load() != 1 {
			t.Fatal("full queue caused reconnect")
		}
		g.Close()
	}
}

func TestConnectFailuresAndRejectedRotation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		attempts int
	}{
		{"invalid", 400, `{"error":"invalid_ack"}`, 2}, {"missing", 409, `{"error":"replay_unavailable"}`, 2},
		{"auth", 403, "", 2}, {"temporary", 503, "", 3}, {"hidden", 409, "", 3}, {"soft", 409, `{"error":"replay_unavailable"}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := make(chan struct{})
			g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
				if n > 1 && r.URL.Query().Get("ack") != "1" {
					t.Error("changed CONNECT offset")
				}
				if n == 2 {
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
					close(refused)
					return
				}
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				if n == 1 {
					send(rw, data(0, "a"))
					if tc.name != "soft" {
						return
					}
					send(rw, Envelope{Type: "rotate", Code: 1012})
					select {
					case <-refused:
					case <-time.After(time.Second):
						return
					}
				}
				send(rw, data(1, "b"))
				send(rw, Envelope{Type: "close", Code: 1000})
				// Keep the wire alive until the client consumes the close. Closing
				// with unread controls can reset TCP and discard the final frame.
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				for receive(rw).Type != "" {
				}
			})
			g.expect(t, "a")
			if tc.name == "soft" || tc.attempts == 3 {
				g.expect(t, "b")
			}
			g.expectClosed(t, tc.attempts)
			if g.Terminal(g.local.LocalAddr().String()) != (tc.status == 403) {
				t.Fatal("wrong terminal classification")
			}
		})
	}
}

func TestZeroOffsetRequiresContinuity(t *testing.T) {
	for _, ack := range []uint64{0, 2} {
		g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
			c, rw, err := serverUpgrade(w, r)
			if err != nil {
				return
			}
			defer c.Close()
			if n == 1 {
				receive(rw)
				return
			}
			if r.URL.Query().Get("ack") != "0" || receiveMessage(rw).Type != "ping" {
				t.Error("replay before proof")
			}
			send(rw, Envelope{Type: "pong", Ack: ack})
			e := receive(rw)
			if ack == 0 {
				if e.Type == "data" {
					t.Error("sent old bytes to new upstream")
				}
				return
			}
			if e.Seq != 2 || e.Data != data(0, "cd").Data {
				t.Error("bad replay after proof")
			}
			send(rw, data(0, "ok"))
			send(rw, Envelope{Type: "close", Code: 1000})
		})
		g.local.Write([]byte("abcd"))
		if ack != 0 {
			g.expect(t, "ok")
		}
		g.expectClosed(t, 2)
	}
}

func TestStopCancelsWSWaits(t *testing.T) {
	for _, phase := range []string{"upgrade", "backoff", "replay", "full"} {
		t.Run(phase, func(t *testing.T) {
			waiting := make(chan struct{}, 1)
			g := startGateway(t, Config{txLimit: 4}, func(n int, w http.ResponseWriter, r *http.Request) {
				if phase == "upgrade" {
					waiting <- struct{}{}
					select {
					case <-r.Context().Done():
					case <-time.After(3 * time.Second):
					}
					return
				}
				if phase == "backoff" && n == 2 {
					w.WriteHeader(503)
					waiting <- struct{}{}
					return
				}
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				if n == 1 {
					send(rw, data(0, "a"))
				}
				if receive(rw).Type != "data" {
					return
				}
				if n == 1 && phase != "full" {
					return
				}
				waiting <- struct{}{}
				receive(rw)
			})
			g.local.Write([]byte("abcd"))
			select {
			case <-waiting:
			case <-time.After(3 * time.Second):
				t.Fatal("phase not reached")
			}
			start := time.Now()
			g.Close()
			if time.Since(start) > 500*time.Millisecond {
				t.Fatal("Stop blocked")
			}
		})
	}
}

func TestAuxiliaryRejectionIsScoped(t *testing.T) {
	g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
		if n > 1 {
			w.WriteHeader(403)
			return
		}
		c, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		send(rw, data(0, "a"))
		receive(rw)
		send(rw, data(1, "b"))
		receive(rw)
	})
	g.expect(t, "a")
	aux, err := net.Dial("tcp", g.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer aux.Close()
	aux.SetReadDeadline(time.Now().Add(time.Second))
	aux.Read(make([]byte, 1))
	if !g.Terminal(aux.LocalAddr().String()) || g.Terminal(g.local.LocalAddr().String()) {
		t.Fatal("refusal escaped auxiliary session")
	}
	g.local.Write([]byte("ok"))
	g.expect(t, "b")
}

func TestPinnedRouteChange(t *testing.T) {
	var checks atomic.Int32
	cfg := Config{ResolvedIP: "127.0.0.1", CheckRoute: func(ip string) error {
		if checks.Add(1) > 1 {
			return errors.New("gateway changed")
		}
		return nil
	}}
	g := startGateway(t, cfg, func(n int, w http.ResponseWriter, r *http.Request) {
		c, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		send(rw, data(0, "a"))
		receive(rw)
	})
	g.expect(t, "a")
	g.UpdateResolvedIP("192.0.2.1")
	g.local.Write([]byte("x"))
	g.expectClosed(t, 1)
	if checks.Load() != 2 || g.LastError() != errRoute.Error() {
		t.Fatal("dial not stopped by route change")
	}
}

func TestIdleAfterReconnectAndStaleEvents(t *testing.T) {
	s := newWsSession(&Shim{ctx: context.Background()}, nil, "test")
	defer s.cancel()
	s.gen = 2
	s.recoverUntil = time.Now().Add(-time.Millisecond)
	if err := s.onTime(time.Now()); err != nil {
		t.Fatal("idle socket closed at old grace deadline")
	}
	for _, e := range []event{{err: io.EOF}, {op: opText, data: []byte(`{"t":"close","code":1002}`)}, {op: opText, data: []byte(`{"t":"rotate"}`)}, {op: opText, data: []byte(`{"t":"data","d":"YQ==","ack":99}`)}, {written: &outbound{end: 99}}} {
		e.gen = 1
		if err := s.apply(e); err != nil || s.cursor != 0 || s.rxAck != 0 || s.peerAck != 0 {
			t.Fatal("stale event changed current generation")
		}
	}
}

func TestRawBinaryRoundTrip(t *testing.T) {
	g := startGateway(t, Config{Mode: ModeRawWS}, func(n int, w http.ResponseWriter, r *http.Request) {
		c, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		op, b, err := serverReadMaskedFrame(rw)
		if err != nil || op != opBinary {
			t.Error("expected binary frame")
			return
		}
		serverWriteFrame(rw, true, opBinary, b)
		rw.Flush()
		serverReadMaskedFrame(rw)
	})
	const payload = "raw\x00\xff"
	g.local.Write([]byte(payload))
	g.expect(t, payload)
}

func TestDuplexRotationUnderLoad(t *testing.T) {
	up := strings.Repeat("up-1234567", 18000)
	down := strings.Repeat("down-ABCD", 20000)
	var accepted atomic.Int64
	g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
		c, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		if n == 1 {
			send(rw, data(0, down[:10000]))
		} else {
			if n != 2 || r.URL.Query().Get("ack") != "10000" {
				t.Error("wrong generation or RX offset")
				return
			}
			for i := 10000; i < len(down); i += 10000 {
				msg := data(uint64(i), down[i:i+10000])
				msg.Ack = uint64(accepted.Load())
				send(rw, msg)
			}
		}
		for {
			e := receive(rw)
			if e.Type == "" || e.Type == "close" {
				return
			}
			if e.Type != "data" {
				continue
			}
			b, err := base64.StdEncoding.DecodeString(e.Data)
			end := int(e.Seq) + len(b)
			if err != nil || e.Seq > uint64(accepted.Load()) || end > len(up) || string(b) != up[e.Seq:end] {
				t.Error("corrupt upstream stream")
				return
			}
			if n == 1 {
				accepted.Store(int64(end / 2))
				send(rw, Envelope{Type: "rotate", Code: 1012, Ack: uint64(end / 2)})
				for receive(rw).Type != "" {
				}
				return
			}
			accepted.Store(max(int64(end), accepted.Load()))
			send(rw, Envelope{Type: "ack", Ack: uint64(accepted.Load())})
			if accepted.Load() == int64(len(up)) {
				msg := data(uint64(len(down)), "!")
				msg.Ack = uint64(len(up))
				send(rw, msg)
			}
		}
	})
	if _, err := io.WriteString(g.local, up); err != nil {
		t.Fatal(err)
	}
	g.expect(t, down+"!")
	if g.connects.Load() != 2 || accepted.Load() != int64(len(up)) {
		t.Fatal("incomplete duplex rotation")
	}
}

// Only a missing cumulative ACK triggers the first reconnect. Keep the
// original WS open through the probe, then stall the next HTTP 101 long
// enough to exhaust a progress timer armed before the Upgrade.
func TestSlowProgressReconnect(t *testing.T) {
	const (
		progress     = 100 * time.Millisecond
		upgradeDelay = 2 * progress
		grace        = 600 * time.Millisecond
		original     = "abcdefgh"
		next         = "ijkl"
		partial      = 2
	)
	for _, mode := range []string{"ack", "no-ack", "repeated-upgrade"} {
		t.Run(mode, func(t *testing.T) {
			var probed, replayed atomic.Bool
			var upgrades atomic.Int32
			var reconnectAt, attachedAt time.Time
			// Only the first two generations write timestamps. Buffered events
			// also let the test distinguish an early close from an Upgrade failure.
			reconnect := make(chan time.Time, 1)
			attached := make(chan time.Time, 1)
			delivered := make(chan string, 1)
			cfg := Config{progressTimeout: progress, ReconnectGrace: grace}
			g := startGateway(t, cfg, func(n int, w http.ResponseWriter, r *http.Request) {
				if n == 2 {
					if !probed.Load() || r.URL.Query().Get("ack") != "1" {
						t.Error("reconnect without progress probe or RX position")
						return
					}
					reconnect <- time.Now()
					time.Sleep(upgradeDelay)
				} else if n > 2 {
					if mode != "repeated-upgrade" || n > 30 {
						t.Error("unexpected reconnect")
						http.Error(w, "stop", 403)
						return
					}
					time.Sleep(35 * time.Millisecond)
				}
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(3 * time.Second))
				if n >= 2 {
					upgrades.Add(1)
				}
				if n == 2 {
					attached <- time.Now()
				}
				for {
					e := receive(rw)
					switch e.Type {
					case "", "close":
						return
					case "ping":
						if n == 1 {
							probed.Store(true)
						}
						send(rw, Envelope{Type: "pong", Ack: partial})
					case "data":
						b, err := base64.StdEncoding.DecodeString(e.Data)
						if err != nil {
							t.Error("invalid encoding")
							return
						}
						if n == 1 {
							if e.Seq != 0 || string(b) != original {
								t.Error("unexpected first upload")
								return
							}
							// The upstream accepted the full write, but the client has
							// only learned of the first two bytes. Keep the WS alive.
							delivered <- string(b)
							response := data(0, "A")
							response.Ack = partial
							send(rw, response)
							continue
						}
						if e.Seq == partial && string(b) == original[partial:] {
							if replayed.Swap(true) && mode != "repeated-upgrade" {
								t.Error("extra replay")
								return
							}
							if mode == "repeated-upgrade" {
								return
							}
							if mode == "ack" {
								send(rw, Envelope{Type: "ack", Ack: uint64(len(original))})
								response := data(1, "B")
								response.Ack = uint64(len(original))
								send(rw, response)
							}
							continue
						}
						if mode != "ack" || !replayed.Load() || e.Seq != uint64(len(original)) || string(b) != next {
							t.Error("wrong replay or next offset")
							return
						}
						stream := <-delivered
						delivered <- stream + string(b)
						response := data(2, "C")
						response.Ack = uint64(len(original) + len(next))
						send(rw, response)
					}
				}
			})
			if _, err := io.WriteString(g.local, original); err != nil {
				t.Fatal(err)
			}
			g.expect(t, "A")
			select {
			case reconnectAt = <-reconnect:
			case <-time.After(2 * time.Second):
				t.Fatal("progress branch not reached")
			}
			select {
			case attachedAt = <-attached:
			case <-time.After(time.Second):
				t.Fatal("second Upgrade failed")
			}
			if mode == "ack" {
				g.expect(t, "B")
				if _, err := io.WriteString(g.local, next); err != nil {
					t.Fatal(err)
				}
				g.expect(t, "C")
				if <-delivered != original+next || !replayed.Load() || g.connects.Load() != 2 {
					t.Fatal("incorrect stream or reconnect count")
				}
				t.Logf("Upgrade=%v, replay confirmed, next write delivered on same TCP", attachedAt.Sub(reconnectAt))
				return
			}
			g.local.SetReadDeadline(reconnectAt.Add(grace + 400*time.Millisecond))
			var buf [1]byte
			if n, err := g.local.Read(buf[:]); n != 0 || err != io.EOF {
				t.Fatalf("expected bounded close: n=%d err=%v", n, err)
			}
			closed := time.Now()
			t.Logf("close after Upgrade=%v, recovery=%v, successful reattachments=%d, replay=%t, reason=%s", closed.Sub(attachedAt), closed.Sub(reconnectAt), upgrades.Load(), replayed.Load(), g.LastError())
			if !replayed.Load() {
				t.Fatal("closed before replay")
			}
			if mode == "no-ack" {
				if closed.Sub(attachedAt) < progress-15*time.Millisecond || closed.Sub(attachedAt) > progress+200*time.Millisecond || g.connects.Load() != 2 || g.LastError() != "WS cumulative ACK did not progress after replay" {
					t.Fatal("incorrect replay timeout")
				}
			} else if upgrades.Load() < 2 || closed.Sub(reconnectAt) < grace-75*time.Millisecond || closed.Sub(reconnectAt) > grace+250*time.Millisecond {
				t.Fatal("repeated Upgrade changed recovery budget")
			}
		})
	}
}

// Deliberately withhold the capability pong. A new session must forward
// application data immediately and never confuse the probe with a data ACK.
func TestStartupWithoutCapabilityPong(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(strconv.FormatBool(delayed), func(t *testing.T) {
			const progress = 200 * time.Millisecond
			timing := make(chan string, 2)
			cfg := Config{progressTimeout: progress, LogFn: func(level, line string) {
				if strings.HasPrefix(line, "Startup after HTTP 101:") {
					select {
					case timing <- line:
					default:
						t.Error("repeated startup diagnostic")
					}
				}
			}}
			g := startGateway(t, cfg, func(n int, w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(2 * time.Second))
				hello := receiveMessage(rw)
				if hello.Type != "ping" || hello.SR != 1 {
					t.Error("missing negotiation")
					return
				}
				start := time.Now()
				e := receiveMessage(rw)
				if e.Type != "data" || e.Seq != 0 || e.Data != data(0, "initial").Data || time.Since(start) >= progress {
					t.Error("startup data stalled")
					return
				}
				if delayed {
					if probe := receiveMessage(rw); probe.Type != "ping" || probe.SR != 0 {
						t.Error("missing progress probe")
						return
					}
				}
				send(rw, Envelope{Type: "ack", Ack: 7})
				send(rw, data(0, "one"))
				send(rw, data(3, "two"))
				for receive(rw).Type != "" {
				}
			})
			if _, err := io.WriteString(g.local, "initial"); err != nil {
				t.Fatal(err)
			}
			g.expect(t, "onetwo")
			select {
			case line := <-timing:
				if !strings.Contains(line, "progress_probe="+strconv.FormatBool(delayed)) || strings.Contains(line, "=-1") {
					t.Fatal("unexpected timing", line)
				}
				t.Log(line)
			case <-time.After(time.Second):
				t.Fatal("no startup diagnostics")
			}
			g.Close()
			if len(timing) != 0 || g.connects.Load() != 1 {
				t.Fatal("repeated startup")
			}
		})
	}
}
