package base

var (
	Cfg            = &ClientConfig{}
	LocalInterface = &Interface{}
)

type ClientConfig struct {
	InterfaceName      string   `json:"interface_name"`
	LogLevel           string   `json:"log_level"`
	LogPath            string   `json:"log_path"`
	InsecureSkipVerify bool     `json:"skip_verify"`
	CiscoCompat        bool     `json:"cisco_compat"`
	NoDTLS             bool     `json:"no_dtls"`
	WsBypass           bool     `json:"ws_bypass"`
	WsURL              string   `json:"ws_url,omitempty"`
	WsMode             string   `json:"ws_mode,omitempty"`
	WsPingIntervalSec  int      `json:"ws_ping_interval_sec,omitempty"`
	WsResolvedIP       string   `json:"ws_resolved_ip,omitempty"`
	WsExtraIPs         []string `json:"ws_extra_ips,omitempty"`
	AgentName          string   `json:"agent_name"`
	AgentVersion       string   `json:"agent_version"`
}

// Interface 应该由外部接口设置
type Interface struct {
	Name    string `json:"name"`
	Ip4     string `json:"ip4"`
	Mac     string `json:"mac"`
	Gateway string `json:"gateway"`
}

func initCfg() {
	Cfg.LogLevel = "Debug"
	Cfg.InsecureSkipVerify = false
	Cfg.CiscoCompat = true
	Cfg.AgentName = ""
	Cfg.AgentVersion = "4.10.07062"
}
