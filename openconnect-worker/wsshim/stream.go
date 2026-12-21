package wsshim

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// Only lifecycleLoop mutates the byte windows. The reader and writer pass
// immutable chunks; no state mutex is held during socket I/O or logging.
type byteStream struct {
	rxAck, rxQueued, sentAck uint64 // written, contiguous accepted (including active write), advertised
	rxReady                  [][]byte
	rxPeak                   uint64
	urgentAckAt              uint64
	rxPending                map[uint64][]byte
	rxPendingBytes           int
	rxOooCount, rxDupCount   uint64
	gapSince, ackDue         time.Time
	gapReplayed              bool
	lastPong, lastData       time.Time
	badJSON, badBase64       uint64

	// [peerAck,txSeq) is retained. sentEnd includes the in-flight write,
	// cursor is the next byte to write on the current generation.
	peerAck, txSeq, sentEnd, cursor uint64
	pending                         []byte
	progressDue                     time.Time
	probed, replayed, legacy        bool
}

func (s *wsSession) formatStats() string {
	age := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return time.Since(t).Round(time.Millisecond).String()
	}
	return fmt.Sprintf("gen=%d tx_bytes=%d rx_bytes=%d seq=%d ack=%d ooo=%d dup=%d pending_chunks=%d pending_bytes=%d rx_queue=%d rx_peak=%d gap_age=%s peer_ack=%d tx_pending=%d last_data=%s last_pong=%s bad_json=%d bad_base64=%d",
		s.gen, s.txSeq, s.rxAck, s.txSeq, s.rxAck, s.rxOooCount, s.rxDupCount, len(s.rxPending), s.rxPendingBytes, s.rxQueued-s.rxAck, s.rxPeak, age(s.gapSince), s.peerAck, len(s.pending), age(s.lastData), age(s.lastPong), s.badJSON, s.badBase64)
}

// The contiguous prefix includes the in-flight TCP write. Only a later
// buffered range proves a hole; neither slow TCP nor pong.seq is evidence.
func (s *byteStream) missingRange() (from, to uint64, ok bool) {
	from = s.rxQueued
	for start := range s.rxPending {
		if start > from && (!ok || start < to) {
			to, ok = start, true
		}
	}
	return
}

func (s *wsSession) handleRxData(seq uint64, raw []byte) error {
	end := seq + uint64(len(raw))
	if end < seq {
		return errors.New("WS RX seq overflow")
	}
	if end <= s.rxQueued || len(raw) == 0 {
		s.rxDupCount++
		return nil
	}
	if seq > s.rxQueued {
		if seq-s.rxQueued > DefaultMaxRxLookahead {
			return errors.New("WS RX gap exceeded lookahead")
		}
		if err := s.storeRange(seq, raw); err != nil {
			return err
		}
		s.recordRxPeak()
		s.rxOooCount++
		if s.gapSince.IsZero() {
			s.gapSince = time.Now()
		}
		return nil
	}
	pendingBefore := len(s.rxPending)
	for {
		if seq < s.rxQueued {
			s.rxDupCount++
		}
		if skip := s.rxQueued - seq; skip < uint64(len(raw)) {
			// Copy small suffixes so a replay cannot pin its full decoded buffer.
			suffix := raw[skip:]
			if len(suffix) < len(raw)/2 {
				suffix = append([]byte(nil), suffix...)
			}
			// Remove already charged overlap before testing the queue limit.
			// Otherwise a contiguous replay that covers pending bytes is counted twice.
			through := s.rxQueued + uint64(len(suffix))
			if uint64(s.rxPendingBytes+len(suffix))+s.rxQueued-s.rxAck > defaultRxLimit {
				for offset, part := range s.rxPending {
					if offset >= through {
						continue
					}
					delete(s.rxPending, offset)
					covered := min(through-offset, uint64(len(part)))
					s.rxPendingBytes -= int(covered)
					if covered < uint64(len(part)) {
						s.rxPending[through] = append([]byte(nil), part[covered:]...)
					}
				}
			}
			if err := s.queueTCP(suffix); err != nil {
				return err
			}
		}
		// Any overlapping chunk is safe: its delivered prefix is trimmed.
		raw = nil
		for offset, chunk := range s.rxPending {
			if offset <= s.rxQueued {
				seq, raw = offset, chunk
				delete(s.rxPending, offset)
				s.rxPendingBytes -= len(chunk)
				break
			}
		}
		if raw == nil {
			break
		}
	}
	if pendingBefore != 0 && len(s.rxPending) == pendingBefore {
		// A partial fill still leaves the original hole. Preserve both the
		// fallback deadline and the retry budget, even across short replies.
		return nil
	}
	if pendingBefore != 0 && s.sr.attempts > 0 {
		s.stats.repairs++
	}
	s.sr.attempts = 0
	s.sr.retryAt = time.Time{}
	if pendingBefore != 0 {
		s.urgentAckAt = s.rxQueued
	}
	s.gapReplayed = false
	if s.rotation == nil && s.nextRotate.IsZero() && s.refused == nil && !s.legacy {
		s.nextRotate = time.Now().Add(s.shim.cfg.RotateAfter)
	}
	s.gapSince = time.Time{}
	if len(s.rxPending) != 0 {
		s.gapSince = time.Now()
	}
	return nil
}

