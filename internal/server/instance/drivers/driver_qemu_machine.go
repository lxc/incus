package drivers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/cfg"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/qemudefault"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/osinfo"
	"github.com/lxc/incus/v7/shared/resources"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

type qemuCPUTopology struct {
	Sockets  int  `json:"sockets"`
	Cores    int  `json:"cores"`
	Threads  int  `json:"threads"`
	Explicit bool `json:"explicit"`

	VCPUs map[uint64]uint64   `json:"vcpus,omitempty"`
	Nodes map[uint64][]uint64 `json:"nodes,omitempty"`
}

// cpuTopology sets up the qemuCPUTopology struct based on configured CPU limits, host system and guest OS.
func (d *qemu) cpuTopology() (*qemuCPUTopology, error) {
	topology := &qemuCPUTopology{}

	// Set default to 1 vCPU.
	limit := d.expandedConfig["limits.cpu"]

	if limit == "" {
		limit = "1"
	}

	// Check if an explicit CPU topology was requested.
	if strings.Contains(limit, "=") {
		sockets, cores, threads, err := validate.ParseCPUTopology(limit)
		if err != nil {
			return nil, err
		}

		topology.Sockets = sockets
		topology.Cores = cores
		topology.Threads = threads
		topology.Explicit = true

		return topology, nil
	}

	// Check if pinned or floating.
	nrLimit, err := strconv.Atoi(limit)
	if err == nil {
		// We're not dealing with a pinned setup.
		topology.Sockets = 1
		topology.Cores = nrLimit
		topology.Threads = 1

		return topology, nil
	}

	// Get CPU topology.
	cpus, err := resources.GetCPU()
	if err != nil {
		return nil, err
	}

	// Expand the pins.
	pins, err := resources.ParseCpuset(limit)
	if err != nil {
		return nil, err
	}

	// A reversed range doesn't select any CPU.
	if len(pins) == 0 {
		return nil, fmt.Errorf("No CPUs requested: %s", limit)
	}

	// Match tracking.
	vcpus := map[uint64]uint64{}
	sockets := map[uint64][]string{}
	cores := map[string][]uint64{}
	numaNodes := map[uint64][]uint64{}

	// Go through the physical CPUs looking for matches.
	i := uint64(0)
	for _, cpu := range cpus.Sockets {
		for _, core := range cpu.Cores {
			// Core identifiers may only be unique within a cluster.
			coreKey := fmt.Sprintf("%d_%d", core.Cluster, core.Core)

			for _, thread := range core.Threads {
				for _, pin := range pins {
					if thread.ID == int64(pin) {
						// Found a matching CPU.
						vcpus[i] = uint64(pin)

						// Track cores per socket.
						_, ok := sockets[cpu.Socket]
						if !ok {
							sockets[cpu.Socket] = []string{}
						}

						if !slices.Contains(sockets[cpu.Socket], coreKey) {
							sockets[cpu.Socket] = append(sockets[cpu.Socket], coreKey)
						}

						// Track threads per core.
						_, ok = cores[coreKey]
						if !ok {
							cores[coreKey] = []uint64{}
						}

						if !slices.Contains(cores[coreKey], thread.Thread) {
							cores[coreKey] = append(cores[coreKey], thread.Thread)
						}

						// Record NUMA node for thread.
						_, ok = numaNodes[thread.NUMANode]
						if !ok {
							numaNodes[thread.NUMANode] = []uint64{}
						}

						numaNodes[thread.NUMANode] = append(numaNodes[thread.NUMANode], i)

						i++
					}
				}
			}
		}
	}

	// Confirm we're getting the expected number of CPUs.
	if len(pins) != len(vcpus) {
		return nil, fmt.Errorf("Unavailable CPUs requested: %s", limit)
	}

	// Validate the topology.
	valid := true
	nrSockets := 0
	nrCores := 0
	nrThreads := 0

	// Confirm that there is no balancing inconsistencies.
	countCores := -1
	for _, cores := range sockets {
		if countCores != -1 && len(cores) != countCores {
			valid = false
			break
		}

		countCores = len(cores)
	}

	countThreads := -1
	for _, threads := range cores {
		if countThreads != -1 && len(threads) != countThreads {
			valid = false
			break
		}

		countThreads = len(threads)
	}

	// Check against double listing of CPU.
	if len(sockets)*countCores*countThreads != len(vcpus) {
		valid = false
	}

	// Build up the topology.
	if valid {
		// Valid topology.
		nrSockets = len(sockets)
		nrCores = countCores
		nrThreads = countThreads
	} else {
		d.logger.Warn("Instance uses a CPU pinning profile which doesn't match hardware layout")

		// Fallback on pretending everything are cores.
		nrSockets = 1
		nrCores = len(vcpus)
		nrThreads = 1
	}

	// Prepare struct.
	topology.Sockets = nrSockets
	topology.Cores = nrCores
	topology.Threads = nrThreads
	topology.VCPUs = vcpus
	topology.Nodes = numaNodes

	return topology, nil
}

