package vpn

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	tls "github.com/refraction-networking/utls"
	"openconnect-worker/auth"
	"openconnect-worker/base"
	"openconnect-worker/session"
	"openconnect-worker/tun"
	"openconnect-worker/utils"
	"openconnect-worker/utils/vpnc"
)

var (
	reqHeaders = make(map[string]string)
)

func init() {
	reqHeaders["X-CSTP-VPNAddress-Type"] = "IPv4"
	// Payload + 8 + 加密扩展位 + TCP或UDP头 + IP头 最好小于 1500，这里参考 AnyConnect 设置
	reqHeaders["X-CSTP-MTU"] = "1399"
	reqHeaders["X-CSTP-Base-MTU"] = "1399"
	// if base.Cfg.OS == "android" || base.Cfg.OS == "ios" {
	//    reqHeaders["X-CSTP-License"] = "mobile"
	// }
}

func initTunnel() {
	mtuStr := "1399"
	if base.Cfg.WsBypass {
		// Bypass mode runs TCP-only with MTU 1320 (inner CSTP ~1292).
		mtuStr = "1320"
	}
	reqHeaders = map[string]string{
		"X-CSTP-VPNAddress-Type": "IPv4",
		"X-CSTP-MTU":             mtuStr,
		"X-CSTP-Base-MTU":        mtuStr,
	}
	// https://datatracker.ietf.org/doc/html/draft-mavrogiannopoulos-openconnect-03#section-2.1.3
	reqHeaders["Cookie"] = "webvpn=" + session.Sess.SessionToken // 无论什么服务端都需要通过 Cookie 发送 Session
	reqHeaders["X-CSTP-Local-VPNAddress-IP4"] = base.LocalInterface.Ip4

	if !base.Cfg.NoDTLS && !base.Cfg.WsBypass {
		// Legacy Establishment of Secondary UDP Channel https://datatracker.ietf.org/doc/html/draft-mavrogiannopoulos-openconnect-02#section-2.1.5.1
		session.Sess.PreMasterSecret, _ = utils.MakeMasterSecret()
		reqHeaders["X-DTLS-Master-Secret"] = hex.EncodeToString(session.Sess.PreMasterSecret)
		reqHeaders["X-DTLS12-CipherSuite"] = "ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:AES128-GCM-SHA256"
	}
}

// SetupTunnel initiates an HTTP CONNECT command to establish a VPN
func SetupTunnel(ctx context.Context, reconnecting func() bool) error {
	initTunnel()

	// https://github.com/golang/go/commit/da6c168378b4c1deb2a731356f1f438e4723b8a7
	// https://github.com/golang/go/issues/17227#issuecomment-341855744
	req, _ := http.NewRequest("CONNECT", auth.Prof.Scheme+auth.Prof.HostWithPort+"/CSCOSSLC/tunnel", nil)
	utils.SetCommonHeader(req)
	for k, v := range reqHeaders {
		// req.Header.Set 会将首字母大写，其它小写
		req.Header[k] = []string{v}
	}

	// 发送 CONNECT 请求
	var err error
	if auth.Conn != nil {
		_ = auth.Conn.SetDeadline(time.Now().Add(20 * time.Second))
		err = req.Write(auth.Conn)
	}
	if auth.Conn == nil || err != nil {
		if auth.Conn != nil {
			_ = auth.Conn.Close()
		}
		auth.Conn, err = auth.Prof.DialTLS(ctx, base.Cfg.InsecureSkipVerify)
		if err != nil {
			return fmt.Errorf("failed to connect for CSTP tunnel: %w", err)
		}
		auth.BufR = bufio.NewReader(auth.Conn)
		_ = auth.Conn.SetDeadline(time.Now().Add(20 * time.Second))
		err = req.Write(auth.Conn)
		if err != nil {
			_ = auth.Conn.Close()
			return fmt.Errorf("failed to send CONNECT: %w", err)
		}
	}

	var resp *http.Response
	// resp.Body closed when tlsChannel exit
	resp, err = http.ReadResponse(auth.BufR, req)
	if err != nil {
		auth.Conn.Close()
		return err
	}

	if resp.StatusCode != http.StatusOK {
		auth.Conn.Close()
		return fmt.Errorf("tunnel negotiation failed: HTTP %d", resp.StatusCode)
	}
	// 协商成功，读取服务端返回的配置
	// https://datatracker.ietf.org/doc/html/draft-mavrogiannopoulos-openconnect-03#section-2.1.3

	_ = auth.Conn.SetDeadline(time.Time{})

	cSess := session.Sess.NewConnSession(&resp.Header)
	cSess.Reconnecting = reconnecting
	if base.Cfg.WsBypass && base.Cfg.WsResolvedIP != "" {
		cSess.ServerAddress = base.Cfg.WsResolvedIP
		cSess.ExtraExcludeIPs = append([]string(nil), base.Cfg.WsExtraIPs...)
	} else {
		cSess.ServerAddress = strings.Split(auth.Conn.RemoteAddr().String(), ":")[0]
	}
	cSess.Hostname = auth.Prof.Host
	cSess.TLSCipherSuite = tls.CipherSuiteName(auth.Conn.ConnectionState().CipherSuite)

	err = setupTun(cSess)
	if err != nil {
		auth.Conn.Close()
		cSess.Close()
		return err
	}

	// 为了靠谱，不再异步设置，路由多的话可能要等等
	err = vpnc.SetRoutes(cSess)
	if err != nil {
		vpnc.ResetRoutes()
		_ = tun.NativeTunDevice.Close()
		auth.Conn.Close()
		cSess.Close()
		return err
	}
	base.Info("tls channel negotiation succeeded")
	base.Info("Session established")
	go tunToPayloadOut(tun.NativeTunDevice, cSess)
	go payloadInToTun(tun.NativeTunDevice, cSess)

	// 只有网卡和路由设置成功才会进行下一步
	// https://datatracker.ietf.org/doc/html/draft-mavrogiannopoulos-openconnect-03#section-2.1.4
	go tlsChannel(auth.Conn, auth.BufR, cSess, resp)

	if !base.Cfg.NoDTLS && !base.Cfg.WsBypass && cSess.DTLSPort != "" {
		// https://datatracker.ietf.org/doc/html/draft-mavrogiannopoulos-openconnect-03#section-2.1.5
		go dtlsChannel(cSess)
	}

	return err
}
