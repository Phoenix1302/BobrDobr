package vpnc

import (
	"errors"
	"fmt"
	"math/bits"
	"net"
	"net/netip"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"openconnect-worker/base"
	"openconnect-worker/session"
	"openconnect-worker/tun"
	"openconnect-worker/utils"
)

var (
	localInterface winipcfg.LUID
	physicalIndex  uint32
	iface          winipcfg.LUID
	nextHopVPN     netip.Addr
	nextHopGateway netip.Addr
	routeMu        sync.Mutex
	ownedRoutes    = make(map[netip.Prefix]struct{})
	closingRoutes  bool
)

// The worker owns one tunnel. Only remove routes we actually created, never
// pre-existing routes reported by Windows as already present.
func addPhysicalRoute(dst netip.Prefix) error {
	routeMu.Lock()
	defer routeMu.Unlock()
	if _, exists := ownedRoutes[dst]; exists || closingRoutes {
		return nil
	}
	if err := localInterface.AddRoute(dst, nextHopGateway, 5); err != nil {
		return err
	}
	ownedRoutes[dst] = struct{}{}
	return nil
}

func isAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS)
}

func ConfigInterface(cSess *session.ConnSession) error {
	prefixVPN, err := utils.IPv4Prefix(cSess.VPNAddress + "/" + cSess.VPNMask)
	if err != nil {
		return err
	}
	iface = winipcfg.LUID(tun.NativeTunDevice.LUID())
	mtu, err := tun.NativeTunDevice.MTU()
	if err != nil {
		return err
	}
	ipif, err := iface.IPInterface(windows.AF_INET)
	if err != nil {
		return err
	}
	ipif.NLMTU = uint32(mtu)
	if err := ipif.Set(); err != nil {
		return fmt.Errorf("set VPN MTU: %w", err)
	}

	// ip address
	if err := iface.FlushIPAddresses(windows.AF_UNSPEC); err != nil {
		return err
	}

	nextHopVPN = prefixVPN.Addr()
	err = iface.SetIPAddressesForFamily(windows.AF_INET, []netip.Prefix{prefixVPN})

	return err
}

func AddPhysicalHostRoutes(ips []string) {
	if localInterface == 0 {
		return
	}
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		if ip == "" || ip == "127.0.0.1" {
			continue
		}
		dst, err := netip.ParsePrefix(ip + "/32")
		if err != nil {
			continue
		}
		if err := addPhysicalRoute(dst); err != nil && !isAlreadyExistsError(err) {
			base.Warn("Local interface add host route warning:", dst, err)
		}
	}
}

func DeletePhysicalHostRoutes(ips []string) {
	if localInterface == 0 || !nextHopGateway.IsValid() {
		return
	}
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		if ip == "" || ip == "127.0.0.1" {
			continue
		}
		dst, err := netip.ParsePrefix(ip + "/32")
		if err != nil {
			continue
		}
		routeMu.Lock()
		if _, owned := ownedRoutes[dst]; owned {
			if err := localInterface.DeleteRoute(dst, nextHopGateway); err == nil {
				delete(ownedRoutes, dst)
			}
		}
		routeMu.Unlock()
	}
}

func SetRoutes(cSess *session.ConnSession) error {
	// routes
	if cSess.ServerAddress != "" && cSess.ServerAddress != "127.0.0.1" {
		dst, err := netip.ParsePrefix(cSess.ServerAddress + "/32")
		if err == nil {
			err = addPhysicalRoute(dst)
			if err != nil && !isAlreadyExistsError(err) {
				base.Warn("Local interface add server route warning:", err)
			}
		}
	}
	if len(cSess.ExtraExcludeIPs) > 0 {
		AddPhysicalHostRoutes(cSess.ExtraExcludeIPs)
	}

	// Windows 排除路由 metric 相对大小好像不起作用，但不影响效果
	if len(cSess.SplitInclude) == 0 {
		cSess.SplitInclude = append(cSess.SplitInclude, "0.0.0.0/0.0.0.0")
	}
	for _, ipMask := range cSess.SplitInclude {
		dst, err := utils.IPv4Prefix(ipMask)
		if err != nil {
			return fmt.Errorf("split include: %w", err)
		}
		err = iface.AddRoute(dst.Masked(), nextHopVPN, 6)
		if err != nil && !isAlreadyExistsError(err) {
			return fmt.Errorf("add VPN route %s: %w", dst, err)
		}
	}

	if len(cSess.SplitExclude) > 0 {
		for _, ipMask := range cSess.SplitExclude {
			dst, err := utils.IPv4Prefix(ipMask)
			if err != nil {
				return fmt.Errorf("split exclude: %w", err)
			}
			err = addPhysicalRoute(dst.Masked())
			if err != nil && !isAlreadyExistsError(err) {
				base.Warn("Add split exclude route warning:", dst, err)
			}
		}
	}

	// dns
	if len(cSess.DNS) > 0 {
		if err := setDNS(cSess); err != nil {
			return fmt.Errorf("configure VPN DNS: %w", err)
		}
	}
	base.Info("Routes configured successfully")
	return nil
}

