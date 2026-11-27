package drivers

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v4"
	"golang.org/x/sys/unix"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/cfg"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/qmp"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/state"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/resources"
	"github.com/lxc/incus/v7/shared/units"
)

// GetClusterCPUFlags returns the list of shared CPU flags across.
func GetClusterCPUFlags(ctx context.Context, s *state.State, servers []string, archName string) ([]string, error) {
	// Get the list of cluster members.
	var nodes []db.RaftNode
	err := s.DB.Node.Transaction(ctx, func(ctx context.Context, tx *db.NodeTx) error {
		var err error
		nodes, err = tx.GetRaftNodes(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}

	// Get all the CPU flags for the architecture.
	flagMembers := map[string]int{}
	coreCount := 0

	for _, node := range nodes {
		// Skip if not in the list of servers we're interested in.
		if servers != nil && !slices.Contains(servers, node.Name) {
			continue
		}

		// Get node resources.
		res, err := getNodeResources(s, node.Name, node.Address)
		if err != nil {
			logger.Errorf("Failed to get resources for CPU baseline on %q: %v", node.Name, err)
			continue
		}

		// Skip if not the correct architecture.
		if res.CPU.Architecture != archName {
			continue
		}

		// Add the CPU flags to the map.
		for _, socket := range res.CPU.Sockets {
			for _, core := range socket.Cores {
				coreCount += 1
				for _, flag := range core.Flags {
					flagMembers[flag] += 1
				}
			}
		}
	}

	// Get the host flags.
	info := DriverStatuses()[instancetype.VM].Info
	hostFlags, ok := info.Features["flags"].(map[string]bool)
	if !ok {
		// No CPU flags found.
		return nil, nil
	}

	// Build a set of flags common to all cores.
	flags := []string{}

	for k, v := range flagMembers {
		if v != coreCount {
			continue
		}

		hostVal, ok := hostFlags[k]
		if !ok || hostVal {
			continue
		}

		flags = append(flags, k)
	}

	return flags, nil
}

// ParseMemoryStr parses a human representation of memory value as int64 type.
func ParseMemoryStr(memory string) (valueInt int64, err error) {
	if strings.HasSuffix(memory, "%") {
		var percent, memoryTotal int64

		percent, err = strconv.ParseInt(strings.TrimSuffix(memory, "%"), 10, 64)
		if err != nil {
			return 0, err
		}

		memoryTotal, err = linux.DeviceTotalMemory()
		if err != nil {
			return 0, err
		}

		valueInt = (memoryTotal / 100) * percent
	} else {
		valueInt, err = units.ParseByteSizeString(memory)
	}

	return valueInt, err
}

func qemuEscapeCmdline(value string) string {
	return strings.ReplaceAll(value, ",", ",,")
}

// qemuMemoryBlockSize is the size hotplugged memory is rounded up to.
const qemuMemoryBlockSize = 128 * 1024 * 1024 // 128MiB

// roundUpToBlockSize returns the smallest multiple of blockSize greater than or equal to the input value.
func roundUpToBlockSize(value int64, blockSize int64) int64 {
	return ((value + blockSize - 1) / blockSize) * blockSize
}

// fileDataSize returns the number of bytes in the data regions of a regular file, leaving its holes out.
func fileDataSize(path string) (int64, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}

	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return -1, err
	}

	if !fi.Mode().IsRegular() {
		return -1, fmt.Errorf("%q is not a regular file", path)
	}

	var total int64
	var offset int64
	for offset < fi.Size() {
		data, err := unix.Seek(int(f.Fd()), offset, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break
		}

		// Count the rest of the file as data when holes can't be told apart.
		if err != nil {
			return total + fi.Size() - offset, nil
		}

		hole, err := unix.Seek(int(f.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			return total + fi.Size() - data, nil
		}

		total += hole - data
		offset = hole
	}

	return total, nil
}

// memoryConfigSectionToMap converts a memory object of type cfg.Section to type map[string]any.
func memoryConfigSectionToMap(section *cfg.Section) map[string]any {
	obj := map[string]any{}
	hostNodes := []int{}

	for key, value := range section.Entries {
		if strings.HasPrefix(key, "host-nodes") {
			hostNode, err := strconv.Atoi(value)
			if err != nil {
				continue
			}

			hostNodes = append(hostNodes, hostNode)
		} else if key == "size" {
			// Size in the config is specified in the format: 1024M, so the last character needs to be removed before parsing.
			memSizeMB, err := strconv.Atoi(value[:len(value)-1])
			if err != nil {
				continue
			}

			obj["size"] = roundUpToBlockSize(int64(memSizeMB)*1024*1024, qemuMemoryBlockSize)
		} else if key == "merge" || key == "dump" || key == "prealloc" || key == "share" || key == "reserve" {
			val := false
			if value == "on" {
				val = true
			}

			obj[key] = val
		} else {
			obj[key] = value
		}
	}

	if len(hostNodes) > 0 {
		obj["host-nodes"] = hostNodes
	}

	return obj
}

// extractTrailingNumber extracts the trailing number from a string.
// For example, given "dimm1", it returns 1.
func extractTrailingNumber(s string, prefix string) (int, error) {
	if !strings.HasPrefix(s, prefix) {
		return -1, fmt.Errorf("Prefix %s not found in %s", prefix, s)
	}

	trimmed := strings.TrimPrefix(s, prefix)
	num, err := strconv.Atoi(trimmed)
	if err != nil {
		return -1, err
	}

	return num, nil
}

// findNextDimmIndex finds the next available index for a pc-dimm device
// whose ID starts with the prefix "dimm".
func findNextDimmIndex(monitor *qmp.Monitor) (int, error) {
	devices, err := monitor.GetDimmDevices()
	if err != nil {
		return -1, err
	}

	index := -1
	for _, dev := range devices {
		i, err := extractTrailingNumber(dev.ID, "dimm")
		if err != nil {
			continue
		}

		if i > index {
			index = i
		}
	}

	return index + 1, nil
}

// findNextMemoryIndex finds the next available index for a memory object
// whose ID starts with the prefix "mem".
func findNextMemoryIndex(monitor *qmp.Monitor) (int, error) {
	memDevs, err := monitor.GetMemdev()
	if err != nil {
		return -1, err
	}

	memIndex := -1
	for _, mem := range memDevs {
		var index int
		index, err := extractTrailingNumber(mem.ID, "mem")
		if err != nil {
			continue
		}

		if index > memIndex {
			memIndex = index
		}
	}

	return memIndex + 1, nil
}

// getNodeResources returns the resources of a cluster member, using a local cache.
func getNodeResources(s *state.State, name string, address string) (*api.Resources, error) {
	resourcesPath := internalUtil.CachePath("resources", fmt.Sprintf("%s.yaml", name))

	// Check if cache is recent (less than 24 hours).
	fi, err := os.Stat(resourcesPath)
	if err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		res, err := loadCachedResources(resourcesPath)
		if err == nil {
			return res, nil
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	res, err := fetchNodeResources(s, name, address)
	if err != nil {
		// Fall back to the stale cache rather than leave the member out.
		cached, cacheErr := loadCachedResources(resourcesPath)
		if cacheErr != nil {
			return nil, err
		}

		logger.Warn("Using cached resources for cluster member", logger.Ctx{"name": name, "err": err})
		return cached, nil
	}

	// Cache the data.
	data, err := yaml.Dump(res, yaml.WithV2Defaults())
	if err == nil {
		_ = os.WriteFile(resourcesPath, data, 0o600)
	}

	return res, nil
}

// loadCachedResources reads a cached resources file.
func loadCachedResources(path string) (*api.Resources, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var res api.Resources
	err = yaml.Load(data, &res)
	if err != nil {
		return nil, err
	}

	return &res, nil
}

// fetchNodeResources gets the current resources of a cluster member.
func fetchNodeResources(s *state.State, name string, address string) (*api.Resources, error) {
	// Handle the local node.
	if name == s.ServerName {
		return resources.GetResources()
	}

	// Handle remote nodes.
	client, err := cluster.Connect(address, s.Endpoints.NetworkCert(), s.ServerCert(), nil, true)
	if err != nil {
		return nil, err
	}

	return client.GetServerResources()
}

type qcow2BlockdevKind int

const (
	backingBlockdevKind qcow2BlockdevKind = iota
	rootBlockdevKind
	overlayBlockdevKind
)

type qcow2BlockdevInfo struct {
	name  string
	kind  qcow2BlockdevKind
	index int
}

// classifyQcow2Blockdev classifies a qcow2 backing, root or overlay node, recognizing the older underscore names too.
func classifyQcow2Blockdev(name string, rootDevName string) (*qcow2BlockdevInfo, bool) {
	if name == rootDevName {
		return &qcow2BlockdevInfo{name: name, kind: rootBlockdevKind, index: 0}, true
	}

	patterns := []struct {
		prefix string
		kind   qcow2BlockdevKind
	}{
		{derivedBlockNodeName(rootDevName, "backing"), backingBlockdevKind},
		{derivedBlockNodeName(rootDevName, "overlay"), overlayBlockdevKind},
		{rootDevName + "_backing", backingBlockdevKind},
		{rootDevName + "_overlay", overlayBlockdevKind},
	}

	for _, pattern := range patterns {
		re := regexp.MustCompile(fmt.Sprintf(`^%s(\d+)$`, regexp.QuoteMeta(pattern.prefix)))

		m := re.FindStringSubmatch(name)
		if m != nil {
			i, _ := strconv.Atoi(m[1])
			return &qcow2BlockdevInfo{name: name, kind: pattern.kind, index: i}, true
		}
	}

	return nil, false
}

// filterAndSortQcow2Blockdevs selects qcow2 related block devices and sorts them in the correct order.
// Backing blockdevs with higher indices represent older layers, while higher-index overlays represent newer layers.
func filterAndSortQcow2Blockdevs(names []string, rootDevName string) []string {
	items := make([]qcow2BlockdevInfo, 0, len(names))

	for _, n := range names {
		info, ok := classifyQcow2Blockdev(n, rootDevName)
		if ok {
			items = append(items, *info)
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].kind != items[j].kind {
			return items[i].kind < items[j].kind
		}

		if items[i].kind == backingBlockdevKind {
			return items[i].index > items[j].index
		}

		return items[i].index < items[j].index
	})

	result := make([]string, len(items))
	for i, it := range items {
		result[i] = it.name
	}

	return result
}

// derivedBlockNodeName returns the name of a helper block node tied to a device node, using a dash that encoded device names can't contain alone.
func derivedBlockNodeName(nodeName string, suffix string) string {
	base := strings.TrimPrefix(nodeName, qemuBlockDevIDPrefix)

	// Keep room for the suffix within the 31 characters QEMU allows for node names.
	if len(base) > 12 {
		// Hashes may contain dashes, swap them out so the separator stays unambiguous.
		base = strings.ReplaceAll(internalInstance.HashName(base, 12), "-", "_")
	}

	return fmt.Sprintf("%s%s-%s", qemuBlockDevIDPrefix, base, suffix)
}

// ephemeralSnapshotName returns the node name of the temporary snapshot of a disk.
func ephemeralSnapshotName(nodeName string) string {
	return derivedBlockNodeName(nodeName, "snap")
}

// ephemeralSnapshotFileName returns the node name of the file behind a temporary snapshot.
func ephemeralSnapshotFileName(snapshotNode string) string {
	return snapshotNode + "-file"
}

// migrationNBDTarget returns the node name of the NBD client used to migrate a disk.
func migrationNBDTarget(nodeName string) string {
	return derivedBlockNodeName(nodeName, "nbd")
}

// qcow2OverlayName returns the node name of a numbered qcow2 overlay of a disk.
func qcow2OverlayName(nodeName string, index int) string {
	return derivedBlockNodeName(nodeName, fmt.Sprintf("overlay%d", index))
}

// qcow2BackingName returns the node name of a numbered qcow2 backing layer of a disk.
func qcow2BackingName(nodeName string, index int) string {
	return derivedBlockNodeName(nodeName, fmt.Sprintf("backing%d", index))
}
