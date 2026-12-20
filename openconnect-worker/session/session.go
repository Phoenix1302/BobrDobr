package session

import (
	"encoding/binary"
	"encoding/xml"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/atomic"
	"openconnect-worker/base"
	"openconnect-worker/proto"
)

var (
	Sess = &Session{}
)

type Session struct {
	SessionToken    string
	PreMasterSecret []byte

	CloseChan chan struct{} // 用于通知所有 UI，ConnSession 已关闭
	CSess     *ConnSession
}

// ConnSession used for both TLS and DTLS
type ConnSession struct {
	Sess *Session `json:"-"`

	ServerAddress   string
	LocalAddress    string
	Hostname        string
	TunName         string
	VPNAddress      string // The IPv4 address of the client
	VPNMask         string // IPv4 netmask
	DNS             []string
	MTU             int
	SplitInclude    []string
	SplitExclude    []string
	ExtraExcludeIPs []string

	DynamicSplitTunneling       bool
	DynamicSplitIncludeDomains  []string
	DynamicSplitIncludeResolved sync.Map // https://github.com/golang/go/issues/31136
	DynamicSplitExcludeDomains  []string
	DynamicSplitExcludeResolved sync.Map

	TLSCipherSuite    string
	TLSDpdTime        int // https://datatracker.ietf.org/doc/html/rfc3706
	TLSKeepaliveTime  int
	DTLSPort          string
	DTLSDpdTime       int
	DTLSKeepaliveTime int
	DTLSId            string `json:"-"` // used by the server to associate the DTLS channel with the CSTP channel
	DTLSCipherSuite   string
	ServerClosed      atomic.Bool
	Reconnecting      func() bool   `json:"-"`
	Verified          chan struct{} `json:"-"`
	verifyOnce        sync.Once
	health            healthState

	closeOnce      sync.Once           `json:"-"`
	byeOnce        sync.Once           `json:"-"`
	CloseChan      chan struct{}       `json:"-"`
	PayloadIn      chan *proto.Payload `json:"-"`
	PayloadOutTLS  chan *proto.Payload `json:"-"`
	PayloadOutDTLS chan *proto.Payload `json:"-"`

	DtlsConnected *atomic.Bool
	DtlsSetupChan chan struct{} `json:"-"`
	DSess         *DtlsSession  `json:"-"`
}

type DtlsSession struct {
	closeOnce sync.Once
	CloseChan chan struct{}
}

func (sess *Session) NewConnSession(header *http.Header) *ConnSession {
	cSess := &ConnSession{
		Sess:           sess,
		LocalAddress:   base.LocalInterface.Ip4,
		closeOnce:      sync.Once{},
		CloseChan:      make(chan struct{}),
		Verified:       make(chan struct{}),
		DtlsSetupChan:  make(chan struct{}),
		PayloadIn:      make(chan *proto.Payload, 64),
		PayloadOutTLS:  make(chan *proto.Payload, 64),
		PayloadOutDTLS: make(chan *proto.Payload, 64),
		DtlsConnected:  atomic.NewBool(false),
		DSess: &DtlsSession{
			closeOnce: sync.Once{},
			CloseChan: make(chan struct{}),
		},
	}
	sess.CSess = cSess

	sess.CloseChan = make(chan struct{})

	cSess.VPNAddress = header.Get("X-CSTP-Address")
	cSess.VPNMask = header.Get("X-CSTP-Netmask")
	cSess.MTU, _ = strconv.Atoi(header.Get("X-CSTP-MTU"))
	cSess.DNS = header.Values("X-CSTP-DNS")
	// 如果服务器下发空字符串，字符串数组不会为 nil，会导致解析ip时报错
	cSess.SplitInclude = header.Values("X-CSTP-Split-Include")
	cSess.SplitExclude = header.Values("X-CSTP-Split-Exclude")
	// debug with https://ip.900cha.com/
	// cSess.SplitExclude = append(cSess.SplitExclude, "47.243.165.103/255.255.255.255")

	cSess.TLSDpdTime, _ = strconv.Atoi(header.Get("X-CSTP-DPD"))
	cSess.TLSKeepaliveTime, _ = strconv.Atoi(header.Get("X-CSTP-Keepalive"))
	// https://datatracker.ietf.org/doc/html/draft-mavrogiannopoulos-openconnect-02#section-2.1.5.1
	cSess.DTLSId = header.Get("X-DTLS-Session-ID")
	if cSess.DTLSId == "" {
		// 兼容最新 ocserv
		cSess.DTLSId = header.Get("X-DTLS-App-ID")
	}
	cSess.DTLSPort = header.Get("X-DTLS-Port")
	cSess.DTLSDpdTime, _ = strconv.Atoi(header.Get("X-DTLS-DPD"))
	cSess.DTLSKeepaliveTime, _ = strconv.Atoi(header.Get("X-DTLS-Keepalive"))
	if base.Cfg.NoDTLS {
		cSess.DTLSCipherSuite = "Unknown"
	} else {
		cSess.DTLSCipherSuite = header.Get("X-DTLS12-CipherSuite") // 连接前后格式不同
	}

	postAuth := header.Get("X-CSTP-Post-Auth-XML")
	if postAuth != "" {
		dtd := proto.DTD{}
		err := xml.Unmarshal([]byte(postAuth), &dtd)
		if err == nil {
			if dtd.Config.Opaque.CustomAttr.DynamicSplitIncludeDomains != "" {
				cSess.DynamicSplitIncludeDomains = strings.Split(dtd.Config.Opaque.CustomAttr.DynamicSplitIncludeDomains, ",")
				cSess.DynamicSplitTunneling = true
			} else if dtd.Config.Opaque.CustomAttr.DynamicSplitExcludeDomains != "" {
				// 字符串最后多一个逗号，导致数组最后一个元素为 ""，不排除配置错误其它元素也为空的可能，go 没有直接删除容器元素的方法，这里不处理
				cSess.DynamicSplitExcludeDomains = strings.Split(dtd.Config.Opaque.CustomAttr.DynamicSplitExcludeDomains, ",")
				cSess.DynamicSplitTunneling = true
			}

		}
	}

	return cSess
}

func (cSess *ConnSession) Close() {
	cSess.closeOnce.Do(func() {
		if cSess.DtlsConnected.Load() {
			cSess.DSess.Close()
		}
		close(cSess.CloseChan)
		close(cSess.Sess.CloseChan)
	})
}

// SendBye sends the Cisco AnyConnect CSTP DISCONNECT (0x05) BYE packet to the server
func (cSess *ConnSession) SendBye(conn net.Conn) {
	if conn == nil {
		return
	}
	cSess.byeOnce.Do(func() {
		base.Info("Sending BYE packet: Client disconnect")
		reasonBytes := []byte("Client disconnect")
		payload := append([]byte{0xb0}, reasonBytes...)
		length := uint16(len(payload))
		byePacket := make([]byte, 8+len(payload))
		copy(byePacket[:4], proto.Header[:4])
		binary.BigEndian.PutUint16(byePacket[4:6], length)
		byePacket[6] = 0x05 // DISCONNECT
		byePacket[7] = 0x00
		copy(byePacket[8:], payload)
		_ = conn.SetWriteDeadline(time.Now().Add(1500 * time.Millisecond))
		if _, err := conn.Write(byePacket); err != nil {
			base.Warn("BYE write failed:", err)
		}
	})
}

func (dSess *DtlsSession) Close() {
	dSess.closeOnce.Do(func() {
		close(dSess.CloseChan)
		if Sess.CSess != nil {
			Sess.CSess.DtlsConnected.Store(false)
		}
	})
}