func (s *wsSession) recordRxPeak() {
	s.rxPeak = max(s.rxPeak, s.rxQueued-s.rxAck+uint64(s.rxPendingBytes))
}

func (s *wsSession) queueTCP(data []byte) error {
	// Normal YC flow control is the sender's bounded unacknowledged window.
	// Fail closed if a peer ignores the window instead of blocking controls
	// behind an unbounded number of inbound data messages.
	if s.rxQueued-s.rxAck+uint64(s.rxPendingBytes+len(data)) > defaultRxLimit || len(s.rxReady) >= 4096 {
		return errors.New("WS local TCP receive queue exceeded")
	}
	s.rxQueued += uint64(len(data))
	// An overlap may leave only a tiny suffix of a large allocation.
	if cap(data) > 2*len(data) {
		data = append([]byte(nil), data...)
	}
	s.rxReady = append(s.rxReady, data)
	s.recordRxPeak()
	return nil
}

type localWrite struct {
	n   int
	err error
}

func (s *wsSession) tcpWriter() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case data := <-s.tcpOut:
			n, err := writeLocalTCP(s.tcpConn, data)
			select {
			case s.tcpWritten <- localWrite{n, err}:
			case <-s.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}
}

func writeLocalTCP(conn net.Conn, data []byte) (int, error) {
	if err := conn.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return 0, err
	}
	total := 0
	for len(data) > 0 {
		n, err := conn.Write(data)
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
		data = data[n:]
	}
	return total, nil
}

func (s *wsSession) finishTCPWrite(result localWrite, now time.Time) error {
	s.tcpWriting = false
	if s.rotateOnProgress {
		s.nextRotate = now
		s.rotateOnProgress = false
	}
	if result.n > 0 && result.err == nil {
		s.shim.MarkStartup("tcp")
		if s.rxAck == 0 {
			s.logFirstDelivery(now)
		}
	}
	s.rxAck += uint64(result.n)
	if result.err != nil {
		return fmt.Errorf("WS local TCP write failed: %w", result.err)
	}
	if s.raw || s.rxAck <= s.sentAck {
		return nil
	}
	timing := s.shim.cfg.timings()
	threshold := timing.ackThreshold > 0 && s.rxAck-s.sentAck >= timing.ackThreshold
	gapClosed := s.urgentAckAt != 0 && s.rxAck >= s.urgentAckAt
	if threshold || gapClosed {
		s.ackDue = now
	} else if s.ackDue.IsZero() {
		s.ackDue = now.Add(timing.ackDelay)
	}
	return nil
}

