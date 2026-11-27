package drivers

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/qemudefault"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/qmp"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/util"
)

// qemuMachineTypeRegex matches the plain machine type names QEMU uses, keeping options out of the boot state.
var qemuMachineTypeRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// qemuCPUTokenRegex matches one model or feature flag of a QEMU CPU type.
var qemuCPUTokenRegex = regexp.MustCompile(`^[A-Za-z0-9_.+-]+(=[A-Za-z0-9_.-]+)?$`)

type qemuBootState struct {
	Version int `json:"version"`

	CPUType     string           `json:"cpu_type"`
	CPUTopology *qemuCPUTopology `json:"cpu_topology"`
	MaxCPUs     int              `json:"max_cpus,omitempty"`

	// CPUCount is the number of plugged vCPUs when live changes made it differ from the topology.
	CPUCount int `json:"cpu_count,omitempty"`

	MachineType string `json:"machine_type"`

	MemoryTopology *qemuMemoryTopology `json:"memory_topology"`

	IOThreads int `json:"io_threads,omitempty"`

	// PCIHotplug holds the PCIe ports of the devices plugged since boot.
	PCIHotplug map[string][]int `json:"pci_hotplug,omitempty"`

	// PCIVacated holds the PCIe ports of the devices unplugged since boot.
	PCIVacated []int `json:"pci_vacated,omitempty"`

	// SCSIIDs holds the SCSI id of each virtio-scsi disk.
	SCSIIDs map[string]int `json:"scsi_ids,omitempty"`
}

var qemuBootStateVersion = 1

// qemuBootStateMaxCPUs is the highest value accepted for each level of a boot state CPU topology.
const qemuBootStateMaxCPUs = 4096

func (bs *qemuBootState) getSCSIQueues() int {
	if bs.Version < 1 {
		return 1
	}

	if bs.CPUTopology != nil {
		return bs.CPUTopology.Sockets * bs.CPUTopology.Cores
	}

	return 1
}

func (d *qemu) getBootState() (*qemuBootState, error) {
	// Prepare a new state struct.
	bs := qemuBootState{
		Version: -1,
	}

	// Check if modern tracking is available.
	if d.localConfig["volatile.vm.boot_state"] != "" {
		err := json.Unmarshal([]byte(d.localConfig["volatile.vm.boot_state"]), &bs)
		if err != nil {
			return nil, err
		}
	} else {
		// Import legacy values if available.
		if d.localConfig["volatile.vm.definition"] != "" {
			bs.MachineType = d.localConfig["volatile.vm.definition"]
		}

		if d.localConfig["volatile.vm.hotplug.memory"] != "" {
			err := json.Unmarshal([]byte(d.localConfig["volatile.vm.hotplug.memory"]), bs.MemoryTopology)
			if err != nil {
				return nil, err
			}
		}
	}

	// Check if dealing with newer state than current.
	if bs.Version > qemuBootStateVersion {
		return nil, errors.New("Received VM state is newer than what this server supports")
	}

	// Refuse values that no start records and that the QEMU configuration can't be generated from.
	if bs.IOThreads < 0 || bs.CPUCount < 0 || bs.MaxCPUs < 0 {
		return nil, errors.New("Invalid CPU or I/O thread count in the boot state")
	}

	if bs.CPUTopology != nil {
		// The upper bound keeps the vCPU count from wrapping around.
		for _, value := range []int{bs.CPUTopology.Sockets, bs.CPUTopology.Cores, bs.CPUTopology.Threads} {
			if value <= 0 || value > qemuBootStateMaxCPUs {
				return nil, errors.New("Invalid CPU topology in the boot state")
			}
		}

		// Pins are always recorded along with their NUMA nodes.
		if bs.CPUTopology.VCPUs != nil && len(bs.CPUTopology.Nodes) == 0 {
			return nil, errors.New("Invalid CPU pinning in the boot state")
		}
	}

	return &bs, nil
}

