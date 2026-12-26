package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/device"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/device/nictype"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/state"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/units"
)

// doProfileUpdate updates the profile and the local instances using it, profile is refreshed to what got replaced.
func doProfileUpdate(ctx context.Context, s *state.State, p api.Project, profileName string, profile *api.Profile, req api.ProfilePut, etag string) error {
	// Check project limits.
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowProfileUpdate(tx, p.Name, profileName, req)
	})
	if err != nil {
		return err
	}

	// Quick checks.
	err = instance.ValidConfig(s.OS, req.Config, false, instancetype.Any)
	if err != nil {
		return err
	}

	// Profiles can be applied to any instance type, so just use instancetype.Any type for validation so that
	// instance type specific validation checks are not performed.
	err = instance.ValidDevices(s, p, instancetype.Any, deviceConfig.NewDevices(req.Devices), nil)
	if err != nil {
		return err
	}

	insts, projects, err := getProfileInstancesInfo(ctx, s.DB.Cluster, p.Name, profileName)
	if err != nil {
		return fmt.Errorf("Failed to query instances associated with profile %q: %w", profileName, err)
	}

	// Check that the update doesn't change or remove the root disk device's pool of an instance using the profile.
	for _, inst := range insts {
		_, oldRootDiskDevice, err := internalInstance.GetRootDiskDevice(db.ExpandInstanceDevices(inst.Devices, inst.Profiles).CloneNative())
		if err != nil {
			continue
		}

		// Expand the instance devices with the new profile devices.
		newProfiles := slices.Clone(inst.Profiles)
		for i := range newProfiles {
			if newProfiles[i].Name == profileName {
				newProfiles[i].Devices = req.Devices
			}
		}

		_, newRootDiskDevice, err := internalInstance.GetRootDiskDevice(db.ExpandInstanceDevices(inst.Devices, newProfiles).CloneNative())
		if errors.Is(err, internalInstance.ErrNoRootDisk) || (err == nil && oldRootDiskDevice["pool"] != newRootDiskDevice["pool"]) {
			return errors.New("At least one instance relies on this profile's root disk device")
		}
	}

	// Validate the changed devices against the local instances before saving, as a change an
	// instance refuses would otherwise stay recorded without being applied.
	for _, inst := range insts {
		// Only OVN NICs can be validated for instances on other members.
		remote := inst.Node != "" && inst.Node != s.ServerName

		newProfiles := make([]api.Profile, 0, len(inst.Profiles))
		for _, profile := range inst.Profiles {
			if profile.Name == profileName && profile.Project == p.Name {
				profile.Config = req.Config
				profile.Devices = req.Devices
			}

			newProfiles = append(newProfiles, profile)
		}

		oldDevices := db.ExpandInstanceDevices(inst.Devices, inst.Profiles)
		newDevices := db.ExpandInstanceDevices(inst.Devices, newProfiles)

		var loaded instance.Instance
		for name, conf := range newDevices {
			if maps.Equal(oldDevices[name], conf) {
				continue
			}

			if remote {
				nicType, err := nictype.NICType(s, inst.Project, conf)
				if err != nil || nicType != "ovn" {
					continue
				}
			}

			if loaded == nil {
				loaded, err = instance.LoadByProjectAndName(s, inst.Project, inst.Name)
				if err != nil {
					return err
				}
			}

			_, err = device.New(loaded, s, name, conf, false, func() map[string]string { return map[string]string{} }, func(map[string]string) error { return nil })
			if err != nil {
				return fmt.Errorf("Invalid device %q for instance %q: %w", name, inst.Name, err)
			}
		}
	}

	// Update the database.
	var old *api.Profile

	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Re-check in the transaction doing the write, as the profile may have been renamed since.
		err := project.AllowProfileUpdate(tx, p.Name, profileName, req)
		if err != nil {
			return err
		}

		// Re-check the ETag now, the profile may have been updated since it was loaded.
		if etag != "" {
			dbProfile, err := cluster.GetProfile(ctx, tx.Tx(), p.Name, profileName)
			if err != nil {
				return err
			}

			current, err := dbProfile.ToAPI(ctx, tx.Tx(), nil, nil)
			if err != nil {
				return err
			}

			err = localUtil.EtagCompare(etag, []any{current.Config, current.Description, current.Devices})
			if err != nil {
				return err
			}
		}

		devices, err := cluster.APIToDevices(req.Devices)
		if err != nil {
			return err
		}

		// Load the profile being replaced as it may have changed since the caller loaded it.
		_, old, err = tx.GetProfile(ctx, p.Name, profileName)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfile(ctx, tx.Tx(), p.Name, profileName, cluster.Profile{
			Project:     p.Name,
			Name:        profileName,
			Description: req.Description,
		})
		if err != nil {
			return err
		}

		id, err := cluster.GetProfileID(ctx, tx.Tx(), p.Name, profileName)
		if err != nil {
			return err
		}

		err = cluster.CheckLimits(ctx, tx.Tx(), "profiles", "profile", id, req.Config, devices)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfileConfig(ctx, tx.Tx(), id, req.Config)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfileDevices(ctx, tx.Tx(), id, devices)
		if err != nil {
			return err
		}

		newProfiles, err := cluster.GetProfilesIfEnabled(ctx, tx.Tx(), p.Name, []string{profileName})
		if err != nil {
			return err
		}

		if len(newProfiles) != 1 {
			return fmt.Errorf("Failed to find profile %q in project %q", profileName, p.Name)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Hand the replaced profile back to the caller (used as the old profile in cluster notifications).
	*profile = *old

	// Update all the instances on this node using the profile. Must be done after db.TxCommit due to DB lock.
	failures := map[*db.InstanceArgs]error{}
	for _, it := range insts {
		inst := it // Local var for instance pointer.

		if inst.Node != "" && inst.Node != s.ServerName {
			continue // This instance does not belong to this member, skip.
		}

		for i, instProfile := range inst.Profiles {
			if instProfile.Name == profileName {
				// The instances were loaded ahead of the update, use what actually got replaced.
				inst.Profiles[i].Config = old.Config
				inst.Profiles[i].Devices = old.Devices
				break
			}
		}

		err := doProfileUpdateInstance(ctx, s, inst, *projects[inst.Project])
		if err != nil {
			failures[&inst] = err

			limitsErr := profileLimitsError(s, p.Name, profileName, inst, *projects[inst.Project], old.Config, req.Config, err)
			if limitsErr == nil {
				continue
			}

			// The profile can't be left recording less than what the instance holds.
			err = profileUpdateRevert(ctx, s, p.Name, profileName, old.ProfilePut, req)
			if err != nil {
				return fmt.Errorf("Failed to restore profile %q: %w (after: %w)", profileName, err, limitsErr)
			}

			return limitsErr
		}
	}

	if len(failures) != 0 {
		return profileUpdateError(p.Name, failures)
	}

	return nil
}

