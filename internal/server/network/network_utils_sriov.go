package network

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/device/pci"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/ip"
	"github.com/lxc/incus/v7/internal/server/network/ovs"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/subprocess"
	"github.com/lxc/incus/v7/shared/util"
)

// sriovReservedDevicesMutex used to coordinate access for checking reserved devices.
var sriovReservedDevicesMutex sync.Mutex

// SRIOVVirtualFunctionMutex used to coordinate access for finding and claiming free virtual functions.
var SRIOVVirtualFunctionMutex sync.Mutex

var sysClassNet = "/sys/class/net"

// SRIOVGetHostDevicesInUse returns a map of host device names that have been used by devices in other instances
// and networks on the local member. Used when selecting physical and SR-IOV VF devices to avoid conflicts.
func SRIOVGetHostDevicesInUse(s *state.State) (map[string]struct{}, error) {
	sriovReservedDevicesMutex.Lock()
	defer sriovReservedDevicesMutex.Unlock()

	var err error
	var projectNetworks map[string]map[int64]api.Network

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get all managed networks across all projects.
		projectNetworks, err = tx.GetCreatedNetworks(ctx)
		if err != nil {
			return fmt.Errorf("Failed to load all networks: %w", err)
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	filter := dbCluster.InstanceFilter{Node: &s.ServerName}
	reservedDevices := map[string]struct{}{}

	// Check if any instances are using the VF device.
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.InstanceList(ctx, func(dbInst db.InstanceArgs, p api.Project) error {
			// Expand configs so we take into account profile devices.
			dbInst.Config = db.ExpandInstanceConfig(dbInst.Config, dbInst.Profiles)
			dbInst.Devices = db.ExpandInstanceDevices(dbInst.Devices, dbInst.Profiles)

			for name, dev := range dbInst.Devices {
				// If device references a parent host interface name, mark that as reserved.
				parent := dev["parent"]
				if parent != "" {
					reservedDevices[parent] = struct{}{}
				}

				// If device references a volatile host interface name, mark that as reserved.
				hostName := dbInst.Config[fmt.Sprintf("volatile.%s.host_name", name)]
				if hostName != "" {
					reservedDevices[hostName] = struct{}{}
				}

				// Mark the parent/VF ID pair if they are specified.
				vfParent := dbInst.Config[fmt.Sprintf("volatile.%s.last_state.vf.parent", name)]
				vfID := dbInst.Config[fmt.Sprintf("volatile.%s.last_state.vf.id", name)]
				if vfParent != "" && vfID != "" {
					reservedDevices[vfParent+"/"+vfID] = struct{}{}
				}
			}

			return nil
		}, filter)
	})
	if err != nil {
		return nil, err
	}

	// Check if any networks are using the VF device.
	for _, networks := range projectNetworks {
		for _, ni := range networks {
			// If network references a parent host interface name, mark that as reserved.
			parent := ni.Config["parent"]
			if parent != "" {
				reservedDevices[parent] = struct{}{}
			}
		}
	}

	return reservedDevices, nil
}

// SRIOVFindFreeVirtualFunction looks on the specified parent device for an unused virtual function.
// Returns the name of the interface, the virtual function ID, and the parsed PCI device.
func SRIOVFindFreeVirtualFunction(s *state.State, parentDev string, preferredDriver string) (string, int, pci.Device, error) {
	reservedDevices, err := SRIOVGetHostDevicesInUse(s)
	if err != nil {
		return "", -1, pci.Device{}, fmt.Errorf("Failed getting in use device list: %w", err)
	}

	sriovNumVFsFile := fmt.Sprintf("/sys/class/net/%s/device/sriov_numvfs", parentDev)

	// Verify that this is indeed a SR-IOV enabled device.
	if !util.PathExists(sriovNumVFsFile) {
		return "", -1, pci.Device{}, fmt.Errorf("Parent device %q doesn't support SR-IOV", parentDev)
	}

	// Get parent dev_port and dev_id values.
	pfDevPort, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/dev_port", parentDev))
	if err != nil {
		return "", -1, pci.Device{}, err
	}

	pfDevID, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/dev_id", parentDev))
	if err != nil {
		return "", -1, pci.Device{}, err
	}

	// Get number of currently enabled VFs.
	sriovNumVFsBuf, err := os.ReadFile(sriovNumVFsFile)
	if err != nil {
		return "", -1, pci.Device{}, err
	}

	sriovNumVFs, err := strconv.Atoi(strings.TrimSpace(string(sriovNumVFsBuf)))
	if err != nil {
		return "", -1, pci.Device{}, err
	}

	// Ensure parent is up (needed for Intel at least).
	link := &ip.Link{Name: parentDev}
	err = link.SetUp()
	if err != nil {
		return "", -1, pci.Device{}, err
	}

	// Check if any free VFs are already enabled.
	vfID, slot, nicName, err := sriovGetFreeVFInterface(reservedDevices, parentDev, sriovNumVFs, 0, pfDevID, pfDevPort, preferredDriver)
	if err != nil {
		return "", -1, pci.Device{}, err
	}

	if vfID == -1 {
		return "", -1, pci.Device{}, fmt.Errorf("All virtual functions on parent device %q are already in use", parentDev)
	}

	// Found a free VF.
	return nicName, vfID, slot, nil
}

