package wsshim

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestSR1Recovery(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		width, drop, wantNacks int
		zero, quick            bool
	}{
		{"legacy-W6", 6, 0, 0, false, false},
		{"W1", 1, 0, 0, false, false},
		{"W4-zero", 4, 0, 1, true, false},
		{"W6", 6, 0, 1, false, false},
		{"W8", 8, 0, 1, false, false},
		{"reordered", 6, 0, 0, false, true},
		{"lost-first", 6, 1, 2, false, false},
		{"lost-both", 6, 2, 2, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const want = "abcdefghijklmnopqrstuvwx"
			from := 2
			if tc.zero {
				from = 0
			}
			negotiated := tc.width > 1 && tc.name != "legacy-W6"
			reconnect := !negotiated || tc.drop == 2
			var probes, nacks atomic.Int32
			started := make(chan time.Time, 1)
			complete := make(chan struct{}, 1)
			fallback := make(chan time.Time, 1)
			g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
				if n > 2 {
					http.Error(w, "unexpected reconnect", 409)
					return
				}
				if n == 2 {
					fallback <- time.Now()
				}
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				hello := receiveMessage(rw)
				if hello.Type != "ping" || hello.SR != 1 || hello.SID == "" || hello.SID != r.URL.Query().Get("sid") {
					t.Error("missing current-generation probe")
					return
				}
				probes.Add(1)
				reply := Envelope{Type: "pong", SID: hello.SID, Seq: 100000}
				if negotiated {
					reply.SR = 1
				}
				send(rw, reply)
				// A subsequent plain pong must not downgrade the generation.
				send(rw, Envelope{Type: "pong", SID: hello.SID})
				var first, begin time.Time
				if n == 1 {
					if from > 0 {
						send(rw, data(0, want[:from]))
					}
					begin = time.Now()
					started <- begin
					// Present different future ranges out of order, nearest last.
					for i := max(tc.width, 1) - 1; i >= 0; i-- {
						offset := 6 + 2*i
						send(rw, data(uint64(offset), want[offset:offset+2]))
					}
					if tc.quick {
						time.Sleep(25 * time.Millisecond)
						send(rw, data(uint64(from), want[from:8]))
					}
				} else {
					if !reconnect || r.URL.Query().Get("ack") != "2" {
						t.Error("bad fallback offset")
						return
					}
					send(rw, data(2, want[2:]))
				}
				for {
					op, raw, err := serverReadMaskedFrame(rw)
					if err != nil {
						return
					}
					var e Envelope
					if op != opText || json.Unmarshal(raw, &e) != nil {
						t.Error("invalid JSON frame")
						return
					}
					switch e.Type {
					case "nack":
						count := int(nacks.Add(1))
						var fields map[string]json.RawMessage
						var request nackRequest
						if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &request) != nil || len(fields) != 4 || fields["gap_from"] == nil || fields["gap_to"] == nil || request.SID != hello.SID || request.From != uint64(from) || request.To != 6 || count > tc.wantNacks || n != 1 {
							t.Error("incorrect NACK or generation")
							return
						}
						if count == 1 {
							first = time.Now()
							if first.Sub(begin) < 95*time.Millisecond {
								t.Error("premature NACK")
							}
						} else if time.Since(first) < 295*time.Millisecond {
							t.Error("premature retry")
						}
						if count <= tc.drop {
							send(rw, Envelope{Type: "ack"})
							send(rw, data(6, want[6:8]))
							continue
						}
						send(rw, data(uint64(from), want[from:6]))
						send(rw, data(uint64(from), want[from:9])) // late, overlapping original
					case "ack":
						if e.Ack == uint64(len(want)) {
							complete <- struct{}{}
							send(rw, data(uint64(len(want)), "!"))
						} else if e.Ack >= 8 && n == 1 {
							send(rw, data(e.Ack, want[e.Ack:]))
						}
					default:
						t.Error("unexpected control")
						return
					}
				}
			})
			var begin time.Time
			select {
			case begin = <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("probe timeout")
			}
			g.expect(t, want[:8])
			elapsed := time.Since(begin)
			g.expect(t, want[8:]+"!")
			select {
			case <-complete:
			default:
				t.Fatal("missing final cumulative ACK")
			}
			expected := int32(1)
			if reconnect {
				expected++
				select {
				case when := <-fallback:
					if delay := when.Sub(begin); delay < 1450*time.Millisecond || delay > 1800*time.Millisecond {
						t.Fatalf("fallback shifted: %v", delay)
					}
				case <-time.After(time.Second):
					t.Fatal("missing reconnect")
				}
			}
			if int(nacks.Load()) != tc.wantNacks || probes.Load() != expected || g.connects.Load() != expected {
				t.Fatal("unexpected probe, NACK or connection count")
			}
			t.Logf("repair=%v nacks=%d connects=%d", elapsed, nacks.Load(), g.connects.Load())
		})
	}
}

