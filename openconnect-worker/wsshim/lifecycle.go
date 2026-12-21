package wsshim

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// SR1 is negotiated per WebSocket generation, never per local TCP stream.
type selectiveRecovery struct {
	probe, enabled bool
	attempts       int
	retryAt        time.Time
}

// Never embed Envelope: a NACK has no ACK or seq, even at offset zero.
type nackRequest struct {
	Type string `json:"t"`
	SID  string `json:"sid"`
	From uint64 `json:"gap_from"`
	To   uint64 `json:"gap_to"`
}

type outbound struct {
	probe    bool
	early    bool
	started  time.Time
	nack     *nackRequest
	gapStart time.Time
	Envelope
	end    uint64
	binary []byte
	opcode byte
}

type event struct {
	gen     uint64
	op      byte
	data    []byte
	written *outbound
	err     error
}

type localRead struct {
	data []byte
	err  error
}

// Startup milestones use the same monotonic origin (the first HTTP 101).
// Only the lifecycle owner updates them. A missing event is distinct from 0 ms.
type startupTiming struct {
	firstTX, firstACK, firstRX time.Time
	progressProbe              bool
}

func (s *wsSession) logFirstDelivery(now time.Time) {
	if s.gen != 1 || s.raw || s.shim.cfg.LogFn == nil {
		return
	}
	elapsed := func(t time.Time) int64 {
		if t.IsZero() {
			return -1
		}
		return t.Sub(s.lastAttach).Milliseconds()
	}
	s.shim.log("INFO", fmt.Sprintf("Startup after HTTP 101: tx_ms=%d peer_ack_ms=%d rx_ms=%d tcp_ms=%d progress_probe=%t",
		elapsed(s.startup.firstTX), elapsed(s.startup.firstACK), elapsed(s.startup.firstRX), elapsed(now), s.startup.progressProbe))
}

type wsSession struct {
	bridgeRotate bool
	earlyPending bool
	writtenEnd   uint64 // current generation: completed writes, not merely dispatched bytes
	probePending bool
	earlySent    bool
	earlyDue     time.Time
	writes       chan event
	rotation     <-chan rotationResult
	stats        transportStats
	startup      startupTiming
	byteStream
	sr           selectiveRecovery
	shim         *Shim
	tcpConn      net.Conn
	sid          string
	ctx          context.Context
	cancel       context.CancelFunc
	reconnecting atomic.Bool
	raw          bool
	gen          uint64
	detach       func()
	wg           sync.WaitGroup
	events       chan event
	out          chan outbound
	local        chan localRead
	credit       chan int
	tcpOut       chan []byte
	tcpWritten   chan localWrite
	tcpWriting   bool
	control      *outbound
	nextWrite    time.Time
	wakeWrite    time.Time

	rotateOnProgress      bool
	reading, writing, eof bool
	ping, pong            bool
	refused               error
	refusedAt             uint64
	rotateBackoff         time.Duration
	lastAttach            time.Time

	proofDue, recoverUntil, nextPing, nextRotate, nextReport time.Time
	sawCumulative, sawLegacyReply                            bool
	replayEnd                                                uint64
}

func newWsSession(shim *Shim, conn net.Conn, sid string) *wsSession {
	ctx, cancel := context.WithCancel(shim.ctx)
	return &wsSession{shim: shim, tcpConn: conn, sid: sid, ctx: ctx, cancel: cancel, raw: shim.cfg.Mode == ModeRawWS,
		tcpOut: make(chan []byte, 1), tcpWritten: make(chan localWrite, 1),
		byteStream: byteStream{rxPending: make(map[uint64][]byte)}, writes: make(chan event), events: make(chan event), local: make(chan localRead), credit: make(chan int, 1)}
}

var errRoute = errors.New("WS physical route changed")
var errContinuity = errors.New("WS stream continuity unavailable")

func terminal(err error) bool {
	var hs *HandshakeError
	var cert *tls.CertificateVerificationError
	return errors.As(err, &cert) || errors.As(err, &hs) && (hs.StatusCode == 403 || hs.StatusCode == 401)
}