// checkBootStateLimits refuses a received boot state giving the VM more than its configured limits.
// Restricted projects can't edit the key, but a stateful transfer brings it in from an untrusted source.
func (d *qemu) checkBootStateLimits(bs *qemuBootState) error {
	if !util.IsTrue(d.project.Config["restricted"]) || d.project.Config["restricted.virtual-machines.lowlevel"] == "allow" {
		return nil
	}

	if bs.MachineType != "" && !qemuMachineTypeRegex.MatchString(bs.MachineType) {
		return fmt.Errorf("Invalid machine type %q in the boot state", bs.MachineType)
	}

	if bs.CPUType != "" {
		// Track the last mention of each flag.
		flags := map[string]string{}
		for _, token := range strings.Split(bs.CPUType, ",") {
			if !qemuCPUTokenRegex.MatchString(token) {
				return fmt.Errorf("Invalid CPU type %q in the boot state", bs.CPUType)
			}

			name, _, _ := strings.Cut(strings.TrimLeft(token, "+-"), "=")
			flags[name] = token
		}

		// Nested virtualization must be left turned off the way cpuType does it.
		if d.architecture == osarch.ARCH_64BIT_INTEL_X86 && util.IsFalse(d.expandedConfig["security.nesting"]) && (flags["svm"] != "-svm" || flags["vmx"] != "-vmx") {
			return fmt.Errorf("Boot state CPU type %q doesn't turn off nested virtualization", bs.CPUType)
		}
	}

	topology, err := d.cpuTopology()
	if err != nil {
		return err
	}

	cpuLimit := topology.Sockets * topology.Cores * topology.Threads
	cpuCount := cpuLimit
	cpuHotplug := d.architectureSupportsCPUHotplug()

	if bs.CPUTopology != nil {
		// Pins are host specific, they can only be used once start has re-computed them from the configuration.
		if bs.CPUTopology.VCPUs != nil && (bs.CPUTopology.Explicit || topology.VCPUs == nil) {
			return errors.New("Boot state CPU pinning doesn't match the configuration")
		}

		cpuCount = bs.CPUTopology.Sockets * bs.CPUTopology.Cores * bs.CPUTopology.Threads
		cpuHotplug = cpuHotplug && !bs.CPUTopology.Explicit && bs.CPUTopology.VCPUs == nil
	}

	// The recorded vCPU count only replaces the topology where the vCPUs get hotplugged.
	if cpuHotplug && bs.CPUCount > 0 {
		cpuCount = bs.CPUCount
	}

	if cpuCount != cpuLimit {
		return fmt.Errorf("Boot state CPU count %d doesn't match the limit of %d", cpuCount, cpuLimit)
	}

	if bs.MemoryTopology != nil {
		memSize := d.expandedConfig["limits.memory"]
		if memSize == "" {
			memSize = qemudefault.MemSize
		}

		limit, err := ParseMemoryStr(memSize)
		if err != nil {
			return err
		}

		topology, err := d.cpuTopology()
		if err != nil {
			return err
		}

		// Hotplugged memory is rounded up to whole blocks per NUMA node.
		blockSize := int64(qemuMemoryBlockSize * max(1, len(topology.Nodes)))

		total := bs.MemoryTopology.Base
		for _, extra := range bs.MemoryTopology.Extra {
			if extra <= 0 || extra%blockSize != 0 {
				return errors.New("Invalid hotplugged memory size in the boot state")
			}

			total += extra

			// Positive sizes only add up to a negative one by wrapping around.
			if total < 0 {
				return errors.New("Invalid hotplugged memory size in the boot state")
			}
		}

		if bs.MemoryTopology.Base <= 0 || total > limit {
			return fmt.Errorf("Boot state memory of %d bytes exceeds the limit of %d bytes", total, limit)
		}
	}

	if bs.IOThreads > qemuIOThreadCount {
		return fmt.Errorf("Boot state I/O thread count %d exceeds the limit of %d", bs.IOThreads, qemuIOThreadCount)
	}

	return nil
}

func (d *qemu) saveBootState(bs qemuBootState) error {
	// Build a list of volatile changes.
	volatileSet := make(map[string]string)

	// Clear all keys.
	volatileSet["volatile.vm.boot_state"] = ""

	volatileSet["volatile.vm.definition"] = ""
	volatileSet["volatile.vm.hotplug.memory"] = ""

	// If stateful isn't enabled, we're done.
	// NOTE: Can't use CanLiveMigrate here as it itself checks the boot state.
	if !util.IsTrue(d.expandedConfig["migration.stateful"]) {
		return d.VolatileSet(volatileSet)
	}

	// Serialize and save the boot state struct.
	encoded, err := json.Marshal(bs)
	if err != nil {
		return err
	}

	volatileSet["volatile.vm.boot_state"] = string(encoded)

	// Save the changes.
	return d.VolatileSet(volatileSet)
}

// saveDeviceAddresses records where the devices sit so that a stateful restore can put them back.
func (d *qemu) saveDeviceAddresses(monitor *qmp.Monitor) error {
	if d.localConfig["volatile.vm.boot_state"] == "" {
		return nil
	}

	bs, err := d.getBootState()
	if err != nil {
		return err
	}

	pciChanged, err := d.updatePCIPorts(monitor, bs)
	if err != nil {
		return err
	}

	scsiChanged, err := d.updateSCSIIDs(monitor, bs)
	if err != nil {
		return err
	}

	if !pciChanged && !scsiChanged {
		return nil
	}

	return d.saveBootState(*bs)
}