// maxCPUs returns the maximum number of vCPUs, used as the hotplug limit for non-fixed topologies.
func (d *qemu) maxCPUs(topology *qemuCPUTopology) (int, error) {
	cpu, err := resources.GetCPU()
	if err != nil {
		return 0, err
	}

	// Cap the max number of CPUs to 64 unless directly assigned more.
	maxCpus := 64
	if int(cpu.Total) < maxCpus {
		maxCpus = int(cpu.Total)
	} else if topology.Cores > maxCpus {
		maxCpus = topology.Cores
	}

	return maxCpus, nil
}

// startupCPUSet returns the host CPUs to confine QEMU to during startup.
// On systems with heterogeneous CPU types (ARM big.LITTLE), KVM vCPU initialization
// fails if the thread gets scheduled across CPU types, so QEMU must start on a
// single type. Returns nil on homogeneous systems where no confinement is needed.
func (d *qemu) startupCPUSet(topology *qemuCPUTopology) []int64 {
	// Get the list of online CPUs.
	online, err := os.ReadFile("/sys/devices/system/cpu/online")
	if err != nil {
		return nil
	}

	cpuIDs, err := resources.ParseCpuset(strings.TrimSpace(string(online)))
	if err != nil {
		return nil
	}

	// Group the CPUs by type.
	keys := []string{}
	groups := map[string][]int64{}
	for _, id := range cpuIDs {
		cpuPath := fmt.Sprintf("/sys/devices/system/cpu/cpu%d", id)

		// Only ARM exposes the MIDR register, other architectures don't have the problem.
		midr, err := os.ReadFile(filepath.Join(cpuPath, "regs/identification/midr_el1"))
		if err != nil {
			return nil
		}

		var key strings.Builder
		key.WriteString(strings.TrimSpace(string(midr)))

		// Include the cache geometry as identical parts may still differ.
		caches, _ := filepath.Glob(filepath.Join(cpuPath, "cache/index[0-9]*"))
		slices.Sort(caches)
		for _, cache := range caches {
			for _, field := range []string{"level", "type", "coherency_line_size", "ways_of_associativity", "number_of_sets"} {
				value, _ := os.ReadFile(filepath.Join(cache, field))
				key.WriteString("/" + strings.TrimSpace(string(value)))
			}
		}

		if groups[key.String()] == nil {
			keys = append(keys, key.String())
		}

		groups[key.String()] = append(groups[key.String()], id)
	}

	// Nothing to do on homogeneous systems.
	if len(groups) <= 1 {
		return nil
	}

	// When pinned, use the largest same-type subset of the pinned CPUs.
	if topology != nil && topology.VCPUs != nil {
		pins := map[int64]bool{}
		for _, pin := range topology.VCPUs {
			pins[int64(pin)] = true
		}

		var best []int64
		for _, key := range keys {
			matches := []int64{}
			for _, id := range groups[key] {
				if pins[id] {
					matches = append(matches, id)
				}
			}

			if len(matches) > len(best) {
				best = matches
			}
		}

		return best
	}

	// When not pinned, use the CPU type with the highest total compute capacity.
	var best []int64
	var bestCapacity int64
	for _, key := range keys {
		var capacity int64
		for _, id := range groups[key] {
			value, err := os.ReadFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpu_capacity", id))
			if err != nil {
				capacity += 1024
				continue
			}

			parsed, err := strconv.ParseInt(strings.TrimSpace(string(value)), 10, 64)
			if err != nil {
				capacity += 1024
				continue
			}

			capacity += parsed
		}

		if capacity > bestCapacity {
			best = groups[key]
			bestCapacity = capacity
		}
	}

	return best
}

