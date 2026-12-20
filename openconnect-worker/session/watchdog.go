package session

import (
	"crypto/rand"
	"fmt"
	"net"
	"sync"
	"time"

	"openconnect-worker/base"
	"openconnect-worker/proto"
)

const probeTimeout = 15 * time.Second

type healthState struct {
	sync.Mutex
	tx, rx, sent, received, dropped, tunDrops       uint64
	lastSent, lastResponse, lastDataIn, lastDataOut time.Time
	queued, awaiting, nextProbe, nextDTLS           time.Time
	tunBlocked, lastDrop, inFull, outFull, writing  time.Time
	missed                                          int
	graceUntil                                      time.Time
}

func (c *ConnSession) RecordReceived(kind byte, size int) {
	h := &c.health
	h.Lock()
	defer h.Unlock()
	h.rx += uint64(size)
	switch kind {
	case 0:
		h.lastDataIn = time.Now()
	case 4:
		h.received++
		h.lastResponse = time.Now()
	default:
		return // keepalives alone are not proof of a working tunnel
	}
	h.awaiting = time.Time{}
	h.missed = 0
	c.verifyOnce.Do(func() { close(c.Verified) })
}

func (c *ConnSession) RecordSent(kind byte, size int, started time.Time) {
	h := &c.health
	h.Lock()
	defer h.Unlock()
	h.tx += uint64(size)
	h.writing = time.Time{}
	h.outFull = time.Time{}
	switch kind {
	case 0:
		h.lastDataOut = time.Now()
	case 3:
		h.sent++
		h.queued = time.Time{}
		h.lastSent = time.Now()
		// A loopback response may arrive before Write returns.
		if h.lastResponse.Before(started) && h.lastDataIn.Before(started) {
			h.awaiting = h.lastSent
		}
	}
}

func (c *ConnSession) BeginWrite() time.Time {
	h := &c.health
	h.Lock()
	defer h.Unlock()
	h.writing = time.Now()
	return h.writing
}

func (c *ConnSession) RecordTunWrite(n, want int) {
	h := &c.health
	h.Lock()
	if n == want {
		h.tunBlocked = time.Time{}
		h.inFull = time.Time{}
		h.Unlock()
		return
	}
	h.tunDrops++
	h.lastDrop = time.Now()
	first := h.tunBlocked.IsZero()
	if first {
		h.tunBlocked = time.Now()
	}
	h.Unlock()
	if first {
		base.Warn("Wintun short write; dropped packet", n, want)
	}
}

func age(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return time.Since(t).Round(time.Second).String()
}

func (c *ConnSession) stats() string {
	h := &c.health
	h.Lock()
	defer h.Unlock()
	return fmt.Sprintf("CSTP tx=%d rx=%d data_out=%s data_in=%s write_age=%s DPD sent=%d responses=%d missed=%d skipped=%d last_sent=%s last_response=%s queues(in/tls/dtls)=%d/%d/%d tun_drops=%d",
		h.tx, h.rx, age(h.lastDataOut), age(h.lastDataIn), age(h.writing), h.sent, h.received, h.missed, h.dropped, age(h.lastSent), age(h.lastResponse), len(c.PayloadIn), len(c.PayloadOutTLS), len(c.PayloadOutDTLS), h.tunDrops)
}

func dpdInterval(seconds int) time.Duration {
	return time.Duration(max(5, seconds-5)) * time.Second
}

