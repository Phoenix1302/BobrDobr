package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"openconnect-worker/auth"
	"openconnect-worker/base"
	"openconnect-worker/session"
	"openconnect-worker/tun"
	"openconnect-worker/utils/vpnc"
	"openconnect-worker/vpn"
	"openconnect-worker/wsshim"
)

func main() {
	// Parse CLI flags
	var (
		serverFlag         string
		userFlag           string
		passFlag           string
		groupFlag          string
		secretFlag         string
		ifaceFlag          string
		insecureFlag       bool
		noCertCheckFlag    bool
		noDtlsFlag         bool
		passwdOnStdinFlag  bool
		nonInterFlag       bool
		verboseFlag        bool
		stdinControlFlag   bool
		wsBypassFlag       bool
		wsURLFlag          string
		wsModeFlag         string
		wsPingIntervalFlag int
		logLevelFlag       string
		logPathFlag        string
	)

	flag.StringVar(&serverFlag, "server", "", "VPN server host or URL (e.g. vpn.example.com, https://vpn.example.com:443/?secret=example)")
	flag.StringVar(&serverFlag, "s", "", "VPN server (shorthand)")

	flag.StringVar(&userFlag, "username", "", "VPN user name")
	flag.StringVar(&userFlag, "user", "", "VPN user name (alias)")
	flag.StringVar(&userFlag, "u", "", "VPN user name (shorthand)")

	flag.StringVar(&passFlag, "password", "", "VPN password")
	flag.StringVar(&passFlag, "p", "", "VPN password (shorthand)")

	flag.BoolVar(&passwdOnStdinFlag, "passwd-on-stdin", false, "Read password strictly from standard input")

	flag.StringVar(&groupFlag, "authgroup", "", "VPN user group")
	flag.StringVar(&groupFlag, "group", "", "VPN user group (alias)")
	flag.StringVar(&groupFlag, "g", "", "VPN user group (shorthand)")

	flag.StringVar(&secretFlag, "secret", "", "Camouflage secret token (e.g. secret)")
	flag.StringVar(&secretFlag, "key", "", "Camouflage secret token (alias)")
	flag.StringVar(&secretFlag, "k", "", "Camouflage secret token (shorthand)")

	flag.StringVar(&ifaceFlag, "interface", "bobr-oc0", "Wintun tunnel interface name")
	flag.StringVar(&ifaceFlag, "i", "bobr-oc0", "Wintun tunnel interface name (shorthand)")

	flag.BoolVar(&insecureFlag, "insecure", true, "Allow untrusted / self-signed TLS certificates")
	flag.BoolVar(&noCertCheckFlag, "no-cert-check", true, "Do not check server certificate (compatibility)")

	flag.BoolVar(&noDtlsFlag, "no-dtls", false, "Disable DTLS and force TLS (CSTP) channel")
	flag.BoolVar(&wsBypassFlag, "ws-bypass", false, "Enable backup WebSocket transport shim (TCP-only, MTU 1320)")
	flag.StringVar(&wsURLFlag, "ws-url", "", "Backup channel WSS endpoint URL")
	flag.StringVar(&wsModeFlag, "ws-mode", wsshim.ModeYcApigw, "Backup channel framing mode")
	flag.IntVar(&wsPingIntervalFlag, "ws-ping-interval", 35, "Backup channel keepalive ping interval in seconds")
	flag.BoolVar(&nonInterFlag, "non-inter", false, "Non-interactive mode (compatibility)")
	flag.BoolVar(&stdinControlFlag, "stdin-control", false, "Close tunnel gracefully when standard input pipe is closed (EOF)")
	flag.BoolVar(&verboseFlag, "verbose", true, "Enable verbose logging")
	flag.BoolVar(&verboseFlag, "v", true, "Enable verbose logging (shorthand)")

	flag.StringVar(&logLevelFlag, "log_level", "info", "Log level (debug, info, warn, error)")
	flag.StringVar(&logPathFlag, "log_path", "", "Log directory path (empty = stdout)")

	flag.Parse()

	// If server not set via flag, check positional arguments
	targetServer := strings.TrimSpace(serverFlag)
	if targetServer == "" && flag.NArg() > 0 {
		targetServer = strings.TrimSpace(flag.Arg(0))
	}

	if targetServer == "" {
		fmt.Fprintf(os.Stderr, "Usage: openconnect-worker.exe [flags] <server>\n")
		fmt.Fprintf(os.Stderr, "Example: openconnect-worker.exe --passwd-on-stdin --user user -k secret vpn.example.com:443\n")
		flag.PrintDefaults()
		os.Exit(1)
	}

	// Initialize Logging
	base.Cfg.LogLevel = logLevelFlag
	if verboseFlag {
		base.Cfg.LogLevel = "debug"
	}
	base.Cfg.LogPath = logPathFlag
	base.Cfg.InsecureSkipVerify = insecureFlag || noCertCheckFlag
	base.Cfg.NoDTLS = noDtlsFlag || wsBypassFlag
	base.Cfg.WsBypass = wsBypassFlag
	base.Cfg.WsURL = wsURLFlag
	base.Cfg.WsMode = wsModeFlag
	base.Cfg.WsPingIntervalSec = wsPingIntervalFlag
	base.Cfg.InterfaceName = ifaceFlag
	base.Cfg.CiscoCompat = true
	base.Cfg.AgentVersion = "4.10.07062"
	base.InitLog()

	// Read and immediately erase the WS auth secret from process environment so it cannot leak.
	wsAuthSecret := strings.TrimSpace(os.Getenv("BOBR_WS_AUTH_SECRET"))
	_ = os.Unsetenv("BOBR_WS_AUTH_SECRET")

	base.Info("[openconnect-worker] OpenConnect Pure-Go CSTP Worker starting...")

	// Normalize server URL and parse camouflage secret if embedded
	parsedHost, parsedPort, parsedSecret := parseTarget(targetServer)
	if secretFlag == "" && parsedSecret != "" {
		secretFlag = parsedSecret
	}

	auth.Prof.Host = parsedHost
	if parsedPort != 0 && parsedPort != 443 {
		auth.Prof.HostWithPort = fmt.Sprintf("%s:%d", parsedHost, parsedPort)
	} else if strings.Contains(parsedHost, ":") {
		auth.Prof.HostWithPort = parsedHost
	} else {
		auth.Prof.HostWithPort = fmt.Sprintf("%s:443", parsedHost)
	}

	auth.Prof.Username = userFlag
	auth.Prof.Group = groupFlag
	auth.Prof.SecretKey = strings.TrimLeft(secretFlag, "/?")

	// Handle Password input
	password := passFlag
	stdinReader := bufio.NewReader(os.Stdin)

	if passwdOnStdinFlag || password == "" {
		// Read password from first line of stdin
		line, err := stdinReader.ReadString('\n')
		if err != nil && err != io.EOF {
			base.Fatal("Failed to read password from stdin:", err)
		}
		password = strings.TrimRight(line, "\r\n")
	}
	auth.Prof.Password = password

	// Channel for graceful termination
	stopCh := make(chan struct{})
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	defer cancelStartup()
	var stopOnce sync.Once
	triggerStop := func(reason string) {
		stopOnce.Do(func() {
			base.Info("[openconnect-worker] Stop triggered:", reason)
			close(stopCh)
			cancelStartup()
		})
	}

	// 1. Monitor os.Stdin in background: when closed (EOF) by parent supervisor or receives STOP -> exit
	go func() {
		for {
			line, err := stdinReader.ReadString('\n')
			if err != nil {
				if err == io.EOF {
					if stdinControlFlag {
						triggerStop("Standard input pipe closed (EOF)")
					}
					return
				}
				if stdinControlFlag {
					triggerStop(fmt.Sprintf("Stdin read error: %v", err))
				}
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			if cmd == "STOP" || cmd == "QUIT" || cmd == "EXIT" {
				triggerStop(fmt.Sprintf("Received command: %s", cmd))
				return
			}
		}
	}()

	// 2. Monitor OS signals (Ctrl+C, SIGTERM)
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		triggerStop(fmt.Sprintf("Received OS signal: %v", sig))
	}()

	// Resolve local network interface and default physical gateway
	base.Info("Detecting local physical network interface...")
	if err := vpnc.GetLocalInterface(); err != nil {
		base.Fatal("Failed to detect local physical interface:", err)
	}

	// Optional backup channel shim management (lock-free state reads in LogFn, close outside mutex).
	var (
		engineState   atomic.Int32 // 0=disconnected, 1=connecting, 2=connected, 3=disconnecting
		shimMu        sync.Mutex
		activeShim    *wsshim.Shim
		wsResolvedIPs []string
	)
	engineState.Store(1)

	stopShim := func() {
		shimMu.Lock()
		s := activeShim
		activeShim = nil
		shimMu.Unlock()
		if s != nil {
			_ = s.Close()
		}
		if len(wsResolvedIPs) > 0 {
			vpnc.DeletePhysicalHostRoutes(wsResolvedIPs)
		}
	}

	if wsBypassFlag {
		if wsURLFlag == "" || wsAuthSecret == "" {
			base.Fatal("Backup channel enabled but endpoint URL or auth secret is missing")
		}
		normURL, err := wsshim.NormalizeWSURL(wsURLFlag)
		if err != nil {
			base.Fatal("Invalid backup channel URL:", err)
		}
		// Resolve ONLY the backup channel domain over the physical network (do NOT resolve VPN domain).
		wsHost := normURL.Hostname()
		if ip := net.ParseIP(wsHost); ip != nil && ip.To4() != nil {
			wsResolvedIPs = []string{ip.To4().String()}
		} else {
			resCtx, resCancel := context.WithTimeout(startupCtx, 6*time.Second)
			addrs, resErr := net.DefaultResolver.LookupIPAddr(resCtx, wsHost)
			resCancel()
			if resErr != nil {
				base.Fatal("Failed to resolve backup channel host:", resErr)
			}
			for _, a := range addrs {
				if v4 := a.IP.To4(); v4 != nil {
					wsResolvedIPs = append(wsResolvedIPs, v4.String())
				}
			}
			if len(wsResolvedIPs) == 0 {
				base.Fatal("Backup channel host resolved to no IPv4 addresses")
			}
		}
		base.Cfg.WsResolvedIP = wsResolvedIPs[0]
		if len(wsResolvedIPs) > 1 {
			base.Cfg.WsExtraIPs = wsResolvedIPs[1:]
		}
		// Pin /32 routes via physical gateway before tunnel starts so WSS never loops into Wintun.
		vpnc.AddPhysicalHostRoutes(wsResolvedIPs)
		// stdin may close during authentication, before the main wait loop.
		go func() {
			<-stopCh
			if engineState.Load() == 1 {
				vpnc.ResetRoutes()
			}
		}()

		pingSec := wsPingIntervalFlag
		if pingSec <= 0 {
			pingSec = 35
		}
		shim, err := wsshim.Start(startupCtx, wsshim.Config{
			WSURL:              wsURLFlag,
			AuthSecret:         wsAuthSecret,
			Mode:               wsModeFlag,
			PingInterval:       time.Duration(pingSec) * time.Second,
			ReconnectGrace:     wsshim.DefaultReconnectGrace,
			RotateAfter:        wsshim.DefaultClientRotateAfter,
			ResolvedIP:         base.Cfg.WsResolvedIP,
			ExtraIPs:           base.Cfg.WsExtraIPs,
			CheckRoute:         vpnc.CheckWSRoute,
			ProtectFn:          vpnc.BindWSSocket,
			InsecureSkipVerify: false,
			LogFn: func(level, msg string) {
				// Lock-free engine state read avoids AB-BA deadlocks during stop/teardown.
				_ = engineState.Load()
				line := "[WSSHIM] [" + level + "] " + msg
				switch strings.ToUpper(level) {
				case "ERROR":
					base.Error(line)
				case "WARN":
					base.Warn(line)
				default:
					base.Info(line)
				}
			},
		})
		if err != nil {
			vpnc.DeletePhysicalHostRoutes(wsResolvedIPs)
			base.Fatal("Failed to start backup channel shim:", err)
		}
		shimMu.Lock()
		activeShim = shim
		shimMu.Unlock()
		auth.Prof.DialAddr = shim.Addr()
		shim.BeginStartupTrace()
		auth.Prof.StartupEvent = shim.MarkStartup
		base.Info("[WSSHIM] Local backup bridge active at", shim.Addr(), "for", wsshim.RedactURL(normURL))
	}

	// Step 1: AnyConnect XML Authentication Handshake
	failStartup := func(err error) {
		s := activeShim
		if s != nil {
			s.EndStartupTrace()
		}
		stopShim()
		if s != nil && s.LastStats() != "" {
			base.Warn("[WSSHIM] Final startup stream counters:", s.LastStats())
		}
		if s != nil && s.Terminal("") {
			base.Error("Backup transport rejected startup")
			os.Exit(77)
		}
		base.Fatal(err)
	}
	base.Info("Initiating authentication with server:", auth.Prof.HostWithPort)
	if err := auth.InitAuth(startupCtx); err != nil {
		failStartup(fmt.Errorf("InitAuth failed: %w", err))
	}

	if err := auth.PasswordAuth(); err != nil {
		failStartup(err)
	}
	if activeShim != nil {
		activeShim.EndStartupTrace()
		auth.Prof.StartupEvent = nil
	}
	base.Info("Authentication successful, session token acquired")

	// Step 2: Establish CSTP Tunnel & Wintun Virtual Adapter
	base.Info("Establishing AnyConnect CSTP tunnel...")
	var reconnecting func() bool
	if activeShim != nil {
		s := activeShim
		reconnecting = func() bool { return s.ReconnectingFor(auth.Conn.LocalAddr().String()) }
	}
	if err := vpn.SetupTunnel(startupCtx, reconnecting); err != nil {
		failStartup(fmt.Errorf("SetupTunnel failed: %w", err))
	}

	c := session.Sess.CSess
	verify := os.Getenv("BOBR_VERIFY_RECOVERY") == "1" && c.TLSDpdTime > 0
	c.StartWatchdog(verify)
	if verify {
		select {
		case <-c.Verified:
		case <-stopCh:
		case <-c.CloseChan:
		}
	}
	select {
	case <-stopCh:
	case <-c.CloseChan:
	default:
		engineState.Store(2)
		base.Info("[openconnect-worker] CSTP tunnel established and ready.")
	}

	// Main wait loop: wait until termination signal or connection drops
	exitCode := 0
	select {
	case <-stopCh:
		base.Info("User cancelled; initiating graceful termination...")
	case <-session.Sess.CloseChan:
		if !c.ServerClosed.Load() {
			exitCode = 75 // transient transport failure
			if activeShim != nil && activeShim.Terminal(auth.Conn.LocalAddr().String()) {
				exitCode = 77
			}
		}
		base.Info("Session terminated by server or network layer.")
	}

	engineState.Store(3)
	if startupCtx.Err() != nil {
		exitCode = 0
	}

	// Step 3: Graceful Teardown & AnyConnect CSTP BYE Packet
	shutdownTimeout := 2500 * time.Millisecond
	doneCh := make(chan struct{})

	go func() {
		select {
		case <-c.CloseChan:
		default:
			c.SendBye(auth.Conn)
		}
		c.Close()
		vpnc.ResetRoutes()
		_ = tun.NativeTunDevice.Close()
		_ = auth.Conn.Close()
		stopShim()
		close(doneCh)
	}()

	select {
	case <-doneCh:
		base.Info("[openconnect-worker] Logout of session completed (clean shutdown)")
		base.Info("[openconnect-worker] Tunnel interface closed, session terminated cleanly.")
	case <-time.After(shutdownTimeout):
		base.Warn("[openconnect-worker] Shutdown timeout elapsed; forcing exit")
	}

	engineState.Store(0)
	os.Exit(exitCode)
}