func retryDial(err error) bool {
	var hs *HandshakeError
	return !terminal(err) && !errors.Is(err, errRoute) && !(errors.As(err, &hs) && hs.Reason != "")
}

func (s *wsSession) markTerminal() {
	s.shim.mu.Lock()
	s.shim.terminal[s.tcpConn.RemoteAddr().String()] = true
	s.shim.mu.Unlock()
}

func (s *wsSession) dial(ctx context.Context, resume bool, offset uint64) (*wsConn, error) {
	ip, _ := s.shim.resolvedIP.Load().(string)
	cfg := s.shim.cfg
	addresses := append([]string{ip}, cfg.ExtraIPs...)
	var lastErr error
	for _, addr := range addresses {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cfg.CheckRoute != nil && cfg.CheckRoute(addr) != nil {
			continue
		}
		c, err := s.dialAddress(ctx, resume, addr, offset)
		if err == nil {
			return c, nil
		}
		if !alternateAddress(err) {
			return nil, err
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errRoute
}

func (s *wsSession) dialAddress(ctx context.Context, resume bool, ip string, offset uint64) (*wsConn, error) {
	cfg := s.shim.cfg
	token, err := GenerateToken(cfg.AuthSecret, s.sid, time.Now())
	if err != nil {
		return nil, err
	}
	return dialWS(ctx, DialOptions{TargetURL: s.shim.baseURL, RawURL: BuildConnectURL(s.shim.baseURL, s.sid, token, resume, offset),
		ResolvedIP: ip, ProtectFn: cfg.ProtectFn, TLSConfig: cfg.TLSConfig, InsecureSkipVerify: cfg.InsecureSkipVerify})
}

func (s *wsSession) install(c *wsConn) {
	if s.detach != nil {
		s.detach()
	}
	s.gen++
	s.writtenEnd = s.peerAck
	s.probePending = false
	s.earlyDue = time.Time{}
	s.stats.resetFlight()
	s.earlyPending = false
	s.lastAttach = time.Now()
	s.shim.MarkStartup("ws101")
	s.rotateBackoff = 0
	s.rotateOnProgress = false
	s.refused = nil
	gen := s.gen
	ctx, cancel := context.WithCancel(s.ctx)
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	s.detach = func() {
		cancel()
		if stop() {
			_ = c.Close()
		}
	}
	s.control = nil
	s.out = make(chan outbound, 1)
	s.nextWrite, s.wakeWrite = time.Time{}, time.Time{}
	if !s.raw && s.rxAck > s.sentAck {
		s.ackDue = time.Now()
	}
	s.writing = false
	s.sr = selectiveRecovery{probe: !s.raw}
	s.ping, s.pong = s.sr.probe, false
	s.nextPing = time.Now().Add(s.shim.cfg.PingInterval)
	s.nextRotate = time.Now().Add(s.shim.cfg.RotateAfter)
	s.wg.Add(2)
	post := func(e event) bool {
		e.gen = gen
		target := s.events
		if e.written != nil {
			target = s.writes
		}
		select {
		case target <- e:
			return true
		case <-ctx.Done():
			return false
		}
	}
	go func() {
		defer s.wg.Done()
		for ctx.Err() == nil {
			op, b, err := c.ReadMessage(max(90*time.Second, 3*s.shim.cfg.PingInterval), func(payload []byte) bool { return post(event{op: opPing, data: payload}) })
			if !post(event{op: op, data: b, err: err}) || err != nil {
				return
			}
		}
	}()
	go func(out <-chan outbound) {
		defer s.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-out:
				// The generation may have been detached with a message still queued.
				if ctx.Err() != nil {
					return
				}
				msg.started = time.Now()
				var err error
				switch {
				case msg.opcode != 0:
					err = c.WriteFrame(msg.opcode, msg.binary)
				case s.raw && msg.Type == "data":
					err = c.WriteBinary(msg.binary)
				case s.raw && msg.Type == "ping":
					err = c.WritePing(nil)
				case s.raw: // no JSON controls on raw sockets
				default:
					var b []byte
					if msg.nack != nil {
						b, err = json.Marshal(msg.nack)
					} else {
						b, err = json.Marshal(msg.Envelope)
					}
					if len(b) > MaxYcEnvelopeBytes {
						err = errors.New("WS envelope exceeds size limit")
					}
					if err == nil {
						err = c.WriteText(b)
					}
				}
				if !post(event{written: &msg, err: err}) || err != nil {
					return
				}
			}
		}
	}(s.out)
}

