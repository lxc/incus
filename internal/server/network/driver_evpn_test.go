package network

import (
	"testing"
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
