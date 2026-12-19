package instance

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/flosch/pongo2/v6"

	scriptletLoad "github.com/lxc/incus/v7/internal/server/scriptlet/load"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/validate"
)

// IsSnapshotPattern checks that a snapshot name pattern is a valid template.
func IsSnapshotPattern(value string) error {
	_, err := pongo2.FromString(value)
	if err != nil {
		return fmt.Errorf("Invalid snapshot pattern: %w", err)
	}

	return nil
}

// IsUserConfig returns true if the config key is a user configuration.
func IsUserConfig(key string) bool {
	return strings.HasPrefix(key, "user.")
}

// isSyscallList validates a list of syscall names, each with an optional seccomp action other than notify.
func isSyscallList(value string) error {
	for line := range strings.SplitSeq(value, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		if !isSyscallName(fields[0]) {
			return fmt.Errorf("Invalid syscall name %q", fields[0])
		}

		if len(fields) > 1 && !slices.Contains([]string{"allow", "errno", "kill", "trap", "log"}, fields[1]) {
			return fmt.Errorf("Invalid syscall action %q", fields[1])
		}
	}

	return nil
}

// isSyscallName checks that a string is made of the characters found in a syscall name.
func isSyscallName(name string) bool {
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}

	return true
}

// isNvidiaConfigValue rejects line breaks that would allow injecting arbitrary directives into the generated LXC configuration.
func isNvidiaConfigValue(value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return errors.New("NVIDIA configuration values cannot contain line breaks")
	}

	return nil
}

// isOCIConfigValue rejects line breaks that would allow injecting arbitrary lines into the LXC config.
func isOCIConfigValue(value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return errors.New("OCI configuration values cannot contain line breaks")
	}

	return nil
}

// isResolvConfValue rejects line breaks that would allow injecting arbitrary lines into the generated resolv.conf.
func isResolvConfValue(value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return errors.New("Value cannot contain line breaks")
	}

	return nil
}

// ConfigVolatilePrefix indicates the prefix used for volatile config keys.
const ConfigVolatilePrefix = "volatile."

// volatileRebarSizeKey matches the volatile keys recording the original size of a resizable BAR.
var volatileRebarSizeKey = regexp.MustCompile(`\.last_state\.rebar\.[0-5]\.size$`)

// HugePageSizeKeys is a list of known hugepage size configuration keys.
var HugePageSizeKeys = [...]string{"limits.hugepages.64KB", "limits.hugepages.1MB", "limits.hugepages.2MB", "limits.hugepages.1GB"}

// HugePageSizeSuffix contains the list of known hugepage size suffixes.
var HugePageSizeSuffix = [...]string{"64KB", "1MB", "2MB", "1GB"}

