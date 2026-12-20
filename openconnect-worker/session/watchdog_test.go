package session

import (
	"net/http"
	"testing"
	"time"

	"openconnect-worker/base"
	"openconnect-worker/proto"
)

func TestWSRecoveryBoundsQueueGrace(t *testing.T) {
	c := new(Session).NewConnSession(&http.Header{})
	c.Reconnecting = func() bool { return true }
	start := c.BeginWrite()
	c.check(start)
	if suspect, reason := c.check(start.Add(50 * time.Second)); !suspect || reason != "" {
		t.Fatal("interrupted WS replay")
	}
	c.RecordReceived(4, 8)
	if _, reason := c.check(start.Add(61 * time.Second)); reason == "" {
		t.Fatal("incoming packet hid a blocked writer")
	}
}

func TestWatchdogMissingResponses(t *testing.T) {
	c := new(Session).NewConnSession(&http.Header{})
	c.TLSDpdTime = 90
	now := time.Now()
	for i := 0; i < 3; i++ {
		_, failure := c.check(now)
		if failure != "" || len(c.PayloadOutTLS) != 1 {
			t.Fatalf("probe %d: %s", i, failure)
		}
		<-c.PayloadOutTLS
		c.RecordSent(3, 8, now)
		now = now.Add(probeTimeout + time.Millisecond)
		c.RecordReceived(7, 8)
	}
	if _, failure := c.check(now); failure == "" {
		t.Fatal("keepalives masked failed probes")
	}
}

func TestTwoHoursOfIdleAndBusyTunnel(t *testing.T) {
	c := new(Session).NewConnSession(&http.Header{})
	c.TLSDpdTime = 90
	start := time.Now()
	for elapsed := time.Duration(0); elapsed < 2*time.Hour; elapsed += 5 * time.Second {
		now := start.Add(elapsed)
		if suspect, reason := c.check(now); suspect || reason != "" {
			t.Fatalf("unexpected failure at %v: %s", elapsed, reason)
		}
		select {
		case probe := <-c.PayloadOutTLS:
			c.RecordSent(probe.Type, 8, now)
			c.RecordReceived(4, 8)
		default:
		}
		if elapsed >= time.Hour {
			c.RecordSent(0, 1300, now)
			c.RecordReceived(0, 1300)
			c.RecordTunWrite(1292, 1292)
		}
	}
	if c.health.sent != 85 || c.health.received != c.health.sent {
		t.Fatalf("unexpected DPD cadence: %s", c.stats())
	}
}

func TestWatchdogDataOrResponseRestoresHealth(t *testing.T) {
	for _, kind := range []byte{0, 4} {
		c := new(Session).NewConnSession(&http.Header{})
		c.TLSDpdTime = 90
		now := time.Now()
		c.check(now)
		<-c.PayloadOutTLS
		c.RecordSent(3, 8, now)
		if suspect, _ := c.check(now.Add(16 * time.Second)); !suspect {
			t.Fatal("missing probe ignored")
		}
		<-c.PayloadOutTLS
		c.RecordSent(3, 8, now)
		c.RecordReceived(kind, 8)
		if suspect, failure := c.check(now.Add(32 * time.Second)); suspect || failure != "" {
			t.Fatal("healthy connection considered stalled")
		}
	}
}

func TestWatchdogFullQueueAndIdle(t *testing.T) {
	base.InitLog()
	c := new(Session).NewConnSession(&http.Header{})
	now := time.Now()
	c.RecordTunWrite(0, 100)
	if suspect, _ := c.check(now.Add(time.Hour)); suspect || len(c.PayloadOutTLS) > 0 {
		t.Fatal("disabled DPD on idle tunnel")
	}
	c.TLSDpdTime = 90
	for len(c.PayloadOutTLS) < cap(c.PayloadOutTLS) {
		c.PayloadOutTLS <- &proto.Payload{}
	}
	c.check(now)
	if c.health.dropped != 1 || c.health.sent != 0 {
		t.Fatal("miscounted skipped DPD")
	}
	if _, failure := c.check(now.Add(time.Minute)); failure == "" {
		t.Fatal("blocked queue undetected")
	}
}

func TestBusyWriterAndTransportRecovery(t *testing.T) {
	c := new(Session).NewConnSession(&http.Header{})
	now := time.Now()
	for len(c.PayloadOutTLS) < cap(c.PayloadOutTLS) {
		c.PayloadOutTLS <- &proto.Payload{}
	}
	c.check(now)
	c.RecordSent(0, 128, now)
	if suspect, reason := c.check(now.Add(time.Minute)); suspect || reason != "" {
		t.Fatal("busy writer counted as stalled")
	}
	for len(c.PayloadOutTLS) > 0 {
		<-c.PayloadOutTLS
	}
	c.TLSDpdTime = 90
	c.health.missed = 3
	reconnecting := true
	c.Reconnecting = func() bool { return reconnecting }
	if _, reason := c.check(now); reason != "" {
		t.Fatal("interrupted WS recovery")
	}
	reconnecting = false
	if _, reason := c.check(now.Add(5 * time.Second)); reason != "" || len(c.PayloadOutTLS) != 1 {
		t.Fatal("did not verify reconnected transport")
	}
	c.RecordReceived(4, 8)
	select {
	case <-c.Verified:
	default:
		t.Fatal("missing verification")
	}
}
