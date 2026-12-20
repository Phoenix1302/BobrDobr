package utils

import (
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/pion/dtls/v3/pkg/protocol"
	"openconnect-worker/base"
	"openconnect-worker/utils/waterutil"
)

func InArray(arr []string, str string) bool {
	for _, d := range arr {
		if d == str {
			return true
		}
	}
	return false
}

func InArrayGeneric(arr []string, str string) bool {
	str = strings.ToLower(strings.TrimSuffix(str, "."))
	for _, d := range arr {
		d = strings.Trim(strings.ToLower(strings.TrimSpace(d)), ".")
		if d != "" && (str == d || strings.HasSuffix(str, "."+d)) {
			return true
		}
	}
	return false
}

// SetCommonHeader 认证和建立隧道都需要的 HTTP Header
// ocserv worker-http.c case HEADER_USER_AGENT 通过 strncasecmp() 函数比较前 n 个字符
func SetCommonHeader(req *http.Request) {
	if base.Cfg.CiscoCompat || base.Cfg.AgentName == "" {
		base.Cfg.AgentName = "AnyConnect"
	}
	req.Header.Set("User-Agent", fmt.Sprintf("%s %s %s", base.Cfg.AgentName, FirstUpper(runtime.GOOS+"_"+runtime.GOARCH), base.Cfg.AgentVersion))
	req.Header.Set("Content-Type", "application/xml")
}

func IPv4Prefix(value string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(value); err == nil && p.Addr().Is4() {
		return p, nil
	}
	ip, mask, _ := strings.Cut(value, "/")
	addr, err := netip.ParseAddr(ip)
	ones, bits := net.IPMask(net.ParseIP(mask).To4()).Size()
	if err != nil || !addr.Is4() || bits != 32 {
		return netip.Prefix{}, fmt.Errorf("invalid IPv4 network prefix")
	}
	return netip.PrefixFrom(addr, ones), nil
}

func ResolvePacket(packet []byte) (string, uint16, string, uint16) {
	if len(packet) < 20 || packet[0]>>4 != 4 || packet[9] != 6 && packet[9] != 17 || packet[6]&0x1f != 0 || packet[7] != 0 {
		return "", 0, "", 0
	}
	header := int(packet[0]&15) * 4
	if header < 20 || len(packet) < header+4 {
		return "", 0, "", 0
	}
	src := waterutil.IPv4Source(packet)
	srcPort := waterutil.IPv4SourcePort(packet)
	dst := waterutil.IPv4Destination(packet)
	dstPort := waterutil.IPv4DestinationPort(packet)
	return src.String(), srcPort, dst.String(), dstPort
}

func MakeMasterSecret() ([]byte, error) {
	masterSecret := make([]byte, 48)
	masterSecret[0] = protocol.Version1_2.Major
	masterSecret[1] = protocol.Version1_2.Minor
	_, err := rand.Read(masterSecret[2:])
	return masterSecret, err
}

func Min(init int, other ...int) int {
	minValue := init
	for _, val := range other {
		if val != 0 && val < minValue {
			minValue = val
		}
	}
	return minValue
}

func Max(init int, other ...int) int {
	maxValue := init
	for _, val := range other {
		if val > maxValue {
			maxValue = val
		}
	}
	return maxValue
}

func CopyFile(dstName, srcName string) (err error) {
	input, err := os.ReadFile(srcName)
	if err != nil {
		return err
	}

	err = os.WriteFile(dstName, input, 0644)
	if err != nil {
		return err
	}
	return nil
}

func FirstUpper(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func RemoveBetween(input, start, end string) string {
	// 构建正则表达式模式，"(?s)" 包括换行符
	pattern := "(?s)" + regexp.QuoteMeta(start) + ".*?" + regexp.QuoteMeta(end)
	r := regexp.MustCompile(pattern)
	return r.ReplaceAllString(input, "")
}