// sriovGetFreeVFInterface checks the system for a free VF interface that belongs to the same device
// and port as the parent device starting from the startVFID to the vfCount-1. Returns the VF ID,
// the parsed PCI device, and the VF interface name (if the VF is seen as a NIC on the host). A free
// interface is either a VF not seen as a NIC (unless specifically requested) or one that is bound
// on the host, is down, and has no global IPs defined on it. The reserved devices are checked to
// avoid reusing a VF.
func sriovGetFreeVFInterface(reservedDevices map[string]struct{}, parentDev string, vfCount int, startVFID int, pfDevID []byte, pfDevPort []byte, preferredDriver string) (int, pci.Device, string, error) {
	var fallbackVFID int
	var fallbackSlot pci.Device
	var fallbackNICName string
	foundCandidate := false
	candidateMustBeUnbound := false
	for vfID := startVFID; vfID < vfCount; vfID++ {
		vfListPath := fmt.Sprintf("/sys/class/net/%s/device/virtfn%d/net", parentDev, vfID)
		var nicName string

		if !util.PathExists(vfListPath) {
			if preferredDriver == pci.DriverKeep {
				continue
			}

			// The caller requesting a VF allows the VF to be unbound, or bound to a driver which doesn’t
			// expose it as a NIC to the host (this is the case with VFIO). In this case, we expect its
			// reference counter to be 0.
			refs, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/device/virtfn%d/enable", parentDev, vfID))
			if err != nil || !bytes.Equal(refs, []byte{'0', '\n'}) {
				continue
			}

			// We can't use this VF interface as it is reserved by another device.
			_, exists := reservedDevices[fmt.Sprintf("%s/%d", parentDev, vfID)]
			if exists {
				continue
			}
		} else {
			ents, err := os.ReadDir(vfListPath)
			if err != nil {
				return -1, pci.Device{}, "", fmt.Errorf("Failed reading VF interface directory %q: %w", vfListPath, err)
			}

			foundNIC := false
			for _, ent := range ents {
				// We expect the entry to be a directory for the VF's interface name.
				if !ent.IsDir() {
					continue
				}

				nicName = ent.Name()

				// We can't use this VF interface as it is reserved by another device.
				_, exists := reservedDevices[nicName]
				if exists {
					continue
				}

				// Get VF dev_port and dev_id values.
				vfDevPort, err := os.ReadFile(fmt.Sprintf("%s/%s/dev_port", vfListPath, nicName))
				if err != nil {
					return -1, pci.Device{}, "", err
				}

				vfDevID, err := os.ReadFile(fmt.Sprintf("%s/%s/dev_id", vfListPath, nicName))
				if err != nil {
					return -1, pci.Device{}, "", err
				}

				// Skip VFs if they do not relate to the same device and port as the parent PF.
				// Some card vendors change the device ID for each port.
				if !bytes.Equal(pfDevPort, vfDevPort) || !bytes.Equal(pfDevID, vfDevID) {
					continue
				}

				addresses, isUp, err := InterfaceStatus(nicName)
				if err != nil {
					return -1, pci.Device{}, "", err
				}

				// Ignore if interface is up or if interface has unicast IP addresses (may be in use by
				// another application already).
				if isUp || len(addresses) > 0 {
					continue
				}

				foundNIC = true
				break
			}

			if !foundNIC {
				continue
			}
		}

		// Found a free VF. Check if it is bound to the preferred driver.
		slot, err := SRIOVGetVFDevicePCISlot(parentDev, strconv.Itoa(vfID))
		if err != nil {
			return -1, pci.Device{}, "", err
		}

		// With DriverKeep, if a VF is found, then it is suitable for us. DriverAny is used to count
		// available VFs, so we want to count them all, and thus return early here.
		if preferredDriver == pci.DriverKeep || preferredDriver == pci.DriverAny {
			return vfID, slot, nicName, nil
		}

		if slot.Driver == preferredDriver {
			// If we have found a VF with our preferred driver, use it.
			return vfID, slot, nicName, nil
		} else if slot.Driver == "" && (!foundCandidate || candidateMustBeUnbound) {
			// If we have found a VF that doesn’t need to be unbound, prefer it over one that needs to.
			fallbackVFID = vfID
			fallbackSlot = slot
			fallbackNICName = nicName
			foundCandidate = true
			candidateMustBeUnbound = false
		} else if !foundCandidate {
			// As a last resort, accept a VF that will need to be unbound later.
			fallbackVFID = vfID
			fallbackSlot = slot
			fallbackNICName = nicName
			foundCandidate = true
			candidateMustBeUnbound = true
		}
	}

	if foundCandidate {
		return fallbackVFID, fallbackSlot, fallbackNICName, nil
	}

	return -1, pci.Device{}, "", nil
}

