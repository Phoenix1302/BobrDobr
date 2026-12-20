package wsshim

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// GenerateSID creates a cryptographically random 12-byte session identifier (24 lowercase hex chars).
func GenerateSID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("failed to generate session id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// GenerateToken builds a single-use HMAC-SHA256 token in the format:
//
//	<unix_ts>.<nonce_hex>.<hmac_sha256_hex>
//
// where hmac_sha256_hex = lowercase hex(HMAC-SHA256(authSecret, "<sid>|<unix_ts>|<nonce_hex>")).
func GenerateToken(authSecret, sid string, now time.Time) (string, error) {
	if authSecret == "" {
		return "", errors.New("auth secret is empty")
	}
	if sid == "" {
		return "", errors.New("session id is empty")
	}

	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("failed to generate nonce: %w", err)
	}
	nonceHex := hex.EncodeToString(nonce[:])
	unixTs := strconv.FormatInt(now.Unix(), 10)

	mac := hmac.New(sha256.New, []byte(authSecret))
	mac.Write([]byte(sid))
	mac.Write([]byte("|"))
	mac.Write([]byte(unixTs))
	mac.Write([]byte("|"))
	mac.Write([]byte(nonceHex))
	sigHex := hex.EncodeToString(mac.Sum(nil))

	return unixTs + "." + nonceHex + "." + sigHex, nil
}

// NormalizeWSURL validates the WebSocket endpoint URL and ensures a non-empty path (defaults to "/ws").
func NormalizeWSURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("ws_url is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, errors.New("invalid ws_url syntax")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "wss" && scheme != "ws" {
		return nil, fmt.Errorf("unsupported ws_url scheme: %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("ws_url missing hostname")
	}
	u.Scheme = scheme
	if u.Path == "" || u.Path == "/" {
		u.Path = "/ws"
	}
	// Strip any caller-provided query/fragment; auth query params are attached per dial.
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}

// BuildConnectURL returns the full WebSocket URL with sid, token, and optional ack offset.
func BuildConnectURL(base *url.URL, sid, token string, includeAck bool, ack uint64) string {
	u := *base
	q := url.Values{}
	q.Set("sid", sid)
	q.Set("token", token)
	if includeAck {
		q.Set("ack", strconv.FormatUint(ack, 10))
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// RedactURL returns scheme://host/path with query parameters and fragment removed for safe logging.
func RedactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	return fmt.Sprintf("%s://%s%s", u.Scheme, u.Host, u.Path)
}