// profileLimitLowered reports whether a limits.cpu or limits.memory change lowers the instance's limit.
func profileLimitLowered(key string, oldValue string, newValue string) bool {
	if oldValue == newValue || oldValue == "" {
		return false
	}

	parse := func(value string) (int64, error) {
		if key == "limits.cpu" {
			return strconv.ParseInt(value, 10, 64)
		}

		return units.ParseByteSizeString(value)
	}

	oldLimit, err := parse(oldValue)
	if err != nil {
		return true
	}

	newLimit, err := parse(newValue)
	if err != nil || newValue == "" {
		return true
	}

	return newLimit < oldLimit
}

// profileLimitsError returns an error if a failed profile update of an instance must undo the profile change.
// This is when the new profile lowers limits.cpu or limits.memory of a running instance in a project
// with that aggregate limit, as the project would otherwise get to hand out what the instance still holds.
func profileLimitsError(s *state.State, profileProject string, profileName string, inst db.InstanceArgs, instProject api.Project, oldConfig map[string]string, newConfig map[string]string, updateErr error) error {
	expand := func(profileConfig map[string]string) map[string]string {
		profiles := slices.Clone(inst.Profiles)
		for i := range profiles {
			if profiles[i].Name == profileName {
				profiles[i].Config = profileConfig
			}
		}

		return db.ExpandInstanceConfig(inst.Config, profiles)
	}

	oldExpanded := expand(oldConfig)
	newExpanded := expand(newConfig)

	lowered := ""
	for _, key := range []string{"limits.cpu", "limits.memory"} {
		if instProject.Config[key] != "" && profileLimitLowered(key, oldExpanded[key], newExpanded[key]) {
			lowered = key
			break
		}
	}

	if lowered == "" {
		return nil
	}

	// A stopped instance holds nothing, one that can't be loaded is assumed to be running.
	loaded, err := instance.LoadByProjectAndName(s, inst.Project, inst.Name)
	if err == nil && !loaded.IsRunning() {
		return nil
	}

	// Only name instances of the profile's own project, the caller may not be allowed to see the others.
	if inst.Project != profileProject {
		logger.Warn("Failed to lower limits of instance on profile update", logger.Ctx{"project": inst.Project, "instance": inst.Name, "key": lowered, "err": updateErr})

		return api.StatusErrorf(http.StatusConflict, "Profile not updated as lowering %q failed on a running instance in another project (see the server log)", lowered)
	}

	return api.StatusErrorf(http.StatusConflict, "Profile not updated as lowering %q failed on running instance %q: %v", lowered, inst.Name, updateErr)
}