// SRIOVCountFreeVirtualFunctions returns the number of available SR-IOV virtual functions.
func SRIOVCountFreeVirtualFunctions(s *state.State, parentDev string, instType instancetype.Type) (int, int, error) {
	reservedDevices, err := SRIOVGetHostDevicesInUse(s)
	if err != nil {
		return -1, -1, fmt.Errorf("Failed getting in use device list: %w", err)
	}

	sriovNumVFsFile := fmt.Sprintf("/sys/class/net/%s/device/sriov_numvfs", parentDev)

	// Verify that this is indeed a SR-IOV enabled device.
	if !util.PathExists(sriovNumVFsFile) {
		return -1, -1, fmt.Errorf("Parent device %q doesn't support SR-IOV", parentDev)
	}

	// Get parent dev_port and dev_id values.
	pfDevPort, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/dev_port", parentDev))
	if err != nil {
		return -1, -1, err
	}

	pfDevID, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/dev_id", parentDev))
	if err != nil {
		return -1, -1, err
	}

	// Get number of currently enabled VFs.
	sriovNumVFsBuf, err := os.ReadFile(sriovNumVFsFile)
	if err != nil {
		return -1, -1, err
	}

	sriovNumVFs, err := strconv.Atoi(strings.TrimSpace(string(sriovNumVFsBuf)))
	if err != nil {
		return -1, -1, err
	}

	// Ensure parent is up (needed for Intel at least).
	link := &ip.Link{Name: parentDev}
	err = link.SetUp()
	if err != nil {
		return -1, -1, err
	}

	freeVfs := 0
	nextVf := 0

	for {
		// Check if any free VFs are already enabled.
		driver := pci.DriverKeep
		if instType == instancetype.VM {
			driver = pci.DriverAny
		}

		vfID, _, _, err := sriovGetFreeVFInterface(reservedDevices, parentDev, sriovNumVFs, nextVf, pfDevID, pfDevPort, driver)
		if err != nil {
			return -1, -1, err
		}

		if vfID == -1 {
			break
		}

		freeVfs += 1
		nextVf = vfID + 1
	}

	return freeVfs, sriovNumVFs, nil
}

// SRIOVGetVFDevicePCISlot returns the PCI slot name for a network virtual function device.
func SRIOVGetVFDevicePCISlot(parentDev string, vfID string) (pci.Device, error) {
	ueventFile := fmt.Sprintf("/sys/class/net/%s/device/virtfn%s/uevent", parentDev, vfID)
	pciDev, err := pci.ParseUeventFile(ueventFile)
	if err != nil {
		return pciDev, err
	}

	return pciDev, nil
}