func (s *wsSession) run() {
	stop := context.AfterFunc(s.ctx, func() { _ = s.tcpConn.Close() })
	defer func() {
		s.cancel()
		if stop() {
			_ = s.tcpConn.Close()
		}
		if s.detach != nil {
			s.detach()
		}
		s.wg.Wait()
		s.shim.lastStats.Store(s.formatStats() + s.stats.summary())
	}()
	c, err := s.dial(s.ctx, false, 0)
	if err == nil {
		s.install(c)
		s.shim.log("INFO", fmt.Sprintf("WS shim session established (HTTP 101, %s, mode=%s)", c.tlsVersion, s.shim.cfg.Mode))
		s.wg.Add(2)
		go func() { defer s.wg.Done(); s.tcpWriter() }()
		go func() { defer s.wg.Done(); s.txLoop() }()
		err = s.lifecycleLoop()
		// A close can immediately follow the final response. Deliver its
		// contiguous prefix before closing TCP, unless Stop cancels the session.
		if s.ctx.Err() == nil && s.tcpWriting {
			if drainErr := s.drainTCP(); drainErr != nil {
				err = drainErr
			}
		}
	}
	if s.ctx.Err() != nil {
		return
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if terminal(err) {
			s.markTerminal()
		}
		s.shim.lastErr.Store(err.Error())
		s.shim.closeReason.Store(err.Error())
		s.shim.log("WARN", err.Error())
	}
}

// Only the owner dispatches; the single credit covers the channel slot
// and the active write. Completions belong to TCP, never to a WS generation.
func (s *wsSession) dispatchTCP() {
	if !s.tcpWriting && len(s.rxReady) != 0 {
		s.tcpWriting = true
		s.tcpOut <- s.rxReady[0]
		s.rxReady[0] = nil
		s.rxReady = s.rxReady[1:]
	}
}

func (s *wsSession) drainTCP() error {
	for s.tcpWriting {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case result := <-s.tcpWritten:
			if err := s.finishTCPWrite(result, time.Now()); err != nil {
				return err
			}
			s.dispatchTCP()
		}
	}
	return nil
}