// profileUpdateRevert restores the replaced profile and has the local instances go back to it.
func profileUpdateRevert(ctx context.Context, s *state.State, projectName string, profileName string, old api.ProfilePut, applied api.ProfilePut) error {
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Leave the profile alone if it got changed again since.
		_, current, err := tx.GetProfile(ctx, projectName, profileName)
		if err != nil {
			return err
		}

		if !maps.Equal(current.Config, applied.Config) || !maps.EqualFunc(current.Devices, applied.Devices, maps.Equal[map[string]string]) {
			return errors.New("Profile was changed by another request")
		}

		devices, err := cluster.APIToDevices(old.Devices)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfile(ctx, tx.Tx(), projectName, profileName, cluster.Profile{
			Project:     projectName,
			Name:        profileName,
			Description: old.Description,
		})
		if err != nil {
			return err
		}

		id, err := cluster.GetProfileID(ctx, tx.Tx(), projectName, profileName)
		if err != nil {
			return err
		}

		err = cluster.UpdateProfileConfig(ctx, tx.Tx(), id, old.Config)
		if err != nil {
			return err
		}

		return cluster.UpdateProfileDevices(ctx, tx.Tx(), id, devices)
	})
	if err != nil {
		return err
	}

	// Same as a member applying an update, with the roles of the two profiles swapped.
	err = doProfileUpdateCluster(ctx, s, projectName, profileName, applied)
	if err != nil {
		logger.Warn("Failed to restore instances after undoing profile update", logger.Ctx{"project": projectName, "profile": profileName, "err": err})
	}

	return nil
}

// profileInstancesError is returned when a profile got saved but couldn't be applied to some instances.
type profileInstancesError struct {
	msg string
}

// Error returns the list of failed instances.
func (e profileInstancesError) Error() string {
	return e.msg
}

// profileUpdateError reports the instances a profile update couldn't be applied to.
func profileUpdateError(projectName string, failures map[*db.InstanceArgs]error) error {
	var msg strings.Builder
	msg.WriteString("The following instances failed to update (profile change still saved):\n")

	others := 0
	for inst, err := range failures {
		// Only name instances of the profile's own project, the caller may not be allowed to see the others.
		if inst.Project != projectName {
			logger.Warn("Failed to apply profile update to instance", logger.Ctx{"project": inst.Project, "instance": inst.Name, "err": err})
			others++
			continue
		}

		fmt.Fprintf(&msg, " - Project: %s, Instance: %s: %v\n", inst.Project, inst.Name, err)
	}

	if others > 0 {
		fmt.Fprintf(&msg, " - %d instance(s) in other projects (see the server log)\n", others)
	}

	return profileInstancesError{msg: msg.String()}
}

