package wsshim

import (
	"fmt"
	"slices"
	"time"
)

// Owned by lifecycleLoop. Samples measure time until the next cumulative
// advance while completed writes are outstanding, not individual frame RTT.
type transportStats struct {
	waitSince, lastPing                                      time.Time
	maxWrite, pongDelay, maxACK                              time.Duration
	samples                                                  [128]int64
	advances, probes, earlyPings, nacks, repairs, reattaches uint64
	txPeak                                                   int
}

func (m *transportStats) resetFlight() {
	m.waitSince = time.Time{}
	m.lastPing = time.Time{}
}

func (m *transportStats) acknowledged(pending bool) {
	now := time.Now()
	if !m.waitSince.IsZero() {
		delay := now.Sub(m.waitSince)
		m.maxACK = max(m.maxACK, delay)
		m.samples[m.advances%128] = delay.Milliseconds()
		m.advances++
	}
	m.waitSince = time.Time{}
	if pending {
		m.waitSince = now
	}
}

func (m *transportStats) summary() string {
	a := m.samples
	v := a[:min(m.advances, 128)]
	var p50, p95 int64
	if len(v) > 0 {
		slices.Sort(v)
		p50 = v[(len(v)-1)/2]
		p95 = v[(95*len(v)-1)/100]
	}
	return fmt.Sprintf(" ack_ms_p50=%d p95=%d max=%d ws_write_max_ms=%d tx_peak=%d probes=%d early=%d pong_ms=%d nacks=%d repaired_gaps=%d reattachments=%d", p50, p95, m.maxACK.Milliseconds(), m.maxWrite.Milliseconds(), m.txPeak, m.probes, m.earlyPings, m.pongDelay.Milliseconds(), m.nacks, m.repairs, m.reattaches)
}
