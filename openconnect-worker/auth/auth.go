package auth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"text/template"
	"time"

	"github.com/elastic/go-sysinfo"
	tls "github.com/refraction-networking/utls"
	"openconnect-worker/base"
	"openconnect-worker/proto"
	"openconnect-worker/session"
	"openconnect-worker/utils"
)

var (
	Prof         = &Profile{Initialized: false}
	Conn         *tls.UConn
	BufR         *bufio.Reader
	reqHeaders   = make(map[string]string)
	WebVpnCookie string
)

// Profile 模板变量字段必须导出，虽然全局，但每次连接都被重置
type Profile struct {
	StartupEvent func(string) `json:"-"`
	Host         string       `json:"host"`
	Username     string       `json:"username"`
	Password     string       `json:"password"`
	Group        string       `json:"group"`
	SecretKey    string       `json:"secret"`

	Initialized bool
	AppVersion  string // for report to server in xml

	HostWithPort string
	DialAddr     string // optional local shim address (e.g. 127.0.0.1:port); Host/HostWithPort remain original server for SNI/Host
	Scheme       string
	AuthPath     string

	MacAddress  string
	TunnelGroup string
	GroupAlias  string
	ConfigHash  string

	ComputerName    string
	DeviceType      string
	PlatformVersion string
	UniqueId        string
}

const (
	tplInit = iota
	tplAuthReply
)

func init() {
	reqHeaders["X-Transcend-Version"] = "1"
	reqHeaders["X-Aggregate-Auth"] = "1"

	Prof.Scheme = "https://"

	host, _ := sysinfo.Host()
	info := host.Info()
	Prof.ComputerName = info.Hostname
	Prof.UniqueId = info.UniqueID

	os := info.OS
	Prof.DeviceType = os.Name
	if runtime.GOOS == "windows" {
		Prof.PlatformVersion = os.Build
	} else {
		Prof.PlatformVersion = strings.Split(os.Version, " ")[0]
	}
	// log.Printf("%+v %+v", info, os)
}

