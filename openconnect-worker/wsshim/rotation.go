package wsshim

import (
	"context"
	"errors"
	"io"
	"net"
	"time"
)

// Retry only transient failures. A certificate failure or explicit bridge
// refusal must not be turned into another CONNECT on a different address.
func alternateAddress(err error) bool {
	if !retryDial(err) {
		return false
	}
	var hs *HandshakeError
	if errors.As(err, &hs) {
		return hs.StatusCode == 502 || hs.StatusCode == 503 || hs.StatusCode == 504
	}
	var op *net.OpError
	return errors.Is(err, errUpgradeRead) || errors.As(err, &op) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded)
}

type rotationResult struct {
	conn    *wsConn
	err     error
	started time.Time
}

// The worker owns only the new socket and a snapshot of the delivered
// prefix. The lifecycle owner keeps reading, acknowledging and writing.
func (s *wsSession) startRotation() {
	result := make(chan rotationResult)
	s.rotation = result
	s.nextRotate = time.Time{}
	offset := s.rxAck
	ctx, cancel := context.WithDeadline(s.ctx, s.recoverUntil)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		started := time.Now()
		conn, err := s.dial(ctx, true, offset)
		select {
		case result <- rotationResult{conn, err, started}:
		case <-s.ctx.Done():
			if conn != nil {
				conn.Close()
			}
		}
	}()
}

func (s *wsSession) completeRotation(r rotationResult) error {
	if r.err != nil {
		if s.retainOnRefusal(r.err) {
			return nil
		}
		if !retryDial(r.err) {
			return r.err
		}
		return s.replace(false)
	}
	if s.legacy {
		r.conn.Close()
		return errContinuity
	}
	s.reconnecting.Store(true)
	s.reattach(r.conn, r.started, "rotate")
	return nil
}

func (s *wsSession) recoveryReason(soft bool) string {
	switch {
	case soft:
		return "rotate"
	case !s.gapSince.IsZero():
		return "rx_gap"
	case s.replayed:
		return "ack_timeout"
	default:
		return "transport"
	}
}