// InstanceConfigKeysAny is a map of config key to validator. (keys applying to containers AND virtual machines).
var InstanceConfigKeysAny = map[string]func(value string) error{
	// gendoc:generate(entity=instance, group=boot, key=boot.autorestart)
	// If set to `true` will attempt up to 10 restarts over a 1 minute period upon unexpected instance exit.
	// ---
	//  type: bool
	//  liveupdate: no
	//  shortdesc: Whether to automatically restart an instance on unexpected exit
	"boot.autorestart": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=boot, key=boot.autostart)
	// If unset or set to `last-state`, restores the last state.
	// ---
	//  type: bool
	//  liveupdate: no
	//  shortdesc: Whether to always start the instance when the daemon starts
	"boot.autostart": validate.Optional(validate.Or(validate.IsBool, validate.IsOneOf("last-state"))),

	// gendoc:generate(entity=instance, group=boot, key=boot.autostart.delay)
	// The number of seconds to wait after the instance started before starting the next one in its project.
	// ---
	//  type: integer
	//  defaultdesc: 0
	//  liveupdate: no
	//  shortdesc: Delay after starting the instance
	"boot.autostart.delay": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=boot, key=boot.autostart.priority)
	// The instance with the highest value is started first.
	// Instances without a priority set will be started (with some parallelism) ahead of
	// instances with a priority set.
	// The order only applies within a project, projects are started in parallel.
	// ---
	//  type: integer
	//  liveupdate: no
	//  shortdesc: What order to start the instances in
	"boot.autostart.priority": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=boot, key=boot.stop.priority)
	// The instance with the highest value is shut down first.
	// The order only applies within a project, projects are shut down in parallel.
	// ---
	//  type: integer
	//  defaultdesc: 0
	//  liveupdate: no
	//  shortdesc: What order to shut down the instances in
	"boot.stop.priority": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=boot, key=boot.host_shutdown_action)
	// Action to take on host shut down
	//
	// Valid values are: `stop`, `force-stop` or `stateful-stop`
	// ---
	//  type: string
	//  defaultdesc: stop
	//  liveupdate: yes
	//  shortdesc: What action to take on the instance when the host is shut down
	"boot.host_shutdown_action": validate.Optional(validate.IsOneOf("stop", "force-stop", "stateful-stop")),

	// gendoc:generate(entity=instance, group=boot, key=boot.host_shutdown_timeout)
	// Number of seconds to wait for the instance to shut down before it is force-stopped.
	// ---
	//  type: integer
	//  defaultdesc: 30
	//  liveupdate: yes
	//  shortdesc: How long to wait for the instance to shut down
	"boot.host_shutdown_timeout": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=cloud-init, key=cloud-init.network-config)
	// The content is used as seed value for `cloud-init`.
	// ---
	//  type: string
	//  defaultdesc: `DHCP on eth0`
	//  liveupdate: no
	//  condition: If supported by image
	//  shortdesc: Network configuration for `cloud-init`
	"cloud-init.network-config": validate.Optional(validate.IsYAML),

	// gendoc:generate(entity=instance, group=cloud-init, key=cloud-init.user-data)
	// The content is used as seed value for `cloud-init`.
	// ---
	//  type: string
	//  defaultdesc: `#cloud-config`
	//  liveupdate: no
	//  condition: If supported by image
	//  shortdesc: User data for `cloud-init`
	"cloud-init.user-data": validate.Optional(validate.IsCloudInitUserData),

	// gendoc:generate(entity=instance, group=cloud-init, key=cloud-init.vendor-data)
	// The content is used as seed value for `cloud-init`.
	// ---
	//  type: string
	//  defaultdesc: `#cloud-config`
	//  liveupdate: no
	//  condition: If supported by image
	//  shortdesc: Vendor data for `cloud-init`
	"cloud-init.vendor-data": validate.Optional(validate.IsCloudInitUserData),

	// gendoc:generate(entity=instance, group=cloud-init, key=user.network-config)
	//
	// ---
	//  type: string
	//  defaultdesc: `DHCP on eth0`
	//  liveupdate: no
	//  condition: If supported by image
	//  shortdesc: Legacy version of `cloud-init.network-config`

	// gendoc:generate(entity=instance, group=cloud-init, key=user.user-data)
	//
	// ---
	//  type: string
	//  defaultdesc: `#cloud-config`
	//  liveupdate: no
	//  condition: If supported by image
	//  shortdesc: Legacy version of `cloud-init.user-data`

	// gendoc:generate(entity=instance, group=cloud-init, key=user.vendor-data)
	//
	// ---
	//  type: string
	//  defaultdesc: `#cloud-config`
	//  liveupdate: no
	//  condition: If supported by image
	//  shortdesc: Legacy version of `cloud-init.vendor-data`

	// gendoc:generate(entity=instance, group=miscellaneous, key=cluster.evacuate)
	// The `cluster.evacuate` provides control over how instances are handled when a cluster member is being
	// evacuated.
	//
	// Available Modes:
	//   - `auto` *(default)*: The system will automatically decide the best evacuation method based on the
	//      instance's type and configured devices:
	//     + If any device is not suitable for migration, the instance will not be migrated (only stopped).
	//     + Live migration will be used only for virtual machines with the `migration.stateful` setting
	//       enabled and for which all its devices can be migrated as well.
	//   - `live-migrate`: Instances are live-migrated to another server. This means the instance remains running
	//      and operational during the migration process, ensuring minimal disruption.
	//   - `refresh-migrate`: Instances are migrated to another server through a series of incremental
	//      transfers, keeping the instance running until the last one. This isn't a live migration, but the
	//      downtime is limited to the final transfer. Only supported for containers.
	//   - `migrate`: In this mode, instances are migrated to another server in the cluster. The migration
	//      process will not be live, meaning there will be a brief downtime for the instance during the
	//      migration.
	//   -  `stop`: Instances are not migrated. Instead, they are stopped on the current server.
	//   -  `stateful-stop`: Instances are not migrated. Instead, they are stopped on the current server
	//      but with their runtime state (memory) stored on disk for resuming on restore.
	//   -  `force-stop`: Instances are not migrated. Instead, they are forcefully stopped.
	//
	// See {ref}`cluster-evacuate` for more information.
	// ---
	//  type: string
	//  defaultdesc: `auto`
	//  liveupdate: yes
	//  shortdesc: What to do when evacuating the instance
	"cluster.evacuate": validate.Optional(validate.IsOneOf("auto", "migrate", "live-migrate", "refresh-migrate", "stop", "stateful-stop", "force-stop")),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.cpu)
	// A number or a specific range of CPUs to expose to the instance.
	// For virtual machines, a CPU topology of the form `sockets=2,cores=4,threads=2` may also be provided.
	//
	// See {ref}`instance-options-limits-cpu` for more information.
	// ---
	//  type: string
	//  defaultdesc: 1 (VMs)
	//  liveupdate: yes
	//  shortdesc: Which CPUs to expose to the instance
	"limits.cpu": validate.Optional(func(value string) error {
		// A CPU topology (e.g. "sockets=2,cores=4,threads=2") is only valid for VMs and is
		// rejected for containers later on, once the instance type is known.
		if strings.Contains(value, "=") {
			return validate.IsValidCPUTopology(value)
		}

		return validate.IsValidCPUSet(value)
	}),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.cpu.nodes)
	// A comma-separated list of NUMA node IDs or ranges to place the instance CPUs on.
	// Alternatively, the value `balanced` may be used to have Incus pick the least busy NUMA node on startup.
	//
	// See {ref}`instance-options-limits-cpu-container` for more information.
	// ---
	//  type: string
	//  liveupdate: yes (containers only)
	//  shortdesc: Which NUMA nodes to place the instance CPUs on
	"limits.cpu.nodes": validate.Optional(validate.Or(validate.IsValidCPUSet, validate.IsOneOf("0", "balanced"))),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.disk.priority)
	// Controls how much priority to give to the instance's I/O requests when under load.
	//
	// Specify an integer between 0 and 10.
	// ---
	//  type: integer
	//  defaultdesc: `5` (medium)
	//  liveupdate: yes (containers only)
	//  shortdesc: Priority of the instance's I/O requests
	"limits.disk.priority": validate.Optional(validate.IsPriority),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.memory)
	// Percentage of the host's memory or a fixed value in bytes.
	// Various suffixes are supported.
	//
	// See {ref}`instances-limit-units` for details.
	// ---
	//  type: string
	//  defaultdesc: `1GiB` (VMs)
	//  liveupdate: yes
	//  shortdesc: Usage limit for the host's memory
	"limits.memory": func(value string) error {
		if value == "" {
			return nil
		}

		before, ok := strings.CutSuffix(value, "%")
		if ok {
			num, err := strconv.ParseInt(before, 10, 64)
			if err != nil {
				return err
			}

			if num == 0 {
				return errors.New("Memory limit can't be 0%")
			}

			return nil
		}

		num, err := units.ParseByteSizeString(value)
		if err != nil {
			return err
		}

		if num == 0 {
			return errors.New("Memory limit can't be 0")
		}

		return nil
	},

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.memory.oom_priority)
	// Specify an integer between -1000 and 1000.
	// A negative value makes the instance less likely to be killed by the Out Of Memory killer,
	// while a positive value makes it more likely to be killed.
	// The default value of 0 means no adjustment to the Out Of Memory score.
	// ---
	//	type: integer
	//	defaultdesc: `0`
	//	liveupdate: yes
	//	shortdesc: Out Of Memory killer priority adjustment for the instance
	"limits.memory.oom_priority": validate.Optional(validate.IsOOMPriority),

	// gendoc:generate(entity=instance, group=migration, key=migration.stateful)
	// Enabling this option prevents the use of some features that are incompatible with it.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  shortdesc: Whether to allow for stateful stop/start and snapshots
	"migration.stateful": validate.Optional(validate.IsBool),

	// Caller is responsible for full validation of any raw.* value.

	// gendoc:generate(entity=instance, group=raw, key=raw.apparmor)
	// The specified entries are appended to the generated profile.
	// ---
	//  type: blob
	//  liveupdate: yes (containers only)
	//  shortdesc: AppArmor profile entries
	"raw.apparmor": validate.IsAny,

	// gendoc:generate(entity=instance, group=raw, key=raw.idmap)
	// For example: `both 1000 1000`
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: Raw idmap configuration
	"raw.idmap": validate.IsAny,

	// gendoc:generate(entity=instance, group=security, key=security.guestapi)
	// See {ref}`dev-incus` for more information.
	// ---
	//  type: bool
	//  defaultdesc: `true`
	//  liveupdate: yes
	//  shortdesc: Whether `/dev/incus` is present in the instance
	"security.guestapi": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.nesting)
	// For containers, this controls whether Incus (nested) can be run inside of the instance.
	// For virtual machines, setting this to `false` disables nested virtualization (turns off the `svm` and `vmx` CPU flags).
	// Explicitly setting this to `true` on a virtual machine also makes it use non-shared memory (allowing transparent huge pages) unless a device requires shared memory, see {ref}`performance-tuning-vm-memory`.
	// ---
	//  type: bool
	//  defaultdesc: `false` (containers), `true` (VMs)
	//  liveupdate: yes (containers only)
	//  shortdesc: Whether to allow nesting inside of the instance
	"security.nesting": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.protection.delete)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: yes
	//  shortdesc: Prevents the instance from being deleted
	"security.protection.delete": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.protection.start)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: yes
	//  shortdesc: Prevents the instance from being started
	"security.protection.start": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.tags)
	// Tags are made of lowercase letters, digits, dots, dashes and underscores and are at most 64 characters long.
	// They are exposed to the authorization backend but don't affect Incus' own authorization decisions.
	// ---
	//  type: string
	//  liveupdate: yes
	//  shortdesc: Comma-separated list of security tags for the authorization backend
	"security.tags": validate.Optional(validate.IsSecurityTagList),

	// gendoc:generate(entity=instance, group=security, key=security.selinux.type)
	// Override the SELinux file type used for labeling instance storage.
	// ---
	//	type: string
	//	defaultdesc: auto-detected (`container_file_t` for containers, `qemu_image_t` or `svirt_image_t` for VMs)
	//	liveupdate: no
	//	condition: container or virtual machine
	//	shortdesc: SELinux file type override
	"security.selinux.type": validate.Optional(validate.IsSELinuxType),

	// gendoc:generate(entity=instance, group=security, key=security.selinux.domain)
	// Override the SELinux process domain for the instance.
	// ---
	//	type: string
	//	defaultdesc: auto-detected (`container_init_t` or `spc_t` for containers, `qemu_t` or `svirt_t` for VMs)
	//	liveupdate: no
	//	condition: container or virtual machine
	//	shortdesc: SELinux process domain override
	"security.selinux.domain": validate.Optional(validate.IsSELinuxType),

	// gendoc:generate(entity=instance, group=security, key=security.selinux.label_rootfs)
	// Control SELinux rootfs labeling behavior.
	// The default (`auto`) will label rootfs files if it is required. Labeling will be skipped
	// only if `security.selinux.level` is explicitly set for the instance, it is not started for
	// the first time and the persisted SELinux context is still valid.
	// Setting to `always` will label rootfs files on every start and `never` will never touch any
	// file labels in the rootfs.
	// ---
	//	type: string
	//	defaultdesc: `auto`
	//	liveupdate: no
	//	condition: container
	//	shortdesc: SELinux rootfs labeling mode (auto, always, never)
	"security.selinux.label_rootfs": validate.Optional(validate.IsOneOf("auto", "always", "never")),

	// gendoc:generate(entity=instance, group=security, key=security.selinux.level)
	// Override the SELinux MCS level for the instance.
	// This key must only be set on individual instances, never on profiles,
	// since using the same MCS level across instances breaks isolation.
	// Values set via profiles are ignored.
	// ---
	//	type: string
	//	defaultdesc: auto-generated
	//	liveupdate: no
	//	condition: container or virtual machine
	//	shortdesc: SELinux MCS level override
	"security.selinux.level": validate.Optional(validate.IsSELinuxLevel),

	// gendoc:generate(entity=instance, group=snapshots, key=snapshots.schedule)
	// Specify either a cron expression (`<minute> <hour> <dom> <month> <dow>`), a comma-and-space-separated list of schedule aliases (`@startup`, `@hourly`, `@daily`, `@midnight`, `@weekly`, `@monthly`, `@annually`, `@yearly`), or leave empty to disable automatic snapshots.
	//
	// Note that unlike most other configuration keys, this one must be comma-and-space-separated and not just comma-separated as cron expression can themselves contain commas.
	//
	// ---
	//  type: string
	//  defaultdesc: empty
	//  liveupdate: no
	//  shortdesc: Schedule for automatic instance snapshots
	"snapshots.schedule": validate.Optional(validate.IsCron([]string{"@hourly", "@daily", "@midnight", "@weekly", "@monthly", "@annually", "@yearly", "@startup", "@never"})),

	// gendoc:generate(entity=instance, group=snapshots, key=snapshots.schedule.stopped)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  shortdesc: Whether to automatically snapshot stopped instances
	"snapshots.schedule.stopped": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=snapshots, key=snapshots.pattern)
	// Specify a Pongo2 template string that represents the snapshot name.
	// This template is used for scheduled snapshots and for unnamed snapshots.
	//
	// See {ref}`instance-options-snapshots-names` for more information.
	// ---
	//  type: string
	//  defaultdesc: `snap%d`
	//  liveupdate: no
	//  shortdesc: Template for the snapshot name
	"snapshots.pattern": IsSnapshotPattern,

	// gendoc:generate(entity=instance, group=snapshots, key=snapshots.expiry)
	// Specify an expression like `1M 2H 3d 4w 5m 6y`.
	//
	// This value is used to compute the expiry date of newly created snapshots.
	// It is added to the current time when a snapshot is taken, and the resulting timestamp is stored as that snapshot's individual expiry date.
	// Changing this value only affects snapshots created after the change; the expiry date of existing snapshots is not modified.
	//
	// The supported units are `S` (seconds), `M` (minutes), `H` (hours), `d` (days), `w` (weeks), `m` (months) and `y` (years).
	// ---
	//  type: string
	//  liveupdate: no
	//  shortdesc: When newly created snapshots are to be deleted
	"snapshots.expiry": func(value string) error {
		// Validate expression
		_, err := GetExpiry(time.Time{}, value)
		return err
	},

	// gendoc:generate(entity=instance, group=snapshots, key=snapshots.expiry.manual)
	// Specify an expression like `1M 2H 3d 4w 5m 6y`.
	//
	// This value is used to compute the expiry date of newly created snapshots that are not created through scheduling.
	// It is added to the current time when a snapshot is taken, and the resulting timestamp is stored as that snapshot's individual expiry date.
	// Changing this value only affects snapshots created after the change; the expiry date of existing snapshots is not modified.
	//
	// See {config:option}`instance-snapshots:snapshots.expiry` for the supported units.
	// ---
	//  type: string
	//  liveupdate: no
	//  shortdesc: When newly created snapshots are to be deleted (for those not created through scheduling)
	"snapshots.expiry.manual": func(value string) error {
		// Validate expression
		_, err := GetExpiry(time.Time{}, value)
		return err
	},

	// Volatile keys.

	// gendoc:generate(entity=instance, group=volatile, key=volatile.apply_template)
	// The template with the given name is triggered upon next startup.
	// ---
	//  type: string
	//  shortdesc: Template hook
	"volatile.apply_template": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.base_image)
	// The hash of the image that the instance was created from (empty if the instance was not created from an image).
	// ---
	//  type: string
	//  shortdesc: Hash of the base image
	"volatile.base_image": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.cloud_init.instance-id)
	//
	// ---
	//  type: string
	//  shortdesc: `instance-id` (UUID) exposed to `cloud-init`
	"volatile.cloud-init.instance-id": validate.Optional(validate.IsUUID),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.cluster.group)
	// The cluster group(s) that the instance was restricted to at creation time.
	// This is used during re-scheduling events like an evacuation to keep the instance within the requested set.
	// ---
	//  type: string
	//  shortdesc: The original cluster group for the instance
	"volatile.cluster.group": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.cpu.nodes)
	// The NUMA node that was selected for the instance.
	// ---
	//  type: string
	//  shortdesc: Instance NUMA node
	"volatile.cpu.nodes": validate.Optional(validate.Or(validate.IsValidCPUSet, validate.IsOneOf("0", "balanced"))),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.evacuate.origin)
	// The cluster member that the instance lived on before evacuation.
	// ---
	//  type: string
	//  shortdesc: The origin of the evacuated instance
	"volatile.evacuate.origin": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.last_state.power)
	//
	// ---
	//  type: string
	//  shortdesc: Instance state as of last host shutdown
	"volatile.last_state.power": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.last_state.ready)
	//
	// ---
	//  type: string
	//  shortdesc: Instance marked itself as ready
	"volatile.last_state.ready": validate.IsBool,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.last_state.agent)
	//
	// ---
	//  type: string
	//  shortdesc: Last recorded instance agent state
	"volatile.last_state.agent": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.last_state.agent.once)
	//
	// ---
	//  type: bool
	//  shortdesc: Whether the agent has been seen at least once since last boot
	"volatile.last_state.agent.once": validate.IsBool,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.rebalance.last_move)
	//
	// ---
	//  type: integer
	//  shortdesc: Timestamp of last move by automatic live-migration
	"volatile.rebalance.last_move": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.uuid)
	// The instance UUID is globally unique across all servers and projects.
	// ---
	//  type: string
	//  shortdesc: Instance UUID
	"volatile.uuid": validate.Optional(validate.IsUUID),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.uuid.generation)
	// The instance generation UUID changes whenever the instance's place in time moves backwards.
	// It is globally unique across all servers and projects.
	// ---
	//  type: string
	//  shortdesc: Instance generation UUID
	"volatile.uuid.generation": validate.Optional(validate.IsUUID),

	// Persisted SELinux context for this instance.
	// ---
	//  type: string
	//  shortdesc: Full SELinux context
	"volatile.selinux.context": validate.Optional(validate.IsAny),
}