// parseTarget parses a server string which can be a hostname, host:port, or full URL with query
func parseTarget(target string) (host string, port int, secret string) {
	raw := strings.TrimSpace(target)
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err == nil {
			host = u.Hostname()
			if p := u.Port(); p != "" {
				port, _ = strconv.Atoi(p)
			}
			secret = u.RawQuery
			if secret == "" && u.Path != "" && u.Path != "/" {
				secret = strings.Trim(u.Path, "/")
			}
			return
		}
	}

	// Format: host/?secret or host:port/?secret
	if strings.Contains(raw, "?") {
		parts := strings.SplitN(raw, "?", 2)
		raw = parts[0]
		secret = parts[1]
	}

	raw = strings.TrimRight(raw, "/")
	if strings.Contains(raw, "/") {
		parts := strings.SplitN(raw, "/", 2)
		raw = parts[0]
		if secret == "" {
			secret = parts[1]
		}
	}

	if strings.Contains(raw, ":") {
		parts := strings.SplitN(raw, ":", 2)
		host = parts[0]
		port, _ = strconv.Atoi(parts[1])
	} else {
		host = raw
		port = 443
	}

	// Special check if secret contains port (e.g. kurwa:443)
	if strings.Contains(secret, ":") {
		secParts := strings.SplitN(secret, ":", 2)
		secret = secParts[0]
		if port == 443 {
			if p, err := strconv.Atoi(secParts[1]); err == nil && p > 0 {
				port = p
			}
		}
	}

	return
}
