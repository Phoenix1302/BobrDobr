package vpn

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Phoenix1302/BobrDobr/pkg/config"
)

func TestNetworkDetector_States(t *testing.T) {
	mkDetector := func(reachable map[string]bool) *NetworkDetector {
		d := NewNetworkDetector()
		d.timeout = 200 * time.Millisecond
		d.dialFn = func(ctx context.Context, addr string) (net.Conn, error) {
			if reachable[addr] {
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			}
			return nil, errors.New("connection refused")
		}
		return d
	}

	// 1. VPN reachable -> Normal
	d1 := mkDetector(map[string]bool{"vpn.example.com:443": true, "ya.ru:443": true})
	res1 := d1.Probe(context.Background(), "https://vpn.example.com/?secret", 443)
	if res1.State != NetEnvNormal || !res1.VPNReachable {
		t.Fatalf("expected normal, got %+v", res1)
	}

	// 2. VPN unreachable, domestic reference reachable -> Restricted
	d2 := mkDetector(map[string]bool{"vpn.example.com:443": false, "yandex.ru:443": true})
	res2 := d2.Probe(context.Background(), "vpn.example.com/?secret", 443)
	if res2.State != NetEnvRestricted || res2.VPNReachable || !res2.ReferenceReachable {
		t.Fatalf("expected restricted, got %+v", res2)
	}

	// 3. Nothing reachable -> Offline
	d3 := mkDetector(map[string]bool{})
	res3 := d3.Probe(context.Background(), "vpn.example.com", 443)
	if res3.State != NetEnvOffline {
		t.Fatalf("expected offline, got %+v", res3)
	}
	if !res3.IsFresh(DefaultNetworkProbeTTL) {
		t.Fatalf("expected fresh probe result")
	}
}

func TestResolveProbeTarget_PrefersOpenConnect(t *testing.T) {
	profiles := []config.Profile{
		{ID: "1", Protocol: config.ProtocolAmneziaWG, Server: "awg.example.com", Port: 51820, IsSubscription: true},
		{ID: "2", Protocol: config.ProtocolOpenConnect, Server: "oc.example.com/?camo", Port: 8443, IsSubscription: true},
	}
	host, port, ok := ResolveProbeTarget(profiles, "1")
	if !ok || host != "oc.example.com" || port != 8443 {
		t.Fatalf("expected oc.example.com:8443, got %s:%d (ok=%v)", host, port, ok)
	}
}

func TestIsAuthError(t *testing.T) {
	if !IsAuthError("Authentication failed: invalid credentials") {
		t.Fatalf("expected auth error for invalid credentials")
	}
	if !IsAuthError("HTTP 403 Forbidden") {
		t.Fatalf("expected auth error for 403")
	}
	if IsAuthError("failed to connect: dial tcp timeout") {
		t.Fatalf("did not expect auth error for timeout")
	}
}

func TestOpenConnect_ParseLine_WsshimDiagnosticDoesNotMutateState(t *testing.T) {
	sup := NewOpenConnectSupervisor("openconnect-worker.exe", nil)
	sup.ParseLine("[openconnect-worker] CSTP tunnel established and ready.", "stdout")
	if sup.State() != StateConnected {
		t.Fatalf("expected connected state, got %s", sup.State())
	}

	var got Event
	sup.AddListener(func(ev Event) { got = ev })
	sup.ParseLine("[WSSHIM] [WARN] WS rotation refused: HTTP 403", "stdout")
	if sup.rejected {
		t.Fatal("auxiliary WS diagnostic disabled worker recovery")
	}
	if sup.State() != StateConnected {
		t.Fatalf("diagnostic line mutated supervisor state to %s", sup.State())
	}
	if got.Channel != "diag" || !strings.Contains(got.Message, "[WSSHIM]") {
		t.Fatalf("unexpected diagnostic event: %+v", got)
	}
}