// InstanceConfigKeysContainer is a map of config key to validator. (keys applying to containers only).
var InstanceConfigKeysContainer = map[string]func(value string) error{
	// gendoc:generate(entity=instance, group=resource-limits, key=limits.cpu.allowance)
	// To control how much of the CPU can be used, specify either a percentage (`50%`) for a soft limit
	// or a chunk of time (`25ms/100ms`) for a hard limit.
	//
	// See {ref}`instance-options-limits-cpu-container` for more information.
	// ---
	//  type: string
	//  defaultdesc: 100%
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: How much of the CPU can be used
	"limits.cpu.allowance": func(value string) error {
		if value == "" {
			return nil
		}

		before, ok := strings.CutSuffix(value, "%")
		if ok {
			// Percentage based allocation
			_, err := strconv.Atoi(before)
			if err != nil {
				return err
			}

			return nil
		}

		// Time based allocation
		fields := strings.SplitN(value, "/", 2)
		if len(fields) != 2 {
			return fmt.Errorf("Invalid allowance: %s", value)
		}

		_, err := strconv.Atoi(strings.TrimSuffix(fields[0], "ms"))
		if err != nil {
			return err
		}

		_, err = strconv.Atoi(strings.TrimSuffix(fields[1], "ms"))
		if err != nil {
			return err
		}

		return nil
	},

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.cpu.priority)
	// When overcommitting resources, specify the CPU scheduling priority compared to other instances that share the same CPUs.
	// Specify an integer between 0 and 10.
	//
	// See {ref}`instance-options-limits-cpu-container` for more information.
	// ---
	//  type: integer
	//  defaultdesc: `10` (maximum)
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: CPU scheduling priority compared to other instances
	"limits.cpu.priority": validate.Optional(validate.IsPriority),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.hugepages.64KB)
	// Fixed value (in bytes) to limit the number of 64 KB huge pages.
	// Various suffixes are supported (see {ref}`instances-limit-units`).
	//
	// See {ref}`instance-options-limits-hugepages` for more information.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Limit for the number of 64 KB huge pages
	"limits.hugepages.64KB": validate.Optional(validate.IsSize),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.hugepages.1MB)
	// Fixed value (in bytes) to limit the number of 1 MB huge pages.
	// Various suffixes are supported (see {ref}`instances-limit-units`).
	//
	// See {ref}`instance-options-limits-hugepages` for more information.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Limit for the number of 1 MB huge pages
	"limits.hugepages.1MB": validate.Optional(validate.IsSize),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.hugepages.2MB)
	// Fixed value (in bytes) to limit the number of 2 MB huge pages.
	// Various suffixes are supported (see {ref}`instances-limit-units`).
	//
	// See {ref}`instance-options-limits-hugepages` for more information.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Limit for the number of 2 MB huge pages
	"limits.hugepages.2MB": validate.Optional(validate.IsSize),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.hugepages.1GB)
	// Fixed value (in bytes) to limit the number of 1 GB huge pages.
	// Various suffixes are supported (see {ref}`instances-limit-units`).
	//
	// See {ref}`instance-options-limits-hugepages` for more information.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Limit for the number of 1 GB huge pages
	"limits.hugepages.1GB": validate.Optional(validate.IsSize),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.memory.enforce)
	// If the instance's memory limit is `hard`, the instance cannot exceed its limit.
	// If it is `soft`, the instance can exceed its memory limit when extra host memory is available.
	// ---
	//  type: string
	//  defaultdesc: `hard`
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Whether the memory limit is `hard` or `soft`
	"limits.memory.enforce": validate.Optional(validate.IsOneOf("soft", "hard")),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.memory.swap)
	// When set to `true` or `false`, it controls whether the container is likely to get some of
	// its memory swapped by the kernel. Alternatively, it can be set to a bytes value which will
	// then allow the container to make use of additional memory through swap.
	//
	// Support for this is limited on cgroup2 systems due to lack of swap priority control.
	// ---
	//  type: string
	//  defaultdesc: `true`
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Control swap usage by the instance
	"limits.memory.swap": validate.Optional(validate.Or(validate.IsBool, validate.IsSize)),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.memory.swap.priority)
	// Specify an integer between 0 and 10.
	// The higher the value, the less likely the instance is to be swapped to disk.
	//
	// This currently doesn't have any effect on cgroup2 systems.
	// ---
	//  type: integer
	//  defaultdesc: `10` (maximum)
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Prevents the instance from being swapped to disk
	"limits.memory.swap.priority": validate.Optional(validate.IsPriority),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.processes)
	// If left empty, no limit is set.
	// ---
	//  type: integer
	//  defaultdesc: empty
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Maximum number of processes that can run in the instance
	"limits.processes": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=miscellaneous, key=linux.kernel_modules)
	// Specify the kernel modules as a comma-separated list.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Kernel modules to load before starting the instance
	"linux.kernel_modules": validate.IsAny,

	// gendoc:generate(entity=instance, group=migration, key=migration.incremental.memory)
	// Using incremental memory transfer of the instance's memory can reduce downtime.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Whether to use incremental memory transfer
	"migration.incremental.memory": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=migration, key=migration.incremental.memory.iterations)
	//
	// ---
	//  type: integer
	//  defaultdesc: `10`
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Maximum number of transfer operations to go through before stopping the instance
	"migration.incremental.memory.iterations": validate.Optional(validate.IsUint32),

	// gendoc:generate(entity=instance, group=migration, key=migration.incremental.memory.goal)
	//
	// ---
	//  type: integer
	//  defaultdesc: `70`
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Percentage of memory to have in sync before stopping the instance
	"migration.incremental.memory.goal": validate.Optional(validate.IsUint32),

	// gendoc:generate(entity=instance, group=nvidia, key=nvidia.runtime)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to pass the host NVIDIA and CUDA runtime libraries into the instance
	"nvidia.runtime": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=nvidia, key=nvidia.driver.capabilities)
	// The specified driver capabilities are used to set `libnvidia-container NVIDIA_DRIVER_CAPABILITIES`.
	// This is a comma-separated list of `compute`, `compat32`, `display`, `graphics`, `ngx`, `utility` and `video`, or `all`.
	// ---
	//  type: string
	//  defaultdesc: `compute,utility`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: What driver capabilities the instance needs
	"nvidia.driver.capabilities": validate.Optional(isNvidiaConfigValue, validate.IsListOf(validate.IsOneOf("all", "compute", "compat32", "display", "graphics", "ngx", "utility", "video"))),

	// gendoc:generate(entity=instance, group=nvidia, key=nvidia.require.cuda)
	// The specified version expression is used to set `libnvidia-container NVIDIA_REQUIRE_CUDA`.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Required CUDA version
	"nvidia.require.cuda": isNvidiaConfigValue,

	// gendoc:generate(entity=instance, group=nvidia, key=nvidia.require.driver)
	// The specified version expression is used to set `libnvidia-container NVIDIA_REQUIRE_DRIVER`.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Required driver version
	"nvidia.require.driver": isNvidiaConfigValue,

	// gendoc:generate(entity=instance, group=oci, key=oci.entrypoint)
	// Override the entry point of an OCI container.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: OCI container
	//  shortdesc: Entry point
	"oci.entrypoint": isOCIConfigValue,

	// gendoc:generate(entity=instance, group=oci, key=oci.cwd)
	// Override the working directory of an OCI container.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: OCI container
	//  shortdesc: Working directory
	"oci.cwd": validate.Optional(validate.IsAbsFilePath, isOCIConfigValue),

	// gendoc:generate(entity=instance, group=oci, key=oci.gid)
	// Override the GID of the process run in an OCI container.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: OCI container
	//  shortdesc: Process GID
	"oci.gid": validate.Optional(validate.IsUint32),

	// gendoc:generate(entity=instance, group=oci, key=oci.uid)
	// Override the UID of the process run in an OCI container.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: OCI container
	//  shortdesc: Process UID
	"oci.uid": validate.Optional(validate.IsUint32),

	// gendoc:generate(entity=instance, group=oci, key=oci.dns.nameservers)
	// Comma-separated list of name server addresses for `resolv.conf`.
	// When set, name servers received over DHCP are ignored.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: OCI container
	//  shortdesc: DNS name servers
	"oci.dns.nameservers": validate.Optional(validate.IsListOf(validate.IsNetworkAddress)),

	// gendoc:generate(entity=instance, group=oci, key=oci.dns.domain)
	// Domain name for `resolv.conf`.
	// When set, the domain name received over DHCP is ignored.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: OCI container
	//  shortdesc: DNS domain
	"oci.dns.domain": validate.Optional(isResolvConfValue),

	// gendoc:generate(entity=instance, group=oci, key=oci.dns.search)
	// Comma-separated list of search domains for `resolv.conf`.
	// When set, search domains received over DHCP are ignored.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: OCI container
	//  shortdesc: DNS search domains
	"oci.dns.search": validate.Optional(validate.IsListOf(isResolvConfValue)),

	// Caller is responsible for full validation of any raw.* value.

	// gendoc:generate(entity=instance, group=raw, key=raw.lxc)
	//
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Raw LXC configuration to be appended to the generated one
	"raw.lxc": validate.IsAny,

	// gendoc:generate(entity=instance, group=raw, key=raw.seccomp)
	//
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Raw Seccomp configuration
	"raw.seccomp": validate.IsAny,

	// gendoc:generate(entity=instance, group=security, key=security.bpffs.delegate_cmds)
	// See {ref}`bpf-tokens` for more information.
	//
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: What BPF command types to delegate
	"security.bpffs.delegate_cmds": validate.Optional(validate.IsListOf(validate.IsAny)),

	// gendoc:generate(entity=instance, group=security, key=security.bpffs.delegate_maps)
	// See {ref}`bpf-tokens` for more information.
	//
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: What BPF map types to delegate
	"security.bpffs.delegate_maps": validate.Optional(validate.IsListOf(validate.IsAny)),

	// gendoc:generate(entity=instance, group=security, key=security.bpffs.delegate_progs)
	// See {ref}`bpf-tokens` for more information.
	//
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: What BPF program types to delegate
	"security.bpffs.delegate_progs": validate.Optional(validate.IsListOf(validate.IsAny)),

	// gendoc:generate(entity=instance, group=security, key=security.bpffs.delegate_attachs)
	// See {ref}`bpf-tokens` for more information.
	//
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: What BPF attach types to delegate
	"security.bpffs.delegate_attachs": validate.Optional(validate.IsListOf(validate.IsAny)),

	// gendoc:generate(entity=instance, group=security, key=security.bpffs.path)
	// The specified path must exist in the container.
	// The BPF file system is only mounted if any of the `security.bpffs.delegate_*` options are set.
	// See {ref}`bpf-tokens` for more information.
	//
	// ---
	//  type: string
	//  defaultdesc: `/sys/fs/bpf`
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: The path to mount the BPF file system at
	"security.bpffs.path": validate.Optional(validate.IsAbsFilePath),

	// gendoc:generate(entity=instance, group=security, key=security.guestapi.images)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Controls the availability of the `/1.0/images` API over `guestapi`
	"security.guestapi.images": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.idmap.base)
	// The range can be shared by other containers using the same base and can't be combined with `security.idmap.isolated`.
	// ---
	//  type: integer
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: The base host ID to use for the ID map
	"security.idmap.base": validate.Optional(validate.IsUint32),

	// gendoc:generate(entity=instance, group=security, key=security.idmap.isolated)
	// If specified, the idmap used for this instance is unique among instances that have this option set.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: Whether to use a unique idmap for this instance
	"security.idmap.isolated": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.idmap.size)
	//
	// ---
	//  type: integer
	//  liveupdate: no
	//  condition: unprivileged container
	//  shortdesc: The size of the idmap to use
	"security.idmap.size": validate.Optional(validate.IsUint32),

	// gendoc:generate(entity=instance, group=security, key=security.no_new_privileges)
	// When enabled, the kernel sets `no_new_privs` on the container's init process.
	// Its descendants inherit the flag, so `setuid` and `setgid` programs and file capabilities cannot grant additional privileges.
	// This can prevent tools such as `sudo` from working.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to prevent processes from gaining privileges on exec
	"security.no_new_privileges": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.privileged)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to run the instance in privileged mode
	"security.privileged": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.protection.shift)
	// Set this option to `true` to prevent the instance's file system from being UID/GID shifted on startup.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Whether to protect the file system from being UID/GID shifted
	"security.protection.shift": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.allow)
	// A `\n`-separated list of syscalls to allow.
	// This list must be mutually exclusive with `security.syscalls.deny*`.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: container
	//  shortdesc: List of syscalls to allow
	"security.syscalls.allow": isSyscallList,

	// Legacy configuration keys (old names).
	"security.syscalls.blacklist_default": validate.Optional(validate.IsBool),
	"security.syscalls.blacklist_compat":  validate.Optional(validate.IsBool),
	"security.syscalls.blacklist":         isSyscallList,

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.deny_default)
	//
	// ---
	//  type: bool
	//  defaultdesc: `true`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to enable the default syscall deny
	"security.syscalls.deny_default": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.deny_compat)
	// On `x86_64`, this option controls whether to block `compat_*` syscalls.
	// On other architectures, the option is ignored.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to block `compat_*` syscalls (`x86_64` only)
	"security.syscalls.deny_compat": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.deny)
	// A `\n`-separated list of syscalls to deny.
	// This list must be mutually exclusive with `security.syscalls.allow`.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: container
	//  shortdesc: List of syscalls to deny
	"security.syscalls.deny": isSyscallList,

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.bpf)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to handle the `bpf()` system call
	"security.syscalls.intercept.bpf": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.bpf.devices)
	// This option controls whether to allow BPF programs for the devices cgroup in the unified hierarchy to be loaded.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to allow BPF programs
	"security.syscalls.intercept.bpf.devices": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.mknod)
	// These system calls allow creation of a limited subset of char/block devices.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to handle the `mknod` and `mknodat` system calls
	"security.syscalls.intercept.mknod": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.mount)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to handle the `mount` system call
	"security.syscalls.intercept.mount": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.mount.allowed)
	// Specify a comma-separated list of file systems that are safe to mount for processes inside the instance.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: File systems that can be mounted
	"security.syscalls.intercept.mount.allowed": validate.IsAny,

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.mount.fuse)
	// Specify the mounts of a given file system that should be redirected to their FUSE implementation (for example, `ext4=fuse2fs`).
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: File system that should be redirected to FUSE implementation
	"security.syscalls.intercept.mount.fuse": validate.IsAny,

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.mount.shift)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: yes
	//  condition: container
	//  shortdesc: Whether to use idmapped mounts for syscall interception
	"security.syscalls.intercept.mount.shift": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.sched_setscheduler)
	// This system call allows increasing process priority.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to handle the `sched_setscheduler` system call
	"security.syscalls.intercept.sched_setscheduler": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.setxattr)
	// This system call allows setting a limited subset of restricted extended attributes.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to handle the `setxattr` system call
	"security.syscalls.intercept.setxattr": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.syscalls.intercept.sysinfo)
	// This system call can be used to get cgroup-based resource usage information.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: container
	//  shortdesc: Whether to handle the `sysinfo` system call
	"security.syscalls.intercept.sysinfo": validate.Optional(validate.IsBool),

	"security.syscalls.whitelist": isSyscallList,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.container.oci)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  shortdesc: Whether the container is an OCI application container
	"volatile.container.oci": validate.IsBool,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.last_state.idmap)
	//
	// ---
	//  type: string
	//  shortdesc: Serialized instance UID/GID map
	"volatile.last_state.idmap": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.idmap.base)
	//
	// ---
	//  type: integer
	//  shortdesc: The first ID in the instance's primary idmap range
	"volatile.idmap.base": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.idmap.current)
	//
	// ---
	//  type: string
	//  shortdesc: The idmap currently in use by the instance
	"volatile.idmap.current": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.idmap.next)
	//
	// ---
	//  type: string
	//  shortdesc: The idmap to use the next time the instance starts
	"volatile.idmap.next": validate.IsAny,
}