// check runs independently of socket and TUN I/O. At most one probe is queued.
func (c *ConnSession) check(now time.Time) (bool, string) {
	recovering := c.Reconnecting != nil && c.Reconnecting()
	h := &c.health
	h.Lock()
	defer h.Unlock()
	if c.DtlsConnected.Load() && c.DTLSDpdTime > 0 && !now.Before(h.nextDTLS) {
		select {
		case c.PayloadOutDTLS <- &proto.Payload{Type: 3}:
			h.nextDTLS = now.Add(dpdInterval(c.DTLSDpdTime))
		default:
			h.dropped++
		}
	}
	trackFull := func(q chan *proto.Payload, since *time.Time) {
		if len(q) < cap(q) {
			*since = time.Time{}
		} else if since.IsZero() {
			*since = now
		}
	}
	trackFull(c.PayloadIn, &h.inFull)
	trackFull(c.PayloadOutTLS, &h.outFull)
	if recovering && h.graceUntil.IsZero() {
		h.graceUntil = now.Add(time.Minute)
	}
	if !recovering && !h.graceUntil.IsZero() {
		if h.missed >= 3 {
			h.missed = 2
			h.nextProbe = now
		}
		h.graceUntil = time.Time{}
	}
	if now.Sub(h.lastDrop) > probeTimeout {
		h.tunBlocked = time.Time{}
	}
	for _, since := range []time.Time{h.inFull, h.outFull, h.tunBlocked, h.queued, h.writing} {
		if !since.IsZero() && now.Sub(since) >= 3*probeTimeout {
			if recovering && now.Before(h.graceUntil) {
				return true, ""
			}
			return true, "stalled packet queue or Wintun writer"
		}
	}
	slow := func(t time.Time) bool { return !t.IsZero() && now.Sub(t) >= probeTimeout }
	suspect := slow(h.tunBlocked) || slow(h.inFull) || slow(h.outFull) || slow(h.writing)
	if c.TLSDpdTime <= 0 {
		return suspect, ""
	}
	if !h.awaiting.IsZero() && now.Sub(h.awaiting) >= probeTimeout {
		h.missed++
		h.awaiting = time.Time{}
		h.nextProbe = now
	}
	if h.missed >= 3 {
		if recovering && now.Before(h.graceUntil) {
			return true, ""
		}
		return true, "three unanswered CSTP probes"
	}
	if !now.Before(h.nextProbe) && h.queued.IsZero() && h.awaiting.IsZero() {
		select {
		case c.PayloadOutTLS <- &proto.Payload{Type: 3}:
			h.queued = now
			h.nextProbe = now.Add(dpdInterval(c.TLSDpdTime))
		default:
			h.dropped++
		}
	}
	return suspect || h.missed > 0 || (!h.queued.IsZero() && now.Sub(h.queued) >= probeTimeout), ""
}

func (c *ConnSession) StartWatchdog(verify bool) {
	now := time.Now()
	c.health.Lock()
	c.health.nextProbe = now.Add(dpdInterval(c.TLSDpdTime))
	c.health.nextDTLS = now.Add(dpdInterval(c.DTLSDpdTime))
	if verify {
		c.health.nextProbe = now
	}
	c.health.Unlock()
	if verify && c.TLSDpdTime > 0 {
		c.check(now)
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		lastLog := now
		checking := false
		for {
			select {
			case <-c.CloseChan:
				return
			case now := <-ticker.C:
				suspect, failure := c.check(now)
				if suspect != checking {
					checking = suspect
					if checking {
						base.Warn("[health] checking", c.stats())
						if len(c.DNS) > 0 {
							go c.checkDNS()
						}
					} else {
						base.Info("[health] restored", c.stats())
					}
				}
				if now.Sub(lastLog) >= time.Minute {
					base.Info("[health]", c.stats())
					if !checking && len(c.DNS) > 0 {
						go c.checkDNS()
					}
					lastLog = now
				}
				if failure != "" {
					base.Error("[health] stalled:", failure, c.stats())
					c.Close()
					return
				}
			}
		}
	}()
}

// Diagnostic only: bind to the VPN IP and ask the supplied resolver for root NS.
func (c *ConnSession) checkDNS() {
	local, remote := net.ParseIP(c.VPNAddress), net.ParseIP(c.DNS[0])
	if local == nil || remote == nil {
		return
	}
	conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: local}, &net.UDPAddr{IP: remote, Port: 53})
	if err != nil {
		base.Warn("[health] VPN DNS unreachable")
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	q := []byte{0, 0, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 1}
	rand.Read(q[:2])
	var buf [512]byte
	if _, err = conn.Write(q); err == nil {
		n, readErr := conn.Read(buf[:])
		if readErr == nil && n >= 12 && buf[0] == q[0] && buf[1] == q[1] && buf[2]&128 != 0 {
			base.Info("[health] VPN DNS response rcode", buf[3]&15)
			return
		}
	}
	base.Warn("[health] no valid VPN DNS response within 3s")
}
