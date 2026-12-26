package netadapter

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// NetworkDisconnected reports only confirmed link loss. A default gateway or
// a successful internet probe is not required to reach a local VPN endpoint.
func NetworkDisconnected() (bool, error) {
	size := uint32(15_000) // Microsoft's recommended initial buffer size
	const flags = windows.GAA_FLAG_INCLUDE_GATEWAYS | windows.GAA_FLAG_SKIP_UNICAST | windows.GAA_FLAG_SKIP_ANYCAST | windows.GAA_FLAG_SKIP_MULTICAST | windows.GAA_FLAG_SKIP_DNS_SERVER
	for {
		buf := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, first, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW && size > uint32(len(buf)) {
			continue
		}
		if err != nil {
			return false, err
		}
		return size != 0 && adaptersDisconnected(first), nil
	}
}

func adaptersDisconnected(first *windows.IpAdapterAddresses) bool {
	for a := first; a != nil; a = a.Next {
		if a.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		switch a.OperStatus {
		case windows.IfOperStatusDown, windows.IfOperStatusNotPresent, windows.IfOperStatusLowerLayerDown:
			continue
		}
		// Wintun reports IF_TYPE_PROP_VIRTUAL (53). A physical adapter can
		// have any user-assigned alias, including "bobr0".
		name := strings.ToLower(windows.UTF16PtrToString(a.FriendlyName))
		// WSL's host-side NAT switch stays Up when the cable is unplugged.
		// Don't discard other Hyper-V switches (an external vSwitch can be
		// the host's only uplink), or even a WSL switch with its own gateway.
		if a.IfType == windows.IF_TYPE_ETHERNET_CSMACD && a.FirstGatewayAddress == nil &&
			(name == "vethernet (wsl)" || name == "vethernet (wsl (hyper-v firewall))" || name == "vethernet (default switch)") &&
			strings.HasPrefix(strings.ToLower(windows.UTF16PtrToString(a.Description)), "hyper-v virtual ethernet adapter") {
			continue
		}
		prefix := strings.TrimRight(name, "0123456789")
		if (a.IfType == 53 || a.IfType == windows.IF_TYPE_TUNNEL) && prefix != name && (prefix == "bobr" || prefix == "awg") {
			continue
		}
		return false // Up, transitional, or unknown: allow the attempt.
	}
	return first != nil
}