// lifecycleLoop is the sole owner of generation changes, offsets and timers.
// The socket writer can block without preventing inbound ACK processing.
func (s *wsSession) lifecycleLoop() error {
	s.nextReport = time.Now().Add(time.Minute)
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for s.ctx.Err() == nil {
		s.dispatchTCP()
		// Prefer an already completed local write before taking a new CONNECT
		// snapshot or producing a control reply.
		select {
		case result := <-s.tcpWritten:
			if err := s.finishTCPWrite(result, time.Now()); err != nil {
				return err
			}
			continue
		default:
		}
		if err := s.onTime(time.Now()); err != nil {
			return err
		}
		// onTime may block in replace. Arm replay progress from reattachment,
		// without moving the overall recovery deadline.
		s.schedule(time.Now())
		due := s.nextReport
		ackDue, nackDue := s.ackDue, s.nackDeadline()
		if s.writing || !s.wakeWrite.IsZero() {
			ackDue, nackDue = time.Time{}, time.Time{}
		}
		for _, t := range []time.Time{s.nextRotate, s.nextPing, ackDue, nackDue, s.wakeWrite, s.gapDeadline(), s.earlyDue, s.proofDue, s.progressDue, s.recoverUntil} {
			if !t.IsZero() && t.Before(due) {
				due = t
			}
		}
		timer.Reset(time.Until(due))
		events := s.events
		// A conforming YC sender stops at 384 KiB without credit. Beyond
		// that (or on raw WS), reserve space for one full frame and let
		// the socket apply backpressure. TCP completions use their own channel.
		if s.rxQueued-s.rxAck > defaultRxLimit-MaxWSMessageSize || len(s.rxReady) >= 4096 {
			events = nil
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-timer.C:
		case result := <-s.tcpWritten:
			if err := s.finishTCPWrite(result, time.Now()); err != nil {
				return err
			}
		case r := <-s.local:
			s.reading = false
			if r.err != nil && !errors.Is(r.err, io.EOF) {
				return r.err
			}
			s.eof = r.err != nil
			if err := s.enqueue(r.data); err != nil {
				return err
			}
			s.stats.txPeak = max(s.stats.txPeak, len(s.pending))
		case r := <-s.rotation:
			s.rotation = nil
			if err := s.completeRotation(r); err != nil {
				return err
			}
		case e := <-s.writes:
			if err := s.apply(e); err != nil {
				return err
			}
		case e := <-events:
			if err := s.apply(e); err != nil {
				return err
			}
		}
	}
	return s.ctx.Err()
}

func (s *wsSession) gapDeadline() time.Time {
	if s.gapSince.IsZero() {
		return time.Time{}
	}
	d := s.shim.cfg.gapTimeout
	if s.gapReplayed {
		d = s.shim.cfg.progressTimeout
	}
	return s.gapSince.Add(d)
}

// A zero deadline disables the timer. Additional out-of-order packets do
// not postpone it. No selective requests during continuity proof or replay.
func (s *wsSession) nackDeadline() time.Time {
	if !s.sr.enabled || s.gapSince.IsZero() || s.gapReplayed || s.reconnecting.Load() || !s.proofDue.IsZero() || s.peerAck < s.replayEnd {
		return time.Time{}
	}
	switch s.sr.attempts {
	case 0:
		return s.gapSince.Add(100 * time.Millisecond)
	case 1:
		return s.sr.retryAt
	default:
		return time.Time{}
	}
}

func expired(t, now time.Time) bool { return !t.IsZero() && !now.Before(t) }

func (s *wsSession) onTime(now time.Time) error {
	if expired(s.proofDue, now) {
		return errContinuity
	}
	if expired(s.recoverUntil, now) {
		if s.rotation != nil {
			// The attempt has its own deadline. Consume its outcome without
			// discarding a still-live socket on a known HTTP refusal.
			select {
			case <-s.ctx.Done():
				return s.ctx.Err()
			case r := <-s.rotation:
				s.rotation = nil
				if r.err != nil && s.retainOnRefusal(r.err) {
					s.recoverUntil = time.Time{}
					s.rotateBackoff = 0
					s.nextRotate = now.Add(s.shim.cfg.RotateAfter)
					return nil
				}
				if r.err != nil {
					return errContinuity
				}
				return s.completeRotation(r)
			}
		}
		if s.reconnecting.Load() {
			return errContinuity
		}
		if s.rotateBackoff > 0 {
			// End this soft retry cycle while the old socket still works.
			s.rotateBackoff = 0
			s.nextRotate = now.Add(s.shim.cfg.RotateAfter)
		}
		s.recoverUntil = time.Time{}
	}
	if expired(s.gapDeadline(), now) {
		if s.gapReplayed {
			return errors.New("WS RX gap persisted after replay")
		}
		return s.replace(false)
	}
	if expired(s.earlyDue, now) {
		s.earlyDue = time.Time{}
		if s.shim.startupTrace.Load() != nil && s.writtenEnd > s.peerAck && !s.earlySent && !s.probed && !s.probePending {
			s.ping = true
			s.earlyPending = true
		}
	}
	if expired(s.progressDue, now) {
		if !s.probed {
			s.ping, s.probePending = true, true
			s.earlyPending = false
			s.shim.MarkStartup("probe_due")
			s.progressDue = time.Time{}
		} else if !s.sawCumulative && s.sawLegacyReply && !s.writing && s.proofDue.IsZero() && !s.replayed {
			// Live-only compatibility: release the written prefix only after
			// disabling resume. Never treat those bytes as acknowledged.
			s.legacy = true
			s.pending = s.pending[s.cursor-s.peerAck:]
			s.progressDue = time.Time{}
			s.shim.log("WARN", "WS bridge lacks cumulative ACK; resume disabled for this TCP stream")
		} else if s.replayed {
			return errors.New("WS cumulative ACK did not progress after replay")
		} else {
			s.replayed = true
			return s.replace(false)
		}
	}
	if expired(s.nextRotate, now) {
		return s.replace(true)
	}
	if expired(s.nextPing, now) {
		s.ping = true
		s.nextPing = now.Add(s.shim.cfg.PingInterval)
	}
	if expired(s.nextReport, now) {
		stats := s.formatStats() + s.stats.summary()
		s.shim.lastStats.Store(stats)
		s.shim.log("INFO", stats)
		s.nextReport = now.Add(time.Minute)
	}
	return nil
}

