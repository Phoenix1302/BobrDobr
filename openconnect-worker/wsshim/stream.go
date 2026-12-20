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
	rxAck, sentAck         uint64
	rxPending              map[uint64][]byte
	rxPendingBytes         int
	rxOooCount, rxDupCount uint64
	gapSince, ackDue       time.Time
	gapReplayed            bool
	lastPong, lastData     time.Time
	badJSON, badBase64     uint64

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
	return fmt.Sprintf("gen=%d tx_bytes=%d rx_bytes=%d seq=%d ack=%d ooo=%d dup=%d pending_chunks=%d pending_bytes=%d gap_age=%s peer_ack=%d tx_pending=%d last_data=%s last_pong=%s bad_json=%d bad_base64=%d",
		s.gen, s.txSeq, s.rxAck, s.txSeq, s.rxAck, s.rxOooCount, s.rxDupCount, len(s.rxPending), s.rxPendingBytes, age(s.gapSince), s.peerAck, len(s.pending), age(s.lastData), age(s.lastPong), s.badJSON, s.badBase64)
}

func (s *wsSession) handleRxData(seq uint64, raw []byte) error {
	end := seq + uint64(len(raw))
	if end < seq {
		return errors.New("WS RX seq overflow")
	}
	if end <= s.rxAck {
		s.rxDupCount++
		return nil
	}
	if seq > s.rxAck {
		if seq-s.rxAck > DefaultMaxRxLookahead {
			return errors.New("WS RX gap exceeded lookahead")
		}
		prev := s.rxPending[seq]
		if len(prev) >= len(raw) {
			s.rxDupCount++
			return nil
		}
		n := s.rxPendingBytes + len(raw) - len(prev)
		if n > DefaultMaxRxReorderBytes || prev == nil && len(s.rxPending) >= DefaultMaxRxReorderChunks {
			return errors.New("WS RX reorder buffer overflow")
		}
		s.rxPending[seq] = raw // freshly decoded, never reused by the reader
		s.rxPendingBytes = n
		s.rxOooCount++
		if s.gapSince.IsZero() {
			s.gapSince = time.Now()
		}
		return nil
	}
	for {
		if seq < s.rxAck {
			s.rxDupCount++
		}
		if skip := s.rxAck - seq; skip < uint64(len(raw)) {
			if err := s.writeAllTCP(raw[skip:]); err != nil {
				return err
			}
			s.rxAck = seq + uint64(len(raw))
			if s.ackDue.IsZero() {
				s.ackDue = time.Now().Add(150 * time.Millisecond)
			}
		}
		// Any overlapping chunk is safe: its delivered prefix is trimmed.
		raw = nil
		for offset, chunk := range s.rxPending {
			if offset <= s.rxAck {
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
	s.gapReplayed = false
	if s.nextRotate.IsZero() && s.refused == nil && !s.legacy {
		s.nextRotate = time.Now().Add(s.shim.cfg.RotateAfter)
	}
	s.gapSince = time.Time{}
	if len(s.rxPending) != 0 {
		s.gapSince = time.Now()
	}
	return nil
}

func (s *wsSession) writeAllTCP(data []byte) error {
	_ = s.tcpConn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	for len(data) > 0 {
		n, err := s.tcpConn.Write(data)
		if err != nil {
			return errors.New("WS local TCP write failed")
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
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
	for {
		select {
		case <-s.ctx.Done():
			return
		case size := <-s.credit:
			buf := make([]byte, size)
			_ = s.tcpConn.SetReadDeadline(time.Time{})
			n, err := s.tcpConn.Read(buf)
			if !s.raw && err == nil && n < size {
				_ = s.tcpConn.SetReadDeadline(time.Now().Add(DefaultCoalesceWindow))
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