// DialTLS is shared by authentication and the fresh socket used if CSTP
// cannot reuse the auth connection. A loopback dial may finish before
// the shim has opened its WebSocket; allow for upgrade and recovery.
func (p *Profile) DialTLS(parent context.Context, insecure bool) (*tls.UConn, error) {
	addr, budget := p.HostWithPort, 10*time.Second
	if p.DialAddr != "" {
		addr, budget = p.DialAddr, 75*time.Second
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	return utils.DialBrowserTLS(ctx, addr, p.Host, insecure)
}

// InitAuth 确定用户组和服务端认证地址 AuthPath
func InitAuth(ctx context.Context) error {
	WebVpnCookie = ""
	base.Info("Attempting to connect to server:", Prof.HostWithPort)
	var err error
	if Prof.DialAddr != "" {
		base.Info("Connecting via backup channel:", Prof.DialAddr, "(SNI:", Prof.Host, ")")
	}
	tlsStart := time.Now()
	Conn, err = Prof.DialTLS(ctx, base.Cfg.InsecureSkipVerify)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	if Prof.DialAddr != "" {
		base.Info(fmt.Sprintf("Connected to HTTPS via backup channel (uTLS Chrome Fingerprint, ALPN: http/1.1, dial_tls_ms=%d)", time.Since(tlsStart).Milliseconds()))
	} else {
		base.Info("Connected to HTTPS on", Prof.HostWithPort, "(uTLS Chrome Fingerprint, ALPN: http/1.1)")
	}
	BufR = bufio.NewReader(Conn)
	// base.Info(Conn.ConnectionState().Version)

	dtd := new(proto.DTD)

	Prof.AppVersion = base.Cfg.AgentVersion
	Prof.MacAddress = base.LocalInterface.Mac

	err = tplPost(tplInit, "", dtd)
	if err != nil {
		return err
	}
	Prof.AuthPath = dtd.Auth.Form.Action
	if Prof.AuthPath == "" {
		Prof.AuthPath = "/"
	}
	Prof.TunnelGroup = dtd.Opaque.TunnelGroup
	Prof.GroupAlias = dtd.Opaque.GroupAlias
	Prof.ConfigHash = dtd.Opaque.ConfigHash

	gps := len(dtd.Auth.Form.Groups)
	if gps != 0 && !utils.InArray(dtd.Auth.Form.Groups, Prof.Group) {
		return errors.New("authentication failed: invalid user group")
	}

	return nil
}

// PasswordAuth 认证成功后，服务端新建 ConnSession，并生成 SessionToken 或者通过 Header 返回 WebVpnCookie
func PasswordAuth() error {
	dtd := new(proto.DTD)
	// 发送用户名或者用户名+密码
	err := tplPost(tplAuthReply, Prof.AuthPath, dtd)
	if err != nil {
		return err
	}
	// 兼容两步登陆，如必要则再次发送
	if dtd.Type == "auth-request" && dtd.Auth.Error.Value == "" {
		dtd = new(proto.DTD)
		err = tplPost(tplAuthReply, Prof.AuthPath, dtd)
		if err != nil {
			return err
		}
	}
	// 用户名、密码等错误
	if dtd.Type == "auth-request" {
		return errors.New("authentication failed: invalid credentials supplied")
	}

	// AnyConnect 客户端支持 XML，OpenConnect 不使用 XML，而是使用 Cookie 反馈给客户端登陆状态
	session.Sess.SessionToken = dtd.SessionToken
	// 兼容 OpenConnect
	if WebVpnCookie != "" {
		session.Sess.SessionToken = WebVpnCookie
	}
	if session.Sess.SessionToken == "" {
		return errors.New("authentication failed: missing session token")
	}
	return nil
}

// 渲染模板并发送请求
func tplPost(typ int, path string, dtd *proto.DTD) error {
	tplBuffer := new(bytes.Buffer)
	if typ == tplInit {
		t, _ := template.New("init").Parse(templateInit)
		_ = t.Execute(tplBuffer, Prof)
	} else {
		t, _ := template.New("auth_reply").Parse(templateAuthReply)
		_ = t.Execute(tplBuffer, Prof)
	}
	url := fmt.Sprintf("%s%s%s", Prof.Scheme, Prof.HostWithPort, path)
	if Prof.SecretKey != "" {
		url += "?" + Prof.SecretKey
	}
	req, err := http.NewRequest("POST", url, tplBuffer)
	if err != nil {
		return fmt.Errorf("invalid authentication URL")
	}
	base.Info("POST", Prof.Scheme+Prof.HostWithPort)
	_ = Conn.SetDeadline(time.Now().Add(20 * time.Second))

	utils.SetCommonHeader(req)
	for k, v := range reqHeaders {
		req.Header[k] = []string{v}
	}

	trace := Prof.StartupEvent
	if trace != nil {
		if typ == tplInit {
			trace("init_post")
		} else {
			trace("reply_post")
		}
	}
	err = req.Write(Conn)
	if err != nil {
		Conn.Close()
		return err
	}

	if trace != nil {
		trace("written")
	}
	var resp *http.Response
	resp, err = http.ReadResponse(BufR, req)
	if err != nil {
		Conn.Close()
		return err
	}
	defer resp.Body.Close()
	if trace != nil {
		trace("headers")
	}
	base.Info("Got HTTP response:", resp.StatusCode)

	const maxAuthResponse = 2 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthResponse+1))
	if trace != nil && err == nil {
		trace("body")
	}
	if len(body) > maxAuthResponse {
		Conn.Close()
		return errors.New("authentication response too large")
	}
	if err != nil {
		Conn.Close()
		return err
	}

	if resp.StatusCode == http.StatusOK {
		err = xml.Unmarshal(body, dtd)
		if dtd.Type == "complete" && dtd.SessionToken == "" {
			// 兼容 ocserv
			cookies := resp.Cookies()
			if len(cookies) != 0 {
				for _, c := range cookies {
					if c.Name == "webvpn" {
						WebVpnCookie = c.Value
						break
					}
				}
			}
		}
		// nil
		return err
	}
	Conn.Close()
	return fmt.Errorf("auth error %d", resp.StatusCode)
}

var templateInit = `<?xml version="1.0" encoding="UTF-8"?>
<config-auth client="vpn" type="init" aggregate-auth-version="2">
    <version who="vpn">{{.AppVersion}}</version>
    <device-id computer-name="{{.ComputerName}}" device-type="{{.DeviceType}}" platform-version="{{.PlatformVersion}}" unique-id="{{.UniqueId}}"></device-id>
</config-auth>`

// https://datatracker.ietf.org/doc/html/draft-mavrogiannopoulos-openconnect-03#section-2.1.2.2
var templateAuthReply = `<?xml version="1.0" encoding="UTF-8"?>
<config-auth client="vpn" type="auth-reply" aggregate-auth-version="2">
    <version who="vpn">{{.AppVersion}}</version>
    <device-id computer-name="{{.ComputerName}}" device-type="{{.DeviceType}}" platform-version="{{.PlatformVersion}}" unique-id="{{.UniqueId}}"></device-id>
    <opaque is-for="sg">
        <tunnel-group>{{.TunnelGroup}}</tunnel-group>
        <group-alias>{{.GroupAlias}}</group-alias>
        <config-hash>{{.ConfigHash}}</config-hash>
    </opaque>
    <mac-address-list>
        <mac-address public-interface="true">{{.MacAddress}}</mac-address>
    </mac-address-list>
    <auth>
        <username>{{.Username}}</username>
        <password>{{.Password}}</password>
    </auth>
    <group-select>{{.Group}}</group-select>
</config-auth>`