func (s *byteStream) enqueue(chunk []byte) error {
	end := s.txSeq + uint64(len(chunk))
	if end < s.txSeq {
		return errors.New("WS TX seq overflow")
	}
	s.pending = append(s.pending, chunk...)
	s.txSeq = end
	return nil
}

func (s *byteStream) acknowledge(ack uint64) {
	if ack <= s.peerAck || ack > s.sentEnd || s.legacy {
		return
	}
	s.pending = s.pending[ack-s.peerAck:]
	s.peerAck = ack
	s.cursor = max(s.cursor, ack)
	s.progressDue = time.Time{}
	s.probed, s.replayed = false, false
}

func (s *wsSession) nextData() outbound {
	start := s.cursor
	n := min(s.txSeq-start, uint64(MaxRawChunkSize))
	if start < s.replayEnd {
		n = min(n, s.replayEnd-start)
	}
	if s.raw {
		n = min(s.txSeq-start, 32768)
	}
	// In legacy mode we keep only the current unsent tail.
	index := start - (s.txSeq - uint64(len(s.pending)))
	chunk := s.pending[index : index+n]
	end := start + n
	s.sentEnd = max(s.sentEnd, end)
	msg := outbound{Envelope: Envelope{Type: "data", Seq: start}, end: end}
	if s.raw {
		msg.binary = chunk
	} else {
		msg.Data = base64.StdEncoding.EncodeToString(chunk)
	}
	return msg
}

// One credit authorizes at most one bounded read. A full TX window stops
// loopback reads, not the WebSocket reader, ACK timer or keepalive.
func (s *wsSession) txLoop() {
	var lastRead time.Time
	// The next credit is issued only after enqueue copied the previous read.
	var scratch []byte
	for {
		select {
		case <-s.ctx.Done():
			return
		case size := <-s.credit:
			if cap(scratch) < size {
				scratch = make([]byte, size)
			}
			buf := scratch[:size]
			_ = s.tcpConn.SetReadDeadline(time.Time{})
			n, err := s.tcpConn.Read(buf)
			now := time.Now()
			window := s.shim.cfg.timings().coalesce
			// Send the first bytes of a burst immediately, then batch tight writes.
			if !s.raw && err == nil && n < size && now.Sub(lastRead) <= 2*window {
				_ = s.tcpConn.SetReadDeadline(now.Add(window))
				for n < size {
					var m int
					m, err = s.tcpConn.Read(buf[n:])
					n += m
					if err != nil {
						if e, ok := err.(net.Error); ok && e.Timeout() {
							err = nil
						}
						break
					}
				}
			}
			lastRead = time.Now()
			select {
			case s.local <- localRead{buf[:n], err}:
			case <-s.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}
}

// Pending ranges are disjoint. Merge before charging the bounded queue;
// preserve previously buffered data where a retransmit overlaps it.
func (s *wsSession) storeRange(seq uint64, data []byte) error {
	start, end := seq, seq+uint64(len(data))
	removed, count := 0, 0
	for pos, part := range s.rxPending {
		stop := pos + uint64(len(part))
		if stop < start || pos > end {
			continue
		}
		if pos <= seq && stop >= seq+uint64(len(data)) {
			s.rxDupCount++
			return nil
		}
		start = min(start, pos)
		end = max(end, stop)
		removed += len(part)
		count++
	}
	total := s.rxPendingBytes - removed + int(end-start)
	if uint64(total)+s.rxQueued-s.rxAck > defaultRxLimit || len(s.rxPending)-count >= DefaultMaxRxReorderChunks {
		return errors.New("WS RX reorder buffer overflow")
	}
	if count > 0 {
		merged := make([]byte, end-start)
		copy(merged[seq-start:], data)
		for pos, part := range s.rxPending {
			if pos >= start && pos < end {
				copy(merged[pos-start:], part)
				delete(s.rxPending, pos)
			}
		}
		data = merged
	}
	s.rxPending[start] = data
	s.rxPendingBytes = total
	return nil
}