// cpuType generates the QEMU cpu flag based on the CPU topology, guest OS and host system.
func (d *qemu) cpuType(bs *qemuBootState) (string, error) {
	// Determine additional CPU flags.
	cpuExtensions := []string{}

	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
		// Use HyperV optimizations on x86_64 when not live-migrating.
		if !d.CanLiveMigrate() {
			// x86_64 can use hv_time to improve Windows guest performance.
			cpuExtensions = append(cpuExtensions, "hv_passthrough")
		} else {
			// Try to emulate hv_passthrough without the migration limitation. Of this set, particularly hv_time has a strong effect on I/O performance.
			cpuExtensions = append(cpuExtensions, "hv_relaxed", "hv_vpindex", "hv_runtime", "hv_time", "hv_synic", "hv_stimer", "hv_tlbflush", "hv_ipi", "hv_frequencies", "hv_stimer_direct", "hv_xmm_input", "hv_tlbflush_ext")
		}

		// x86_64 requires the use of topoext when SMT is used.
		if bs.CPUTopology.Threads > 1 {
			cpuExtensions = append(cpuExtensions, "topoext")
		}
	}

	cpuType := "host"

	// Handle CPU flags.
	if d.state.ServerClustered && d.CanLiveMigrate() {
		// Get the cluster group config.
		var groupConfig map[string]string
		err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Get the group name.
			clusterGroupName := d.localConfig["volatile.cluster.group"]
			if clusterGroupName == "" {
				clusterGroupName = "default"
			}

			// Try to get the cluster group.
			group, err := dbCluster.GetClusterGroup(ctx, tx.Tx(), clusterGroupName)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}

			// Fallback to default group.
			if errors.Is(err, sql.ErrNoRows) && clusterGroupName != "default" {
				group, err = dbCluster.GetClusterGroup(ctx, tx.Tx(), "default")
				if err != nil {
					return err
				}
			}

			// Get the config.
			groupConfig, err = dbCluster.GetClusterGroupConfig(ctx, tx.Tx(), group.ID)
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return "", err
		}

		// Get the local architecture name.
		archName, err := osarch.ArchitectureName(d.architecture)
		if err != nil {
			return "", err
		}

		// Set the cpu type and extensions.
		groupConfigBaseline := fmt.Sprintf("instances.vm.cpu.%s.baseline", archName)
		groupConfigFlags := fmt.Sprintf("instances.vm.cpu.%s.flags", archName)

		if groupConfig[groupConfigBaseline] != "" {
			// Apply group config if present.
			cpuType = groupConfig[groupConfigBaseline]
			cpuExtensions = append(cpuExtensions, util.SplitNTrimSpace(groupConfig[groupConfigFlags], ",", -1, true)...)
		} else if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
			// Apply automatic handling if on x86_64.
			cpuFlags, err := GetClusterCPUFlags(context.TODO(), d.state, nil, archName)
			if err != nil {
				return "", err
			}

			cpuType = "kvm64"
			cpuExtensions = append(cpuExtensions, cpuFlags...)
		}
	}

	// Turn off nested virtualization when security.nesting is disabled.
	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 && util.IsFalse(d.expandedConfig["security.nesting"]) {
		cpuExtensions = append(cpuExtensions, "-svm", "-vmx")
	}

	// Get the feature flags.
	info := DriverStatuses()[instancetype.VM].Info
	_, nested := info.Features["nested"]

	// Add +invtsc for fast TSC on x86 when not expected to be migratable and not nested.
	// The model itself stays migratable so that CPU features unknown to QEMU aren't passed through.
	if !nested && d.architecture == osarch.ARCH_64BIT_INTEL_X86 && !d.CanLiveMigrate() {
		cpuExtensions = append(cpuExtensions, "+invtsc")
	}

	// Some older OSes will kernel panic with SMAP enabled, so explicitly disable it if we detect those versions.
	osType, distro, version := osinfo.DetermineOSDetails(d.expandedConfig["image.os"], d.expandedConfig["image.release"])
	_, _, disableFlags := osinfo.GetOSQemuCompatibility(osType, distro, version)
	cpuExtensions = append(cpuExtensions, disableFlags...)

	if len(cpuExtensions) > 0 {
		cpuType += "," + strings.Join(cpuExtensions, ",")
	}

	return cpuType, nil
}

type qemuMemoryTopology struct {
	Base      int64   `json:"base"`
	Max       int64   `json:"max"`
	Extra     []int64 `json:"extra"`
	Anonymous bool    `json:"anonymous,omitempty"`
}