func (s *wsSession) replace(soft bool) error {
	if soft && s.rxAck == 0 && s.tcpWriting && !s.raw {
		s.rotateOnProgress = true
		s.nextRotate = time.Time{}
		return nil
	}
	if s.gapReplayed {
		if !soft {
			return errors.New("WS disconnected without RX replay progress")
		}
		s.nextRotate = time.Time{}
		return nil
	}
	if s.refused != nil && (terminal(s.refused) || s.rxAck == s.refusedAt) {
		if !soft {
			return s.refused
		}
		s.nextRotate = time.Time{}
		return nil
	}
	if s.legacy && !s.raw {
		if soft {
			s.nextRotate = time.Time{}
			return nil
		}
		return errContinuity
	}
	if s.rotation != nil {
		if soft {
			s.nextRotate = time.Time{}
			return nil
		}
		// Old socket failed while its successor was negotiating. Never issue
		// concurrent CONNECTs for the same stream; consume this attempt first.
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case r := <-s.rotation:
			s.rotation = nil
			if r.err == nil {
				return s.completeRotation(r)
			}
			if !retryDial(r.err) {
				return r.err
			}
		}
	}
	if s.recoverUntil.IsZero() {
		s.recoverUntil = time.Now().Add(s.shim.cfg.ReconnectGrace)
	}
	if soft && !s.raw && s.rxAck > 0 && !s.bridgeRotate {
		s.startRotation()
		return nil
	}
	s.reconnecting.Store(true)
	started := time.Now()
	ctx, cancel := context.WithDeadline(s.ctx, s.recoverUntil)
	defer cancel()
	if !soft {
		s.detach()
		// A zero CONNECT offset can create a different upstream. Wait for
		// the first local write only when the old transport is already gone.
		if s.rxAck == 0 && s.tcpWriting && !s.raw {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case result := <-s.tcpWritten:
				if err := s.finishTCPWrite(result, time.Now()); err != nil {
					return err
				}
				s.dispatchTCP()
			}
		}
	}
	for backoff := 500 * time.Millisecond; ctx.Err() == nil; backoff = min(2*backoff, 4*time.Second) {
		c, err := s.dial(ctx, true, s.rxAck)
		if err == nil {
			s.reattach(c, started, s.recoveryReason(soft))
			return nil
		}
		if soft {
			if s.retainOnRefusal(err) {
				return nil
			}
			soft = false
			s.detach()
		}
		if !retryDial(err) {
			return err
		}
		s.shim.log("WARN", "WS reconnect attempt failed: "+err.Error())
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
	}
	return errors.New("WS reconnect grace expired")
}

