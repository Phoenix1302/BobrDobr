package subscription

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Phoenix1302/BobrDobr/pkg/config"
)

// SubscriptionStatus indicates the operational status of a subscription.
type SubscriptionStatus string

const (
	StatusActive   SubscriptionStatus = "active"
	StatusExpiring SubscriptionStatus = "expiring"
	StatusExpired  SubscriptionStatus = "expired"
	StatusBlocked  SubscriptionStatus = "blocked"
	StatusBanned   SubscriptionStatus = "banned"
	StatusFrozen   SubscriptionStatus = "frozen"
	StatusUnknown  SubscriptionStatus = "unknown"
)

// ServerErrorCode represents error codes returned or synthesized from server responses.
type ServerErrorCode string

const (
	CodeAccountBlocked ServerErrorCode = "account_blocked"
	CodeSubExpired     ServerErrorCode = "subscription_expired"
	CodeTokenRevoked   ServerErrorCode = "token_revoked"
	CodeRateLimited    ServerErrorCode = "rate_limited"
)

// ServerError represents a structured error returned when subscription requests fail.
type ServerError struct {
	StatusCode int             `json:"status_code"`
	Code       ServerErrorCode `json:"code"`
	Message    string          `json:"message"`
	ServerHost string          `json:"server_host"`
	CabinetURL string          `json:"cabinet_url"`
	RawBody    string          `json:"-"`
}

func (e *ServerError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("server error: status=%d code=%s", e.StatusCode, e.Code)
}

func (e *ServerError) Is(target error) bool {
	if target == nil {
		return false
	}
	switch e.Code {
	case CodeTokenRevoked:
		return target == ErrUnauthorized
	case CodeAccountBlocked, CodeSubExpired:
		return target == ErrForbidden
	case CodeRateLimited:
		return target == ErrRateLimited
	}
	return false
}

// IsBlocked reports whether the error indicates an account blocked by administrator.
func IsBlocked(err error) bool {
	var srvErr *ServerError
	if errors.As(err, &srvErr) {
		return srvErr.Code == CodeAccountBlocked
	}
	return false
}

// IsExpired reports whether the error indicates an expired subscription.
func IsExpired(err error) bool {
	var srvErr *ServerError
	if errors.As(err, &srvErr) {
		return srvErr.Code == CodeSubExpired
	}
	return false
}

// IsRevoked reports whether the error indicates an invalid or revoked token.
func IsRevoked(err error) bool {
	if errors.Is(err, ErrUnauthorized) {
		return true
	}
	var srvErr *ServerError
	if errors.As(err, &srvErr) {
		return srvErr.Code == CodeTokenRevoked
	}
	return false
}

// IsRateLimited reports whether the error indicates a rate limiting error.
func IsRateLimited(err error) bool {
	if errors.Is(err, ErrRateLimited) {
		return true
	}
	var srvErr *ServerError
	if errors.As(err, &srvErr) {
		return srvErr.Code == CodeRateLimited
	}
	return false
}

// parseFrozenValue extracts the integer value of is_frozen (0, 1, or 2).
func parseFrozenValue(val any) int {
	if val == nil {
		return 0
	}
	switch v := val.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		s := strings.TrimSpace(v)
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
		if strings.EqualFold(s, "true") {
			return 1
		}
	case bool:
		if v {
			return 1
		}
	}
	return 0
}

// SubscriptionInfo holds the parsed and processed details of a subscription bundle.
type SubscriptionInfo struct {
	Bypass         config.SubscriptionBypass `json:"-"`
	URL            string                    `json:"url"`
	CabinetURL     string                    `json:"cabinet_url"`
	UserID         string                    `json:"user_id"`
	Username       string                    `json:"username"`
	Role           string                    `json:"role"`
	Status         SubscriptionStatus        `json:"status"`
	ExpiresAt      time.Time                 `json:"expires_at"`
	DaysLeft       int                       `json:"days_left"`
	IsActive       bool                      `json:"is_active"`
	IsFrozen       bool                      `json:"is_frozen"`
	IsExpired      bool                      `json:"is_expired"`
	IsExpiringSoon bool                      `json:"is_expiring_soon"`
	Profiles       []config.Profile          `json:"profiles"`
	ServerHost     string                    `json:"server_host"`
	AppVersion     string                    `json:"app_version"`
	LastSync       time.Time                 `json:"last_sync"`
	RawResponse    []byte                    `json:"-"`
}