func (d *qemu) memoryTopology(bs *qemuBootState) (*qemuMemoryTopology, error) {
	// Configure memory limit.
	memSize := d.expandedConfig["limits.memory"]
	if memSize == "" {
		memSize = qemudefault.MemSize // Default if no memory limit specified.
	}

	memSizeBytes, err := ParseMemoryStr(memSize)
	if err != nil {
		return nil, fmt.Errorf("Invalid limits.memory value %q: %w", memSize, err)
	}

	// Set hotplug limits.
	// QEMU gives named x86_64 CPU models 40 physical bits unless told otherwise, so limit those to 39 bits (512GB).
	// Other architectures only support hotplug with CPU passthrough.

	var maxMemoryBytes int64
	cpuPhysBits := uint64(39)

	// Parse the CPU type and its physical address options.
	cpuType, cpuOptions, _ := strings.Cut(bs.CPUType, ",")
	hostPhysBits := cpuType == "host"

	for _, option := range strings.Split(cpuOptions, ",") {
		key, value, _ := strings.Cut(option, "=")
		if key == "phys-bits" {
			physBits, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("Invalid CPU option %q: %w", option, err)
			}

			cpuPhysBits = physBits
		} else if key == "host-phys-bits" && util.IsTrue(value) {
			hostPhysBits = true
		}
	}

	hotplugCapable := hostPhysBits || cpuType == "kvm64" || d.architecture == osarch.ARCH_64BIT_INTEL_X86

	limitsMemoryHotplug := d.expandedConfig["limits.memory.hotplug"]
	memoryHotplugEnabled := !util.IsFalse(limitsMemoryHotplug)

	// SEV-SNP guests terminate when memory gets added.
	if util.IsTrue(d.expandedConfig["security.sev"]) && util.IsTrue(d.expandedConfig["security.sev.policy.snp"]) {
		memoryHotplugEnabled = false
	}

	if d.GuestOS() == osinfo.FreeBSD {
		memoryHotplugEnabled = false

		// We handle the empty value a bit differently here, as FreeBSD doesn’t have memory hotplug.
		if !util.IsFalseOrEmpty(limitsMemoryHotplug) {
			return nil, errors.New("FreeBSD doesn't support setting 'limits.memory.hotplug'")
		}
	}

	if hotplugCapable && memoryHotplugEnabled {
		if !util.IsTrueOrEmpty(limitsMemoryHotplug) {
			maxMemoryBytes, err = units.ParseByteSizeString(limitsMemoryHotplug)
			if err != nil {
				return nil, err
			}

			if maxMemoryBytes < memSizeBytes {
				return nil, errors.New("'limits.memory.hotplug' value should be greater than or equal to 'limits.memory'")
			}
		}

		if maxMemoryBytes == 0 {
			// Attempt to get the CPU physical address space limits.
			cpu, err := resources.GetCPU()
			if err != nil {
				return nil, err
			}

			var lowestPhysBits uint64

			for _, socket := range cpu.Sockets {
				if socket.AddressSizes != nil && (socket.AddressSizes.PhysicalBits < lowestPhysBits || lowestPhysBits == 0) {
					lowestPhysBits = socket.AddressSizes.PhysicalBits
				}
			}

			// If a physical address size was detected, either align it with the VM (CPU passthrough) or use it as an upper bound.
			if lowestPhysBits > 0 && (hostPhysBits || lowestPhysBits < cpuPhysBits) {
				cpuPhysBits = lowestPhysBits
			}

			// Reduce the maximum by one bit to allow QEMU some headroom.
			cpuPhysBits--

			// Calculate the max memory limit, capped to 1TB.
			maxMemoryBytes = min(int64(math.Pow(2, float64(cpuPhysBits))), 1024*1024*1024*1024)

			// On standalone systems, further cap to the system's total memory.
			if !d.state.ServerClustered {
				totalMemory, err := linux.DeviceTotalMemory()
				if err != nil {
					return nil, err
				}

				maxMemoryBytes = totalMemory
			}

			// The AMD SEV firmware fails to boot with a larger hotplug range.
			if util.IsTrue(d.expandedConfig["security.sev"]) {
				maxMemoryBytes = min(maxMemoryBytes, 512*1024*1024*1024)
			}
		}

		// Allow the user to go past any expected limit.
		if maxMemoryBytes < memSizeBytes {
			maxMemoryBytes = memSizeBytes
		}
	} else {
		// Prevent memory hotplug.
		maxMemoryBytes = memSizeBytes
	}

	// Create the struct.
	memInfo := &qemuMemoryTopology{}
	memInfo.Base = memSizeBytes
	memInfo.Max = maxMemoryBytes

	return memInfo, nil
}

func (d *qemu) osVersionSpecificOptions() []cfg.Section {
	imageOS := d.expandedConfig["image.os"]
	imageRelease := d.expandedConfig["image.release"]

	osType, distro, version := osinfo.DetermineOSDetails(imageOS, imageRelease)

	supportsVioSCSI, supportsModernVioNet, _ := osinfo.GetOSQemuCompatibility(osType, distro, version)

	var conf []cfg.Section
	if !supportsModernVioNet {
		conf = append(conf, cfg.Section{
			Name: "global",
			Entries: map[string]string{
				"driver":   "virtio-net-pci",
				"property": "disable-legacy",
				"value":    "off",
			},
		})
	}

	if !supportsVioSCSI {
		conf = append(conf, cfg.Section{
			Name: "global",
			Entries: map[string]string{
				"driver":   "virtio-blk-pci",
				"property": "disable-legacy",
				"value":    "off",
			},
		})
	}

	if osType == osinfo.Windows {
		versionCode, _ := osinfo.MapWindowsVersionToAbbrev(version)
		if versionCode == "2k3" || versionCode == "xp" {
			conf = append(conf, cfg.Section{
				Name: "global",
				Entries: map[string]string{
					"driver":   "q35-pcihost",
					"property": "x-pci-hole64-fix",
					"value":    "off",
				},
			})
		}
	}

	return conf
}
