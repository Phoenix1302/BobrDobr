package vpnc

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Test the actual socket option without dialing, adding routes or creating an adapter.
func TestBindWSSocket(t *testing.T) {
	if err := GetLocalInterface(); err != nil {
		t.Skip("no active physical gateway")
	}
	fd, err := windows.Socket(windows.AF_INET, windows.SOCK_STREAM, windows.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.Closesocket(fd)
	if !BindWSSocket(int(fd)) {
		t.Fatal("failed to bind WSS to physical adapter")
	}
	idx, err := windows.GetsockoptInt(fd, windows.IPPROTO_IP, 31)
	// Winsock returns the index in host order, unlike setsockopt.
	if err != nil || uint32(idx) != physicalIndex {
		t.Fatalf("unexpected bound interface: %v", err)
	}
}
