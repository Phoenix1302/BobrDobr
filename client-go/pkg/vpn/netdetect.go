package vpn

import (
	"context"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Phoenix1302/BobrDobr/pkg/config"
)

// NetworkEnvState represents the detected direct connectivity state relative to VPN servers.
type NetworkEnvState string

const (
	NetEnvUnknown    NetworkEnvState = "unknown"
	NetEnvChecking   NetworkEnvState = "checking"
	NetEnvNormal     NetworkEnvState = "normal"
	NetEnvRestricted NetworkEnvState = "restricted"
	NetEnvOffline    NetworkEnvState = "offline"
)

// DefaultNetworkProbeTTL controls how long a network probe result is reused.
const DefaultNetworkProbeTTL = 120 * time.Second

// DefaultProbeTimeout limits each individual TCP reachability probe.
const DefaultProbeTimeout = 2500 * time.Millisecond

var defaultReferenceHosts = []string{"ya.ru", "yandex.ru"}

// NetworkProbeResult holds the outcome of a direct vs reference connectivity probe.
type NetworkProbeResult struct {
	State              NetworkEnvState `json:"state"`
	VPNReachable       bool            `json:"vpn_reachable"`
	ReferenceReachable bool            `json:"reference_reachable"`
	TargetHost         string          `json:"target_host,omitempty"`
	TargetPort         int             `json:"target_port,omitempty"`
	CheckedAt          time.Time       `json:"checked_at"`
}

// IsFresh reports whether the cached result is still within maxAge.
func (r NetworkProbeResult) IsFresh(maxAge time.Duration) bool {
	if r.State == "" || r.State == NetEnvUnknown || r.State == NetEnvChecking {
		return false
	}
	if maxAge <= 0 {
		maxAge = DefaultNetworkProbeTTL
	}
	return time.Since(r.CheckedAt) <= maxAge
}

// TCPDialFunc dials host:port within ctx for testing or custom network binding.
type TCPDialFunc func(ctx context.Context, addr string) (net.Conn, error)

// NetworkDetector performs fast, non-blocking reachability checks without delaying normal starts.
type NetworkDetector struct {
	timeout  time.Duration
	refHosts []string
	dialFn   TCPDialFunc

	mu     sync.RWMutex
	cached NetworkProbeResult
}

// NewNetworkDetector creates a NetworkDetector with sensible defaults.
func NewNetworkDetector() *NetworkDetector {
	dialer := &net.Dialer{Timeout: DefaultProbeTimeout}
	return &NetworkDetector{
		timeout:  DefaultProbeTimeout,
		refHosts: append([]string(nil), defaultReferenceHosts...),
		dialFn: func(ctx context.Context, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr)
		},
		cached: NetworkProbeResult{State: NetEnvUnknown},
	}
}

// Cached returns the last probe result.
func (d *NetworkDetector) Cached() NetworkProbeResult {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cached
}

// ResolveProbeTarget picks the best VPN host:port to probe (prefers OpenConnect TCP listener).
func ResolveProbeTarget(profiles []config.Profile, preferredID string) (string, int, bool) {
	// 1. Preferred OpenConnect profile
	for _, p := range profiles {
		if p.ID == preferredID && p.Protocol == config.ProtocolOpenConnect && p.Server != "" {
			if h := extractProbeHost(p.Server); h != "" {
				return h, normalizeProbePort(p.Port), true
			}
		}
	}
	// 2. Any OpenConnect profile (prefer subscription)
	for _, p := range profiles {
		if p.IsSubscription && p.Protocol == config.ProtocolOpenConnect && p.Server != "" {
			if h := extractProbeHost(p.Server); h != "" {
				return h, normalizeProbePort(p.Port), true
			}
		}
	}
	for _, p := range profiles {
		if p.Protocol == config.ProtocolOpenConnect && p.Server != "" {
			if h := extractProbeHost(p.Server); h != "" {
				return h, normalizeProbePort(p.Port), true
			}
		}
	}
	// 3. Fallback to any server host on port 443
	for _, p := range profiles {
		if p.ID == preferredID && p.Server != "" {
			if h := extractProbeHost(p.Server); h != "" {
				return h, 443, true
			}
		}
	}
	for _, p := range profiles {
		if p.Server != "" {
			if h := extractProbeHost(p.Server); h != "" {
				return h, 443, true
			}
		}
	}
	return "", 0, false
}

func normalizeProbePort(port int) int {
	if port >= 1 && port <= 65535 {
		return port
	}
	return 443
}

func extractProbeHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	if u, err := url.Parse(candidate); err == nil && u.Hostname() != "" {
		return strings.TrimSpace(u.Hostname())
	}
	s := strings.SplitN(trimmed, "?", 2)[0]
	s = strings.SplitN(s, "/", 2)[0]
	s = strings.SplitN(s, ":", 2)[0]
	return strings.TrimSpace(s)
}

// Probe tests VPN server reachability and reference domestic host reachability in parallel.
func (d *NetworkDetector) Probe(ctx context.Context, vpnHost string, vpnPort int) NetworkProbeResult {
	host := extractProbeHost(vpnHost)
	if host == "" {
		res := NetworkProbeResult{State: NetEnvUnknown, CheckedAt: time.Now()}
		d.storeResult(res)
		return res
	}
	port := normalizeProbePort(vpnPort)

	var (
		vpnOK bool
		refOK bool
		wg    sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		vpnOK = d.probeTCP(ctx, host, port)
	}()
	go func() {
		defer wg.Done()
		refOK = d.probeReferences(ctx)
	}()
	wg.Wait()

	state := NetEnvOffline
	switch {
	case vpnOK:
		state = NetEnvNormal
	case refOK:
		state = NetEnvRestricted
	}

	res := NetworkProbeResult{
		State:              state,
		VPNReachable:       vpnOK,
		ReferenceReachable: refOK,
		TargetHost:         host,
		TargetPort:         port,
		CheckedAt:          time.Now(),
	}
	d.storeResult(res)
	return res
}

func (d *NetworkDetector) storeResult(res NetworkProbeResult) {
	d.mu.Lock()
	d.cached = res
	d.mu.Unlock()
}

func (d *NetworkDetector) probeReferences(ctx context.Context) bool {
	for _, host := range d.refHosts {
		if d.probeTCP(ctx, host, 443) {
			return true
		}
	}
	return false
}

func (d *NetworkDetector) probeTCP(ctx context.Context, host string, port int) bool {
	pCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	conn, err := d.dialFn(pCtx, net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// IsAuthError reports whether a VPN connection error message indicates an auth/credentials/subscription rejection
// (which should NOT trigger a bypass-mode offer).
func IsAuthError(msg string) bool {
	low := strings.ToLower(msg)
	for _, kw := range []string{
		"authentication failed",
		"invalid credentials",
		"invalid password",
		"wrong password",
		"401",
		"403",
		"unauthorized",
		"forbidden",
		"expired",
		"blocked",
		"revoked",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}