// InstanceConfigKeysVM is a map of config key to validator. (keys applying to VM only).
var InstanceConfigKeysVM = map[string]func(value string) error{
	// gendoc:generate(entity=instance, group=boot, key=boot.kernel.cmdline)
	// This overrides the command line passed to a kernel booted directly from the configuration volume.
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Command-line arguments to pass to the kernel
	"boot.kernel.cmdline": validate.IsAny,

	// gendoc:generate(entity=instance, group=boot, key=boot.pxe)
	// This controls IPv4 and IPv6 PXE support in the UEFI firmware of the virtual machine.
	//
	// The option is read when the virtual machine starts and must be set on the instance itself, a value inherited from a profile is ignored.
	// ---
	//  type: bool
	//  defaultdesc: no
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether to enable PXE boot
	"boot.pxe": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=initial.secureboot.pk)
	//
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: virtual machine
	//  shortdesc: Initial platform key to enroll when generating the NVRAM (PEM certificate)
	"initial.secureboot.pk": validate.IsPEM(false),

	// gendoc:generate(entity=instance, group=security, key=initial.secureboot.kek)
	//
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: virtual machine
	//  shortdesc: Initial key exchange keys to enroll when generating the NVRAM (PEM certificate bundle)
	"initial.secureboot.kek": validate.IsPEM(true),

	// gendoc:generate(entity=instance, group=security, key=initial.secureboot.db)
	// This option accepts signatures armored with `SIGNATURE` in addition to certificates.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: virtual machine
	//  shortdesc: Initial authorized signature database entries to enroll when generating the NVRAM (PEM certificate and signature bundle)
	"initial.secureboot.db": validate.IsPEM(true, "CERTIFICATE", "SIGNATURE"),

	// gendoc:generate(entity=instance, group=security, key=initial.secureboot.dbx)
	// This option accepts signatures armored with `SIGNATURE` in addition to certificates.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: virtual machine
	//  shortdesc: Initial forbidden signature database entries to enroll when generating the NVRAM (PEM certificate and signature bundle)
	"initial.secureboot.dbx": validate.IsPEM(true, "CERTIFICATE", "SIGNATURE"),

	// gendoc:generate(entity=instance, group=security, key=initial.secureboot.dbt)
	//
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: virtual machine
	//  shortdesc: Initial authorized timestamp signature database certificates to enroll when generating the NVRAM (PEM certificate bundle)
	"initial.secureboot.dbt": validate.IsPEM(true),

	// gendoc:generate(entity=instance, group=security, key=initial.secureboot.mok)
	// This option accepts signatures armored with `SIGNATURE` in addition to certificates.
	// ---
	//  type: string
	//  liveupdate: yes
	//  condition: virtual machine
	//  shortdesc: Initial machine owner key entries to enroll when generating the NVRAM (PEM certificate and signature bundle)
	"initial.secureboot.mok": validate.IsPEM(true, "CERTIFICATE", "SIGNATURE"),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.memory.hotplug)
	// If this option is set to `false`, disable memory hotplug entirely.
	// Alternatively, it can be set to a bytes value which will define an upper limit for hotplugged memory.
	// The value must be greater than or equal to limits.memory.
	// ---
	//  type: string
	//  defaultdesc: `true`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Control upper limit for hotplugged memory or disable memory hotplug.
	"limits.memory.hotplug": validate.Optional(validate.Or(validate.IsBool, validate.IsSize)),

	// gendoc:generate(entity=instance, group=resource-limits, key=limits.memory.hugepages)
	// If this option is set to `false`, regular system memory is used.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether to back the instance using huge pages
	"limits.memory.hugepages": validate.Optional(validate.IsBool),

	// Caller is responsible for full validation of any raw.* value.

	// gendoc:generate(entity=instance, group=raw, key=raw.qemu)
	//
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Raw QEMU configuration to be appended to the generated command line
	"raw.qemu": validate.IsAny,

	// gendoc:generate(entity=instance, group=raw, key=raw.qemu.conf)
	// See {ref}`instance-options-qemu` for more information.
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Addition/override to the generated `qemu.conf` file
	"raw.qemu.conf": validate.IsAny,

	// gendoc:generate(entity=instance, group=raw, key=raw.qemu.qmp.early)
	//
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: QMP commands to run before Incus QEMU initialization
	"raw.qemu.qmp.early": validate.IsAny,

	// gendoc:generate(entity=instance, group=raw, key=raw.qemu.qmp.post-start)
	//
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: QMP commands to run after the VM has started
	"raw.qemu.qmp.post-start": validate.IsAny,

	// gendoc:generate(entity=instance, group=raw, key=raw.qemu.qmp.pre-start)
	//
	// ---
	//  type: blob
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: QMP commands to run after Incus QEMU initialization and before the VM has started
	"raw.qemu.qmp.pre-start": validate.IsAny,

	// gendoc:generate(entity=instance, group=raw, key=raw.qemu.scriptlet)
	//
	// ---
	//  type: string
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: QEMU scriptlet to run at early, pre-start and post-start stages
	"raw.qemu.scriptlet": validate.Optional(scriptletLoad.QEMUValidate),

	// gendoc:generate(entity=instance, group=security, key=security.agent.metrics)
	//
	// ---
	//  type: bool
	//  defaultdesc: `true`
	//  liveupdate: yes
	//  condition: virtual machine
	//  shortdesc: Whether the `incus-agent` is queried for state information and metrics
	"security.agent.metrics": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.csm)
	// When enabling this option, set {config:option}`instance-security:security.secureboot` to `false`.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether to use a firmware that supports UEFI-incompatible operating systems
	"security.csm": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.iommu)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether to enable virtual IOMMU, useful for device passthrough and nesting
	"security.iommu": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.secureboot)
	// When disabling this option, consider enabling {config:option}`instance-security:security.csm`.
	// ---
	//  type: bool
	//  defaultdesc: `true`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether UEFI secure boot is enforced with the default Microsoft keys
	"security.secureboot": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.sev)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether AMD SEV (Secure Encrypted Virtualization) is enabled for this VM
	"security.sev": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.sev.policy.es)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether AMD SEV-ES (SEV Encrypted State) is enabled for this VM
	"security.sev.policy.es": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.sev.policy.snp)
	//
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether AMD SEV-SNP (SEV Secure Nested Paging) is enabled for this VM
	"security.sev.policy.snp": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=security, key=security.sev.session.dh)
	//
	// ---
	//  type: string
	//  defaultdesc: `true`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: The guest owner's `base64`-encoded Diffie-Hellman key
	"security.sev.session.dh": validate.Optional(validate.IsAny),

	// gendoc:generate(entity=instance, group=security, key=security.sev.session.data)
	//
	// ---
	//  type: string
	//  defaultdesc: `true`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: The guest owner's `base64`-encoded session blob
	"security.sev.session.data": validate.Optional(validate.IsAny),

	// gendoc:generate(entity=instance, group=miscellaneous, key=agent.nic_config)
	// For containers, the name and MTU of the default network interfaces is used for the instance devices.
	// For virtual machines, set this option to `true` to set the name and MTU of the default network interfaces to be the same as the instance devices.
	// ---
	//  type: bool
	//  defaultdesc: `false`
	//  liveupdate: no
	//  condition: virtual machine
	//  shortdesc: Whether to use the name and MTU of the default network interfaces
	"agent.nic_config": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.apply_nvram)
	//
	// ---
	//  type: bool
	//  shortdesc: Whether to regenerate VM NVRAM the next time the instance starts
	"volatile.apply_nvram": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.vm.boot_state)
	//
	// ---
	//  type: string
	//  shortdesc: JSON encoded VM properties used during live migration and other state restoration.
	"volatile.vm.boot_state": validate.Optional(validate.IsAny),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.vm.needs_reset)
	//
	// ---
	//  type: bool
	//  shortdesc: Indicates that the VM needs a full reset on next reboot
	"volatile.vm.needs_reset": validate.Optional(validate.IsBool),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.vm.rtc_adjustment)
	// Real Time Clock adjustment time to allow virtual machines to run on a different base than the host.
	// ---
	//  type: int64
	//  shortdesc: Real Time Clock change adjustment
	"volatile.vm.rtc_adjustment": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.vm.rtc_offset)
	// Real Time Clock offset to allow virtual machines to run on a different base than the host.
	// ---
	//  type: int64
	//  shortdesc: Real Time Clock change offset
	"volatile.vm.rtc_offset": validate.Optional(validate.IsInt64),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.vsock_id)
	//
	// ---
	//  type: string
	//  shortdesc: Instance `vsock ID` used as of last start
	"volatile.vsock_id": validate.Optional(validate.IsInt64),

	// Deprecated keys, keep in map to allow transition.
	"volatile.vm.definition":     validate.Optional(validate.IsAny),
	"volatile.vm.hotplug.memory": validate.Optional(validate.IsAny),
}