// SRIOVSwitchdevEnabled returns true if switchdev mode is enabled on the given device.
func SRIOVSwitchdevEnabled(deviceName string) bool {
	var buf bytes.Buffer

	ueventFile := fmt.Sprintf("%s/%s/device/uevent", sysClassNet, deviceName)

	pciDev, err := pci.ParseUeventFile(ueventFile)
	if err != nil {
		return false
	}

	slotName := fmt.Sprintf("pci/%s", pciDev.SlotName)

	err = subprocess.RunCommandWithFds(context.TODO(), nil, &buf, "devlink", "-j", "dev", "eswitch", "show", slotName)
	if err != nil {
		return false
	}

	dev := map[string]map[string]struct {
		Mode string
	}{}

	err = json.NewDecoder(&buf).Decode(&dev)
	if err != nil {
		return false
	}

	if dev["dev"][slotName].Mode == "switchdev" {
		return true
	}

	return false
}

// SRIOVFindRepresentorPort finds the associated representor port name for a switchdev VF ID.
func SRIOVFindRepresentorPort(nicEntries []fs.DirEntry, pfSwitchID string, pfID int, vfID int) string {
	for _, nic := range nicEntries {
		nicSwitchID, err := os.ReadFile(filepath.Join(sysClassNet, nic.Name(), "phys_switch_id"))
		if err != nil {
			continue // Skip non-physical interfaces.
		}

		if string(nicSwitchID) != pfSwitchID {
			continue // Skip interfaces not connected to PF's switchdev.
		}

		// Check if this representor port matches the PF and VF by parsing phys_port_name.
		physPortName, err := os.ReadFile(filepath.Join(sysClassNet, nic.Name(), "phys_port_name"))
		if err != nil {
			continue // Skip interfaces with no physical port name.
		}

		var nicPFID, nicVFID int
		_, err = fmt.Sscanf(string(physPortName), "pf%dvf%d", &nicPFID, &nicVFID)
		if err != nil {
			continue // Skip non-VF interfaces.
		}

		if nicPFID == pfID && nicVFID == vfID {
			return nic.Name() // We have a match.
		}
	}

	return ""
}

// SRIOVGetSwitchAndPFID returns the switch ID and physical function ID for the given physical port device.
func SRIOVGetSwitchAndPFID(parentDev string) (string, int, error) {
	physPortName, err := os.ReadFile(filepath.Join(sysClassNet, parentDev, "phys_port_name"))
	if err != nil {
		return "", -1, err // Skip non-physical ports.
	}

	// Check the port is a physical port and not an existing representor port connected to the bridge
	// but belonging to a physical device. This avoids trying to find a free VF repeatedly for the same
	// PF by mistakenly considering an existing representor ported connected to the bridge as a PF.
	if strings.HasPrefix(string(physPortName), "pf") || !strings.HasPrefix(string(physPortName), "p") {
		return "", -1, fmt.Errorf("Not a physical port: %s", string(physPortName))
	}

	var pfID int
	_, err = fmt.Sscanf(string(physPortName), "p%d", &pfID)
	if err != nil {
		return "", -1, fmt.Errorf("Not a PF: %s.", string(physPortName)) // Skip non-PF interfaces.
	}

	// Check if switchdev is enabled on physical port.
	if !SRIOVSwitchdevEnabled(parentDev) {
		return "", -1, fmt.Errorf("Not a switchdev capable device: %s", parentDev)
	}

	physSwitchID, err := os.ReadFile(filepath.Join(sysClassNet, parentDev, "phys_switch_id"))
	if err != nil {
		return "", -1, fmt.Errorf("Unable to get phys_switch_id: %w", err)
	}

	return string(physSwitchID), pfID, nil
}

// sriovInterfaceIndex returns the index field (ifindex or iflink) of an interface, or -1 if unavailable.
func sriovInterfaceIndex(name string, field string) int {
	content, err := os.ReadFile(filepath.Join(sysClassNet, name, field))
	if err != nil {
		return -1
	}

	index, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		return -1
	}

	return index
}

// sriovVethPeer returns the local peer of a veth interface, or an empty string if there is none.
func sriovVethPeer(nics []fs.DirEntry, name string) string {
	index := sriovInterfaceIndex(name, "ifindex")
	peerIndex := sriovInterfaceIndex(name, "iflink")
	if index < 0 || peerIndex < 0 || index == peerIndex {
		return ""
	}

	// Both ends must point at each other, this rules out a peer living in another network namespace.
	for _, nic := range nics {
		if sriovInterfaceIndex(nic.Name(), "ifindex") == peerIndex && sriovInterfaceIndex(nic.Name(), "iflink") == index {
			return nic.Name()
		}
	}

	return ""
}