func ResetRoutes() {
	var failures []error
	routeMu.Lock()
	closingRoutes = true
	for dst := range ownedRoutes {
		if err := localInterface.DeleteRoute(dst, nextHopGateway); err != nil {
			failures = append(failures, fmt.Errorf("remove VPN host route %s: %w", dst, err))
			continue
		}
		delete(ownedRoutes, dst)
	}
	routeMu.Unlock()
	for _, err := range failures {
		base.Warn(err)
	}
}

func DynamicAddIncludeRoutes(ips []string) {
	for _, ip := range ips {
		dst, _ := netip.ParsePrefix(ip + "/32")
		_ = iface.AddRoute(dst, nextHopVPN, 6)
	}
}

func DynamicAddExcludeRoutes(ips []string) {
	for _, ip := range ips {
		dst, _ := netip.ParsePrefix(ip + "/32")
		_ = addPhysicalRoute(dst)
	}
}

func GetLocalInterface() error {
	primaryInterface, err := physicalAdapter()
	if err != nil {
		return err
	}
	base.LocalInterface.Name = primaryInterface.FriendlyName()
	base.LocalInterface.Ip4 = primaryInterface.FirstUnicastAddress.Address.IP().String()
	base.LocalInterface.Gateway = primaryInterface.FirstGatewayAddress.Address.IP().String()
	nextHopGateway, err = netip.ParseAddr(base.LocalInterface.Gateway)
	if err != nil {
		return fmt.Errorf("invalid physical gateway: %w", err)
	}
	base.LocalInterface.Mac = net.HardwareAddr(primaryInterface.PhysicalAddress()).String()
	localInterface = primaryInterface.LUID
	physicalIndex = primaryInterface.IfIndex
	return nil
}

// IP_UNICAST_IF expects the IPv4 interface index in network byte order.
// Bind every socket as well as pinning /32s: Windows may replace a route
// between validating it and opening the socket.
func BindWSSocket(fd int) bool {
	const ipUnicastIF = 31
	return physicalIndex != 0 && windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipUnicastIF, int(bits.ReverseBytes32(physicalIndex))) == nil
}

// Do not mutate the route ownership tuple: teardown must still delete via
// the original LUID and gateway if Windows has since switched networks.
func CheckWSRoute(ip string) error {
	a, err := physicalAdapter()
	if err != nil {
		return err
	}
	if a.LUID != localInterface || a.IfIndex != physicalIndex || a.FirstGatewayAddress.Address.IP().String() != base.LocalInterface.Gateway || a.FirstUnicastAddress.Address.IP().String() != base.LocalInterface.Ip4 {
		return errors.New("physical gateway changed")
	}
	dst, err := netip.ParsePrefix(ip + "/32")
	if err != nil {
		return err
	}
	_, err = localInterface.Route(dst, nextHopGateway)
	return err
}

func physicalAdapter() (*winipcfg.IPAdapterAddresses, error) {
	ifcs, err := winipcfg.GetAdaptersAddresses(windows.AF_INET, winipcfg.GAAFlagIncludeGateways)
	if err != nil {
		return nil, err
	}

	var primaryInterface *winipcfg.IPAdapterAddresses
	var virtualPrimaryInterface *winipcfg.IPAdapterAddresses
	for _, ifc := range ifcs {
		if ifc.OperStatus != winipcfg.IfOperStatusUp {
			continue
		}
		// exclude Virtual Ethernet and Loopback Adapter
		// https://git.zx2c4.com/wireguard-windows/tree/tunnel/winipcfg/types.go?h=v0.5.3#n61
		if (ifc.IfType == 6 || ifc.IfType == 71) && ifc.FirstGatewayAddress != nil && ifc.FirstUnicastAddress != nil {
			if primaryInterface == nil || (ifc.Ipv4Metric < primaryInterface.Ipv4Metric) {
				if !strings.Contains(ifc.Description(), "Virtual") {
					primaryInterface = ifc
				} else if virtualPrimaryInterface == nil {
					virtualPrimaryInterface = ifc
				}
			}
		}
	}

	if primaryInterface == nil {
		if virtualPrimaryInterface != nil {
			primaryInterface = virtualPrimaryInterface
		} else {
			return nil, fmt.Errorf("unable to find a valid network interface")
		}
	}

	return primaryInterface, nil
}

func setDNS(cSess *session.ConnSession) error {

	if len(cSess.DynamicSplitIncludeDomains) > 0 {
		DynamicAddIncludeRoutes(cSess.DNS)
	}

	var servers []netip.Addr
	for _, dns := range cSess.DNS {
		addr, err := netip.ParseAddr(dns)
		if err != nil || !addr.Is4() {
			return fmt.Errorf("invalid IPv4 DNS address")
		}
		servers = append(servers, addr)
	}

	err := iface.SetDNS(windows.AF_INET, servers, []string{})
	return err
}