// Internal raw JSON response representations from subscription APIs.
type rawSubscriptionResponse struct {
	Status       string          `json:"status"`
	Error        string          `json:"error"`
	IsFrozen     any             `json:"is_frozen"`
	CabinetURL   string          `json:"cabinet_url"`
	DashboardURL string          `json:"dashboard_url"`
	User         *rawUser        `json:"user"`
	Server       *rawServer      `json:"server"`
	Bypass       *rawBypass      `json:"bypass"`
	WSURL        string          `json:"ws_url"`
	WSAuthSecret string          `json:"ws_auth_secret"`
	WSMode       string          `json:"ws_mode"`
	WSPingSec    int             `json:"ws_ping_interval_sec"`
	Connections  []rawConnection `json:"connections"`
	Profiles     []rawConnection `json:"profiles"` // alternate naming
	Servers      []rawConnection `json:"servers"`  // alternate naming
}

type rawUser struct {
	ID        any    `json:"id"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	ExpiresAt any    `json:"expires_at"`
	IsFrozen  any    `json:"is_frozen"`
}

type rawServer struct {
	Host         string `json:"host"`
	CabinetURL   string `json:"cabinet_url"`
	DashboardURL string `json:"dashboard_url"`
	AppVersion   string `json:"app_version"`
}

type rawConnection struct {
	ID            any             `json:"id"`
	Name          string          `json:"name"`
	Proto         string          `json:"proto"` // "awg", "amnezia", "amneziawg", "ocserv", "openconnect"
	Host          string          `json:"host"`
	Server        string          `json:"server"`
	Port          any             `json:"port"`
	Username      string          `json:"username"`
	Password      string          `json:"password"`
	Protocol      string          `json:"protocol"`
	ConfigContent string          `json:"config_content"`
	ConfigText    string          `json:"config_text"`
	Group         string          `json:"group"`
	Mode          string          `json:"mode"`
	RoutingMode   string          `json:"routing_mode"`
	URI           string          `json:"uri"`
	Camouflage    *rawCamouflage  `json:"camouflage"`
	Bypass        *rawBypass      `json:"bypass"`
	Obfuscation   *rawObfuscation `json:"obfuscation"`

	// Optional bypass channel fields on connection
	WSBypass          bool   `json:"ws_bypass"`
	WSURL             string `json:"ws_url"`
	WSAuthSecret      string `json:"ws_auth_secret"`
	WSMode            string `json:"ws_mode"`
	WSPingIntervalSec int    `json:"ws_ping_interval_sec"`

	// Direct AWG fields
	IP           string `json:"ip"`
	IPv6         string `json:"ipv6"`
	Address      string `json:"address"`
	DNS          string `json:"dns"`
	Endpoint     string `json:"endpoint"`
	AllowedIPs   string `json:"allowed_ips"`
	PrivateKey   string `json:"private_key"`
	PublicKey    string `json:"public_key"`
	PresharedKey string `json:"preshared_key"`
	Jc           int    `json:"jc"`
	Jmin         int    `json:"jmin"`
	Jmax         int    `json:"jmax"`
	S1           int    `json:"s1"`
	S2           int    `json:"s2"`
	H1           int    `json:"h1"`
	H2           int    `json:"h2"`
	H3           int    `json:"h3"`
	H4           int    `json:"h4"`
}

type rawObfuscation struct {
	Jc   int `json:"Jc"`
	Jmin int `json:"Jmin"`
	Jmax int `json:"Jmax"`
	S1   int `json:"S1"`
	S2   int `json:"S2"`
	H1   int `json:"H1"`
	H2   int `json:"H2"`
	H3   int `json:"H3"`
	H4   int `json:"H4"`
}

type rawCamouflage struct {
	Enabled            bool   `json:"enabled"`
	Secret             string `json:"secret"`
	Path               string `json:"path"`
	Query              string `json:"query"`
	ConnectURL         string `json:"connect_url"`
	HostWithCamouflage string `json:"host_with_camouflage"`
	TLSSNI             string `json:"tls_sni"`
	DTLS               bool   `json:"dtls"`
	WSBypass           bool   `json:"ws_bypass"`
	WSURL              string `json:"ws_url"`
	WSAuthSecret       string `json:"ws_auth_secret"`
	WSMode             string `json:"ws_mode"`
	WSPingIntervalSec  int    `json:"ws_ping_interval_sec"`
}

type rawBypass struct {
	Enabled           *bool  `json:"enabled"`
	WSBypass          bool   `json:"ws_bypass"`
	WSURL             string `json:"ws_url"`
	WSAuthSecret      string `json:"ws_auth_secret"`
	AuthSecret        string `json:"auth_secret"`
	WSMode            string `json:"ws_mode"`
	WSPingIntervalSec int    `json:"ws_ping_interval_sec"`
}