// sriovTunnelParents returns the switchdev PFs carrying the traffic of the interface holding the OVN tunnel address.
func sriovTunnelParents(vswitch *ovs.VSwitch, nics []fs.DirEntry) []string {
	encapIP, err := vswitch.GetOVNEncapIP(context.TODO())
	if err != nil {
		return nil
	}

	// Find the interface holding the tunnel address.
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var pending []string
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if ok && ipNet.IP.Equal(encapIP) {
				pending = append(pending, iface.Name)
			}
		}
	}

	// Walk down through VLANs, bonds and bridges until reaching the PFs.
	var parents []string
	seen := map[string]struct{}{}
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]

		_, ok := seen[name]
		if ok {
			continue
		}

		seen[name] = struct{}{}

		_, _, err := SRIOVGetSwitchAndPFID(name)
		if err == nil {
			parents = append(parents, name)
			continue
		}

		entries, err := os.ReadDir(filepath.Join(sysClassNet, name))
		if err != nil {
			continue
		}

		hasLower := false
		for _, entry := range entries {
			lower, ok := strings.CutPrefix(entry.Name(), "lower_")
			if ok {
				hasLower = true
				pending = append(pending, lower)
			}
		}

		if hasLower {
			continue
		}

		// A veth pair connects the host to a bridge (as done by IncusOS), continue from that bridge.
		peer := sriovVethPeer(nics, name)
		if peer == "" {
			continue
		}

		master, err := os.Readlink(filepath.Join(sysClassNet, peer, "master"))
		if err == nil {
			pending = append(pending, filepath.Base(master))
		}
	}

	return parents
}

// SRIOVFindFreeVFAndRepresentor tries to find a free SR-IOV virtual function usable for OVN hardware acceleration.
// It considers the switchdev PFs carrying the OVN tunnel traffic and those connected to the OVS integration bridge.
// It then tries to find a free VF on one of those PFs and the representor port associated to the VF ID.
// It returns the PF name, representor port name, VF name, VF ID and VF PCI device.
func SRIOVFindFreeVFAndRepresentor(s *state.State, ovsBridgeName string, preferredDriver string) (string, string, string, int, pci.Device, error) {
	nics, err := os.ReadDir(sysClassNet)
	if err != nil {
		return "", "", "", -1, pci.Device{}, fmt.Errorf("Failed to read directory %q: %w", sysClassNet, err)
	}

	vswitch, err := s.OVS()
	if err != nil {
		return "", "", "", -1, pci.Device{}, fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	// Get all ports on the integration bridge.
	ports, err := vswitch.GetBridgePorts(context.TODO(), ovsBridgeName)
	if err != nil {
		return "", "", "", -1, pci.Device{}, fmt.Errorf("Failed to get port list: %w", err)
	}

	// Prefer the PFs carrying the tunnel traffic as those can offload the encapsulation.
	candidates := sriovTunnelParents(vswitch, nics)
	for _, port := range ports {
		if !slices.Contains(candidates, port) {
			candidates = append(candidates, port)
		}
	}

	// Iterate through the candidates and identify the PFs by trying to locate a VF (virtual function).
	for _, port := range candidates {
		physSwitchID, pfID, err := SRIOVGetSwitchAndPFID(port)
		if err != nil {
			continue
		}

		vfName, vfID, vfPCIDev, err := SRIOVFindFreeVirtualFunction(s, port, preferredDriver)
		if err != nil {
			continue
		}

		// Track down the representor port. The number of representor ports depends on the number of enabled VFs.
		// All representor ports have the same phys_switch_id as a PF connected to the same switch, and there may be
		// multiple PFs on one switch.
		representorPort := SRIOVFindRepresentorPort(nics, string(physSwitchID), pfID, vfID)
		if representorPort != "" {
			return port, representorPort, vfName, vfID, vfPCIDev, nil
		}
	}

	return "", "", "", -1, pci.Device{}, errors.New("No free virtual function and representor port found")
}
