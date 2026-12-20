package utils

import "testing"

func TestIPv4Routes(t *testing.T) {
	for _, route := range []string{"192.0.2.0/24", "192.0.2.0/255.255.255.0", "0.0.0.0/0.0.0.0"} {
		if _, err := IPv4Prefix(route); err != nil {
			t.Fatal(route, err)
		}
	}
	for _, route := range []string{"", "192.0.2.1", "192.0.2.0/255.0.255.0"} {
		if _, err := IPv4Prefix(route); err == nil {
			t.Fatal("invalid prefix accepted")
		}
	}
	for name, want := range map[string]bool{"example.org": true, "WWW.Example.Org.": true, "notexample.org": false} {
		if InArrayGeneric([]string{"example.org"}, name) != want {
			t.Fatal(name)
		}
	}
}