func (s *wsSession) schedule(now time.Time) {
	if s.proofDue.IsZero() && (s.peerAck >= s.replayEnd || s.raw) && !s.gapReplayed {
		s.reconnecting.Store(false)
		// A succession of upgrades followed immediately by EOF must share
		// the same budget. A stable idle socket needs no traffic to qualify.
		if s.rotation == nil && s.rotateBackoff == 0 && now.Sub(s.lastAttach) >= min(time.Second, s.shim.cfg.ReconnectGrace/2) {
			s.recoverUntil = time.Time{}
		}
	}
	if !s.reading && !s.eof && len(s.pending) < s.shim.cfg.txLimit {
		limit := MaxRawChunkSize
		if s.raw {
			limit = 32768
		}
		s.reading = true
		s.credit <- min(limit, s.shim.cfg.txLimit-len(s.pending))
	}
	if !s.raw && !s.legacy && s.progressDue.IsZero() && !s.probePending && s.writtenEnd > s.peerAck {
		s.progressDue = now.Add(s.shim.cfg.progressTimeout)
		if !s.earlySent && s.gen == 1 && s.shim.startupTrace.Load() != nil && s.shim.cfg.progressTimeout > time.Second {
			s.earlyDue = now.Add(time.Second)
		}
	}
	if s.writing {
		return
	}
	if s.earlyPending && s.shim.startupTrace.Load() == nil {
		s.earlyPending = false
		s.ping = s.sr.probe
	}
	s.wakeWrite = time.Time{}
	if s.control != nil {
		s.writing = true
		s.out <- *s.control
		s.control = nil
		return
	}
	canSendData := s.cursor < s.txSeq && s.proofDue.IsZero()
	nackReady := expired(s.nackDeadline(), now)
	if now.Before(s.nextWrite) && (s.pong || s.ping || nackReady || canSendData || expired(s.ackDue, now) || s.eof) {
		s.wakeWrite = s.nextWrite
		return
	}
	var msg outbound
	switch {
	case s.pong:
		msg.Type = "pong"
		s.pong = false
	case s.ping:
		msg.Type = "ping"
		msg.probe = s.probePending
		msg.early = s.earlyPending
		s.earlyPending = false
		if s.sr.probe {
			msg.SR = 1
			s.sr.probe = false
		}
		s.ping = false
	case nackReady:
		// Resolve the nearest range only after both writer and rate limiter
		// are ready. Nothing is enqueued while waiting for the write slot.
		from, to, ok := s.missingRange()
		if !ok {
			return
		}
		msg.nack = &nackRequest{Type: "nack", SID: s.sid, From: from, To: to}
		msg.gapStart = s.gapSince
		s.writing = true
		s.out <- msg
		return
	case canSendData:
		msg = s.nextData()
	case !s.raw && expired(s.ackDue, now) && s.rxAck > s.sentAck:
		msg.Type = "ack"
	case s.eof && s.cursor == s.txSeq:
		msg.Type = "close"
		msg.Code = 1000
	default:
		return
	}
	if msg.Type != "data" {
		msg.Seq = s.txSeq
	}
	msg.SID = s.sid
	msg.Ack = s.rxAck
	s.writing = true
	s.out <- msg
}

