package network

import (
	"strings"
	"testing"

	"github.com/lxc/incus/v7/internal/server/cluster/request"
)

func TestVTEPValidate(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]string
		ok     bool
	}{
		{"empty", map[string]string{}, true},
		{"all keys", map[string]string{"local": "10.0.0.1", "port": "4790", "mtu": "1450", "evpn.route_target.asn": "65000", "user.foo": "bar"}, true},
		{"IPv6 local", map[string]string{"local": "fd00::1"}, true},
		{"4 byte route target AS", map[string]string{"evpn.route_target.asn": "4294967295"}, true},
		{"bad local", map[string]string{"local": "10.0.0.256"}, false},
		{"local with prefix", map[string]string{"local": "10.0.0.1/24"}, false},
		{"port 0", map[string]string{"port": "0"}, false},
		{"port too big", map[string]string{"port": "65536"}, false},
		{"bad mtu", map[string]string{"mtu": "abc"}, false},
		{"route target AS 0", map[string]string{"evpn.route_target.asn": "0"}, false},
		{"route target AS too big", map[string]string{"evpn.route_target.asn": "4294967296"}, false},
		{"unknown key", map[string]string{"vxlan.vni": "100"}, false},
	}

	for _, tt := range tests {
		n := &vtep{common{name: "vtep0"}}
		err := n.Validate(tt.config, request.ClientTypeNormal)
		if (err == nil) != tt.ok {
			t.Errorf("%s: Validate(%v) = %v, want ok=%v", tt.name, tt.config, err, tt.ok)
		}
	}
}

func TestVTEPValidateName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"vtep0", true},
		{"abcdefghijkl", true},
		{"abcdefghijklm", false},
		{"a:b", false},
		{"a b", false},
		{"", false},
	}

	for _, tt := range tests {
		n := &vtep{}
		err := n.ValidateName(tt.name)
		if (err == nil) != tt.ok {
			t.Errorf("ValidateName(%q) = %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}

func TestVTEPDeviceName(t *testing.T) {
	if vtepDeviceName("vtep0") != "vx-vtep0" {
		t.Errorf("vtepDeviceName(%q) = %q", "vtep0", vtepDeviceName("vtep0"))
	}

	// The longest valid VTEP name gives a device name that fits IFNAMSIZ.
	name := strings.Repeat("a", 15-len(vtepDeviceName("")))
	if len(vtepDeviceName(name)) != 15 {
		t.Errorf("vtepDeviceName(%q) has %d characters", name, len(vtepDeviceName(name)))
	}
}

func TestVTEPPort(t *testing.T) {
	tests := []struct {
		port string
		want int
	}{
		{"", vtepDefaultPort},
		{"0", vtepDefaultPort},
		{"abc", vtepDefaultPort},
		{"4790", 4790},
	}

	for _, tt := range tests {
		n := &vtep{}
		got := n.port(map[string]string{"port": tt.port})
		if got != tt.want {
			t.Errorf("port(%q) = %d, want %d", tt.port, got, tt.want)
		}
	}

	if vtepDefaultPort != 4789 {
		t.Errorf("vtepDefaultPort = %d, want the IANA port 4789", vtepDefaultPort)
	}
}
