package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Phoenix1302/BobrDobr/pkg/config"
	"github.com/Phoenix1302/BobrDobr/pkg/crash"
	"github.com/Phoenix1302/BobrDobr/pkg/gui"
	"github.com/Phoenix1302/BobrDobr/pkg/logger"
	"github.com/Phoenix1302/BobrDobr/pkg/netadapter"
	"github.com/Phoenix1302/BobrDobr/pkg/singleinstance"
	"github.com/Phoenix1302/BobrDobr/pkg/subscription"
	"github.com/Phoenix1302/BobrDobr/pkg/tray"
	"github.com/Phoenix1302/BobrDobr/pkg/updater"
	"github.com/Phoenix1302/BobrDobr/pkg/vpn"
)

func validBrowserURL(raw string) bool {
	u, err := url.ParseRequestURI(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && !strings.ContainsAny(raw, "\\\"\r\n\t ")
}

func getAppDataDir() string {
	// 1. Standard Windows User Profile AppData (Roaming) for user config
	appData := os.Getenv("APPDATA")
	if appData == "" {
		appData = os.Getenv("LOCALAPPDATA")
	}
	if appData == "" {
		home, _ := os.UserHomeDir()
		appData = filepath.Join(home, "AppData", "Roaming")
	}
	dir := filepath.Join(appData, "BobrDobr")
	_ = os.MkdirAll(dir, 0700)

	// 2. Seamless Migration: If Roaming has no settings.json yet, check LocalAppData for existing config
	roamingSettings := filepath.Join(dir, "settings.json")
	if _, err := os.Stat(roamingSettings); os.IsNotExist(err) {
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData != "" {
			localSettings := filepath.Join(localAppData, "BobrDobr", "settings.json")
			if _, err := os.Stat(localSettings); err == nil {
				data, err := os.ReadFile(localSettings)
				if err == nil && len(data) > 0 {
					_ = os.WriteFile(roamingSettings, data, 0600)
				}
			}
		}
	}

	return dir
}

func findBinaryPath(name string) string {
	// 1. Primary search: strictly relative to the currently running binary (supports custom install locations)
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		exeDir := filepath.Dir(exePath)
		primaryCandidates := []string{
			filepath.Join(exeDir, "bin", name),
			filepath.Join(exeDir, name),
		}
		for _, c := range primaryCandidates {
			if _, err := os.Stat(c); err == nil {
				if abs, err := filepath.Abs(c); err == nil {
					return abs
				}
				return c
			}
		}
	}

	// Never resolve a missing installation component through PATH or the working directory.
	exe, err := os.Executable()
	if err != nil {
		return string(os.PathSeparator) + "__missing_installation__/" + name
	}
	return filepath.Join(filepath.Dir(exe), "bin", name)
}