func (s *wsSession) apply(e event) error {
	if e.gen != s.gen {
		return nil
	}
	if e.op == opPing {
		// RFC 6455 permits replying to just the most recent outstanding Ping.
		s.control = &outbound{opcode: opPong, binary: e.data}
		return nil
	}
	if e.err != nil {
		var closeErr *CloseError
		if errors.As(e.err, &closeErr) {
			s.control = &outbound{opcode: opClose, binary: []byte{byte(closeErr.Code >> 8), byte(closeErr.Code)}}
			return nil
		}
		return s.replace(false)
	}
	if msg := e.written; msg != nil {
		s.writing = false
		now := time.Now()
		if !msg.started.IsZero() {
			s.stats.maxWrite = max(s.stats.maxWrite, now.Sub(msg.started))
		}
		if msg.opcode == opClose {
			return s.replace(false)
		}
		if msg.opcode == opPong {
			return nil
		}
		if !s.raw {
			s.nextWrite = time.Now().Add(s.shim.cfg.timings().writeGap)
		}
		if msg.nack != nil {
			// An immediate reply can close this gap before the write event.
			s.stats.nacks++
			s.shim.MarkStartup("nack")
			if msg.gapStart == s.gapSince {
				s.sr.attempts++
				if s.sr.attempts == 1 {
					s.sr.retryAt = time.Now().Add(300 * time.Millisecond)
				} else {
					s.sr.retryAt = time.Time{}
				}
			}
			return nil
		}
		s.sentAck = max(s.sentAck, msg.Ack)
		if s.sentAck >= s.urgentAckAt {
			s.urgentAckAt = 0
		}
		if s.sentAck >= s.rxAck {
			s.ackDue = time.Time{}
		}
		if msg.Type == "close" {
			return io.EOF
		}
		switch msg.Type {
		case "ping":
			s.stats.lastPing = now
			if msg.early {
				s.earlySent = true
				s.shim.MarkStartup("early_ping")
				s.stats.earlyPings++
			}
			if msg.probe && s.probePending {
				s.probePending = false
				s.probed = true
				s.stats.probes++
				if s.gen == 1 && s.rxAck == 0 {
					s.startup.progressProbe = true
				}
				s.progressDue = now.Add(s.shim.cfg.progressTimeout)
			}
			s.shim.MarkStartup("ping")
		case "ack":
			s.shim.MarkStartup("ack_out")
		case "data":
			s.writtenEnd = max(s.writtenEnd, msg.end)
			if s.writtenEnd > s.peerAck && s.stats.waitSince.IsZero() {
				s.stats.waitSince = now
			}
			s.shim.MarkStartup("ws_sent")
			if s.gen == 1 && msg.Seq == 0 && s.startup.firstTX.IsZero() {
				s.startup.firstTX = time.Now()
			}
			s.cursor = max(s.cursor, msg.end)
			if s.raw || s.legacy {
				s.pending = s.pending[msg.end-(s.txSeq-uint64(len(s.pending))):]
			}
		}
		return nil
	}
	if s.raw && e.op == opBinary {
		s.lastData = time.Now()
		return s.queueTCP(e.data)
	}
	if e.op != opText {
		return nil
	}
	var env struct {
		Envelope
		Ack        *uint64         `json:"ack"`
		Capability json.RawMessage `json:"sr"`
	}
	if json.Unmarshal(e.data, &env) != nil {
		s.badJSON++
		return errors.New("WS invalid JSON envelope")
	}
	if env.SID != "" && env.SID != s.sid {
		return errors.New("WS unexpected session identifier")
	}
	if env.Ack != nil && !s.raw {
		if *env.Ack <= s.sentEnd && *env.Ack > 0 {
			if s.gen == 1 && !s.sawCumulative {
				s.startup.firstACK = time.Now()
			}
			s.sawCumulative = true
		}
		before := s.peerAck
		s.acknowledge(*env.Ack)
		if s.peerAck > before {
			s.stats.acknowledged(s.writtenEnd > s.peerAck)
			if s.probePending || s.earlyPending {
				s.ping = s.sr.probe
			}
			s.probePending = false
			s.earlyPending = false
			s.earlyDue = time.Time{}
			if s.peerAck == s.sentEnd {
				s.shim.MarkStartup("ack_all")
			} else {
				s.shim.MarkStartup("ack_part")
			}
		}
	} else if env.Type == "pong" && (s.probed || s.probePending && !s.ping) {
		s.sawLegacyReply = true
	}
	if !s.proofDue.IsZero() && env.Ack != nil && *env.Ack > 0 && *env.Ack >= s.peerAck && *env.Ack <= s.sentEnd {
		s.proofDue = time.Time{}
	}
	switch env.Type {
	case "data":
		if !s.proofDue.IsZero() {
			return errContinuity
		}
		b, err := base64.StdEncoding.DecodeString(env.Data)
		if err != nil {
			s.badBase64++
			return errors.New("WS invalid base64 payload")
		}
		s.lastData = time.Now()
		if s.gen == 1 && len(b) > 0 && s.startup.firstRX.IsZero() {
			s.startup.firstRX = s.lastData
		}
		s.shim.MarkStartup("ws_rx")
		return s.handleRxData(env.Seq, b)
	case "ping":
		s.pong = true
	case "pong":
		s.shim.MarkStartup("pong")
		s.lastPong = time.Now()
		if !s.stats.lastPing.IsZero() {
			s.stats.pongDelay = s.lastPong.Sub(s.stats.lastPing)
			s.stats.lastPing = time.Time{}
		}
		if !s.raw && !s.sr.probe && env.SID == s.sid && string(env.Capability) == "1" {
			s.sr.enabled = true
		}
		if !s.proofDue.IsZero() {
			return errContinuity
		}
	case "rotate":
		if s.rotateBackoff > 0 && time.Now().Before(s.nextRotate) {
			return nil
		}
		// The bridge may send close 1012 immediately after rotate. Do not
		// continue reading that generation while accepting its replacement.
		if s.rotation != nil {
			return s.replace(false)
		}
		s.bridgeRotate = true
		err := s.replace(true)
		s.bridgeRotate = false
		return err
	case "close":
		if env.Code == 1012 && s.rotation != nil {
			return s.replace(false)
		}
		msg := fmt.Sprintf("WS bridge close code=%d", env.Code)
		if env.Code == 1002 || env.Code == 1009 {
			s.markTerminal()
		}
		if len(s.rxPending) > 0 {
			return errors.New(msg + " with unresolved RX gap")
		}
		if env.Code == 1000 {
			s.shim.closeReason.Store(msg)
			return io.EOF
		}
		return errors.New(msg)
	}
	return nil
}