// Like doProfileUpdate but does not update the database, since it was already
// updated by doProfileUpdate itself, called on the notifying node.
func doProfileUpdateCluster(ctx context.Context, s *state.State, projectName string, profileName string, old api.ProfilePut) error {
	insts, projects, err := getProfileInstancesInfo(ctx, s.DB.Cluster, projectName, profileName)
	if err != nil {
		return fmt.Errorf("Failed to query instances associated with profile %q: %w", profileName, err)
	}

	failures := map[*db.InstanceArgs]error{}
	for _, it := range insts {
		inst := it // Local var for instance pointer.

		if inst.Node != "" && inst.Node != s.ServerName {
			continue // This instance does not belong to this member, skip.
		}

		var newConfig map[string]string

		for i, profile := range inst.Profiles {
			if profile.Name == profileName {
				// As profile has already been updated in the database by this point, overwrite the
				// new config from the database with the old config and devices, so that
				// doProfileUpdateInstance will detect the changes and apply them.
				newConfig = profile.Config
				inst.Profiles[i].Config = old.Config
				inst.Profiles[i].Devices = old.Devices
				break
			}
		}

		err := doProfileUpdateInstance(ctx, s, inst, *projects[inst.Project])
		if err != nil {
			failures[&inst] = err

			// The member which saved the profile undoes it on getting this error.
			limitsErr := profileLimitsError(s, projectName, profileName, inst, *projects[inst.Project], old.Config, newConfig, err)
			if limitsErr != nil {
				return limitsErr
			}
		}
	}

	if len(failures) != 0 {
		return profileUpdateError(projectName, failures)
	}

	return nil
}

// Profile update of a single instance.
func doProfileUpdateInstance(ctx context.Context, s *state.State, args db.InstanceArgs, p api.Project) error {
	profileNames := make([]string, 0, len(args.Profiles))

	for _, profile := range args.Profiles {
		profileNames = append(profileNames, profile.Name)
	}

	var profiles []api.Profile

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		profiles, err = tx.GetProfiles(ctx, args.Project, profileNames)

		return err
	})
	if err != nil {
		return err
	}

	// Serialise with instance PUT/PATCH and refresh the config and devices from the current record,
	// so a concurrent instance update isn't reverted by writing back the copy listed earlier. The
	// profile content stays as it was before the update, so Update still detects the change.
	unlock, err := instanceOperationLock(s.ShutdownCtx, args.Project, args.Name)
	if err != nil {
		return err
	}

	defer unlock()

	current, err := instance.LoadByProjectAndName(s, args.Project, args.Name)
	if err != nil {
		return err
	}

	args.Config = current.LocalConfig()
	args.Devices = current.LocalDevices()

	// Load the instance using the old profile config.
	inst, err := instance.Load(s, args, p)
	if err != nil {
		return err
	}

	// Update will internally load the new profile configs and detect the changes to apply.
	return inst.Update(db.InstanceArgs{
		Architecture: inst.Architecture(),
		Config:       inst.LocalConfig(),
		Description:  inst.Description(),
		Devices:      inst.LocalDevices(),
		Ephemeral:    inst.IsEphemeral(),
		Profiles:     profiles, // Supply with new profile config.
		Project:      inst.Project().Name,
		Type:         inst.Type(),
		Snapshot:     inst.IsSnapshot(),
	}, true)
}

// Query the db for information about instances associated with the given profile.
func getProfileInstancesInfo(ctx context.Context, dbCluster *db.Cluster, projectName string, profileName string) (map[int]db.InstanceArgs, map[string]*api.Project, error) {
	var projectInstNames map[string][]string

	// Query the db for information about instances associated with the given profile.
	err := dbCluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		projectInstNames, err = tx.GetInstancesWithProfile(ctx, projectName, profileName)

		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to query instances with profile %q: %w", profileName, err)
	}

	var instances map[int]db.InstanceArgs
	projects := make(map[string]*api.Project)

	err = dbCluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var dbInstances []cluster.Instance

		for instProject, instNames := range projectInstNames {
			// Load project if not already loaded.
			_, found := projects[instProject]
			if !found {
				dbProject, err := cluster.GetProject(context.Background(), tx.Tx(), instProject)
				if err != nil {
					return err
				}

				projects[instProject], err = dbProject.ToAPI(ctx, tx.Tx())
				if err != nil {
					return err
				}
			}

			for _, instName := range instNames {
				dbInst, err := cluster.GetInstance(ctx, tx.Tx(), instProject, instName)
				if err != nil {
					return err
				}

				dbInstances = append(dbInstances, *dbInst)
			}
		}

		instances, err = tx.InstancesToInstanceArgs(ctx, true, dbInstances...)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to fetch instances: %w", err)
	}

	return instances, projects, nil
}