func buildAmneziaWGConfigText(cfg *config.AmneziaWGConfig) string {
	if cfg == nil {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("[Interface]\n")
	if cfg.Address != "" {
		sb.WriteString(fmt.Sprintf("Address = %s\n", cfg.Address))
	}
	if cfg.PrivateKey != "" {
		sb.WriteString(fmt.Sprintf("PrivateKey = %s\n", cfg.PrivateKey))
	}
	if cfg.DNS != "" {
		sb.WriteString(fmt.Sprintf("DNS = %s\n", cfg.DNS))
	}
	if cfg.Jc > 0 {
		sb.WriteString(fmt.Sprintf("Jc = %d\n", cfg.Jc))
	}
	if cfg.Jmin > 0 {
		sb.WriteString(fmt.Sprintf("Jmin = %d\n", cfg.Jmin))
	}
	if cfg.Jmax > 0 {
		sb.WriteString(fmt.Sprintf("Jmax = %d\n", cfg.Jmax))
	}
	if cfg.S1 > 0 {
		sb.WriteString(fmt.Sprintf("S1 = %d\n", cfg.S1))
	}
	if cfg.S2 > 0 {
		sb.WriteString(fmt.Sprintf("S2 = %d\n", cfg.S2))
	}
	if cfg.H1 > 0 {
		sb.WriteString(fmt.Sprintf("H1 = %d\n", cfg.H1))
	}
	if cfg.H2 > 0 {
		sb.WriteString(fmt.Sprintf("H2 = %d\n", cfg.H2))
	}
	if cfg.H3 > 0 {
		sb.WriteString(fmt.Sprintf("H3 = %d\n", cfg.H3))
	}
	if cfg.H4 > 0 {
		sb.WriteString(fmt.Sprintf("H4 = %d\n", cfg.H4))
	}

	sb.WriteString("\n[Peer]\n")
	if cfg.PublicKey != "" {
		sb.WriteString(fmt.Sprintf("PublicKey = %s\n", cfg.PublicKey))
	}
	if cfg.PresharedKey != "" {
		sb.WriteString(fmt.Sprintf("PresharedKey = %s\n", cfg.PresharedKey))
	}
	if cfg.Endpoint != "" {
		sb.WriteString(fmt.Sprintf("Endpoint = %s\n", cfg.Endpoint))
	}
	if cfg.AllowedIPs != "" {
		sb.WriteString(fmt.Sprintf("AllowedIPs = %s\n", cfg.AllowedIPs))
	}
	return sb.String()
}

// isSubscriptionExpired checks if subscription has an expiration date configured and if it has passed.
func isSubscriptionExpired(expiresAt time.Time, now time.Time) bool {
	if expiresAt.IsZero() || expiresAt.Year() <= 1 {
		return false
	}
	return expiresAt.Before(now)
}

// getSubscriptionDaysLeft calculates days remaining until expiration and flags if expiring soon (<= 3 days, >= 0).
func getSubscriptionDaysLeft(expiresAt time.Time, now time.Time) (int, bool) {
	if expiresAt.IsZero() || expiresAt.Year() <= 1 || expiresAt.Before(now) {
		return 0, false
	}
	daysLeft := int(expiresAt.Sub(now).Hours()/24) + 1
	if daysLeft <= 3 && daysLeft >= 0 {
		return daysLeft, true
	}
	return daysLeft, false
}

// canConnectProfile validates whether a profile is allowed to connect based on subscription status.
// Expired, blocked, or revoked subscription profiles are rejected, while personal/custom profiles always remain accessible.
func canConnectProfile(p config.Profile, subStatus string, subExpiresAt time.Time, now time.Time) (bool, string) {
	if p.IsSubscription {
		if subStatus == "blocked" || subStatus == "banned" {
			return false, "Подключение к '" + p.Name + "' заблокировано: ваш аккаунт заблокирован администратором. Обратитесь в поддержку."
		}
		if subStatus == "revoked" {
			return false, "Подключение к '" + p.Name + "' заблокировано: токен подписки недействителен или был удален."
		}
		if subStatus == "expired" || isSubscriptionExpired(subExpiresAt, now) {
			return false, fmt.Sprintf("Подключение к '%s' заблокировано: срок действия подписки истёк. Подписные туннели заморожены.", p.Name)
		}
	}
	return true, ""
}

func main() {
	SetCurrentProcessExplicitAppUserModelID("BobrDobr.VPN.Client")
	ensureAppUserModelIDRegistry()

	defer func() {
		if r := recover(); r != nil {
			crash.HandleCrash(r, "Top-level main()")
			os.Exit(1)
		}
	}()

	// 0. Initialize robust persistent file logging with automatic rotation and safe stdout fallback
	appDir := getAppDataDir()
	logWriter, err := logger.Setup(appDir, "1.4.4")
	if err == nil {
		defer logWriter.Close()
	}
	configPath := filepath.Join(appDir, "settings.json")

	// 0a. Purge leftover installers from previous updates to prevent disk clutter
	if err := updater.CleanupOldInstallers(); err != nil {
		log.Printf("[ОБНОВЛЕНИЕ] Очистка старых файлов установки: %v", err)
	}

	// 0b. Protect host GUI process from accidental console termination (CTRL_C / CTRL_BREAK / SIGTERM)
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer crash.Recover("Signal watcher")
		for sig := range sigCh {
			log.Printf("[БОБР] Перехвачен консольный сигнал %v: игнорируется в GUI процессе для стабильности", sig)
		}
	}()

	// 1. Single Instance Protection & Named Pipe IPC
	// Note: We check single instance BEFORE elevation so that secondary protocol activations
	// (e.g. clicking toast notifications or buttons) run unelevated (asInvoker), deliver the IPC
	// message to the running instance in 2ms, and exit without triggering any UAC prompts!
	instance := singleinstance.New(singleinstance.DefaultMutexName, singleinstance.DefaultPipeName)
	acquired, err := instance.TryAcquire()
	if err != nil {
		log.Printf("[ПРОТЕЧКА] Ошибка проверки единственного экземпляра: %v", err)
	}

	if !acquired {
		log.Println("[БОБР] Обнаружен работающий экземпляр БобрДобр VPN.")
		allowSetForegroundWindow()
		resp, pingErr := instance.SendMessage(singleinstance.MsgPing, 2*time.Second)
		if pingErr == nil && resp == singleinstance.RespPong {
			handledAction := false
			isMinimizedArg := false
			for _, arg := range os.Args[1:] {
				low := strings.ToLower(arg)
				if strings.EqualFold(arg, "--minimized") || strings.EqualFold(arg, "-minimized") {
					isMinimizedArg = true
				}
				if strings.Contains(low, "disable-notifications") {
					log.Println("[БОБР] Передача IPC флага: --disable-notifications")
					_, _ = instance.SendMessage("--disable-notifications", 2*time.Second)
					handledAction = true
				}
				if strings.Contains(low, "silent-tray") {
					log.Println("[БОБР] Передача IPC флага: --silent-tray")
					_, _ = instance.SendMessage("--silent-tray", 2*time.Second)
					handledAction = true
				}
				if strings.Contains(low, "activate") || strings.Contains(low, "toggle") {
					log.Println("[БОБР] Передача IPC флага: activate")
					_, _ = instance.SendMessage(singleinstance.MsgActivate, 2*time.Second)
					handledAction = true
				}
			}
			if !isMinimizedArg && !handledAction {
				log.Println("[БОБР] Активный экземпляр откликнулся на PING. Вывод на передний план...")
				_, _ = instance.SendMessage(singleinstance.MsgActivate, 2*time.Second)
			}
			time.Sleep(100 * time.Millisecond)
			os.Exit(0)
		} else {
			log.Printf("[ВНИМАНИЕ] Другой процесс удерживает блокировку, но не отвечает: %v", pingErr)
		}
	}

	// 0c. Guarantee UAC elevation for Wintun and network route management
	if !gui.IsElevated() {
		_ = instance.Release()
		if err := gui.RelaunchAsAdmin(); err == nil {
			os.Exit(0)
		}
		log.Printf("[ВНИМАНИЕ] Не удалось автоматически повысить привилегии: продолжение работы")
	}

	log.Println("[БОБР] Запуск БобрДобр VPN v1.4.4 (Go Native Engine)...")

	// 2. Initialize encrypted configuration store
	store, err := config.NewStore(configPath)
	if err != nil {
		log.Printf("[ПРОТЕЧКА] Ошибка загрузки хранилища конфигураций: %v", err)
	}

	if store == nil {
		return
	}
	// 3. Initialize Adapter Manager (Ping-Pong rotation bobr0 <-> bobr1)
	adapterMgr := netadapter.NewAdapterManager()

	// 3b. Initialize Host Routing Exceptions Manager
	routeMgr := vpn.NewRouteManager()

	// 4. Initialize Windows Job Object for bulletproof child process termination
	jobObject, err := vpn.NewJobObject()
	if err != nil {
		log.Printf("[ПРОТЕЧКА] Предупреждение JobObject: %v", err)
	}
	if jobObject != nil {
		defer jobObject.Close()
	}

	// Locate binary engines (preferring pure-Go openconnect-worker.exe)
	amneziaBin := findBinaryPath("amneziawg-go.exe")
	openconnectBin := findBinaryPath("openconnect-worker.exe")
	if _, err := os.Stat(openconnectBin); err != nil {
		legacy := findBinaryPath("openconnect.exe")
		if _, err2 := os.Stat(legacy); err2 == nil {
			openconnectBin = legacy
		}
	}
	wintunDll := findBinaryPath("wintun.dll")
	vpncScript := findBinaryPath("vpnc-script-win.js")

	// Whitelist VPN engines in Windows Defender Firewall (in background, non-blocking)
	go func() {
		defer crash.Recover("Firewall rules initialization")
		ensureFirewallRule("BobrDobr AmneziaWG", amneziaBin)
		ensureFirewallRule("BobrDobr OpenConnect", openconnectBin)
	}()

	amneziaSup := vpn.NewAmneziaSupervisor(amneziaBin, jobObject)
	openconnectSup := vpn.NewOpenConnectSupervisor(openconnectBin, jobObject)

	// 5. Initialize GUI (Spacious Desktop Window)
	ui := gui.NewGUI("БобрДобр VPN", 920, 820)

	// Check startup CLI arguments
	startMinimized := false
	disableNotificationsCLI := false
	silentTrayCLI := false
	for _, arg := range os.Args[1:] {
		low := strings.ToLower(arg)
		if strings.EqualFold(arg, "--minimized") || strings.EqualFold(arg, "-minimized") {
			startMinimized = true
		}
		if strings.Contains(low, "disable-notifications") {
			disableNotificationsCLI = true
		}
		if strings.Contains(low, "silent-tray") {
			silentTrayCLI = true
		}
	}

	if disableNotificationsCLI || silentTrayCLI {
		st, err := store.GetSettings()
		if err == nil {
			if disableNotificationsCLI {
				st.Notifications = false
			}
			if silentTrayCLI {
				st.SilentTray = true
			}
			_ = store.SaveSettings(st)
			log.Printf("[БОБР] CLI флаги применены к настройкам: Notifications=%v, SilentTray=%v", st.Notifications, st.SilentTray)
		}
	}

	var minimizedOnce sync.Once
	hideIfMinimized := func() {
		if startMinimized {
			minimizedOnce.Do(func() {
				ui.Hide()
			})
		}
	}

	if startMinimized {
		log.Println("[БОБР] Запуск в фоновом режиме (--minimized): окно будет скрыто в системный трей")
		go func() {
			defer crash.Recover("Startup minimized watcher")
			for i := 0; i < 100; i++ {
				time.Sleep(30 * time.Millisecond)
				if ui.IsVisible() {
					hideIfMinimized()
					break
				}
			}
		}()
	}

	// Start IPC server to listen for future conflict / activation signals
	ipcCtx, cancelIPC := context.WithCancel(context.Background())
	defer cancelIPC()

	_ = instance.StartIPCServer(ipcCtx, func(msg string) (string, error) {
		log.Printf("[БОБР] Получена IPC команда: %s", msg)
		trimmed := strings.TrimSpace(msg)
		switch {
		case trimmed == singleinstance.MsgPing:
			return singleinstance.RespPong, nil
		case trimmed == singleinstance.MsgActivate:
			ui.Show()
			ui.Emit("activateWindow", map[string]bool{"focus": true})
			return singleinstance.RespOK, nil
		case strings.EqualFold(trimmed, "--disable-notifications") || strings.EqualFold(trimmed, "-disable-notifications") || strings.EqualFold(trimmed, "DISABLE_NOTIFICATIONS") || strings.Contains(strings.ToLower(trimmed), "disable-notifications"):
			st, err := store.GetSettings()
			if err == nil {
				st.Notifications = false
				_ = store.SaveSettings(st)
				ui.Emit("settingsLoaded", st)
				log.Println("[БОБР] IPC: уведомления отключены (--disable-notifications), настройки обновлены в UI")
			}
			return singleinstance.RespOK, nil
		case strings.EqualFold(trimmed, "--silent-tray") || strings.EqualFold(trimmed, "-silent-tray") || strings.EqualFold(trimmed, "SILENT_TRAY") || strings.Contains(strings.ToLower(trimmed), "silent-tray"):
			st, err := store.GetSettings()
			if err == nil {
				st.SilentTray = true
				_ = store.SaveSettings(st)
				ui.Emit("settingsLoaded", st)
				log.Println("[БОБР] IPC: режим тишины трея включен (--silent-tray), настройки обновлены в UI")
			}
			return singleinstance.RespOK, nil
		case trimmed == singleinstance.MsgKill:
			log.Println("[БОБР] Получен сигнал завершения от другого экземпляра. Освобождение ресурсов...")
			go func() {
				time.Sleep(200 * time.Millisecond)
				_ = instance.Release()
				os.Exit(0)
			}()
			return singleinstance.RespOK, nil
		default:
			return "", singleinstance.ErrInvalidMessage
		}
	})

	// Active tunnel state
	var tunnelMu sync.Mutex
	var transitionMu sync.Mutex
	var activeProtocol string
	var activeAdapter string
	var activeProfileID string
	var activeProfileName string
	var activeBypassDomains []string
	var activeBypass bool
	var isRunning bool
	var isSwitching bool
	var tunnelConnected bool
	netDetector := vpn.NewNetworkDetector()
	var probeMu, probeDialMu sync.Mutex
	var subscriptionMu sync.Mutex
	var subscriptionRevision uint64
	var probeInFlight, recheckPending bool
	var probeGeneration uint64

	hasActiveSubscription := func(st config.Settings, profiles []config.Profile) bool {
		if strings.TrimSpace(st.SubscriptionURL) != "" {
			return true
		}
		for _, p := range profiles {
			if p.IsSubscription || p.SubID != "" {
				return true
			}
		}
		return false
	}

	// Optional local override file for testing (never committed to git).
	type localBypassOverride struct {
		WSURL             string `json:"ws_url"`
		WSAuthSecret      string `json:"ws_auth_secret"`
		WSMode            string `json:"ws_mode"`
		WSPingIntervalSec int    `json:"ws_ping_interval_sec"`
	}
	loadLocalBypassOverride := func() localBypassOverride {
		var ov localBypassOverride
		ovPath := filepath.Join(appDir, "ws_bypass.local.json")
		data, err := os.ReadFile(ovPath)
		if err != nil {
			return ov
		}
		// Strip optional UTF-8 BOM (e.g. written by Windows PowerShell Set-Content -Encoding UTF8).
		data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
		if err := json.Unmarshal(data, &ov); err != nil {
			log.Printf("[БОБР] Предупреждение: не удалось разобрать %s: %v", ovPath, err)
			return ov
		}
		ov.WSURL = strings.TrimSpace(ov.WSURL)
		ov.WSAuthSecret = strings.TrimSpace(ov.WSAuthSecret)
		ov.WSMode = strings.TrimSpace(ov.WSMode)
		return ov
	}

	resolveBypassCreds := func() (wsURL, wsSecret, wsMode string, pingSec int, ok bool) {
		shared := store.GetSubscriptionBypass()
		if !shared.Available() {
			ov := loadLocalBypassOverride()
			shared = config.SubscriptionBypass(ov)
		}
		return shared.WSURL, shared.WSAuthSecret, shared.WSMode, shared.WSPingIntervalSec, shared.Available()
	}
	findPreferredOCProfile := func(profiles []config.Profile, preferredID string) *config.Profile {
		for i := range profiles {
			if profiles[i].ID == preferredID && profiles[i].Protocol == config.ProtocolOpenConnect {
				return &profiles[i]
			}
		}
		for i := range profiles {
			if profiles[i].IsSubscription && profiles[i].Protocol == config.ProtocolOpenConnect {
				return &profiles[i]
			}
		}
		for i := range profiles {
			if profiles[i].Protocol == config.ProtocolOpenConnect {
				return &profiles[i]
			}
		}
		return nil
	}

	emitBypassStatus := func() {
		st, _ := store.GetSettings()
		profiles, _ := store.ListProfiles()
		hasSub := hasActiveSubscription(st, profiles)
		ocProf := findPreferredOCProfile(profiles, st.ActiveProfileID)
		_, _, _, _, hasCreds := resolveBypassCreds()
		cached := netDetector.Cached()
		tunnelMu.Lock()
		curBypass := activeBypass
		tunnelMu.Unlock()
		ui.Emit("bypassStatusUpdated", map[string]interface{}{
			"hasSubscription":    hasSub,
			"hasOpenConnect":     ocProf != nil,
			"bypassAvailable":    hasSub && ocProf != nil && hasCreds,
			"bypassMode":         config.NormalizeBypassMode(st.BypassMode),
			"bypassEnabled":      st.BypassEnabled(),
			"bypassActive":       curBypass,
			"networkState":       string(cached.State),
			"vpnReachable":       cached.VPNReachable,
			"referenceReachable": cached.ReferenceReachable,
		})
	}

	runNetworkProbe := func(reason string, onlyIfIdle bool) {
		probeMu.Lock()
		if reason == "after_stop" && !recheckPending {
			probeMu.Unlock()
			return
		}
		if reason == "bypass_disabled" {
			recheckPending = true
		}
		if probeInFlight && reason != "bypass_disabled" && reason != "after_stop" {
			probeMu.Unlock()
			return
		}
		probeGeneration++
		generation := probeGeneration
		probeInFlight = true
		probeMu.Unlock()

		go func() {
			defer crash.Recover("runNetworkProbe")
			defer func() {
				probeMu.Lock()
				if generation == probeGeneration {
					probeInFlight = false
				}
				probeMu.Unlock()
			}()

			st, _ := store.GetSettings()
			profiles, _ := store.ListProfiles()
			hasSub := hasActiveSubscription(st, profiles)
			mode := config.NormalizeBypassMode(st.BypassMode)
			ocProf := findPreferredOCProfile(profiles, st.ActiveProfileID)
			_, _, _, _, hasCreds := resolveBypassCreds()
			if !hasSub || st.BypassEnabled() || mode != config.BypassModeAuto || ocProf == nil || !hasCreds {
				probeMu.Lock()
				if generation == probeGeneration {
					recheckPending = false
				}
				probeMu.Unlock()
				emitBypassStatus()
				return
			}
			if onlyIfIdle {
				tunnelMu.Lock()
				busy := isRunning || tunnelConnected || amneziaSup.IsRunning() || openconnectSup.IsRunning()
				tunnelMu.Unlock()
				if busy {
					return
				}
			}
			host, port, ok := vpn.ResolveProbeTarget(profiles, st.ActiveProfileID)
			if !ok {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			// Serialize actual dials: a stale check must never overwrite the
			// cached result of the fresh check after a banner action.
			probeDialMu.Lock()
			defer probeDialMu.Unlock()
			probeMu.Lock()
			stale := generation != probeGeneration
			probeMu.Unlock()
			if stale {
				return
			}
			res := netDetector.Probe(ctx, host, port)
			probeMu.Lock()
			current := generation == probeGeneration
			if current {
				recheckPending = false
			}
			probeMu.Unlock()
			latest, _ := store.GetSettings()
			if !current || latest.BypassEnabled() || latest.BypassMode != config.BypassModeAuto {
				return
			}
			ui.Log(fmt.Sprintf("Проверка доступности сети завершена: state=%s (vpn=%t, ref=%t)", res.State, res.VPNReachable, res.ReferenceReachable), "БОБР")
			emitBypassStatus()

			if res.State == vpn.NetEnvRestricted {
				ui.Emit("bypassOffer", map[string]interface{}{
					"reason":  reason,
					"message": "Прямое подключение сейчас недоступно. Включите обход, затем нажмите «Подключить» у нужного профиля OpenConnect.",
				})
			}
		}()
	}

	// Stop any running tunnel
	var stopCurrentTunnel func()

	// Initialize System Tray
	var systemTray *tray.Tray
	systemTray, err = tray.New(
		func() {
			// onToggle
			ui.ToggleVisibility()
		},
		func() {
			// onDisconnect
			if stopCurrentTunnel != nil {
				go func() {
					defer crash.Recover("Tray onDisconnect")
					stopCurrentTunnel()
				}()
			}
		},
		func() {
			// onSettings: activate window and open settings modal
			ui.Show()
			ui.Emit("openSettings", map[string]interface{}{})
			go func() {
				time.Sleep(80 * time.Millisecond)
				ui.Emit("openSettings", map[string]interface{}{})
			}()
		},
		func() {
			// onExit
			if stopCurrentTunnel != nil {
				stopCurrentTunnel()
			}
			if systemTray != nil {
				systemTray.Destroy()
			}
			ui.Close()
			_ = instance.Release()
			os.Exit(0)
		},
	)
	if err != nil {
		log.Printf("[ВНИМАНИЕ] Ошибка создания системного трея: %v", err)
	} else if systemTray != nil {
		defer systemTray.Destroy()
	}

	// Event forwarder to UI (deduplicating stateChange to prevent DOM re-render storm)
	forwardEvent := func(proto string) vpn.EventListener {
		var lastState vpn.State
		var stateMu sync.Mutex
		return func(ev vpn.Event) {
			tag := "БОБР"
			stateChanged := false

			// Diagnostic log lines from backup channel shim do not mutate state or tray.
			if ev.Channel == "diag" {
				ui.Log(ev.Message, "ДИАГ")
				return
			}

			stateMu.Lock()
			if ev.State != lastState {
				lastState = ev.State
				stateChanged = true
			}
			stateMu.Unlock()

			tunnelMu.Lock()
			switching := isSwitching
			curProto := activeProtocol
			if curProto == "" {
				curProto = proto
			}
			curAdapter := activeAdapter
			curProfName := activeProfileName
			if curProfName == "" {
				curProfName = "Основной"
			}
			curBypass := activeBypass
			wasConnected := tunnelConnected

			if ev.State == vpn.StateChecking || ev.State == vpn.StateRecovering {
				isRunning = true
				tunnelConnected = false
				if systemTray != nil && stateChanged {
					label := "Проверка связи"
					if ev.State == vpn.StateRecovering {
						label = "Восстановление соединения"
					}
					systemTray.SetStatus(false, "")
					systemTray.SetTooltip("БобрДобр VPN — " + label + ": " + curProfName)
				}
			} else if ev.State == vpn.StateConnected {
				tag = "ПЛОТИНА"
				isRunning = true
				tunnelConnected = true
				if systemTray != nil {
					systemTray.SetStatus(true, curProfName)
				}

				if !wasConnected && !strings.Contains(ev.Message, "[health] restored") {
					settings, _ := store.GetSettings()
					if settings.Notifications && systemTray != nil {
						systemTray.ShowActionNotification(
							"🟢 БобрДобр VPN — Защищено",
							fmt.Sprintf("Подключение успешно установлено: %s [%s]", curProfName, curProto),
							"⚙️ Отключить уведомления",
							"bobrdobr://action/disable-notifications",
						)
					}

					// Apply host routing exceptions for bypass strictly ONCE upon establishing connection
					bypassToApply := make([]string, len(activeBypassDomains))
					copy(bypassToApply, activeBypassDomains)

					if len(bypassToApply) > 0 {
						go func(exceptions []string) {
							defer crash.Recover("ApplyBypassRoutes")
							ui.Log(fmt.Sprintf("Применение исключений маршрутизации (%d записей)...", len(exceptions)), "МАРШРУТЫ")
							added, err := routeMgr.ApplyBypassRoutes(exceptions)
							if err != nil {
								ui.Log(fmt.Sprintf("Ошибка настройки маршрутов обхода: %v", err), "ПРОТЕЧКА")
							} else {
								ui.Log(fmt.Sprintf("Маршруты обхода активированы: %d адресов направлено через физический шлюз", added), "МАРШРУТЫ")
							}
						}(bypassToApply)
					}
				}
			} else if ev.State == vpn.StateDisconnected || ev.State == vpn.StateError {
				if !switching {
					isRunning = false
					tunnelConnected = false
					activeBypassDomains = nil
					activeBypass = false
					if systemTray != nil {
						systemTray.SetStatus(false, "")
					}
					routeMgr.ClearBypassRoutes()
				}
				if ev.State == vpn.StateError {
					tag = "ПРОТЕЧКА"
					tunnelConnected = false
					if stateChanged {
						settings, _ := store.GetSettings()
						if settings.Notifications && systemTray != nil {
							systemTray.ShowActionNotification(
								"⚠️ БобрДобр VPN — Сбой",
								fmt.Sprintf("Сбой гидротурбины: %s", ev.Message),
								"⚙️ Отключить уведомления",
								"bobrdobr://action/disable-notifications",
							)
						}
					}
				} else if ev.State == vpn.StateDisconnected {
					if !switching && wasConnected {
						settings, _ := store.GetSettings()
						if settings.Notifications && systemTray != nil {
							systemTray.ShowActionNotification(
								"🔴 БобрДобр VPN — Отключено",
								fmt.Sprintf("Туннель отключён: %s", curProfName),
								"⚙️ Отключить уведомления",
								"bobrdobr://action/disable-notifications",
							)
						}
					}
				}
			}
			tunnelMu.Unlock()

			ui.Log(ev.Message, tag)

			// If we are actively switching profiles, do NOT emit the old tunnel's disconnection event to UI
			if switching && (ev.State == vpn.StateDisconnected || ev.State == vpn.StateDisconnecting) {
				return
			}

			if stateChanged {
				tunnelMu.Lock()
				curProfID := activeProfileID
				tunnelMu.Unlock()

				ui.Emit("stateChange", map[string]interface{}{
					"status":       strings.ToLower(string(ev.State)),
					"message":      ev.Message,
					"protocol":     curProto,
					"adapter":      curAdapter,
					"profileId":    curProfID,
					"bypassActive": curBypass,
				})
				probeMu.Lock()
				retryProbe := recheckPending
				probeMu.Unlock()
				if retryProbe && !switching && (ev.State == vpn.StateDisconnected || ev.State == vpn.StateError) {
					runNetworkProbe("after_stop", true)
				} else if ev.State == vpn.StateError && !curBypass && !vpn.IsAuthError(ev.Message) {
					runNetworkProbe("after_failure", false)
				}
			}
		}
	}

	amneziaSup.AddListener(forwardEvent("AmneziaWG"))
	openconnectSup.AddListener(forwardEvent("OpenConnect"))

	// Stop any running tunnel
	stopCurrentTunnel = func() {
		tunnelMu.Lock()
		activeProto := activeProtocol
		wasRunning := isRunning || amneziaSup.IsRunning() || openconnectSup.IsRunning()
		switching := isSwitching
		tunnelMu.Unlock()

		if !wasRunning {
			return
		}

		ui.Log("Остановка гидротурбины...", "БОБР")
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()

		if activeProto == "openconnect" || openconnectSup.IsRunning() {
			_ = openconnectSup.Stop(ctx)
		}
		if activeProto == "amneziawg" || amneziaSup.IsRunning() {
			_ = amneziaSup.Stop(ctx)
		}

		// Cleanly remove any bypass routes
		if n := routeMgr.ClearBypassRoutes(); n > 0 {
			ui.Log(fmt.Sprintf("Маршруты обхода деактивированы (%d удалено)", n), "МАРШРУТЫ")
		}

		tunnelMu.Lock()
		if !switching {
			tunnelConnected = false
			isRunning = false
			activeBypassDomains = nil
			activeBypass = false
			if systemTray != nil {
				systemTray.SetStatus(false, "")
			}
		}
		tunnelMu.Unlock()
		probeMu.Lock()
		retryProbe := recheckPending
		probeMu.Unlock()
		if retryProbe && !switching {
			runNetworkProbe("after_stop", true)
		}
	}

	startProfileTunnel := func(p config.Profile, selectProfile bool) {
		if !transitionMu.TryLock() {
			return // A start/switch is already in progress; never queue another.
		}
		go func() {
			defer crash.Recover(fmt.Sprintf("startProfileTunnel(%s)", p.Name))

			defer transitionMu.Unlock()

			st, _ := store.GetSettings()
			profilesAll, _ := store.ListProfiles()
			hasSub := hasActiveSubscription(st, profilesAll)
			bypassEnabled := st.BypassEnabled()

			if p.IsSubscription {
				if allowed, blockReason := canConnectProfile(p, st.SubscriptionStatus, st.SubscriptionExpiresAt, time.Now()); !allowed {
					ui.Log(blockReason, "ОШИБКА")
					ui.Emit("toastError", map[string]interface{}{
						"message": blockReason,
					})
					if systemTray != nil && st.Notifications {
						systemTray.ShowNotification("БобрДобр VPN - Подключение заблокировано", blockReason)
					}
					tunnelMu.Lock()
					isSwitching = false
					tunnelMu.Unlock()
					ui.Emit("stateChange", map[string]interface{}{
						"status":  "disconnected",
						"message": blockReason,
					})
					return
				}
			}

			useBypass := false
			var wsURL, wsSecret, wsMode string
			var wsPingSec int
			if hasSub && bypassEnabled {
				if p.Protocol != config.ProtocolOpenConnect {
					msg := "В режиме обхода ограничений доступен только профиль OpenConnect"
					ui.Log(msg, "ВНИМАНИЕ")
					ui.Emit("toastError", map[string]interface{}{"message": msg})
					tunnelMu.Lock()
					isSwitching = false
					tunnelMu.Unlock()
					ui.Emit("stateChange", map[string]interface{}{
						"status":    "disconnected",
						"message":   msg,
						"profileId": p.ID,
					})
					return
				}
				var hasCreds bool
				wsURL, wsSecret, wsMode, wsPingSec, hasCreds = resolveBypassCreds()
				if !hasCreds {
					msg := "Резервный канал не настроен для этой подписки"
					ui.Log(msg, "ОШИБКА")
					ui.Emit("toastError", map[string]interface{}{"message": msg})
					tunnelMu.Lock()
					isSwitching = false
					tunnelMu.Unlock()
					ui.Emit("stateChange", map[string]interface{}{
						"status":    "disconnected",
						"message":   msg,
						"profileId": p.ID,
					})
					return
				}
				useBypass = true
			}

			disconnected, err := netadapter.NetworkDisconnected()
			if err != nil {
				log.Printf("Не удалось проверить сетевые интерфейсы: %v", err)
			} else if disconnected {
				const title = "Нет подключения к сети"
				const message = "Подключитесь к Wi-Fi, Ethernet или мобильной сети и попробуйте снова."
				ui.Log(title+". "+message, "ВНИМАНИЕ")
				if ui.IsVisible() {
					ui.Emit("networkDisconnected", map[string]string{"title": title, "message": message})
				} else if systemTray != nil && st.Notifications {
					systemTray.ShowNotification(title, message)
				}
				return
			}
			if selectProfile {
				if err := store.SelectProfile(p.ID); err != nil {
					ui.Emit("toastError", map[string]string{"message": "Не удалось сохранить выбранный профиль: " + err.Error()})
					return
				}
				ui.Emit("profileStartAccepted", map[string]string{"id": p.ID})
			}

			tunnelMu.Lock()
			isSwitching = true
			tunnelConnected = false
			tunnelMu.Unlock()

			stopCurrentTunnel()

			// Prepare bypass exceptions for this profile
			var bypassList []string
			if len(p.BypassDomains) > 0 {
				bypassList = append(bypassList, p.BypassDomains...)
			}
			// Load from %APPDATA%\BobrDobr\bypass.txt if present
			bypassFile := filepath.Join(appDir, "bypass.txt")
			if fileEntries, err := vpn.ParseBypassExceptionsFile(bypassFile); err == nil && len(fileEntries) > 0 {
				bypassList = append(bypassList, fileEntries...)
			}

			// Pre-resolve bypass domain entries while tunnel is DOWN and local DNS cache is flushed.
			// This prevents the VPN server's DNS intercept/spoofing from corrupting route targets.
			if len(bypassList) > 0 {
				bypassList = vpn.PreResolveBypassEntries(bypassList)
			}

			// Clean existing bypass routes and detect physical gateway before tunnel establishes
			routeMgr.ClearBypassRoutes()
			physGw, err := routeMgr.DetectPhysicalGateway()
			if err == nil {
				ui.Log(fmt.Sprintf("Физический интернет-шлюз определен: %s", physGw), "МАРШРУТЫ")
			}

			tunnelMu.Lock()
			activeAdapter = adapterMgr.NextAdapterName("bobr0")
			activeProtocol = p.Protocol
			activeProfileID = p.ID
			activeProfileName = p.Name
			activeBypassDomains = bypassList
			activeBypass = useBypass
			isSwitching = false
			currentAdapter := activeAdapter
			tunnelMu.Unlock()

			if useBypass {
				ui.Log(fmt.Sprintf("Запуск профиля '%s' в режиме обхода ограничений (резервный канал)...", p.Name), "БОБР")
			} else {
				ui.Log(fmt.Sprintf("Запуск гидротурбины для профиля '%s' [%s] через адаптер %s...", p.Name, p.Protocol, currentAdapter), "БОБР")
			}

			ui.Emit("stateChange", map[string]interface{}{
				"status":       "connecting",
				"message":      fmt.Sprintf("Подключение к %s...", p.Server),
				"protocol":     p.Protocol,
				"adapter":      currentAdapter,
				"profileId":    p.ID,
				"bypassActive": useBypass,
			})

			ctx := context.Background()
			if p.Protocol == "openconnect" && p.OpenConnect != nil {
				camo := ""
				if p.OpenConnect.Camouflage != "" {
					camo = p.OpenConnect.Camouflage
				}
				cfg := vpn.OpenConnectConfig{
					BinaryPath:        openconnectBin,
					Server:            p.OpenConnect.Server,
					Port:              p.OpenConnect.Port,
					Username:          p.OpenConnect.Username,
					Password:          p.OpenConnect.Password,
					Protocol:          p.OpenConnect.Protocol,
					CamouflageSecret:  camo,
					Group:             p.OpenConnect.AuthGroup,
					Script:            vpncScript,
					InterfaceName:     currentAdapter,
					PhysicalGateway:   physGw,
					NoDTLS:            useBypass,
					WSBypass:          useBypass,
					WSURL:             wsURL,
					WSAuthSecret:      wsSecret,
					WSMode:            wsMode,
					WSPingIntervalSec: wsPingSec,
				}
				if err := openconnectSup.Start(ctx, cfg); err != nil {
					tunnelMu.Lock()
					activeBypass = false
					tunnelMu.Unlock()
					ui.Log(fmt.Sprintf("Ошибка запуска OpenConnect: %v", err), "ПРОТЕЧКА")
					ui.Emit("stateChange", map[string]interface{}{
						"status":       "error",
						"message":      err.Error(),
						"protocol":     p.Protocol,
						"adapter":      currentAdapter,
						"profileId":    p.ID,
						"bypassActive": false,
					})
				}
			} else if p.AmneziaConfig != nil || p.RawConfig != "" {
				confText := ""
				if p.AmneziaConfig != nil && p.AmneziaConfig.ConfigContent != "" {
					confText = p.AmneziaConfig.ConfigContent
				} else if p.RawConfig != "" {
					confText = p.RawConfig
				} else if p.AmneziaConfig != nil {
					confText = buildAmneziaWGConfigText(p.AmneziaConfig)
				}

				// If bypass exceptions exist, calculate adjusted AllowedIPs to allow bypass traffic
				// past WireGuard's WFP firewall filter on Windows.
				if len(bypassList) > 0 {
					origAllowed := vpn.ExtractAllowedIPsFromConfig(confText)
					if origAllowed == "" && p.AmneziaConfig != nil && p.AmneziaConfig.AllowedIPs != "" {
						origAllowed = p.AmneziaConfig.AllowedIPs
					}
					if origAllowed == "" {
						origAllowed = "0.0.0.0/0, ::/0"
					}

					adjustedAllowed, err := vpn.CalculateAllowedIPsForBypass(origAllowed, bypassList, nil)
					if err == nil && adjustedAllowed != "" {
						confText = vpn.ReplaceAllowedIPsInConfig(confText, adjustedAllowed)
						ui.Log(fmt.Sprintf("Пересчитан AllowedIPs для AmneziaWG: исключено %d адресов/подсетей", len(bypassList)), "МАРШРУТЫ")
					} else if err != nil {
						ui.Log(fmt.Sprintf("Предупреждение: не удалось пересчитать AllowedIPs: %v", err), "МАРШРУТЫ")
					}
				}

				cfg := vpn.AmneziaConfig{
					BinaryPath:    amneziaBin,
					ConfigContent: confText,
					InterfaceName: currentAdapter,
					WintunDLLDir:  filepath.Dir(wintunDll),
				}
				if err := amneziaSup.Start(ctx, cfg); err != nil {
					ui.Log(fmt.Sprintf("Ошибка запуска AmneziaWG: %v", err), "ПРОТЕЧКА")
					ui.Emit("stateChange", map[string]interface{}{
						"status":    "error",
						"message":   err.Error(),
						"protocol":  p.Protocol,
						"adapter":   currentAdapter,
						"profileId": p.ID,
					})
				}
			} else {
				ui.Log("Некорректная конфигурация профиля", "ПРОТЕЧКА")
				ui.Emit("stateChange", map[string]interface{}{
					"status":    "error",
					"message":   "Некорректная конфигурация профиля",
					"protocol":  p.Protocol,
					"adapter":   currentAdapter,
					"profileId": p.ID,
				})
			}
		}()
	}

	calculateDaysLeft := func(expiresAt time.Time) int {
		if expiresAt.IsZero() || expiresAt.Year() <= 1 {
			return 9999
		}
		now := time.Now()
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		expDate := time.Date(expiresAt.Year(), expiresAt.Month(), expiresAt.Day(), 0, 0, 0, 0, expiresAt.Location())
		return int(expDate.Sub(today).Hours() / 24)
	}

	daysDeclension := func(n int) string {
		abs := n
		if abs < 0 {
			abs = -abs
		}
		rem100 := abs % 100
		rem10 := abs % 10
		if rem100 > 10 && rem100 < 20 {
			return "дней"
		}
		if rem10 > 1 && rem10 < 5 {
			return "дня"
		}
		if rem10 == 1 {
			return "день"
		}
		return "дней"
	}

	// Helper to handle subscription status transitions and enforcement
	handleSubscriptionStateChange := func(st *config.Settings, status string, srvErr *subscription.ServerError, info *subscription.SubscriptionInfo) bool {
		if st == nil {
			cur, _ := store.GetSettings()
			st = &cur
		}

		if status == "ratelimit" {
			ui.Log("Сработала защита от частых запросов (429). Используются кэшированные профили.", "ВНИМАНИЕ")
			return false
		}

		// Check if VPN is currently connected to a subscription profile
		tunnelMu.Lock()
		curActiveID := activeProfileID
		curConnected := tunnelConnected || isRunning
		tunnelMu.Unlock()

		isSubConnected := false
		if curConnected && curActiveID != "" {
			if actProf, err := store.GetProfile(curActiveID); err == nil && actProf.IsSubscription {
				isSubConnected = true
			}
		}

		// If status is "blocked", "expired", or "revoked" and VPN is connected:
		if (status == "blocked" || status == "expired" || status == "revoked") && isSubConnected {
			// Immediately terminate tunnel: stopCurrentTunnel()!
			stopCurrentTunnel()
			disconnectMsg := fmt.Sprintf("Туннель принудительно остановлен: подписка '%s'", status)
			if status == "blocked" {
				disconnectMsg = "Туннель остановлен: ваш аккаунт заблокирован администратором."
			} else if status == "expired" {
				disconnectMsg = "Туннель остановлен: срок действия вашей подписки истёк."
			} else if status == "revoked" {
				disconnectMsg = "Туннель остановлен: токен подписки недействителен или был удален."
			}
			ui.Log(disconnectMsg, "ОШИБКА")
			ui.Emit("stateChange", map[string]interface{}{
				"status":    "disconnected",
				"message":   disconnectMsg,
				"profileId": curActiveID,
			})
		}

		// Update settings in store:
		st.SubscriptionStatus = status
		if status == "expired" || status == "blocked" {
			st.SubscriptionExpiresAt = time.Now().Add(-24 * time.Hour) // ensure cached date is permanently in the past!
		} else if info != nil && !info.ExpiresAt.IsZero() {
			st.SubscriptionExpiresAt = info.ExpiresAt
		}
		if info != nil {
			if info.Username != "" {
				st.SubscriptionUsername = info.Username
			}
			if info.ServerHost != "" {
				st.SubscriptionServer = info.ServerHost
			}
			if info.UserID != "" {
				st.SubscriptionToken = info.UserID
			}
		}
		st.LastSyncTime = time.Now()
		var shared config.SubscriptionBypass
		var incoming []config.Profile
		if status == "active" && info != nil {
			shared = info.Bypass
			incoming = info.Profiles
		}
		if err := store.SaveSubscription(*st, shared, incoming); err != nil {
			ui.Log("Не удалось сохранить настройки подписки: "+err.Error(), "ОШИБКА")
			return false
		}
		emitBypassStatus()

		// Determine cabinet_url and message
		cabinetURL := ""
		msg := ""
		if srvErr != nil {
			cabinetURL = srvErr.CabinetURL
			msg = srvErr.Message
		} else if info != nil {
			cabinetURL = info.CabinetURL
		}
		if cabinetURL == "" && st.SubscriptionURL != "" {
			cabinetURL = subscription.ExtractCabinetURL(nil, st.SubscriptionURL)
		}

		// Emit UI events:
		switch status {
		case "blocked":
			if msg == "" {
				msg = "Ваш аккаунт заблокирован администратором. Обратитесь в поддержку."
			}
			ui.Emit("subscriptionBlocked", map[string]interface{}{
				"message":     msg,
				"cabinet_url": cabinetURL,
			})
			if systemTray != nil && st.Notifications {
				systemTray.ShowNotification("БобрДобр VPN - Аккаунт заблокирован", msg)
			}
		case "expired":
			if msg == "" {
				msg = "Срок действия подписки истёк. Продлите доступ в личном кабинете веб-панели."
			}
			ui.Emit("subscriptionExpiredNotification", map[string]interface{}{
				"message":     msg,
				"cabinet_url": cabinetURL,
				"expires_at":  st.SubscriptionExpiresAt.Format("02.01.2006"),
			})
			if systemTray != nil && st.Notifications {
				systemTray.ShowNotification("БобрДобр VPN - Подписка истекла", msg)
			}
		case "revoked":
			if msg == "" {
				msg = "Токен подписки недействителен или был удален. Скопируйте новую ссылку в веб-панели."
			}
			ui.Emit("subscriptionRevoked", map[string]interface{}{
				"message":     msg,
				"cabinet_url": cabinetURL,
			})
			if systemTray != nil && st.Notifications {
				systemTray.ShowNotification("БобрДобр VPN - Токен отозван", msg)
			}
		}

		expStr := "Бессрочно"
		if !st.SubscriptionExpiresAt.IsZero() && st.SubscriptionExpiresAt.Year() > 1 {
			expStr = st.SubscriptionExpiresAt.Format("02.01.2006")
		}
		ui.Emit("subscriptionUpdated", map[string]interface{}{
			"subscription": map[string]interface{}{
				"url":        st.SubscriptionURL,
				"username":   st.SubscriptionUsername,
				"server":     st.SubscriptionServer,
				"status":     status,
				"expires_at": expStr,
				"last_sync":  st.LastSyncTime.Format("15:04:05"),
			},
		})

		updatedProfiles, _ := store.ListProfiles()
		ui.Emit("profilesUpdated", map[string]interface{}{
			"profiles":        updatedProfiles,
			"activeProfileId": st.ActiveProfileID,
		})
		return true
	}

	// Register GUI handlers
	ui.On("ready", func(payload json.RawMessage) {
		if startMinimized {
			hideIfMinimized()
		}

		settings, _ := store.GetSettings()
		profiles, _ := store.ListProfiles()

		ui.Emit("profilesUpdated", map[string]interface{}{
			"profiles":        profiles,
			"activeProfileId": settings.ActiveProfileID,
		})

		expStr := "Бессрочно"
		if !settings.SubscriptionExpiresAt.IsZero() && settings.SubscriptionExpiresAt.Year() > 1 {
			expStr = settings.SubscriptionExpiresAt.Format("02.01.2006")
		}

		username := settings.SubscriptionUsername
		if username == "" {
			if settings.SubscriptionURL != "" {
				username = "Пользователь"
			} else {
				username = "Не указан"
			}
		}

		server := settings.SubscriptionServer
		if server == "" {
			if settings.SubscriptionURL != "" {
				server = "Подписка"
			} else {
				server = "Не указан"
			}
		}

		lastSyncStr := "Не проводилась"
		if !settings.LastSyncTime.IsZero() && settings.LastSyncTime.Year() > 1 {
			lastSyncStr = settings.LastSyncTime.Format("02.01.2006 15:04")
		}

		status := settings.SubscriptionStatus
		if status == "" {
			if !settings.SubscriptionExpiresAt.IsZero() && settings.SubscriptionExpiresAt.Before(time.Now()) {
				status = "expired"
			} else {
				status = "active"
			}
		}

		subInfo := map[string]interface{}{
			"url":        settings.SubscriptionURL,
			"last_sync":  lastSyncStr,
			"status":     status,
			"expires_at": expStr,
			"username":   username,
			"server":     server,
		}
		ui.Emit("subscriptionUpdated", map[string]interface{}{
			"subscription": subInfo,
		})
		ui.Emit("settingsLoaded", settings)

		if status == "blocked" || status == "banned" {
			ui.Log("Аккаунт заблокирован администратором. Подписные туннели заблокированы.", "БОБР")
			ui.Emit("subscriptionBlocked", map[string]interface{}{
				"message":     "Ваш аккаунт заблокирован администратором. Обратитесь в поддержку.",
				"cabinet_url": subscription.ExtractCabinetURL(nil, settings.SubscriptionURL),
			})
			if settings.Notifications && systemTray != nil {
				systemTray.ShowNotification("БобрДобр VPN - Аккаунт заблокирован", "Ваш аккаунт заблокирован администратором.")
			}
		} else if status == "revoked" {
			ui.Log("Токен подписки недействителен или отозван.", "БОБР")
			ui.Emit("subscriptionRevoked", map[string]interface{}{
				"message":     "Токен подписки недействителен или был удален.",
				"cabinet_url": subscription.ExtractCabinetURL(nil, settings.SubscriptionURL),
			})
		} else if status == "expired" || (!settings.SubscriptionExpiresAt.IsZero() && settings.SubscriptionExpiresAt.Year() > 1 && settings.SubscriptionExpiresAt.Before(time.Now())) {
			ui.Log("Срок действия подписки истёк. Подписные туннели заморожены.", "БОБР")
			ui.Emit("subscriptionExpiredNotification", map[string]interface{}{
				"message":     "Срок действия вашей подписки истёк. Подписные туннели заморожены.",
				"expires_at":  settings.SubscriptionExpiresAt.Format("02.01.2006"),
				"cabinet_url": subscription.ExtractCabinetURL(nil, settings.SubscriptionURL),
			})
			if settings.Notifications && systemTray != nil {
				systemTray.ShowNotification("БобрДобр VPN - Подписка истекла", "Срок действия подписки истёк. Подписные туннели заморожены.")
			}
		} else if !settings.SubscriptionExpiresAt.IsZero() && settings.SubscriptionExpiresAt.Year() > 1 {
			daysLeft := calculateDaysLeft(settings.SubscriptionExpiresAt)
			if daysLeft <= 3 && daysLeft >= 0 {
				ui.Log(fmt.Sprintf("Внимание: до окончания подписки осталось %d дн.", daysLeft), "БОБР")
				msg := fmt.Sprintf("Срок действия подписки истекает (осталось %d %s). Пожалуйста, продлите доступ.", daysLeft, daysDeclension(daysLeft))
				if daysLeft == 0 {
					msg = "Срок действия подписки истекает сегодня. Пожалуйста, продлите доступ."
				}
				ui.Emit("subscriptionExpiringNotification", map[string]interface{}{
					"days_left":   daysLeft,
					"message":     msg,
					"expires_at":  settings.SubscriptionExpiresAt.Format("02.01.2006"),
					"cabinet_url": subscription.ExtractCabinetURL(nil, settings.SubscriptionURL),
				})
				if settings.Notifications && systemTray != nil {
					systemTray.ShowNotification("БобрДобр VPN - Подписка истекает", msg)
				}
			}
		}

		if settings.SubscriptionURL != "" {
			go func(subURL string) {
				defer crash.Recover("Startup silent subscription sync")
				time.Sleep(1500 * time.Millisecond)
				subClient := subscription.NewClient(subscription.WithTimeout(15 * time.Second))
				info, err := subClient.FetchSubscription(context.Background(), subURL)
				subscriptionMu.Lock()
				defer subscriptionMu.Unlock()
				st, _ := store.GetSettings()
				if st.SubscriptionURL != subURL || subscriptionRevision != 0 {
					return
				}
				if err != nil {
					log.Printf("[БОБР] Фоновая синхронизация подписки: %v", err)
					var srvErr *subscription.ServerError
					if errors.As(err, &srvErr) {
						switch srvErr.Code {
						case subscription.CodeAccountBlocked:
							handleSubscriptionStateChange(&st, "blocked", srvErr, nil)
						case subscription.CodeSubExpired:
							handleSubscriptionStateChange(&st, "expired", srvErr, nil)
						case subscription.CodeTokenRevoked:
							handleSubscriptionStateChange(&st, "revoked", srvErr, nil)
						case subscription.CodeRateLimited:
							handleSubscriptionStateChange(&st, "ratelimit", srvErr, nil)
						}
					}
					return
				}

				if info.Status == subscription.StatusBlocked || info.Status == subscription.StatusBanned {
					handleSubscriptionStateChange(&st, "blocked", nil, info)
					return
				}
				if info.Status == subscription.StatusExpired || info.IsExpired {
					handleSubscriptionStateChange(&st, "expired", nil, info)
					return
				}

				if !handleSubscriptionStateChange(&st, "active", nil, info) {
					return
				}

				if !info.ExpiresAt.IsZero() && info.ExpiresAt.Year() > 1 {
					diffDays := calculateDaysLeft(info.ExpiresAt)

					if diffDays < 0 {
						handleSubscriptionStateChange(&st, "expired", nil, info)
					} else if diffDays <= 3 {
						msg := fmt.Sprintf("Срок действия подписки истекает (осталось %d %s). Пожалуйста, продлите доступ.", diffDays, daysDeclension(diffDays))
						if diffDays == 0 {
							msg = "Срок действия подписки истекает сегодня. Пожалуйста, продлите доступ."
						}
						ui.Emit("subscriptionExpiringNotification", map[string]interface{}{
							"expires_at":  info.ExpiresAt.Format("02.01.2006"),
							"days_left":   diffDays,
							"message":     msg,
							"cabinet_url": info.CabinetURL,
						})
					}
				}
				ui.Log(fmt.Sprintf("Фоновая синхронизация подписки завершена: профилей %d", len(info.Profiles)), "БОБР")
			}(settings.SubscriptionURL)
		}

		if settings.AutoConnect && settings.ActiveProfileID != "" {
			for _, p := range profiles {
				if p.ID == settings.ActiveProfileID {
					go func(prof config.Profile) {
						defer crash.Recover("AutoConnect")
						time.Sleep(800 * time.Millisecond)
						startProfileTunnel(prof, false)
					}(p)
					break
				}
			}
		}

		if !acquired {
			procs, _ := singleinstance.FindOtherProcesses()
			pid := 0
			mode := "Другой процесс BobrDobr"
			if len(procs) > 0 {
				pid = procs[0].PID
				if procs[0].IsInstalled {
					mode = "Установленная версия"
				} else {
					mode = "Портативная версия"
				}
			}
			ui.Emit("instanceConflict", map[string]interface{}{
				"pid":  pid,
				"mode": mode,
			})
		}
		emitBypassStatus()
		// Non-blocking background network probe when idle in Auto mode.
		go func() {
			defer crash.Recover("Startup network probe")
			time.Sleep(1800 * time.Millisecond)
			runNetworkProbe("precheck", true)
		}()
	})

	ui.On("toggleTunnel", func(payload json.RawMessage) {
		tunnelMu.Lock()
		running := isRunning
		tunnelMu.Unlock()

		if running {
			stopCurrentTunnel()
		} else {
			settings, _ := store.GetSettings()
			profiles, _ := store.ListProfiles()
			var targetProfile *config.Profile
			for _, p := range profiles {
				if p.ID == settings.ActiveProfileID {
					targetProfile = &p
					break
				}
			}
			if targetProfile == nil && len(profiles) > 0 {
				targetProfile = &profiles[0]
			}
			if targetProfile != nil {
				if allowed, blockReason := canConnectProfile(*targetProfile, settings.SubscriptionStatus, settings.SubscriptionExpiresAt, time.Now()); !allowed {
					ui.Log(blockReason, "ОШИБКА")
					ui.Emit("toastError", map[string]interface{}{
						"message": blockReason,
					})
					if systemTray != nil && settings.Notifications {
						systemTray.ShowNotification("БобрДобр VPN - Подключение заблокировано", blockReason)
					}
					ui.Emit("stateChange", map[string]interface{}{
						"status":  "disconnected",
						"message": blockReason,
					})
					return
				}
				startProfileTunnel(*targetProfile, false)
			} else {
				ui.Log("Нет активного профиля для подключения. Выберите профиль из списка.", "ВНИМАНИЕ")
			}
		}
	})

	ui.On("connectProfile", func(payload json.RawMessage) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(payload, &req); err == nil && req.ID != "" {
			tunnelMu.Lock()
			running := isRunning || amneziaSup.IsRunning() || openconnectSup.IsRunning()
			currentID := activeProfileID
			tunnelMu.Unlock()

			if running && currentID == req.ID {
				stopCurrentTunnel()
				return
			}

			p, err := store.GetProfile(req.ID)
			if err == nil {
				settings, _ := store.GetSettings()
				if p.Protocol != config.ProtocolOpenConnect && settings.BypassEnabled() {
					profiles, _ := store.ListProfiles()
					if hasActiveSubscription(settings, profiles) {
						ui.Emit("toastError", map[string]interface{}{"message": "В режиме обхода доступны только подключения OpenConnect"})
						return
					}
				}
				if allowed, blockReason := canConnectProfile(p, settings.SubscriptionStatus, settings.SubscriptionExpiresAt, time.Now()); !allowed {
					ui.Log(blockReason, "ОШИБКА")
					ui.Emit("toastError", map[string]interface{}{
						"message": blockReason,
					})
					if systemTray != nil && settings.Notifications {
						systemTray.ShowNotification("БобрДобр VPN - Подключение заблокировано", blockReason)
					}
					ui.Emit("stateChange", map[string]interface{}{
						"status":    "disconnected",
						"message":   blockReason,
						"profileId": req.ID,
					})
					return
				}
				startProfileTunnel(p, true)
			}
		}
	})

	ui.On("getBypassStatus", func(payload json.RawMessage) {
		emitBypassStatus()
	})

	ui.On("checkNetworkBypass", func(payload json.RawMessage) {
		runNetworkProbe("manual", true)
	})

	saveBypassMode := func(st config.Settings, enabled bool) {
		st.SetBannerBypass(enabled)
		if err := store.SaveSettings(st); err != nil {
			ui.Emit("toastError", map[string]interface{}{"message": "Не удалось сохранить режим обхода"})
			return
		}
		ui.Emit("settingsLoaded", st)
		emitBypassStatus()
		if !enabled && st.BypassMode == config.BypassModeAuto {
			runNetworkProbe("bypass_disabled", true)
		}
	}
	ui.On("disableBypass", func(payload json.RawMessage) {
		st, err := store.GetSettings()
		if err != nil {
			ui.Emit("toastError", map[string]interface{}{"message": "Не удалось прочитать настройки"})
			return
		}
		saveBypassMode(st, false)
	})
	ui.On("enableBypass", func(payload json.RawMessage) {
		st, _ := store.GetSettings()
		profiles, _ := store.ListProfiles()
		if !hasActiveSubscription(st, profiles) {
			ui.Emit("toastError", map[string]interface{}{"message": "Режим обхода ограничений доступен только при активной подписке"})
			return
		}
		if findPreferredOCProfile(profiles, st.ActiveProfileID) == nil {
			ui.Emit("toastError", map[string]interface{}{"message": "Не найден профиль OpenConnect для резервного канала"})
			return
		}
		if _, _, _, _, ok := resolveBypassCreds(); !ok {
			ui.Emit("toastError", map[string]interface{}{"message": "Резервный канал не настроен для этой подписки"})
			return
		}
		if st.BypassMode == config.BypassModeAuto {
			saveBypassMode(st, true)
		}
	})

	ui.On("selectProfile", func(payload json.RawMessage) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(payload, &req); err == nil && req.ID != "" {
			tunnelMu.Lock()
			running := isRunning || amneziaSup.IsRunning() || openconnectSup.IsRunning()
			tunnelMu.Unlock()
			if !running {
				settings, _ := store.GetSettings()
				settings.ActiveProfileID = req.ID
				_ = store.SaveSettings(settings)
			}
			profiles, _ := store.ListProfiles()
			settings, _ := store.GetSettings()
			ui.Emit("profilesUpdated", map[string]interface{}{
				"profiles":        profiles,
				"activeProfileId": settings.ActiveProfileID,
			})
		}
	})

	ui.On("deleteProfile", func(payload json.RawMessage) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(payload, &req); err == nil && req.ID != "" {
			tunnelMu.Lock()
			running := isRunning || amneziaSup.IsRunning() || openconnectSup.IsRunning()
			currentID := activeProfileID
			tunnelMu.Unlock()

			settings, _ := store.GetSettings()
			if running && (currentID == req.ID || settings.ActiveProfileID == req.ID) {
				ui.Log(fmt.Sprintf("Удаляемый профиль '%s' активен — принудительный разрыв VPN-соединения...", req.ID), "БОБР")
				if stopCurrentTunnel != nil {
					stopCurrentTunnel()
				}
			}

			_ = store.DeleteProfile(req.ID)
			updatedSettings, _ := store.GetSettings()
			profiles, _ := store.ListProfiles()
			ui.Emit("profilesUpdated", map[string]interface{}{
				"profiles":        profiles,
				"activeProfileId": updatedSettings.ActiveProfileID,
			})
			ui.Log("Профиль удалён", "БОБР")
		}
	})

	ui.On("checkSubscriptionStatus", func(payload json.RawMessage) {
		var req struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(payload, &req); err != nil || strings.TrimSpace(req.URL) == "" {
			ui.Emit("subscriptionStatusResult", map[string]interface{}{
				"success": false,
				"error":   "URL подписки не указан",
			})
			return
		}

		go func() {
			defer crash.Recover("checkSubscriptionStatus")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			ui.Log("Проверка статуса подписки...", "БОБР")
			subClient := subscription.NewClient(subscription.WithTimeout(10 * time.Second))
			info, err := subClient.FetchSubscription(ctx, req.URL)
			if err != nil {
				var srvErr *subscription.ServerError
				if errors.As(err, &srvErr) {
					switch srvErr.Code {
					case subscription.CodeAccountBlocked:
						ui.Emit("subscriptionStatusResult", map[string]interface{}{
							"success": false,
							"error":   "Аккаунт заблокирован администратором",
							"status":  "blocked",
						})
						return
					case subscription.CodeSubExpired:
						ui.Emit("subscriptionStatusResult", map[string]interface{}{
							"success": false,
							"error":   "Срок действия подписки истёк",
							"status":  "expired",
						})
						return
					case subscription.CodeTokenRevoked:
						ui.Emit("subscriptionStatusResult", map[string]interface{}{
							"success": false,
							"error":   "Токен недействителен или отозван (401)",
							"status":  "revoked",
						})
						return
					case subscription.CodeRateLimited:
						ui.Emit("subscriptionStatusResult", map[string]interface{}{
							"success": false,
							"error":   "Слишком много запросов (429). Подождите немного",
							"status":  "ratelimit",
						})
						return
					default:
						ui.Emit("subscriptionStatusResult", map[string]interface{}{
							"success": false,
							"error":   srvErr.Message,
						})
						return
					}
				}
				ui.Emit("subscriptionStatusResult", map[string]interface{}{
					"success": false,
					"error":   err.Error(),
				})
				return
			}

			if info.Status == subscription.StatusBlocked || info.Status == subscription.StatusBanned {
				ui.Emit("subscriptionStatusResult", map[string]interface{}{
					"success": false,
					"error":   "Аккаунт заблокирован администратором",
					"status":  "blocked",
				})
				return
			}
			if info.Status == subscription.StatusExpired || info.IsExpired {
				ui.Emit("subscriptionStatusResult", map[string]interface{}{
					"success": false,
					"error":   "Срок действия подписки истёк",
					"status":  "expired",
				})
				return
			}

			ui.Emit("subscriptionStatusResult", map[string]interface{}{
				"success":       true,
				"profilesCount": len(info.Profiles),
				"server":        info.ServerHost,
				"username":      info.Username,
				"expires_at":    info.ExpiresAt.Format("02.01.2006"),
				"status":        "active",
			})
		}()
	})

	ui.On("syncSubscription", func(payload json.RawMessage) {
		var req struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(payload, &req); err == nil && req.URL != "" {
			ui.Log("Синхронизация подписки...", "БОБР")
			subscriptionMu.Lock()
			subscriptionRevision++
			revision := subscriptionRevision
			subscriptionMu.Unlock()
			subClient := subscription.NewClient()
			info, err := subClient.FetchSubscription(context.Background(), req.URL)
			subscriptionMu.Lock()
			defer subscriptionMu.Unlock()
			if revision != subscriptionRevision {
				return
			}
			st, _ := store.GetSettings()
			st.SubscriptionURL = req.URL

			if err != nil {
				ui.Log(fmt.Sprintf("Ошибка обновления подписки: %v", err), "ПРОТЕЧКА")
				var srvErr *subscription.ServerError
				if errors.As(err, &srvErr) {
					switch srvErr.Code {
					case subscription.CodeAccountBlocked:
						handleSubscriptionStateChange(&st, "blocked", srvErr, nil)
					case subscription.CodeSubExpired:
						handleSubscriptionStateChange(&st, "expired", srvErr, nil)
					case subscription.CodeTokenRevoked:
						handleSubscriptionStateChange(&st, "revoked", srvErr, nil)
					case subscription.CodeRateLimited:
						handleSubscriptionStateChange(&st, "ratelimit", srvErr, nil)
					default:
						ui.Emit("toastError", map[string]interface{}{"message": srvErr.Message})
					}
				} else {
					ui.Emit("toastError", map[string]interface{}{"message": err.Error()})
				}
				return
			}

			if info.Status == subscription.StatusBlocked || info.Status == subscription.StatusBanned {
				handleSubscriptionStateChange(&st, "blocked", nil, info)
				return
			}
			if info.Status == subscription.StatusExpired || info.IsExpired {
				handleSubscriptionStateChange(&st, "expired", nil, info)
				return
			}

			if !handleSubscriptionStateChange(&st, "active", nil, info) {
				return
			}
			ui.Log(fmt.Sprintf("Подписка обновлена: загружено %d профилей", len(info.Profiles)), "ПЛОТИНА")
		}
	})

	ui.On("deleteSubscription", func(payload json.RawMessage) {
		subscriptionMu.Lock()
		defer subscriptionMu.Unlock()
		subscriptionRevision++
		ui.Log("Удаление подписки и связанных подключений...", "БОБР")
		profiles, _ := store.ListProfiles()

		tunnelMu.Lock()
		running := isRunning || amneziaSup.IsRunning() || openconnectSup.IsRunning()
		activeID := activeProfileID
		tunnelMu.Unlock()

		settings, _ := store.GetSettings()
		shouldDisconnect := false

		for _, p := range profiles {
			if p.IsSubscription || p.SubID != "" {
				if running && (p.ID == activeID || p.ID == settings.ActiveProfileID) {
					shouldDisconnect = true
				}
			}
		}

		if shouldDisconnect {
			ui.Log("Активное подключение принадлежало удалённой подписке — принудительный разрыв VPN...", "БОБР")
			if stopCurrentTunnel != nil {
				stopCurrentTunnel()
			}
		}

		if err := store.DeleteSubscription(); err != nil {
			ui.Log("Не удалось удалить подписку: "+err.Error(), "ОШИБКА")
			return
		}

		updatedProfiles, _ := store.ListProfiles()
		updatedSettings, _ := store.GetSettings()
		ui.Emit("profilesUpdated", map[string]interface{}{
			"profiles":        updatedProfiles,
			"activeProfileId": updatedSettings.ActiveProfileID,
		})
		ui.Emit("subscriptionUpdated", map[string]interface{}{
			"subscription": map[string]interface{}{
				"url":        "",
				"username":   "Не указан",
				"server":     "Не указан",
				"expires_at": "Бессрочно",
				"last_sync":  "Не проводилась",
			},
		})
		emitBypassStatus()
		ui.Log("Подписка удалена. Ручные подключения сохранены.", "БОБР")
	})

	ui.On("saveProfile", func(payload json.RawMessage) {
		var p config.Profile
		if err := json.Unmarshal(payload, &p); err == nil {
			if p.ID == "" {
				p.ID = fmt.Sprintf("prof-%d", time.Now().UnixNano())
			}
			if p.Protocol == "amneziawg" && p.AmneziaConfig != nil && p.AmneziaConfig.ConfigContent != "" {
				if parsedCfg, sHost, sPort, err := subscription.ParseAmneziaWGConfigText(p.AmneziaConfig.ConfigContent); err == nil {
					p.AmneziaConfig.Address = parsedCfg.Address
					p.AmneziaConfig.DNS = parsedCfg.DNS
					p.AmneziaConfig.PrivateKey = parsedCfg.PrivateKey
					p.AmneziaConfig.PublicKey = parsedCfg.PublicKey
					p.AmneziaConfig.PresharedKey = parsedCfg.PresharedKey
					p.AmneziaConfig.Endpoint = parsedCfg.Endpoint
					p.AmneziaConfig.AllowedIPs = parsedCfg.AllowedIPs
					p.AmneziaConfig.Jc = parsedCfg.Jc
					p.AmneziaConfig.Jmin = parsedCfg.Jmin
					p.AmneziaConfig.Jmax = parsedCfg.Jmax
					p.AmneziaConfig.S1 = parsedCfg.S1
					p.AmneziaConfig.S2 = parsedCfg.S2
					p.AmneziaConfig.H1 = parsedCfg.H1
					p.AmneziaConfig.H2 = parsedCfg.H2
					p.AmneziaConfig.H3 = parsedCfg.H3
					p.AmneziaConfig.H4 = parsedCfg.H4
					if p.Server == "" || p.Server == "custom" {
						p.Server = sHost
					}
					if p.Port == 0 || p.Port == 443 {
						p.Port = sPort
					}
					p.Address = parsedCfg.Address
				}
				p.RawConfig = p.AmneziaConfig.ConfigContent
			}
			_ = store.SaveProfile(p)
			updatedProfiles, _ := store.ListProfiles()
			settings, _ := store.GetSettings()
			ui.Emit("profilesUpdated", map[string]interface{}{
				"profiles":        updatedProfiles,
				"activeProfileId": settings.ActiveProfileID,
			})
			ui.Log(fmt.Sprintf("Профиль '%s' сохранён", p.Name), "БОБР")

			tunnelMu.Lock()
			isThisActive := isRunning && activeProfileID == p.ID
			tunnelMu.Unlock()

			if isThisActive {
				ui.Log(fmt.Sprintf("Профиль '%s' активен: перезапуск для применения новых параметров...", p.Name), "БОБР")
				startProfileTunnel(p, false)
			}
		}
	})

	ui.On("getProfile", func(payload json.RawMessage) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(payload, &req); err == nil && req.ID != "" {
			if p, err := store.GetProfile(req.ID); err == nil {
				ui.Emit("profileDetails", p)
			}
		}
	})

	ui.On("parseConf", func(payload json.RawMessage) {
		var req struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(payload, &req); err == nil && req.Content != "" {
			if cfg, host, port, err := subscription.ParseAmneziaWGConfigText(req.Content); err == nil {
				ui.Emit("confParsed", map[string]interface{}{
					"valid":    true,
					"host":     host,
					"port":     port,
					"address":  cfg.Address,
					"dns":      cfg.DNS,
					"endpoint": cfg.Endpoint,
					"jc":       cfg.Jc,
					"jmin":     cfg.Jmin,
					"jmax":     cfg.Jmax,
					"s1":       cfg.S1,
					"s2":       cfg.S2,
					"h1":       cfg.H1,
					"h2":       cfg.H2,
					"h3":       cfg.H3,
					"h4":       cfg.H4,
				})
			} else {
				ui.Emit("confParsed", map[string]interface{}{
					"valid": false,
					"error": err.Error(),
				})
			}
		}
	})

	ui.On("openCabinet", func(payload json.RawMessage) {
		var req struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(payload, &req)

		targetURL := req.URL
		if targetURL == "" {
			settings, _ := store.GetSettings()
			if settings.SubscriptionURL != "" {
				targetURL = subscription.ExtractCabinetURL(nil, settings.SubscriptionURL)
			} else {
				targetURL = "https://example.com/cloud"
			}
		}
		if runtime.GOOS == "windows" && validBrowserURL(targetURL) {
			_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start()
		}
	})

	ui.On("openUrl", func(payload json.RawMessage) {
		var req struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(payload, &req)
		if validBrowserURL(req.URL) && runtime.GOOS == "windows" {
			_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", req.URL).Start()
		}
	})

	ui.On("instanceAction", func(payload json.RawMessage) {
		var req struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(payload, &req)
		if req.Action == "kill_other" {
			ui.Log("Завершение конфликтующих процессов BobrDobr...", "БОБР")
			_ = singleinstance.TerminateOtherBobrDobrProcesses()
			time.Sleep(500 * time.Millisecond)
			_, _ = instance.TryAcquire()
		}
	})

	ui.On("minimize", func(payload json.RawMessage) {
		ui.Hide()
	})

	ui.On("hideToTray", func(payload json.RawMessage) {
		settings, _ := store.GetSettings()
		if !settings.SilentTray && systemTray != nil {
			systemTray.ShowActionNotification(
				"БобрДобр VPN",
				"Приложение свернуто в системный трей и продолжает работать в фоновом режиме.",
				"🔇 Больше не показывать",
				"bobrdobr://action/silent-tray",
			)
		}
		ui.Hide()
	})

	ui.On("showWindow", func(payload json.RawMessage) {
		ui.Show()
	})

	// Intercept native Windows (X) close button on title bar
	ui.SetOnClose(func() bool {
		settings, _ := store.GetSettings()
		if settings.CloseAction == "exit" {
			stopCurrentTunnel()
			if systemTray != nil {
				systemTray.Destroy()
			}
			_ = instance.Release()
			return false // allow window to close and app to terminate
		}
		// Default: hide to system tray, keeping VPN connection active
		if !settings.SilentTray && systemTray != nil {
			systemTray.ShowActionNotification(
				"БобрДобр VPN",
				"Приложение свернуто в системный трей и продолжает работать в фоновом режиме.",
				"🔇 Больше не показывать",
				"bobrdobr://action/silent-tray",
			)
		}
		return true // intercepted, hide to tray
	})

	ui.On("close", func(payload json.RawMessage) {
		settings, _ := store.GetSettings()
		if settings.CloseAction == "exit" {
			stopCurrentTunnel()
			if systemTray != nil {
				systemTray.Destroy()
			}
			ui.Close()
			_ = instance.Release()
			os.Exit(0)
		} else {
			if !settings.SilentTray && systemTray != nil {
				systemTray.ShowActionNotification(
					"БобрДобр VPN",
					"Приложение свернуто в системный трей и продолжает работать в фоновом режиме.",
					"🔇 Больше не показывать",
					"bobrdobr://action/silent-tray",
				)
			}
			ui.Hide()
		}
	})

	ui.On("quitApp", func(payload json.RawMessage) {
		stopCurrentTunnel()
		if systemTray != nil {
			systemTray.Destroy()
		}
		ui.Close()
		_ = instance.Release()
		os.Exit(0)
	})

	ui.On("copyToClipboard", func(payload json.RawMessage) {
		var req struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(payload, &req); err == nil && req.Text != "" {
			_ = gui.SetClipboardText(req.Text)
		}
	})

	ui.On("getSettings", func(payload json.RawMessage) {
		settings, _ := store.GetSettings()
		ui.Emit("settingsLoaded", settings)
	})

	ui.On("saveSettings", func(payload json.RawMessage) {
		var newSettings config.Settings
		if err := json.Unmarshal(payload, &newSettings); err == nil {
			cur, _ := store.GetSettings()
			cur.AutoStart = newSettings.AutoStart
			cur.CloseAction = newSettings.CloseAction
			cur.SilentTray = newSettings.SilentTray
			cur.AutoConnect = newSettings.AutoConnect
			cur.Notifications = newSettings.Notifications
			cur.CheckUpdates = newSettings.CheckUpdates
			if newSettings.BypassMode != "" {
				cur.BypassMode = config.NormalizeBypassMode(newSettings.BypassMode)
				if cur.BypassMode != config.BypassModeAuto {
					cur.AutoBypassEnabled = false
				}
			}
			_ = store.SaveSettings(cur)
			if errAutoStart := gui.SetAutoStart(cur.AutoStart); errAutoStart != nil {
				log.Printf("[БОБР] Ошибка установки автозапуска (%v): %v", cur.AutoStart, errAutoStart)
			} else {
				log.Printf("[БОБР] Автозапуск Windows синхронизирован (включен: %v)", cur.AutoStart)
			}
			ui.Log("Настройки программы успешно обновлены", "БОБР")
			ui.Emit("settingsLoaded", cur)
			emitBypassStatus()
			if cur.BypassMode == config.BypassModeAuto {
				runNetworkProbe("precheck", true)
			}
		}
	})

	ui.On("openAppDataDir", func(payload json.RawMessage) {
		if runtime.GOOS == "windows" {
			_ = exec.Command("explorer.exe", appDir).Start()
		}
	})

	ui.On("openLogDir", func(payload json.RawMessage) {
		if runtime.GOOS == "windows" {
			logDir := filepath.Join(appDir, "log")
			_ = exec.Command("explorer.exe", logDir).Start()
		}
	})

	ui.On("getBypassExceptions", func(payload json.RawMessage) {
		appData := os.Getenv("APPDATA")
		if appData == "" {
			home, _ := os.UserHomeDir()
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		bypassFile := filepath.Join(appData, "BobrDobr", "bypass.txt")
		entries, _ := vpn.ParseBypassExceptionsFile(bypassFile)
		active := routeMgr.GetActiveRoutes()
		ui.Emit("bypassExceptionsLoaded", map[string]interface{}{
			"fileEntries":  entries,
			"activeRoutes": active,
			"gateway":      routeMgr.CachedGateway(),
		})
	})

	ui.On("saveBypassExceptions", func(payload json.RawMessage) {
		var req struct {
			Content string   `json:"content"`
			Entries []string `json:"entries"`
		}
		if err := json.Unmarshal(payload, &req); err == nil {
			appData := os.Getenv("APPDATA")
			if appData == "" {
				home, _ := os.UserHomeDir()
				appData = filepath.Join(home, "AppData", "Roaming")
			}
			bypassDir := filepath.Join(appData, "BobrDobr")
			_ = os.MkdirAll(bypassDir, 0755)
			bypassFile := filepath.Join(bypassDir, "bypass.txt")

			textToSave := req.Content
			if textToSave == "" && len(req.Entries) > 0 {
				textToSave = strings.Join(req.Entries, "\r\n") + "\r\n"
			}
			_ = os.WriteFile(bypassFile, []byte(textToSave), 0644)
			ui.Log("Файл исключений обхода сохранен: %APPDATA%\\BobrDobr\\bypass.txt", "МАРШРУТЫ")
		}
	})

	currentAppVersion := "1.4.4"

	ui.On("checkUpdate", func(payload json.RawMessage) {
		ui.Log("Проверка обновлений на сервере...", "БОБР")
		go func() {
			defer crash.Recover("checkUpdate")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			rel, hasUpdate, err := updater.CheckUpdate(ctx, "", currentAppVersion)
			if err != nil {
				ui.Log(fmt.Sprintf("Ошибка проверки обновлений: %v", err), "ПРОТЕЧКА")
				ui.Emit("updateCheckResult", map[string]interface{}{
					"has_update": false,
					"error":      err.Error(),
				})
				return
			}
			if hasUpdate && rel != nil {
				ui.Log(fmt.Sprintf("Доступно обновление: %s (%s)", rel.Version, rel.Title), "ПЛОТИНА")
				ui.Emit("updateAvailable", rel)
			} else {
				ui.Log(fmt.Sprintf("Установлена актуальная версия BobrDobr VPN (v%s)", currentAppVersion), "БОБР")
				ui.Emit("updateCheckResult", map[string]interface{}{
					"has_update": false,
					"latest":     currentAppVersion,
				})
			}
		}()
	})

	var updateMu sync.Mutex
	ui.On("downloadUpdate", func(_ json.RawMessage) {
		if !updateMu.TryLock() {
			return
		}
		ui.Log("Загрузка пакета обновления...", "БОБР")

		go func() {
			defer crash.Recover("downloadUpdate")
			defer updateMu.Unlock()
			ctx := context.Background()
			release, newer, err := updater.CheckUpdate(ctx, "", currentAppVersion)
			if err != nil || !newer || release == nil || release.DownloadURL == "" {
				ui.Log("Не найден URL для скачивания обновления", "ПРОТЕЧКА")
				ui.Emit("downloadError", map[string]string{"error": "Не найден URL для скачивания обновления"})
				return
			}

			ui.Emit("downloadProgress", map[string]int{"percent": 0})
			installerPath, err := updater.DownloadInstaller(ctx, release, func(percent int) {
				ui.Emit("downloadProgress", map[string]int{"percent": percent})
			})
			if err != nil {
				ui.Log(fmt.Sprintf("Ошибка загрузки обновления: %v", err), "ПРОТЕЧКА")
				ui.Emit("downloadError", map[string]string{"error": err.Error()})
				return
			}

			ui.Log(fmt.Sprintf("Обновление загружено: %s. Запуск установщика...", installerPath), "ПЛОТИНА")
			time.Sleep(500 * time.Millisecond)

			if err := updater.LaunchInstallerAndExit(installerPath, release, false); err != nil {
				ui.Log(fmt.Sprintf("Ошибка запуска установщика: %v", err), "ПРОТЕЧКА")
				ui.Emit("downloadError", map[string]string{"error": err.Error()})
				return
			}
			stopCurrentTunnel()
			if systemTray != nil {
				systemTray.Destroy()
			}
			_ = instance.Release()
			ui.Close()
			os.Exit(0)
		}()
	})

	// Background silent check for updates on startup
	go func() {
		defer crash.Recover("Startup checkUpdate")
		time.Sleep(3500 * time.Millisecond)
		if s, err := store.GetSettings(); err == nil && !s.CheckUpdates {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		rel, hasUpdate, err := updater.CheckUpdate(ctx, "", currentAppVersion)
		if err == nil && hasUpdate && rel != nil {
			ui.Log(fmt.Sprintf("Обнаружено обновление v%s", rel.Version), "ПЛОТИНА")
			ui.Emit("updateAvailable", rel)
		}
	}()

	// Run GUI loop
	if err := ui.Run(); err != nil {
		log.Printf("[ОШИБКА] Сбой GUI: %v", err)
	}
}