// ConfigDeviceVolatileKeys holds the validators of the volatile keys kept per device under volatile.<device>.
var ConfigDeviceVolatileKeys = map[string]func(value string) error{
	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.apply_quota)
	// The disk quota is applied the next time the instance starts.
	// ---
	//  type: string
	//  shortdesc: Disk quota
	"apply_quota": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.ceph_rbd)
	//
	// ---
	//  type: string
	//  shortdesc: RBD device path for Ceph disk devices
	"ceph_rbd": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.host_name)
	//
	// ---
	//  type: string
	//  shortdesc: Network device name on the host
	"host_name": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.hwaddr)
	// The network device MAC address is used when no `hwaddr` property is set on the device itself.
	// ---
	//  type: string
	//  shortdesc: Network device MAC address
	"hwaddr": validate.Optional(validate.IsHardwareAddress),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.io.bus)
	// The IO bus stores the actual IO bus being used, checked in case `io.bus=auto`.
	// ---
	//  type: string
	//  shortdesc: IO bus in use
	"io.bus": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.ipv4.address)
	// The address is assigned from the network's `ipv4.subnets` when no `ipv4.address` property is set on a NIC of a `routed` network.
	// ---
	//  type: string
	//  shortdesc: Assigned IPv4 address
	"ipv4.address": validate.Optional(validate.IsNetworkAddressV4),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.ipv6.address)
	// The address is assigned from the network's `ipv6.subnets` when no `ipv6.address` property is set on a NIC of a `routed` network.
	// ---
	//  type: string
	//  shortdesc: Assigned IPv6 address
	"ipv6.address": validate.Optional(validate.IsNetworkAddressV6),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.mig.uuid)
	// The NVIDIA MIG instance UUID.
	// ---
	//  type: string
	//  shortdesc: MIG instance UUID
	"mig.uuid": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.name)
	// The network interface name inside of the instance when no `name` property is set on the device itself.
	// ---
	//  type: string
	//  shortdesc: Network interface name inside of the instance
	"name": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.vgpu.uuid)
	// The NVIDIA virtual GPU instance UUID.
	// ---
	//  type: string
	//  shortdesc: virtual GPU instance UUID
	"vgpu.uuid": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.created)
	// Possible values are `true` or `false`.
	// ---
	//  type: string
	//  shortdesc: Whether the network device physical device was created
	"last_state.created": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.hwaddr)
	// The original MAC that was used when moving a physical device into an instance.
	// ---
	//  type: string
	//  shortdesc: Network device original MAC
	"last_state.hwaddr": validate.Optional(validate.IsHardwareAddress),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.ip_addresses)
	// Comma-separated list of the last used IP addresses of the network device.
	// ---
	//  type: string
	//  shortdesc: Last used IP addresses
	"last_state.ip_addresses": validate.IsListOf(validate.IsNetworkAddress),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.kind)
	// The kind of physical device that was moved into an instance.
	// ---
	//  type: string
	//  shortdesc: Network device original kind
	"last_state.kind": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.mtu)
	// The original MTU that was used when moving a physical device into an instance.
	// ---
	//  type: string
	//  shortdesc: Network device original MTU
	"last_state.mtu": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.pci.driver)
	// The original host driver for the PCI device.
	// ---
	//  type: string
	//  shortdesc: PCI original host driver
	"last_state.pci.driver": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.pci.parent)
	// The parent host device used when allocating a PCI device to an instance.
	// ---
	//  type: string
	//  shortdesc: PCI parent host device
	"last_state.pci.parent": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.pci.slot.name)
	// The parent host device PCI slot name.
	// ---
	//  type: string
	//  shortdesc: PCI parent slot name
	"last_state.pci.slot.name": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.usb.bus)
	// The original USB bus address.
	// ---
	//  type: string
	//  shortdesc: USB bus address
	"last_state.usb.bus": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.usb.device)
	// The original USB device identifier.
	// ---
	//  type: string
	//  shortdesc: USB device identifier
	"last_state.usb.device": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.vdpa.name)
	// The VDPA device name used when moving a VDPA device file descriptor into an instance.
	// ---
	//  type: string
	//  shortdesc: VDPA device name
	"last_state.vdpa.name": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.vf.hwaddr)
	// The original MAC used when moving a VF into an instance.
	// ---
	//  type: string
	//  shortdesc: SR-IOV virtual function original MAC
	"last_state.vf.hwaddr": validate.Optional(validate.IsHardwareAddress),

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.vf.id)
	// The ID used when moving a VF into an instance.
	// ---
	//  type: string
	//  shortdesc: SR-IOV virtual function ID
	"last_state.vf.id": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.vf.parent)
	// The parent host device used when allocating a VF into an instance.
	// ---
	//  type: string
	//  shortdesc: SR-IOV parent host device
	"last_state.vf.parent": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.vf.spoofcheck)
	// The original spoof check setting used when moving a VF into an instance.
	// ---
	//  type: string
	//  shortdesc: SR-IOV virtual function original spoof check setting
	"last_state.vf.spoofcheck": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.vf.trusted)
	// The original trusted setting used when moving a VF into an instance.
	// ---
	//  type: string
	//  shortdesc: SR-IOV virtual function original trusted setting
	"last_state.vf.trusted": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.vf.vlan)
	// The original VLAN used when moving a VF into an instance.
	// ---
	//  type: string
	//  shortdesc: SR-IOV virtual function original VLAN
	"last_state.vf.vlan": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.representor)
	// The representor port name
	// ---
	//  type: string
	//  shortdesc: Representor name
	"last_state.representor": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.representor.mtu)
	// The original representor MTU
	// ---
	//  type: string
	//  shortdesc: Representor original MTU
	"last_state.representor.mtu": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.representor.pvid)
	// The original representor PVID
	// ---
	//  type: string
	//  shortdesc: Representor original PVID
	"last_state.representor.pvid": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.representor.tagged)
	// The original representor tagged VLANs
	// ---
	//  type: string
	//  shortdesc: Representor original tagged VLANs
	"last_state.representor.tagged": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.representor.untagged)
	// The original representor untagged VLANs
	// ---
	//  type: string
	//  shortdesc: Representor original untagged VLANs
	"last_state.representor.untagged": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.representor.up)
	// The original representor state
	// ---
	//  type: string
	//  shortdesc: Representor original state
	"last_state.representor.up": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.migratable)
	// The original NIC migratable capability
	// ---
	//  type: string
	//  shortdesc: NIC original migratable capability
	"last_state.migratable": validate.IsAny,

	// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.failover.host_name)
	//
	// ---
	//  type: string
	//  shortdesc: Network device name on the host for the failover interface
	"failover.host_name": validate.IsAny,
}