func (s *wsSession) reattach(c *wsConn, started time.Time, reason string) {
	s.install(c)
	s.stats.reattaches++
	// Rotation may have negotiated an older offset while the previous
	// reader kept making progress. Advertise the committed prefix again.
	if reason == "rotate" && !s.raw && s.rxAck > 0 {
		s.sentAck = 0
		s.ackDue = time.Now()
	}
	s.replayEnd = s.sentEnd
	if !s.raw {
		s.cursor = s.peerAck
	}
	if !s.raw && s.rxAck == 0 {
		// A new upstream is legal at ack=0. Require evidence of bytes
		// accepted on the old stream before sending ANY application data.
		s.proofDue = time.Now().Add(s.shim.cfg.progressTimeout)
		s.ping = true
	}
	if !s.gapSince.IsZero() && !s.gapReplayed {
		s.gapReplayed = true
		s.gapSince = time.Now()
	}
	s.progressDue = time.Time{}
	s.shim.log("INFO", fmt.Sprintf("WS reattached gen=%d rx_ack=%d peer_ack=%d reason=%s elapsed_ms=%d", s.gen, s.rxAck, s.peerAck, reason, time.Since(started).Milliseconds()))
}

func (s *wsSession) retainOnRefusal(err error) bool {
	var hs *HandshakeError
	// Only a known rejection leaves the existing connection intact.
	if errors.As(err, &hs) || terminal(err) {
		if !retryDial(err) {
			s.refused, s.refusedAt = err, s.rxAck
			s.nextRotate = time.Time{}
		} else {
			s.rotateBackoff = min(4*time.Second, max(500*time.Millisecond, 2*s.rotateBackoff))
			s.nextRotate = time.Now().Add(s.rotateBackoff)
		}
		s.reconnecting.Store(s.peerAck < s.replayEnd && !s.raw || !s.proofDue.IsZero())
		s.shim.log("WARN", "WS rotation refused; retaining current generation: "+err.Error())
		return true
	}
	return false
}
