package network

import (
	"testing"

	"github.com/lxc/incus/v7/internal/server/cluster/request"
)

func TestEVPNValidateRouteTarget(t *testing.T) {
	tests := []struct {
		value string
		ok    bool
	}{
		{"65000:10100", true},
		{"65001:200", true},
		{"65535:4294967295", true},
		{"4200000000:65535", true},
		{"4200000000:70000", false},
		{"65000:4294967296", false},
		{"0:100", false},
		{"4294967296:1", false},
		{"65000", false},
		{"65000:", false},
		{":100", false},
		{"10.0.0.1:100", false},
	}

	for _, tt := range tests {
		err := evpnValidateRouteTarget(tt.value)
		if (err == nil) != tt.ok {
			t.Errorf("evpnValidateRouteTarget(%q) = %v, want ok=%v", tt.value, err, tt.ok)
		}
	}
}

func TestEVPNValidate(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]string
		ok     bool
	}{
		{"minimal", map[string]string{"network": "vtep0", "vxlan.vni": "10100"}, true},
		{"all keys", map[string]string{"network": "vtep0", "vxlan.vni": "10100", "vxlan.vlan": "2", "evpn.route_target": "65001:200", "user.foo": "bar"}, true},
		{"largest VNI", map[string]string{"network": "vtep0", "vxlan.vni": "16777215"}, true},
		{"VLAN range", map[string]string{"network": "vtep0", "vxlan.vni": "1", "vxlan.vlan": "4094"}, true},
		{"no network", map[string]string{"vxlan.vni": "10100"}, false},
		{"no VNI", map[string]string{"network": "vtep0"}, false},
		{"VNI 0", map[string]string{"network": "vtep0", "vxlan.vni": "0"}, false},
		{"VNI too big", map[string]string{"network": "vtep0", "vxlan.vni": "16777216"}, false},
		{"VLAN 1", map[string]string{"network": "vtep0", "vxlan.vni": "10100", "vxlan.vlan": "1"}, false},
		{"VLAN too big", map[string]string{"network": "vtep0", "vxlan.vni": "10100", "vxlan.vlan": "4095"}, false},
		{"bad route target", map[string]string{"network": "vtep0", "vxlan.vni": "10100", "evpn.route_target": "65000"}, false},
		{"route target number too big", map[string]string{"network": "vtep0", "vxlan.vni": "10100", "evpn.route_target": "4200000000:70000"}, false},
		{"unknown key", map[string]string{"network": "vtep0", "vxlan.vni": "10100", "evpn.route_target.asn": "65000"}, false},
	}

	for _, tt := range tests {
		// Without a state, only the keys are checked, not the VTEP and the other networks on it.
		n := &evpn{common{name: "blue"}}
		err := n.Validate(tt.config, request.ClientTypeNormal)
		if (err == nil) != tt.ok {
			t.Errorf("%s: Validate(%v) = %v, want ok=%v", tt.name, tt.config, err, tt.ok)
		}
	}
}
