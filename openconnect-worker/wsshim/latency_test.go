package wsshim

import (
	"bytes"
	"context"

	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A zero-buffer stream makes a stalled application deterministic on all OSes.
func TestSlowLocalReader(t *testing.T) {
	for _, pause := range []time.Duration{500 * time.Millisecond, 3 * time.Second} {
		t.Run(pause.String(), func(t *testing.T) {
			type sample struct {
				delay time.Duration
				reply Envelope
			}
			result := make(chan sample, 1)
			start := make(chan struct{})
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				send(rw, data(0, "first"))
				close(start)
				begin := time.Now()
				send(rw, Envelope{Type: "ping"})
				e := receive(rw)
				result <- sample{time.Since(begin), e}
				for receive(rw).Type != "" {
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			shim, err := Start(ctx, Config{WSURL: "wss" + strings.TrimPrefix(srv.URL, "https"), AuthSecret: testSecret, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
			if err != nil {
				t.Fatal(err)
			}
			defer shim.Close()
			a, b := net.Pipe()
			defer b.Close()
			s := newWsSession(shim, a, "local")
			done := make(chan struct{})
			go func() { s.run(); close(done) }()
			defer func() {
				s.cancel()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Error("writer did not stop")
				}
			}()
			select {
			case <-start:
			case <-time.After(3 * time.Second):
				t.Fatal("no upgrade")
			}
			time.Sleep(pause)
			b.SetReadDeadline(time.Now().Add(time.Second))
			buf := make([]byte, 5)
			if _, err := io.ReadFull(b, buf); err != nil || string(buf) != "first" {
				t.Fatal("bad payload", err)
			}
			select {
			case got := <-result:
				t.Logf("control=%s ack=%d latency=%v", got.reply.Type, got.reply.Ack, got.delay)
				if got.reply.Type != "pong" || got.reply.Ack != 0 || got.delay >= pause/2 {
					t.Error("control blocked or premature ACK")
				}
			case <-time.After(time.Second):
				t.Fatal("missing reply")
			}
		})
	}
}

// Run explicitly; all traffic stays on loopback. Idle samples are 32-byte
// round trips. Loaded samples are application ping -> pong while two streams
// saturate the local shim. The gateway has a byte credit cap and a fixed batch.
func TestLocalProfile(t *testing.T) {
	if os.Getenv("BOBR_LOCAL_PROFILE") == "" {
		t.Skip("local comparison only")
	}
	const size = 2 << 20
	const chunk = 16384
	up := bytes.Repeat([]byte("abcdefgh"), size/8)
	down := bytes.Repeat([]byte("87654321"), size/8)
	var idle, loaded []time.Duration
	type stats struct {
		ack, ping, pong, msg int
		upload, download     time.Duration
	}
	complete := make(chan stats, 1)
	var mem0, mem1 runtime.MemStats
	cpuStart := cpuTicks()
	runtime.GC()
	runtime.ReadMemStats(&mem0)
	cfg := Config{}
	if os.Getenv("BOBR_LOCAL_PROFILE") == "A" {
		cfg.timing = &transportTiming{2 * time.Millisecond, 4 * time.Millisecond, 50 * time.Millisecond, 65536}
	}
	if os.Getenv("BOBR_LOCAL_PROFILE") == "B" {
		cfg.timing = &transportTiming{time.Millisecond, 2 * time.Millisecond, 25 * time.Millisecond, 65536}
	}
	g := startGateway(t, cfg, func(n int, w http.ResponseWriter, r *http.Request) {
		c, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(15 * time.Second))
		var st stats
		const prefix = 128 * 32
		for i := 0; i < prefix; {
			e := receive(rw)
			if e.Type == "" {
				return
			}
			if e.Type != "data" {
				continue
			}
			if e.Seq != uint64(i) {
				t.Error("idle sequence")
				return
			}
			i += 32
			send(rw, Envelope{Type: "data", Seq: e.Seq, Ack: uint64(i), Data: e.Data})
		}
		begin := time.Now()
		var got, issued int
		var probe time.Time
		for {
			if probe.IsZero() && got < size && st.pong <= got/22528 {
				probe = time.Now()
				send(rw, Envelope{Type: "ping", Ack: uint64(prefix + got)})
			}
			e := receive(rw)
			if e.Type == "" {
				return
			}
			st.msg++
			switch e.Type {
			case "ack":
				st.ack++
			case "pong":
				st.pong++
				loaded = append(loaded, time.Since(probe))
				probe = time.Time{}
			case "ping":
				st.ping++
				send(rw, Envelope{Type: "pong", Ack: uint64(prefix + got)})
			case "data":
				raw, err := base64.StdEncoding.DecodeString(e.Data)
				end := got + len(raw)
				if err != nil || end > size || int(e.Seq) != prefix+got || !bytes.Equal(up[got:end], raw) {
					t.Error("bad upload")
					return
				}
				got = end
				if got == size {
					st.upload = time.Since(begin)
				}
				send(rw, Envelope{Type: "ack", Ack: uint64(prefix + got)})
			}
			for i := 0; i < 6 && issued < size && prefix+issued+chunk <= int(e.Ack)+384*1024; i++ {
				m := data(uint64(prefix+issued), string(down[issued:issued+chunk]))
				m.Ack = uint64(prefix + got)
				send(rw, m)
				issued += chunk
			}
			if int(e.Ack) == prefix+size && st.download == 0 {
				st.download = time.Since(begin)
			}
			if got == size && st.download > 0 && probe.IsZero() {
				complete <- st
				for receive(rw).Type != "" {
				}
				return
			}
		}
	})
	g.local.SetDeadline(time.Now().Add(16 * time.Second))
	buf := make([]byte, 32)
	for i := 0; i < 128; i++ {
		time.Sleep(12 * time.Millisecond)
		start := time.Now()
		g.local.Write(up[:32])
		if _, err := io.ReadFull(g.local, buf); err != nil || !bytes.Equal(buf, up[:32]) {
			t.Fatal("bad echo", err)
		}
		idle = append(idle, time.Since(start))
	}
	written := make(chan error, 1)
	go func() { _, err := g.local.Write(up); written <- err }()
	out := make([]byte, size)
	if _, err := io.ReadFull(g.local, out); err != nil || !bytes.Equal(out, down) {
		t.Fatal("bad download", err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	select {
	case st := <-complete:
		runtime.ReadMemStats(&mem1)
		percentiles := func(v []time.Duration) string {
			sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
			return fmt.Sprintf("%v/%v/%v/%v", v[len(v)/2], v[len(v)*95/100], v[(len(v)*99+99)/100-1], v[len(v)-1])
		}
		g.Close()
		t.Logf("cpu_ticks=%d", cpuTicks()-cpuStart)
		t.Logf("idle=%s loaded=%s down=%.2f up=%.2f MiB/s ACK=%d ping=%d pong=%d msgs/MiB=%.2f alloc=%.1fMiB stats=%s", percentiles(idle), percentiles(loaded), 2/st.download.Seconds(), 2/st.upload.Seconds(), st.ack, st.ping, st.pong, float64(st.msg)/4, float64(mem1.TotalAlloc-mem0.TotalAlloc)/(1<<20), g.LastStats())
	case <-time.After(12 * time.Second):
		t.Fatal("missing final ACK")
	}
}

// Linux procfs is optional; the Windows functional tests use no counters.
func cpuTicks() int {
	b, _ := os.ReadFile("/proc/self/stat")
	fields := strings.Fields(string(b))
	if len(fields) < 15 {
		return 0
	}
	u, _ := strconv.Atoi(fields[13])
	s, _ := strconv.Atoi(fields[14])
	return u + s
}

// Small application writes at a fixed cadence expose the message cost of
// tighter batching. The bridge acknowledges each data message, no probes.
func TestLocalCadence(t *testing.T) {
	if os.Getenv("BOBR_LOCAL_PROFILE") == "" {
		t.Skip("local comparison only")
	}
	const total = 512 * 1024
	payload := bytes.Repeat([]byte("01234567"), total/8)
	finished := make(chan int, 1)
	cfg := Config{}
	if os.Getenv("BOBR_LOCAL_PROFILE") == "A" {
		cfg.timing = &transportTiming{2 * time.Millisecond, 4 * time.Millisecond, 50 * time.Millisecond, 65536}
	}
	if os.Getenv("BOBR_LOCAL_PROFILE") == "B" {
		cfg.timing = &transportTiming{time.Millisecond, 2 * time.Millisecond, 25 * time.Millisecond, 65536}
	}
	g := startGateway(t, cfg, func(n int, w http.ResponseWriter, r *http.Request) {
		c, rw, err := serverUpgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		count := 0
		for offset := 0; offset < total; {
			e := receive(rw)
			if e.Type == "" {
				return
			}
			count++
			if e.Type != "data" {
				continue
			}
			b, err := base64.StdEncoding.DecodeString(e.Data)
			end := offset + len(b)
			if err != nil || int(e.Seq) != offset || end > total || !bytes.Equal(b, payload[offset:end]) {
				t.Error("cadence: invalid bytes")
				return
			}
			offset = end
			send(rw, Envelope{Type: "ack", Ack: uint64(offset)})
		}
		finished <- count
		receive(rw)
	})
	start := time.Now()
	for offset := 0; offset < total; offset += 1024 {
		time.Sleep(time.Until(start.Add(time.Duration(offset/1024) * time.Millisecond)))
		if _, err := g.local.Write(payload[offset : offset+1024]); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case count := <-finished:
		t.Logf("cadence messages/MiB=%d", 2*count)
	case <-time.After(3 * time.Second):
		t.Fatal("incomplete upload")
	}
}

type shortConn struct {
	net.Conn
	limit   int
	failure error
}

func (c shortConn) Write(p []byte) (int, error) {
	if c.limit == 0 {
		return 0, c.failure
	}
	n, err := c.Conn.Write(p[:min(len(p), c.limit)])
	if err != nil {
		return n, err
	}
	return n, c.failure
}
func TestPartialLocalWrite(t *testing.T) {
	for _, failure := range []error{nil, io.ErrUnexpectedEOF} {
		a, b := net.Pipe()
		c := shortConn{a, 2, failure}
		done := make(chan localWrite, 1)
		go func() { n, err := writeLocalTCP(c, []byte("abcdef")); a.Close(); done <- localWrite{n, err} }()
		got, err := io.ReadAll(b)
		b.Close()
		r := <-done
		want := "abcdef"
		if failure != nil {
			want = "ab"
		}
		if err != nil || string(got) != want || r.err != failure || r.n != len(want) {
			t.Fatal("short write accounting", r)
		}
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := writeLocalTCP(shortConn{a, 0, nil}, []byte{1}); err != io.ErrShortWrite {
		t.Fatal(err)
	}
}
func TestACKPolicyAndQueue(t *testing.T) {
	s := newWsSession(&Shim{ctx: context.Background()}, nil, "test")
	defer s.cancel()
	now := time.Now()
	finish := func(n int) {
		t.Helper()
		if err := s.finishTCPWrite(localWrite{n: n}, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.handleRxData(0, make([]byte, defaultRxLimit)); err != nil {
		t.Fatal(err)
	}
	if s.rxAck != 0 || s.rxPeak != defaultRxLimit || s.queueTCP([]byte{1}) == nil {
		t.Fatal("unbounded admission or premature ACK")
	}
	s.rxReady = nil
	finish(12)
	due := s.ackDue
	if due.Sub(now) != defaultAckDelay {
		t.Fatal("delay", due.Sub(now))
	}
	now = now.Add(time.Millisecond)
	finish(1)
	if s.ackDue != due {
		t.Fatal("sliding deadline")
	}
	finish(65536 - 13)
	if !expired(s.ackDue, now) {
		t.Fatal("threshold")
	}
	if err := s.queueTCP([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.apply(event{written: &outbound{Envelope: Envelope{Type: "pong", Ack: s.rxAck}}}); err != nil || !s.ackDue.IsZero() {
		t.Fatal("redundant ACK")
	}
}
func TestLocalWriteAcrossGeneration(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	defer a.Close()
	s := newWsSession(&Shim{ctx: context.Background()}, a, "test")
	defer s.cancel()
	done := make(chan struct{})
	go func() { s.tcpWriter(); close(done) }()
	feed := func(seq uint64, payload string) {
		t.Helper()
		if err := s.handleRxData(seq, []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	feed(0, "abc")
	s.dispatchTCP()
	feed(6, "ghi")
	feed(3, "def")
	s.gen++
	feed(0, "abcde")
	feed(4, "efghijk")
	feed(9, "jk")
	if s.rxAck != 0 || s.rxQueued != 11 || s.urgentAckAt != 9 {
		t.Fatal("bad queued prefix")
	}
	b.SetReadDeadline(time.Now().Add(time.Second))
	for _, want := range []string{"abc", "def", "ghi", "jk"} {
		s.dispatchTCP()
		buf := make([]byte, len(want))
		if _, err := io.ReadFull(b, buf); err != nil || string(buf) != want {
			t.Fatal("bad replay", err)
		}
		now := time.Now()
		if err := s.finishTCPWrite(<-s.tcpWritten, now); err != nil {
			t.Fatal(err)
		}
		if s.rxAck == 9 && !expired(s.ackDue, now) {
			t.Fatal("gap closure did not trigger ACK")
		}
	}
	if s.rxAck != 11 || len(s.rxReady) != 0 {
		t.Fatal("bad final ACK")
	}
	s.cancel()
	<-done
}
func TestFixedWindows(t *testing.T) {
	for _, width := range []int{1, 4, 6, 8} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			const total = 96
			g := startGateway(t, Config{}, func(n int, w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(9 * time.Second))
				for start := 0; start < total; start += width {
					for i := start + width - 1; i >= start; i-- {
						send(rw, data(uint64(i), string([]byte{byte(i)})))
					}
					for {
						e := receive(rw)
						if e.Type == "" {
							return
						}
						if e.Ack > uint64(start+width) {
							t.Error("invalid cumulative ACK")
							return
						}
						if int(e.Ack) == start+width {
							break
						}
					}
				}
				send(rw, data(total, "!"))
				receive(rw)
			})
			g.local.SetDeadline(time.Now().Add(10 * time.Second))
			buf := make([]byte, total+1)
			if _, err := io.ReadFull(g.local, buf); err != nil {
				t.Fatal(err)
			}
			for i, b := range buf[:total] {
				if int(b) != i {
					t.Fatal("byte order")
				}
			}
			if buf[total] != '!' {
				t.Fatal("tail")
			}
		})
	}
}

// Reattach with an active TCP write, a full 384 KiB bridge window, and
// replay that overlaps both the in-flight slice and the queued tail.
func TestBlockedReplayAndStop(t *testing.T) {
	for iteration := 0; iteration < 8; iteration++ {
		t.Run(strconv.Itoa(iteration), func(t *testing.T) {
			const chunk = 16384
			const window = 384 * 1024
			body := make([]byte, window)
			for i := range body {
				body[i] = byte(i*31 + i/chunk)
			}
			resumed := make(chan bool, 1)
			finished := make(chan bool, 1)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, rw, err := serverUpgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(6 * time.Second))
				if r.URL.Query().Get("ack") != "1" {
					send(rw, data(0, "!"))
					if receive(rw).Ack != 1 {
						return
					}
					for i := 0; i < window; i += chunk {
						send(rw, data(uint64(i+1), string(body[i:i+chunk])))
					}
					send(rw, Envelope{Type: "ping"})
					e := receive(rw)
					if e.Type != "pong" || e.Ack != 1 {
						return
					}
					return
				}
				send(rw, data(1, string(body[:chunk+37])))
				send(rw, data(window-chunk+1, string(body[window-chunk:])))
				send(rw, Envelope{Type: "ping"})
				e := receive(rw)
				resumed <- e.Type == "pong" && e.Ack == 1
				for e.Ack != window+1 {
					e = receive(rw)
					if e.Type == "" {
						return
					}
				}
				send(rw, data(window+1, "."))
				finished <- true
				for receive(rw).Type != "" {
				}
			}))
			defer srv.Close()
			shim, err := Start(context.Background(), Config{WSURL: "wss" + strings.TrimPrefix(srv.URL, "https"), AuthSecret: testSecret, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
			if err != nil {
				t.Fatal(err)
			}
			defer shim.Close()
			a, b := net.Pipe()
			defer b.Close()
			s := newWsSession(shim, a, "local")
			done := make(chan struct{})
			go func() { s.run(); close(done) }()
			defer func() {
				s.cancel()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("worker leak")
				}
			}()
			b.SetReadDeadline(time.Now().Add(5 * time.Second))
			first := make([]byte, 1)
			if _, err := io.ReadFull(b, first); err != nil || first[0] != '!' {
				t.Fatal("first byte", err)
			}
			select {
			case ok := <-resumed:
				if !ok {
					t.Fatal("invalid resume ACK")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("blocked resume")
			}
			if iteration%2 == 0 {
				return
			} // teardown during a blocked write
			out := make([]byte, window+1)
			if _, err := io.ReadFull(b, out); err != nil || !bytes.Equal(out[:window], body) || out[window] != '.' {
				t.Fatal("replay identity", err)
			}
			<-finished
		})
	}
}
