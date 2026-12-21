package wsshim

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTransportWriteAndProbe(t *testing.T) {
	sh := &Shim{ctx: context.Background(), cfg: Config{progressTimeout: 5 * time.Second, txLimit: 1024}}
	s := newWsSession(sh, nil, "local")
	defer s.cancel()
	s.out = make(chan outbound, 1)
	s.lastAttach = time.Now()
	s.gen = 1
	if err := s.enqueue([]byte("abcdefgh")); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.schedule(now)
	msg := <-s.out
	s.schedule(now.Add(time.Second))
	if !s.progressDue.IsZero() {
		t.Fatal("ACK clock ran before data write")
	}
	if err := s.apply(event{gen: 1, written: &msg}); err != nil {
		t.Fatal(err)
	}
	s.schedule(time.Now())
	due := s.progressDue
	if due.IsZero() {
		t.Fatal("missing ACK timer")
	}
	if err := s.onTime(due); err != nil {
		t.Fatal(err)
	}
	s.schedule(due)
	probe := <-s.out
	if probe.Type != "ping" || s.probed || !s.progressDue.IsZero() {
		t.Fatal("queued probe treated as written")
	}
	if err := s.apply(event{gen: 1, written: &probe}); err != nil {
		t.Fatal(err)
	}
	if !s.probed || s.progressDue.IsZero() {
		t.Fatal("probe timeout missing")
	}
}

func TestTransportOverlap(t *testing.T) {
	s := newWsSession(&Shim{ctx: context.Background()}, nil, "local")
	defer s.cancel()
	want := bytes.Repeat([]byte("abcdefgh"), 2100)
	for i := 1; i <= 40; i++ {
		if err := s.handleRxData(uint64(i), want[i:i+16384]); err != nil {
			t.Fatal(err)
		}
	}
	if s.rxPendingBytes != 16423 || len(s.rxPending) != 1 {
		t.Fatal("non-unique buffer charge", s.rxPendingBytes)
	}
	t.Logf("40 overlapping ranges: %d unique bytes", s.rxPendingBytes)
	if err := s.handleRxData(0, want[:20]); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.Join(s.rxReady, nil), want[:16424]) || s.rxPendingBytes != 0 {
		t.Fatal("overlap changed byte stream")
	}
}

func TestTransportAsyncRotation(t *testing.T) {
	for _, mode := range []string{"refused", "success", "stop"} {
		t.Run(mode, func(t *testing.T) {
			ready := make(chan struct{})
			sent := make(chan time.Time, 1)
			release := make(chan struct{})
			done := make(chan struct{})
			defer close(done)
			g := startGateway(t, Config{RotateAfter: 180 * time.Millisecond, ReconnectGrace: 2 * time.Second, progressTimeout: time.Second}, func(n int, w http.ResponseWriter, r *http.Request) {
				if n == 2 {
					close(ready)
					select {
					case <-release:
					case <-done:
						return
					case <-time.After(2 * time.Second):
						return
					}
					if mode == "refused" {
						http.Error(w, "busy", 502)
						return
					}
				}
				if n > 2 {
					http.Error(w, "busy", 502)
					return
				}
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(3 * time.Second))
				if n == 1 {
					if receive(rw).Type != "data" {
						return
					}
					resp := data(0, "A")
					resp.Ack = 1
					send(rw, resp)
					select {
					case <-ready:
					case <-done:
						return
					case <-time.After(time.Second):
						return
					}
					resp = data(1, "B")
					resp.Ack = 1
					send(rw, resp)
					sent <- time.Now()
				} else {
					resp := data(1, "BC")
					resp.Ack = 1
					send(rw, resp)
				}
				for {
					e := receive(rw)
					if e.Type == "" {
						return
					}
					if e.Type == "data" && e.Seq == 1 {
						resp := data(2, "C")
						resp.Ack = 2
						send(rw, resp)
					}
				}
			})
			defer g.Close()
			if _, err := io.WriteString(g.local, "x"); err != nil {
				t.Fatal(err)
			}
			g.expect(t, "A")
			var at time.Time
			select {
			case at = <-sent:
			case <-time.After(2 * time.Second):
				t.Fatal("no rotation")
			}
			g.local.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
			g.expect(t, "B")
			t.Logf("old socket delivered before Upgrade completed in %s", time.Since(at))
			if mode == "stop" {
				g.Close()
				return
			}
			close(release)
			if mode == "refused" {
				io.WriteString(g.local, "y")
			}
			g.expect(t, "C")
		})
	}
}

func TestTransportStartup(t *testing.T) {
	for _, mode := range []string{"late_tls", "late_post", "ack_before_response"} {
		t.Run(mode, func(t *testing.T) {
			log := make(chan string, 1)
			g := startGateway(t, Config{LogFn: func(_ string, line string) {
				if strings.Contains(line, "Auth timeline") {
					log <- line
				}
			}}, func(n int, w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(4 * time.Second))
				for i := 0; i < 2; i++ {
					for {
						e := receive(rw)
						if e.Type == "" {
							return
						}
						if e.Type == "data" {
							break
						}
					}
					if (i == 0 && mode == "late_tls") || (i == 1 && mode == "late_post") {
						for {
							e := receiveMessage(rw)
							if e.Type == "" {
								return
							}
							if e.Type == "ping" {
								break
							}
						}
					}
					send(rw, Envelope{Type: "ack", Ack: uint64(i + 1)})
					if i == 1 && mode == "ack_before_response" {
						time.Sleep(1100 * time.Millisecond)
					}
					send(rw, data(uint64(i), "A"))
				}
				for receive(rw).Type != "" {
				}
			})
			defer g.Close()
			g.BeginStartupTrace()
			io.WriteString(g.local, "x")
			g.expect(t, "A")
			g.MarkStartup("init_post")
			io.WriteString(g.local, "y")
			g.expect(t, "A")
			g.EndStartupTrace()
			line := <-log
			t.Log(line)
			expected := 1
			if mode == "ack_before_response" {
				expected = 0
			}
			if strings.Count(line, "early_ping=") != expected || strings.Contains(line, "probe_due=") || g.connects.Load() != 1 {
				t.Fatal("wrong probe or reconnect count")
			}
		})
	}
}
func TestTransportAddresses(t *testing.T) {
	for _, err := range []error{&HandshakeError{StatusCode: 403}, &HandshakeError{StatusCode: 502, Reason: "refused"}, errRoute, errors.New("invalid response")} {
		if alternateAddress(err) {
			t.Fatal("unexpected retry")
		}
	}
	for _, err := range []error{&HandshakeError{StatusCode: 503}, errUpgradeRead, &net.OpError{Op: "dial", Err: io.EOF}} {
		if !alternateAddress(err) {
			t.Fatal("no fallback")
		}
	}
}
