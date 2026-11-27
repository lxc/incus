package acl

import (
	"fmt"

	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
)

// BridgeUpdateACLs reloads the bridged and routed NIC devices that have the changed ACL applied.
func BridgeUpdateACLs(s *state.State, l logger.Logger, aclProjectName string, aclNetDevices map[string]NetworkACLUsage) error {
	// Update of the bridge NICs affected by the ACL change
	for _, aclNetDevice := range aclNetDevices {
		// Profile devices are applied through the instances using the profile.
		if aclNetDevice.InstanceName == "" {
			continue
		}

		// Handle instances in a different project than their ACL.
		instProject := aclNetDevice.InstanceProject
		if instProject == "" {
			instProject = aclProjectName
		}

		// Load the instance.
		inst, err := instance.LoadByProjectAndName(s, instProject, aclNetDevice.InstanceName)
		if err != nil {
			return err
		}

		// Skip remote instances.
		if inst.Location() != "" && inst.Location() != s.ServerName {
			continue
		}

		// Skip stopped instances
		if !inst.IsRunning() {
			continue
		}

		// Skip NICs without a host interface as the instance can remove its own.
		hostName := inst.LocalConfig()[fmt.Sprintf("volatile.%s.host_name", aclNetDevice.DeviceName)]
		if hostName == "" || !util.PathExists(fmt.Sprintf("/sys/class/net/%s", hostName)) {
			l.Warn("Skipping network ACL update for NIC without host interface", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "device": aclNetDevice.DeviceName})
			continue
		}

		// Trigger the device update.
		err = inst.ReloadDevice(aclNetDevice.DeviceName)
		if err != nil {
			return fmt.Errorf("Failed to trigger device update for device %q of instance %q in project %q: %w", aclNetDevice.DeviceName, inst.Name(), inst.Project().Name, err)
		}
	}

	return nil
}
