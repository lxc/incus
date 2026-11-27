package dnsmasq

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_staticAllocationFileName(t *testing.T) {
	projectName := "test.project"
	instanceName := "test-instance"
	deviceName := "test/.-_--.device"
	fileName := StaticAllocationFileName(projectName, instanceName, deviceName)
	assert.Equal(t, "test.project_test-instance.test-.--_----.device", fileName)
}

// A DHCPv6 client can make its lease line longer than the bufio.Scanner line limit.
func TestDHCPAllAllocationsLongLease(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("INCUS_DIR", dir)

	networkDir := filepath.Join(dir, "networks", "testbr0")
	require.NoError(t, os.MkdirAll(filepath.Join(networkDir, "dnsmasq.hosts"), 0o755))

	leases := "duid 00:01:00:01:2f:a2:9c:11:10:66:6a:00:00:01\n"
	leases += "1794747409 1 fd42::2 * 00:02" + strings.Repeat(":00", 24998) + "\n"
	leases += "1794747409 10:66:6a:00:00:02 10.0.0.2 c1 01:10:66:6a:00:00:02\n"
	require.NoError(t, os.WriteFile(filepath.Join(networkDir, "dnsmasq.leases"), []byte(leases), 0o644))

	IPv4s, IPv6s, err := DHCPAllAllocations("testbr0")
	require.NoError(t, err)
	assert.Contains(t, IPv4s, [4]byte{10, 0, 0, 2})
	assert.Len(t, IPv6s, 1)
}

func Test_DHCPAllAllocations(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("INCUS_DIR", dir)

	networkDir := filepath.Join(dir, "networks", "br0")
	require.NoError(t, os.MkdirAll(filepath.Join(networkDir, "dnsmasq.hosts"), 0o700))

	// DHCP clients choose the length and type of their hardware address.
	leases := "1792012953 10:66:6a:11:22:33 10.77.0.100 c1 *\n" +
		"1792012953 aa:bb 10.77.0.101 * *\n" +
		"1792012953 06-10:66:6a:11:22:33 10.77.0.102 * *\n"

	require.NoError(t, os.WriteFile(filepath.Join(networkDir, "dnsmasq.leases"), []byte(leases), 0o600))

	IPv4s, _, err := DHCPAllAllocations("br0")
	require.NoError(t, err)
	assert.Equal(t, "10:66:6a:11:22:33", IPv4s[[4]byte{10, 77, 0, 100}].MAC.String())

	// Other hardware addresses still mark the IP as used.
	for _, IPKey := range [][4]byte{{10, 77, 0, 101}, {10, 77, 0, 102}} {
		allocation, found := IPv4s[IPKey]
		require.True(t, found)
		assert.Nil(t, allocation.MAC)
	}
}