// updateSCSIIDs sets the SCSI ids in the boot state, as hotplugged disks take the lowest free one.
func (d *qemu) updateSCSIIDs(monitor *qmp.Monitor, bs *qemuBootState) (bool, error) {
	ids, err := monitor.GetSCSIIDs("qemu_scsi.0")
	if err != nil {
		return false, err
	}

	scsiIDs := map[string]int{}
	for deviceID, id := range ids {
		name, ok := strings.CutPrefix(deviceID, qemuDeviceIDPrefix)
		if ok {
			scsiIDs[linux.PathNameDecode(name)] = id
		}
	}

	if maps.Equal(scsiIDs, bs.SCSIIDs) {
		return false, nil
	}

	bs.SCSIIDs = scsiIDs

	return true, nil
}

// updatePCIPorts sets how the PCIe ports differ from what a regular start sets up in the boot state.
func (d *qemu) updatePCIPorts(monitor *qmp.Monitor, bs *qemuBootState) (bool, error) {
	devices, err := monitor.QueryPCI()
	if err != nil {
		return false, err
	}

	// Get the devices sitting on each port.
	ports := map[int][]string{}
	for _, dev := range devices {
		index, ok := strings.CutPrefix(dev.DevID, busDevicePortPrefix)
		if !ok {
			continue
		}

		port, err := strconv.Atoi(index)
		if err != nil {
			continue
		}

		ports[port] = []string{}
		for _, child := range dev.Bridge.Devices {
			ports[port] = append(ports[port], child.DevID)
		}
	}

	// Find the failover NICs whose VF is still hidden.
	visible := map[string]bool{}
	standby := map[string]int{}
	for port, ids := range ports {
		for _, id := range ids {
			name, ok := strings.CutPrefix(id, qemuDeviceIDPrefix)
			if !ok {
				continue
			}

			name = linux.PathNameDecode(name)
			visible[name] = true

			primary, failover := strings.CutSuffix(name, "/failover")
			if failover {
				standby[primary] = port
			}
		}
	}

	// QEMU only plugs the VF once the guest negotiates the standby feature.
	// Until then, its port looks empty, so give it the one it got, the first empty port after the standby NIC.
	for _, name := range slices.SortedFunc(maps.Keys(standby), func(a string, b string) int { return standby[a] - standby[b] }) {
		if visible[name] {
			continue
		}

		port := -1
		recorded := bs.PCIHotplug[name]
		if len(recorded) == 2 && recorded[0] == standby[name] {
			ids, ok := ports[recorded[1]]
			if ok && len(ids) == 0 {
				port = recorded[1]
			}
		}

		if port < 0 {
			for _, p := range slices.Sorted(maps.Keys(ports)) {
				if p > standby[name] && len(ports[p]) == 0 {
					port = p
					break
				}
			}
		}

		if port >= 0 {
			ports[port] = []string{qemuDeviceIDPrefix + linux.PathNameEncode(name)}
		}
	}

	// The last ports are the spare ones, an empty one below those lost its device.
	spare := len(ports) - busSparePorts
	vacated := slices.Clone(bs.PCIVacated)
	for port, ids := range ports {
		if port < spare && len(ids) == 0 && !slices.Contains(vacated, port) {
			vacated = append(vacated, port)
		}
	}

	slices.Sort(vacated)

	// A device on a spare or vacated port was plugged since boot.
	hotplug := map[string][]int{}
	for _, port := range slices.Sorted(maps.Keys(ports)) {
		if port < spare && !slices.Contains(vacated, port) {
			continue
		}

		for _, id := range ports[port] {
			name, ok := strings.CutPrefix(id, qemuDeviceIDPrefix)
			if !ok {
				continue
			}

			// The failover NIC comes first, as on a regular start.
			name, failover := strings.CutSuffix(linux.PathNameDecode(name), "/failover")
			if failover {
				hotplug[name] = append([]int{port}, hotplug[name]...)
			} else {
				hotplug[name] = append(hotplug[name], port)
			}
		}
	}

	if slices.Equal(vacated, bs.PCIVacated) && maps.EqualFunc(hotplug, bs.PCIHotplug, slices.Equal[[]int]) {
		return false, nil
	}

	bs.PCIHotplug = hotplug
	bs.PCIVacated = vacated

	return true, nil
}
