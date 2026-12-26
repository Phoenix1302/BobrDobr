package netadapter

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestAdaptersDisconnected(t *testing.T) {
	adapter := func(name string, kind, status uint32) windows.IpAdapterAddresses {
		n, err := windows.UTF16PtrFromString(name)
		if err != nil {
			t.Fatal(err)
		}
		return windows.IpAdapterAddresses{FriendlyName: n, IfType: kind, OperStatus: status}
	}
	const up = windows.IfOperStatusUp
	lo := adapter("loopback", windows.IF_TYPE_SOFTWARE_LOOPBACK, up)
	wifi := adapter("Wi-Fi", windows.IF_TYPE_IEEE80211, windows.IfOperStatusDown)
	vpn := adapter("bobr0", 53, up)
	wsl := adapter("vEthernet (WSL)", windows.IF_TYPE_ETHERNET_CSMACD, up)
	wsl.Description, _ = windows.UTF16PtrFromString("Hyper-V Virtual Ethernet Adapter")
	wslWithGateway := wsl
	wslWithGateway.FirstGatewayAddress = &windows.IpAdapterGatewayAddress{}
	externalSwitch := wsl
	externalSwitch.FriendlyName, _ = windows.UTF16PtrFromString("vEthernet (External)")
	for _, tc := range []struct {
		name string
		rows []windows.IpAdapterAddresses
		want bool
	}{
		{"empty snapshot is inconclusive", nil, false},
		{"offline", []windows.IpAdapterAddresses{lo, wifi, vpn}, true},
		{"cable unplugged with WSL still up", []windows.IpAdapterAddresses{adapter("Ethernet", 6, windows.IfOperStatusDown), wifi, lo, vpn, wsl}, true},
		{"cable restored with WSL still up", []windows.IpAdapterAddresses{adapter("Ethernet", 6, up), wsl}, false},
		{"routed WSL", []windows.IpAdapterAddresses{wslWithGateway}, false},
		{"Hyper-V external LAN without a gateway", []windows.IpAdapterAddresses{externalSwitch}, false},
		{"legacy tunnel", []windows.IpAdapterAddresses{adapter("AWG2", 53, up)}, true},
		{"local network without gateway", []windows.IpAdapterAddresses{vpn, adapter("LAN", 6, up)}, false},
		{"renamed physical NIC", []windows.IpAdapterAddresses{adapter("bobr0", 6, up)}, false},
		{"VM uplink", []windows.IpAdapterAddresses{adapter("virtual", 6, up)}, false},
		{"ambiguous state", []windows.IpAdapterAddresses{adapter("WWAN", 243, windows.IfOperStatusDormant)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var first *windows.IpAdapterAddresses
			for i := range tc.rows {
				tc.rows[i].Next = first
				first = &tc.rows[i]
			}
			if got := adaptersDisconnected(first); got != tc.want {
				t.Errorf("disconnected = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestWindowsNetworkSnapshot(t *testing.T) {
	disconnected, err := NetworkDisconnected()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("local snapshot: disconnected=%v", disconnected)
}