func TestSR1GenerationAndDispatch(t *testing.T) {
	s := newWsSession(&Shim{ctx: context.Background(), cfg: Config{gapTimeout: 1500 * time.Millisecond}}, nil, "local")
	defer s.cancel()
	s.gen = 2
	s.out = make(chan outbound, 1)
	s.reading = true
	pong := event{gen: 1, op: opText, data: []byte(`{"t":"pong","sid":"local","sr":1,"seq":42}`)}
	if err := s.apply(pong); err != nil || s.sr.enabled {
		t.Fatal("stale pong")
	}
	for _, body := range []string{`{"t":"pong","sr":1}`, `{"t":"pong","sid":"local","sr":"1"}`, `{"t":"ack","sid":"local","sr":1}`} {
		if err := s.apply(event{gen: 2, op: opText, data: []byte(body)}); err != nil || s.sr.enabled {
			t.Fatal("invalid negotiation")
		}
	}
	pong.gen = 2
	if err := s.apply(pong); err != nil || !s.sr.enabled {
		t.Fatal("valid negotiation")
	}
	feed := func(pos uint64, p string) {
		t.Helper()
		if err := s.handleRxData(pos, []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	feed(0, "abc")
	s.dispatchTCP()
	now := time.Now().Add(time.Second)
	s.schedule(now)
	if !s.nackDeadline().IsZero() || len(s.out) != 0 || s.rxAck != 0 {
		t.Fatal("slow writer mistaken for gap")
	}
	feed(10, "k")
	due := s.nackDeadline()
	limit := s.gapDeadline()
	s.nextWrite = now.Add(time.Second)
	s.schedule(now)
	if len(s.out) != 0 || s.wakeWrite != s.nextWrite {
		t.Fatal("write gap bypassed")
	}
	feed(6, "ghij")
	if due != s.nackDeadline() {
		t.Fatal("sliding NACK deadline")
	}
	feed(3, "def")
	s.schedule(s.nextWrite)
	if len(s.out) != 0 || !s.nackDeadline().IsZero() || limit.IsZero() {
		t.Fatal("obsolete queued NACK")
	}
	feed(15, "p")
	limit = s.gapDeadline()
	s.ackDue = now
	s.rxAck = 1
	s.schedule(now.Add(2 * time.Second))
	if len(s.out) != 1 {
		t.Fatal("missing NACK")
	}
	msg := <-s.out
	if msg.nack == nil || msg.nack.From != 11 || msg.nack.To != 15 {
		t.Fatal("queued prefix excluded")
	}
	feed(11, "lm")
	if err := s.apply(event{gen: 2, written: &msg}); err != nil || s.sentAck != 0 || s.ackDue != now || s.gapDeadline() != limit {
		t.Fatal("NACK changed ACK or fallback")
	}
	s.schedule(s.sr.retryAt)
	if len(s.out) != 1 {
		t.Fatal("missing retry")
	}
	retry := <-s.out
	if retry.nack == nil || retry.nack.From != 13 || retry.nack.To != 15 {
		t.Fatal("stale retry bounds")
	}
	feed(13, "no")
	if err := s.apply(event{gen: 2, written: &retry}); err != nil || !s.nackDeadline().IsZero() || s.sr.attempts != 0 {
		t.Fatal("stale completion")
	}
}

func TestSR1StopAndRotate(t *testing.T) {
	for _, mode := range []string{"stop", "rotate"} {
		t.Run(mode, func(t *testing.T) {
			armed := make(chan struct{}, 1)
			closed := make(chan struct{}, 2)
			var unexpected atomic.Int32
			g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer func() { c.Close(); closed <- struct{}{} }()
				c.SetDeadline(time.Now().Add(3 * time.Second))
				hello := receiveMessage(rw)
				if hello.Type != "ping" || hello.SR != 1 {
					t.Error("missing SR1 negotiation")
					return
				}
				if n == 1 {
					send(rw, Envelope{Type: "pong", SID: hello.SID, SR: 1})
					send(rw, data(0, "a"))
					send(rw, data(2, "c"))
					for {
						e := receiveMessage(rw)
						if e.Type == "" {
							return
						}
						if e.Type == "nack" {
							break
						}
					}
					// The retry timer is active. No pending request may migrate to a new CID.
					armed <- struct{}{}
					if mode == "rotate" {
						send(rw, Envelope{Type: "rotate"})
					}
				} else {
					if n != 2 || mode != "rotate" || hello.Ack != 1 {
						t.Error("unexpected generation")
						return
					}
					send(rw, Envelope{Type: "pong", SID: hello.SID, SR: 1})
					// During sequential replay even a negotiated generation must not NACK.
					time.Sleep(450 * time.Millisecond)
					send(rw, data(1, "bc"))
				}
				for {
					e := receiveMessage(rw)
					if e.Type == "" {
						return
					}
					if e.Type == "nack" {
						unexpected.Add(1)
					}
					if n == 2 && e.Ack == 3 {
						send(rw, data(3, "!"))
					}
				}
			})
			g.expect(t, "a")
			select {
			case <-armed:
			case <-time.After(time.Second):
				t.Fatal("NACK timer not armed")
			}
			if mode == "rotate" {
				g.expect(t, "bc!")
			}
			g.Close()
			for i := int32(0); i < g.connects.Load(); i++ {
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Fatal("session failed to stop")
				}
			}
			if unexpected.Load() != 0 {
				t.Fatal("stale retry")
			}
		})
	}
}