// DeviceVolatileKeyConflict returns whether a device of that name would own volatile keys of the other device, such as eth0.last_state next to eth0.
func DeviceVolatileKeyConflict(devName string, otherName string) bool {
	rest, ok := strings.CutPrefix(devName, otherName+".")
	if !ok {
		return false
	}

	for key := range ConfigDeviceVolatileKeys {
		if strings.HasPrefix(key, rest+".") {
			return true
		}
	}

	return false
}

// ConfigKeyChecker returns a function that will check whether or not
// a provide value is valid for the associate config key.  Returns an
// error if the key is not known.  The checker function only performs
// syntactic checking of the value, semantic and usage checking must
// be done by the caller.  User defined keys are always considered to
// be valid, e.g. user.* and environment.* keys.
func ConfigKeyChecker(key string, instanceType api.InstanceType) (func(value string) error, error) {
	f, ok := InstanceConfigKeysAny[key]
	if ok {
		return f, nil
	}

	if instanceType == api.InstanceTypeAny || instanceType == api.InstanceTypeContainer {
		f, ok := InstanceConfigKeysContainer[key]
		if ok {
			return f, nil
		}
	}

	if instanceType == api.InstanceTypeAny || instanceType == api.InstanceTypeVM {
		f, ok := InstanceConfigKeysVM[key]
		if ok {
			return f, nil
		}

		parts := strings.SplitN(key, ".", 4)
		if len(parts) == 4 && (strings.HasPrefix(key, "initial.nvram.") || strings.HasPrefix(key, "initial.nvram-binary.")) {
			// Reject GUIDs that don’t follow the strict lowercase 8-4-4-4-12 format, to avoid costly
			// checks for duplicates.
			validGUID := true
			guid := parts[2]
			if len(guid) != 36 {
				validGUID = false
			} else {
			out:
				for i := 0; i < len(guid); i++ {
					switch i {
					case 8, 13, 18, 23:
						if guid[i] != '-' {
							validGUID = false
							break out
						}

					default:
						c := guid[i]
						if (c < '0' || c > '9') && (c < 'a' && c > 'f') {
							validGUID = false
							break out
						}
					}
				}
			}

			if !validGUID {
				return nil, fmt.Errorf("Invalid configuration key %s: invalid GUID", key)
			}

			if strings.HasPrefix(key, "initial.nvram.") {
				// gendoc:generate(entity=instance, group=raw, key=initial.nvram.<GUID>.<name>)
				//
				// ---
				//  type: blob
				//  liveupdate: yes
				//  condition: virtual machine
				//  shortdesc: Dissected NVRAM variable value to set when generating the NVRAM
				return validate.IsAny, nil
			}

			if strings.HasPrefix(key, "initial.nvram-binary.") {
				// gendoc:generate(entity=instance, group=raw, key=initial.nvram-binary.<GUID>.<name>)
				// Base64-encoded variable value to set when generating the NVRAM, optionally prefixed by `<attributes>:`, with `<attributes>` an integer.
				// ---
				//  type: blob
				//  liveupdate: yes
				//  condition: virtual machine
				//  shortdesc: Base64-encoded NVRAM variable value to set when generating the NVRAM, optionally prefixed by its attributes
				return validate.IsRawNVRAMVariable, nil
			}
		}
	}

	if strings.HasPrefix(key, ConfigVolatilePrefix) {
		for devKey, validator := range ConfigDeviceVolatileKeys {
			if strings.HasSuffix(key, "."+devKey) {
				return validator, nil
			}
		}

		// gendoc:generate(entity=instance, group=volatile, key=volatile.<name>.last_state.rebar.<N>.size)
		// The original size in bytes of resizable BAR `N` of the PCI device.
		// ---
		//  type: string
		//  shortdesc: PCI original resizable BAR size
		if volatileRebarSizeKey.MatchString(key) {
			return validate.IsAny, nil
		}
	}

	// gendoc:generate(entity=instance, group=miscellaneous, key=environment.*)
	// Extra environment variables to set on boot and during exec.
	// ---
	//  type: string
	//  liveupdate: yes
	//  shortdesc: Free-form environment key/value
	if strings.HasPrefix(key, "environment.") {
		return func(val string) error {
			if strings.Contains(val, "\n") {
				return errors.New("Environment variables cannot contain line breaks")
			}

			return nil
		}, nil
	}

	// gendoc:generate(entity=instance, group=miscellaneous, key=user.*)
	// User keys can be used in search.
	// ---
	//  type: string
	//  liveupdate: yes
	//  shortdesc: Free-form user key/value storage
	if strings.HasPrefix(key, "user.") {
		return validate.IsAny, nil
	}

	if strings.HasPrefix(key, "image.") {
		return validate.IsAny, nil
	}

	// gendoc:generate(entity=instance, group=miscellaneous, key=smbios11.*)
	// `SMBIOS Type 11` configuration keys.
	// ---
	//  type: string
	//  liveupdate: no
	//  shortdesc: Free-form `SMBIOS Type 11` key/value
	if strings.HasPrefix(key, "smbios11.") && instanceType == api.InstanceTypeAny || instanceType == api.InstanceTypeVM {
		return validate.IsAny, nil
	}

	if strings.HasPrefix(key, "limits.kernel.") {
		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.as)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_AS`
		//  shortdesc: Maximum size of the process's virtual memory
		if strings.HasSuffix(key, ".as") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.core)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_CORE`
		//  shortdesc: Maximum size of the process's core dump file
		if strings.HasSuffix(key, ".core") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.cpu)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_CPU`
		//  shortdesc: Limit in seconds on the amount of CPU time the process can consume
		if strings.HasSuffix(key, ".cpu") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.data)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_DATA`
		//  shortdesc: Maximum size of the process's data segment
		if strings.HasSuffix(key, ".data") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.fsize)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_FSIZE`
		//  shortdesc: Maximum size of files the process may create
		if strings.HasSuffix(key, ".fsize") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.locks)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_LOCKS`
		//  shortdesc: Limit on the number of file locks that this process may establish
		if strings.HasSuffix(key, ".locks") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.memlock)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_MEMLOCK`
		//  shortdesc: Limit on the number of bytes of memory that the process may lock in RAM
		if strings.HasSuffix(key, ".memlock") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.nice)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_NICE`
		//  shortdesc: Maximum value to which the process's nice value can be raised
		if strings.HasSuffix(key, ".nice") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.nofile)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_NOFILE`
		//  shortdesc: Maximum number of open files for the process
		if strings.HasSuffix(key, ".nofile") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.nproc)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_NPROC`
		//  shortdesc: Maximum number of processes that can be created for the user of the calling process
		if strings.HasSuffix(key, ".nproc") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.rtprio)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_RTPRIO`
		//  shortdesc: Maximum value on the real-time-priority that may be set for this process
		if strings.HasSuffix(key, ".rtprio") {
			return validate.IsAny, nil
		}

		// gendoc:generate(entity=kernel, group=limits, key=limits.kernel.sigpending)
		//
		// ---
		//  type: string
		//  resource: `RLIMIT_SIGPENDING`
		//  shortdesc: Limit on the number of bytes of memory that the process may lock in RAM
		if strings.HasSuffix(key, ".sigpending") {
			return validate.IsAny, nil
		}

		if len(key) > len("limits.kernel.") {
			return validate.IsAny, nil
		}
	}

	if (instanceType == api.InstanceTypeAny || instanceType == api.InstanceTypeContainer) &&
		strings.HasPrefix(key, "linux.sysctl.") {
		return validate.IsAny, nil
	}

	// gendoc:generate(entity=instance, group=miscellaneous, key=systemd.credential.*)
	// Systemd credential key/value pair passed as a read-only bind mount in containers and as `SMBIOS Type 11` data in virtual machines.
	// ---
	//  type: string
	//  liveupdate: yes (containers only)
	//  shortdesc: Systemd credential key/value
	if strings.HasPrefix(key, "systemd.credential.") {
		return validate.IsAny, nil
	}

	// gendoc:generate(entity=instance, group=miscellaneous, key=systemd.credential-binary.*)
	// Systemd credential key/value pair passed as a read-only bind mount in containers and as `SMBIOS Type 11` data in virtual machines. The value is Base64 encoded.
	// ---
	//  type: string
	//  liveupdate: yes (containers only)
	//  shortdesc: Systemd credential key/value, where value is Base64 encoded
	if strings.HasPrefix(key, "systemd.credential-binary.") {
		return validate.IsBase64, nil
	}

	return nil, fmt.Errorf("Unknown configuration key: %s", key)
}

// IsVMBootStateKey returns whether the key records the QEMU layout a VM was started with.
func IsVMBootStateKey(configKey string) bool {
	return slices.Contains([]string{"volatile.vm.boot_state", "volatile.vm.definition", "volatile.vm.hotplug.memory"}, configKey)
}

// InstanceIncludeWhenCopying is used to decide whether to include a config item or not when copying an instance.
// The remoteCopy argument indicates if the copy is remote (i.e between servers) as this affects the keys kept.
func InstanceIncludeWhenCopying(configKey string, remoteCopy bool, stateful bool) bool {
	if configKey == "volatile.apply_nvram" {
		return true // Include volatile.apply_nvram to also reset the NVRAM in copied instances.
	}

	if configKey == "volatile.base_image" {
		return true // Include volatile.base_image always as it can help optimize copies.
	}

	if configKey == "volatile.last_state.idmap" && !remoteCopy {
		return true // Include volatile.last_state.idmap when doing local copy to avoid needless remapping.
	}

	if configKey == "volatile.vm.rtc_adjustment" || configKey == "volatile.vm.rtc_offset" {
		return true // The guest's clock depends on its RTC correction.
	}

	if stateful && IsVMBootStateKey(configKey) {
		return true // The saved VM state can only be restored with the layout it was started with.
	}

	if strings.HasPrefix(configKey, ConfigVolatilePrefix) {
		return false // Exclude all other volatile keys.
	}

	return true // Keep all other keys.
}
