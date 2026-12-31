package project

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	deviceconfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/idmap"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
)

// HiddenStoragePools returns a list of storage pools that should be hidden from users of the project.
func HiddenStoragePools(ctx context.Context, tx *db.ClusterTx, projectName string, allPoolNames []string) ([]string, error) {
	dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
	if err != nil {
		return nil, fmt.Errorf("Failed getting project: %w", err)
	}

	project, err := dbProject.ToAPI(ctx, tx.Tx())
	if err != nil {
		return nil, err
	}

	hiddenPools := []string{}
	for _, poolName := range allPoolNames {
		if !StoragePoolAllowed(project.Config, poolName) {
			hiddenPools = append(hiddenPools, poolName)
		}
	}

	return hiddenPools, nil
}

// AllowImageDownload returns an error if any project-specific restriction is violated when downloading a new image.
func AllowImageDownload(tx *db.ClusterTx, projectName string, uri string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	// Check if we have image server restrictions.
	if util.IsTrue(info.Project.Config["restricted"]) && info.Project.Config["restricted.images.servers"] != "" {
		u, err := url.Parse(uri)
		if err != nil {
			return err
		}

		servers := util.SplitNTrimSpace(info.Project.Config["restricted.images.servers"], ",", -1, false)
		if !slices.Contains(servers, u.Host) {
			return fmt.Errorf("Image server %q isn't allowed in this project", u.Host)
		}
	}

	return nil
}

// AllowInstanceCreation returns an error if any project-specific limit or
// restriction is violated when creating a new instance.
func AllowInstanceCreation(tx *db.ClusterTx, projectName string, req api.InstancesPost) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	var instanceType instancetype.Type
	switch req.Type {
	case api.InstanceTypeContainer:
		instanceType = instancetype.Container
	case api.InstanceTypeVM:
		instanceType = instancetype.VM
	default:
		return fmt.Errorf("Unexpected instance type %q", req.Type)
	}

	if req.Profiles == nil {
		req.Profiles = []string{"default"}
	}

	if util.IsTrue(info.Project.Config["restricted"]) {
		err = checkMigrationSource(info.Project, req)
		if err != nil {
			return err
		}

		// Check if we have image server restrictions (local images have no server).
		if req.Source.Type == "image" && req.Source.Server != "" && info.Project.Config["restricted.images.servers"] != "" {
			u, err := url.Parse(req.Source.Server)
			if err != nil {
				return err
			}

			servers := util.SplitNTrimSpace(info.Project.Config["restricted.images.servers"], ",", -1, false)
			if !slices.Contains(servers, u.Host) {
				return fmt.Errorf("Image server %q isn't allowed in this project", u.Host)
			}
		}
	}

	newInstance := api.Instance{
		Name:        req.Name,
		Project:     projectName,
		InstancePut: req.InstancePut,
		Type:        string(req.Type),
	}

	// A refresh replaces an existing instance rather than adding one.
	refreshIdx := -1
	if req.Source.Refresh {
		refreshIdx = slices.IndexFunc(info.Instances, func(inst api.Instance) bool {
			return inst.Name == req.Name
		})
	}

	if refreshIdx >= 0 {
		info.Instances[refreshIdx] = newInstance
	} else {
		err = checkInstanceCountLimit(info, instanceType)
		if err != nil {
			return err
		}

		err = checkTotalInstanceCountLimit(info)
		if err != nil {
			return err
		}

		// Add the instance being created.
		info.Instances = append(info.Instances, newInstance)
	}

	// Special case restriction checks on volatile.* keys.
	strip := false // nolint:staticcheck
	keepVMState := false

	if slices.Contains([]string{"copy", "migration", "backup"}, req.Source.Type) {
		// Allow stripping volatile keys if dealing with a copy, migration or backup.
		strip = true

		// A transferred VM state can only be restored with the QEMU layout it was started with.
		keepVMState = req.Stateful || req.Source.Live
	}

	err = checkRestrictionsOnVolatileConfig(
		info.Project, instanceType, req.Name, req.Config, map[string]string{}, strip, keepVMState,
	)
	if err != nil {
		return err
	}

	err = checkRestrictionsAndAggregateLimits(tx, info)
	if err != nil {
		return fmt.Errorf("Failed checking if instance creation allowed: %w", err)
	}

	return nil
}

// CheckLimits returns an error if the project's current instances and volumes violate its limits or restrictions.
// It is meant to run inside the transaction recording a new instance or volume, closing the window
// between the pre-creation check and the database insert.
func CheckLimits(tx *db.ClusterTx, projectName string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	count, limit, err := getTotalInstanceCountLimit(info)
	if err != nil {
		return err
	}

	if limit >= 0 && count > limit {
		return fmt.Errorf("Reached maximum number of instances in project %q", projectName)
	}

	for _, instanceType := range []instancetype.Type{instancetype.Container, instancetype.VM} {
		count, limit, err := getInstanceCountLimit(info, instanceType)
		if err != nil {
			return err
		}

		if limit >= 0 && count > limit {
			return fmt.Errorf("Reached maximum number of instances of type %q in project %q", instanceType, projectName)
		}
	}

	// The project or its profiles may have changed since the pre-creation check.
	return checkRestrictionsAndAggregateLimits(tx, info)
}

// AllowInstanceMigrationSource checks that the project restrictions allow the migration source of the request.
func AllowInstanceMigrationSource(tx *db.ClusterTx, projectName string, req api.InstancesPost) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	return checkMigrationSource(info.Project, req)
}

// AllowMigrationTarget returns an error if a restricted project can't push a migration to operationURL.
func AllowMigrationTarget(tx *db.ClusterTx, projectName string, operationURL string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	return checkMigrationServer(info.Project.Config, "push", operationURL)
}

// checkMigrationServer returns an error if a restricted project can't have the server connect to operationURL.
func checkMigrationServer(projectConfig map[string]string, mode string, operationURL string) error {
	if !util.IsTrue(projectConfig["restricted"]) {
		return nil
	}

	if projectConfig["restricted.migrations.servers"] == "" {
		return api.StatusErrorf(http.StatusForbidden, "Restricted projects aren't allowed to use %s mode migration", mode)
	}

	// The migration dials the URL with its https:// prefix swapped for wss://, so the host checked must be the one dialed.
	if !strings.HasPrefix(operationURL, "https://") {
		return api.StatusErrorf(http.StatusBadRequest, "Migration operation URL must start with https://")
	}

	u, err := url.Parse(operationURL)
	if err != nil {
		return api.StatusErrorf(http.StatusBadRequest, "Invalid migration operation URL: %v", err)
	}

	// Only a bare operation URL is expected, keep the rest of the request out of the user's hands.
	operationID, ok := strings.CutPrefix(u.EscapedPath(), "/1.0/operations/")
	if !ok || operationID == "" || strings.Contains(operationID, "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return api.StatusErrorf(http.StatusBadRequest, "Invalid migration operation URL")
	}

	if !serverAllowed(projectConfig["restricted.migrations.servers"], u.Host) {
		return api.StatusErrorf(http.StatusForbidden, "Migration server %q isn't allowed in this project", u.Host)
	}

	return nil
}

// serverAllowed returns whether host is in the comma-delimited list of servers.
func serverAllowed(servers string, host string) bool {
	return slices.ContainsFunc(util.SplitNTrimSpace(servers, ",", -1, true), func(server string) bool { return strings.EqualFold(server, host) })
}

// checkMigrationSource refuses unlisted pull mode sources and, unless allowed, container live migration as CRIU restores the source's state as root.
func checkMigrationSource(project api.Project, req api.InstancesPost) error {
	if !util.IsTrue(project.Config["restricted"]) || req.Source.Type != "migration" {
		return nil
	}

	if req.Source.Mode == "pull" {
		err := checkMigrationServer(project.Config, req.Source.Mode, req.Source.Operation)
		if err != nil {
			return err
		}
	}

	if req.Source.Live && req.Type != api.InstanceTypeVM && project.Config["restricted.containers.lowlevel"] != "allow" {
		return errors.New("Restricted projects aren't allowed to use container live migration")
	}

	return nil
}

// Check that we have not exceeded the maximum total allotted number of instances for both containers and vms.
func checkTotalInstanceCountLimit(info *projectInfo) error {
	count, limit, err := getTotalInstanceCountLimit(info)
	if err != nil {
		return err
	}

	if limit >= 0 && count >= limit {
		return fmt.Errorf("Reached maximum number of instances in project %q", info.Project.Name)
	}

	return nil
}

func getTotalInstanceCountLimit(info *projectInfo) (int, int, error) {
	overallValue, ok := info.Project.Config["limits.instances"]
	if ok {
		limit, err := strconv.Atoi(overallValue)
		if err != nil {
			return -1, -1, err
		}

		return len(info.Instances), limit, nil
	}

	return len(info.Instances), -1, nil
}

// Check that we have not reached the maximum number of instances for this type.
func checkInstanceCountLimit(info *projectInfo, instanceType instancetype.Type) error {
	count, limit, err := getInstanceCountLimit(info, instanceType)
	if err != nil {
		return err
	}

	if limit >= 0 && count >= limit {
		return fmt.Errorf("Reached maximum number of instances of type %q in project %q", instanceType, info.Project.Name)
	}

	return nil
}

func getInstanceCountLimit(info *projectInfo, instanceType instancetype.Type) (int, int, error) {
	var key string
	switch instanceType {
	case instancetype.Container:
		key = "limits.containers"
	case instancetype.VM:
		key = "limits.virtual-machines"
	default:
		return -1, -1, fmt.Errorf("Unexpected instance type %q", instanceType)
	}

	instanceCount := 0
	for _, inst := range info.Instances {
		if inst.Type == instanceType.String() {
			instanceCount++
		}
	}

	value, ok := info.Project.Config[key]
	if ok {
		limit, err := strconv.Atoi(value)
		if err != nil || limit < 0 {
			return -1, -1, fmt.Errorf("Unexpected %q value: %q", key, value)
		}

		return instanceCount, limit, nil
	}

	return instanceCount, -1, nil
}

// isVolatileConfigRestricted returns whether the project restricts setting volatile.* keys.
func isVolatileConfigRestricted(project api.Project, instanceType instancetype.Type) bool {
	if util.IsFalseOrEmpty(project.Config["restricted"]) {
		return false
	}

	var restrictedLowLevel string
	switch instanceType {
	case instancetype.Container:
		restrictedLowLevel = "restricted.containers.lowlevel"
	case instancetype.VM:
		restrictedLowLevel = "restricted.virtual-machines.lowlevel"
	}

	return project.Config[restrictedLowLevel] != "allow"
}

// isSafeVolatileKey returns whether a volatile.* key may be set in restricted projects.
func isSafeVolatileKey(key string) bool {
	if slices.Contains([]string{"volatile.apply_template", "volatile.base_image", "volatile.last_state.power", "volatile.vm.rtc_adjustment", "volatile.vm.rtc_offset"}, key) {
		return true
	}

	if strings.HasPrefix(key, instance.ConfigVolatilePrefix) {
		if strings.HasSuffix(key, ".apply_quota") {
			return true
		}

		if strings.HasSuffix(key, ".hwaddr") && !strings.Contains(key, ".last_state.") {
			return true
		}
	}

	return false
}

// Check restrictions on setting volatile.* keys.
func checkRestrictionsOnVolatileConfig(project api.Project, instanceType instancetype.Type, instanceName string, config, currentConfig map[string]string, strip bool, keepVMState bool) error {
	if !isVolatileConfigRestricted(project, instanceType) {
		return nil
	}

	for key, value := range config {
		if !strings.HasPrefix(key, instance.ConfigVolatilePrefix) {
			continue
		}

		// Allow given safe volatile keys to be set
		if isSafeVolatileKey(key) {
			continue
		}

		if strip {
			// The recorded QEMU layout is server generated, not a user override.
			if keepVMState && instance.IsVMBootStateKey(key) {
				continue
			}

			delete(config, key)
			continue
		}

		currentValue, ok := currentConfig[key]
		if !ok {
			return fmt.Errorf("Setting %q on %s %q in project %q is forbidden", key, instanceType, instanceName, project.Name)
		}

		if currentValue != value {
			return fmt.Errorf("Changing %q on %s %q in project %q is forbidden", key, instanceType, instanceName, project.Name)
		}
	}

	return nil
}

// StripRestrictedVolatileConfig drops the unsafe volatile.* keys of an imported backup in restricted projects, keeping the on-disk idmap state.
func StripRestrictedVolatileConfig(tx *db.ClusterTx, projectName string, instanceType instancetype.Type, config map[string]string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	lastIdmap, ok := config["volatile.last_state.idmap"]

	// Never fails when stripping.
	_ = checkRestrictionsOnVolatileConfig(info.Project, instanceType, "", config, nil, true, false)

	if ok {
		config["volatile.last_state.idmap"] = lastIdmap
	}

	return nil
}

// Replace unsafe volatile.* keys that can't be restored from a snapshot with the instance's current values.
func restoreRestrictedVolatileConfig(project api.Project, instanceType instancetype.Type, config, currentConfig map[string]string) {
	if !isVolatileConfigRestricted(project, instanceType) {
		return
	}

	for key := range config {
		if !strings.HasPrefix(key, instance.ConfigVolatilePrefix) || isSafeVolatileKey(key) {
			continue
		}

		// The on-disk idmap state must come from the snapshot, its allocation is replaced on restore.
		if key == "volatile.last_state.idmap" {
			continue
		}

		currentValue, ok := currentConfig[key]
		if !ok {
			delete(config, key)
			continue
		}

		config[key] = currentValue
	}
}

// Keep the unsafe volatile.* keys that an update leaves out, the server relies on them to release host resources.
func keepRestrictedVolatileConfig(project api.Project, instanceType instancetype.Type, config, currentConfig map[string]string) {
	if !isVolatileConfigRestricted(project, instanceType) {
		return
	}

	for key, value := range currentConfig {
		if !strings.HasPrefix(key, instance.ConfigVolatilePrefix) || isSafeVolatileKey(key) {
			continue
		}

		_, ok := config[key]
		if !ok {
			config[key] = value
		}
	}
}

// AllowVolumeCreation returns an error if any project-specific limit or
// restriction is violated when creating a new custom volume in a project.
func AllowVolumeCreation(tx *db.ClusterTx, projectName string, poolName string, req api.StorageVolumesPost) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	// Restricted projects aren't allowed to use migration or backup servers outside their allow lists.
	if util.IsTrue(info.Project.Config["restricted"]) {
		if req.Source.Type == "migration" && req.Source.Mode == "pull" {
			err := checkMigrationServer(info.Project.Config, req.Source.Mode, req.Source.Operation)
			if err != nil {
				return err
			}
		}

		if req.Source.Type == "backup" {
			u, err := url.Parse(req.Source.Backup.URL)
			if err != nil {
				return err
			}

			err = CheckBackupSourceURL(info.Project.Config, u)
			if err != nil {
				return err
			}
		}
	}

	// The size of an imported backup is only known once downloaded, where the project's disk budget applies.
	if req.Source.Type == "backup" {
		return nil
	}

	err = checkRestrictedVolumeConfig(tx, info, poolName, req.Config, nil)
	if err != nil {
		return err
	}

	// Add the volume being created.
	info.Volumes = append(info.Volumes, db.StorageVolumeArgs{
		Name:     req.Name,
		Config:   req.Config,
		PoolName: poolName,
	})

	err = checkRestrictionsAndAggregateLimits(tx, info)
	if err != nil {
		return fmt.Errorf("Failed checking if volume creation allowed: %w", err)
	}

	return nil
}

// CheckBackupSourceURL returns an error if a restricted project isn't allowed to import a backup from u.
func CheckBackupSourceURL(projectConfig map[string]string, u *url.URL) error {
	if !util.IsTrue(projectConfig["restricted"]) {
		return nil
	}

	if !serverAllowed(projectConfig["restricted.backups.servers"], u.Host) {
		return api.StatusErrorf(http.StatusForbidden, "Backup server %q isn't allowed in this project", u.Host)
	}

	return nil
}

// AllowBucketCreation returns an error if the project's storage pool restrictions forbid the pool.
func AllowBucketCreation(tx *db.ClusterTx, projectName string, poolName string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	if !StoragePoolAllowed(info.Project.Config, poolName) {
		return fmt.Errorf("Storage pool %q not allowed for project %q", poolName, projectName)
	}

	return nil
}

// AllowVolumeMove returns an error if moving the given custom volume into the target project would
// violate the project's limits or restrictions.
func AllowVolumeMove(tx *db.ClusterTx, srcProjectName string, srcPoolName string, projectName string, poolName string, vol *api.StorageVolume, newName string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	// Drop the source volume from the totals when moving within the same project.
	if srcProjectName == projectName {
		info.Volumes = slices.DeleteFunc(info.Volumes, func(v db.StorageVolumeArgs) bool {
			return v.Name == vol.Name && v.PoolName == srcPoolName
		})
	}

	// Add the volume being moved.
	info.Volumes = append(info.Volumes, db.StorageVolumeArgs{
		Name:     newName,
		Config:   vol.Config,
		PoolName: poolName,
	})

	err = checkRestrictionsAndAggregateLimits(tx, info)
	if err != nil {
		return fmt.Errorf("Failed checking if volume move allowed: %w", err)
	}

	return nil
}

// GetImageSpaceBudget returns how much disk space is left in the given project
// for writing images.
//
// If no limit is in place, return -1.
func GetImageSpaceBudget(tx *db.ClusterTx, projectName string) (int64, error) {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return -1, err
	}

	if info == nil {
		return -1, nil
	}

	// If "features.images" is not enabled, the budget is unlimited.
	if util.IsFalse(info.Project.Config["features.images"]) {
		return -1, nil
	}

	return getSpaceBudget(tx, info, "")
}

// GetSpaceBudget returns how much disk space is left in the given project on the given storage pool.
//
// If no pool is given, the pool with the most space left is used.
//
// If no limit is in place, return -1.
func GetSpaceBudget(tx *db.ClusterTx, projectName string, poolName string) (int64, error) {
	// Check that the pool exists as a missing pool can't have a limit.
	if poolName != "" {
		_, err := tx.GetStoragePoolID(context.Background(), poolName)
		if err != nil {
			return -1, err
		}
	}

	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return -1, err
	}

	if info == nil {
		return -1, nil
	}

	return getSpaceBudget(tx, info, poolName)
}

func getSpaceBudget(tx *db.ClusterTx, info *projectInfo, poolName string) (int64, error) {
	// If no pool is given, the data may end up on any of them.
	poolNames := []string{poolName}
	if poolName == "" {
		var err error

		poolNames, err = tx.GetStoragePoolNames(context.Background())
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			return -1, fmt.Errorf("Failed loading storage pool names: %w", err)
		}
	}

	// The pool limits only apply if all the pools the project can use have one.
	poolKeys := []string{}
	poolLimited := len(poolNames) > 0
	for _, name := range poolNames {
		if !StoragePoolAllowed(info.Project.Config, name) {
			continue
		}

		key := projectLimitDiskPool + name
		if info.Project.Config[key] == "" {
			poolLimited = false
			break
		}

		poolKeys = append(poolKeys, key)
	}

	keys := []string{}
	if info.Project.Config["limits.disk"] != "" {
		keys = append(keys, "limits.disk")
	}

	if poolLimited {
		keys = append(keys, poolKeys...)
	}

	// If neither "limits.disk" nor the pool limits apply, the budget is unlimited.
	if len(keys) == 0 && !poolLimited {
		return -1, nil
	}

	instances, err := expandInstancesConfigAndDevices(info.Instances, info.Profiles)
	if err != nil {
		return -1, err
	}

	info.Instances = instances

	totals, err := getTotalsAcrossProjectEntities(info, keys, false)
	if err != nil {
		return -1, err
	}

	// Get what's left of the project limit and on the pool with the most space left.
	parser := aggregateLimitConfigValueParsers["limits.disk"]
	budget := int64(-1)
	poolBudget := int64(0)
	for _, key := range keys {
		quota, err := parser(info.Project.Config[key])
		if err != nil {
			return -1, err
		}

		left := max(quota-totals[key], 0)
		if key == "limits.disk" {
			budget = left
		} else {
			poolBudget = max(poolBudget, left)
		}
	}

	// Use the lowest of the two.
	if poolLimited && (budget < 0 || poolBudget < budget) {
		budget = poolBudget
	}

	return budget, nil
}

// Check that we would not violate the project limits or restrictions if we
// were to commit the given instances and profiles.
func checkRestrictionsAndAggregateLimits(tx *db.ClusterTx, info *projectInfo) error {
	// List of config keys for which we need to check aggregate values
	// across all project instances.
	aggregateKeys := []string{}
	isRestricted := false

	for key, value := range info.Project.Config {
		if slices.Contains(allAggregateLimits, key) || strings.HasPrefix(key, projectLimitDiskPool) {
			aggregateKeys = append(aggregateKeys, key)
			continue
		}

		if key == "restricted" && util.IsTrue(value) {
			isRestricted = true
			continue
		}
	}

	if len(aggregateKeys) == 0 && !isRestricted {
		return nil
	}

	// Check pool usage restrictions.
	if isRestricted && info.Project.Config["restricted.storage-pools.access"] != "" {
		// Build a list of all the storage pools in use.
		pools := map[string]int{}

		for _, profile := range info.Profiles {
			for _, dev := range profile.Devices {
				if dev["type"] == "disk" && dev["pool"] != "" {
					pools[dev["pool"]]++
				}
			}
		}

		for _, inst := range info.Instances {
			for _, dev := range inst.Devices {
				if dev["type"] == "disk" && dev["pool"] != "" {
					pools[dev["pool"]]++
				}
			}
		}

		for _, vol := range info.Volumes {
			pools[vol.PoolName]++
		}

		// Check that those pools are allowed.
		for poolName := range pools {
			if !StoragePoolAllowed(info.Project.Config, poolName) {
				return fmt.Errorf("Storage pool %q is not accessible from this project", poolName)
			}
		}
	}

	instances, err := expandInstancesConfigAndDevices(info.Instances, info.Profiles)
	if err != nil {
		return err
	}

	info.Instances = instances

	err = checkAggregateLimits(info, aggregateKeys)
	if err != nil {
		return err
	}

	if isRestricted {
		err = checkRestrictions(info.Project, info.Instances, info.Profiles)
		if err != nil {
			return err
		}
	}

	return nil
}

func getAggregateLimits(info *projectInfo, aggregateKeys []string) (map[string]api.ProjectStateResource, error) {
	result := map[string]api.ProjectStateResource{}

	if len(aggregateKeys) == 0 {
		return result, nil
	}

	totals, err := getTotalsAcrossProjectEntities(info, aggregateKeys, true)
	if err != nil {
		return nil, err
	}

	for _, key := range aggregateKeys {
		limit := int64(-1)
		limitStr := info.Project.Config[key]
		if limitStr != "" {
			keyName := key

			// Handle pool-specific limits.
			if strings.HasPrefix(key, projectLimitDiskPool) {
				keyName = "limits.disk"
			}

			parser := aggregateLimitConfigValueParsers[keyName]
			limit, err = parser(limitStr)
			if err != nil {
				return nil, err
			}
		}

		resource := api.ProjectStateResource{
			Usage: totals[key],
			Limit: limit,
		}

		result[key] = resource
	}

	return result, nil
}

func checkAggregateLimits(info *projectInfo, aggregateKeys []string) error {
	if len(aggregateKeys) == 0 {
		return nil
	}

	totals, err := getTotalsAcrossProjectEntities(info, aggregateKeys, false)
	if err != nil {
		return fmt.Errorf("Failed getting usage of project entities: %w", err)
	}

	for _, key := range aggregateKeys {
		keyName := key

		// Handle pool-specific limits.
		if strings.HasPrefix(key, projectLimitDiskPool) {
			keyName = "limits.disk"
		}

		parser := aggregateLimitConfigValueParsers[keyName]
		limit, err := parser(info.Project.Config[key])
		if err != nil {
			return err
		}

		if totals[key] > limit {
			return fmt.Errorf("Reached maximum aggregate value %q for %q in project %q", info.Project.Config[key], key, info.Project.Name)
		}
	}

	return nil
}

// parseHostIDMapRange parse the supplied list of host ID map ranges into a idmap.Entry slice.
func parseHostIDMapRange(isUID bool, isGID bool, listValue string) ([]idmap.Entry, error) {
	var idmaps []idmap.Entry

	for _, listItem := range util.SplitNTrimSpace(listValue, ",", -1, true) {
		rangeStart, rangeSize, err := util.ParseUint32Range(listItem)
		if err != nil {
			return nil, err
		}

		idmaps = append(idmaps, idmap.Entry{
			HostID:   int64(rangeStart),
			MapRange: int64(rangeSize),
			IsUID:    isUID,
			IsGID:    isGID,
			NSID:     -1, // We don't have this as we are just parsing host IDs.
		})
	}

	return idmaps, nil
}

// Check that the project's restrictions are not violated across the given
// instances and profiles.
func checkRestrictions(project api.Project, instances []api.Instance, profiles []api.Profile) error {
	containerConfigChecks := map[string]func(value string) error{}
	devicesChecks := map[string]func(value map[string]string) error{}

	allowContainerLowLevel := false
	allowContainerInterception := false
	allowVMLowLevel := false
	blockVMNesting := false
	requireIsolated := false
	var allowedIDMapHostUIDs, allowedIDMapHostGIDs []idmap.Entry

	for i := range allRestrictions {
		// Check if this particular restriction is defined explicitly in the project config.
		// If not, use the default value. Assign to local var so it doesn't change to the default value of
		// another restriction by time check functions run.
		// An empty value means the key is being unset, so the default value applies then too.
		restrictionKey := i
		restrictionValue := project.Config[restrictionKey]
		if restrictionValue == "" {
			restrictionValue = allRestrictions[restrictionKey]
		}

		switch restrictionKey {
		case "restricted.containers.interception":
			if restrictionValue == "full" {
				allowContainerInterception = true
			}

			for _, key := range allowableIntercept {
				containerConfigChecks[key] = func(instanceValue string) error {
					disabled := util.IsFalseOrEmpty(instanceValue)

					if restrictionValue != "allow" && restrictionValue != "full" && !disabled {
						return errors.New("Container syscall interception is forbidden")
					}

					return nil
				}
			}
		case "restricted.containers.nesting":
			containerConfigChecks["security.nesting"] = func(instanceValue string) error {
				if restrictionValue == "block" && util.IsTrue(instanceValue) {
					return errors.New("Container nesting is forbidden")
				}

				return nil
			}

		case "restricted.containers.lowlevel":
			if restrictionValue == "allow" {
				allowContainerLowLevel = true
			}

		case "restricted.containers.privilege":
			containerConfigChecks["security.privileged"] = func(instanceValue string) error {
				if restrictionValue != "allow" && util.IsTrue(instanceValue) {
					return errors.New("Privileged containers are forbidden")
				}

				return nil
			}

			requireIsolated = restrictionValue == "isolated"

			containerConfigChecks["security.idmap.isolated"] = func(instanceValue string) error {
				if restrictionValue == "isolated" && util.IsFalseOrEmpty(instanceValue) {
					return errors.New("Non-isolated containers are forbidden")
				}

				return nil
			}

		case "restricted.virtual-machines.lowlevel":
			if restrictionValue == "allow" {
				allowVMLowLevel = true
			}

		case "restricted.virtual-machines.nesting":
			if restrictionValue == "block" {
				blockVMNesting = true
			}

		case "restricted.devices.unix-char":
			devicesChecks["unix-char"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("Unix character devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.unix-block":
			devicesChecks["unix-block"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("Unix block devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.unix-hotplug":
			devicesChecks["unix-hotplug"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("Unix hotplug devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.infiniband":
			devicesChecks["infiniband"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("Infiniband devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.gpu":
			devicesChecks["gpu"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("GPU devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.usb":
			devicesChecks["usb"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("USB devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.pci":
			devicesChecks["pci"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("PCI devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.proxy":
			devicesChecks["proxy"] = func(device map[string]string) error {
				if restrictionValue != "allow" {
					return errors.New("Proxy devices are forbidden")
				}

				return nil
			}

		case "restricted.devices.nic":
			devicesChecks["nic"] = func(device map[string]string) error {
				// Check if the NICs are allowed at all.
				switch restrictionValue {
				case "block":
					return errors.New("Network devices are forbidden")
				case "managed":
					if device["network"] == "" {
						return errors.New("Only managed network devices are allowed")
					}
				}

				// The host-side interface name is the host's to pick.
				if restrictionValue != "allow" && device["host_name"] != "" {
					return errors.New("Setting the host interface name is forbidden")
				}

				// VLANs on a shared network aren't the project's to pick (nested OVN NICs are their own).
				if restrictionValue != "allow" && device["nested"] == "" {
					for _, key := range []string{"vlan", "vlan.tagged", "vlan.ingress"} {
						if device[key] != "" {
							return fmt.Errorf("Setting %q on network devices is forbidden", key)
						}
					}
				}

				// Check if the NIC's parent/network setting is allowed based on the
				// restricted.devices.nic and restricted.networks.access settings.
				if device["network"] != "" {
					if !NetworkAllowed(&project, device["network"], true) {
						return errors.New("Network not allowed in project")
					}
				} else if device["parent"] != "" {
					if !NetworkAllowed(&project, device["parent"], false) {
						return errors.New("Network not allowed in project")
					}
				}

				if device["failover"] != "" && !NetworkAllowed(&project, device["failover"], false) {
					return errors.New("Failover network not allowed in project")
				}

				if device["vrf"] != "" && !NetworkAllowed(&project, device["vrf"], false) {
					return errors.New("VRF not allowed in project")
				}

				return nil
			}

		case "restricted.devices.disk":
			devicesChecks["disk"] = func(device map[string]string) error {
				// The root device is always allowed, but the pool it references
				// must still be accessible (not equivalent to a size limit of 0).
				if device["path"] == "/" && device["pool"] != "" {
					if !StoragePoolAllowed(project.Config, device["pool"]) {
						return fmt.Errorf("Storage pool %q is not accessible from this project", device["pool"])
					}

					return nil
				}

				// Always allow the cloud-init config drive.
				if device["path"] == "" && device["source"] == "cloud-init:config" {
					return nil
				}

				// Always allow the agent config drive.
				if device["path"] == "" && device["source"] == "agent:config" {
					return nil
				}

				switch restrictionValue {
				case "block":
					return errors.New("Disk devices are forbidden")
				case "managed":
					if device["pool"] == "" {
						return errors.New("Attaching disks not backed by a pool is forbidden")
					}

				case "allow":
					if device["pool"] == "" {
						allowed, _ := CheckRestrictedDevicesDiskPaths(project.Config, device["source"])
						if !allowed {
							return fmt.Errorf("Disk source path %q not allowed", device["source"])
						}
					}
				}

				if device["pool"] != "" && !StoragePoolAllowed(project.Config, device["pool"]) {
					return fmt.Errorf("Storage pool %q is not accessible from this project", device["pool"])
				}

				// A dependent volume is deleted with the instance, so it can't be borrowed from another project.
				if device["pool"] != "" && util.IsTrue(device["dependent"]) && StorageVolumeProjectFromRecord(&project, db.StoragePoolVolumeTypeCustom) != project.Name {
					return errors.New("Dependent disks are forbidden when using the storage volumes of another project")
				}

				return nil
			}

		case "restricted.idmap.uid":
			var err error
			allowedIDMapHostUIDs, err = parseHostIDMapRange(true, false, restrictionValue)
			if err != nil {
				return fmt.Errorf("Failed parsing %q: %w", "restricted.idmap.uid", err)
			}

		case "restricted.idmap.gid":
			var err error
			allowedIDMapHostGIDs, err = parseHostIDMapRange(false, true, restrictionValue)
			if err != nil {
				return fmt.Errorf("Failed parsing %q: %w", "restricted.idmap.uid", err)
			}
		}
	}

	// Common config check logic between instances and profiles.
	entityConfigChecker := func(instType instancetype.Type, entityName string, config map[string]string) error {
		entityTypeLabel := instType.String()
		if instType == instancetype.Any {
			entityTypeLabel = "profile"
		}

		isContainerOrProfile := instType == instancetype.Container || instType == instancetype.Any
		isVMOrProfile := instType == instancetype.VM || instType == instancetype.Any

		// VM nesting is on by default, so when blocked, require it to be explicitly disabled.
		if blockVMNesting && instType == instancetype.VM && !util.IsFalse(config["security.nesting"]) {
			return fmt.Errorf(`Virtual machine nesting is forbidden on %s %q of project %q ("security.nesting" must be set to "false")`, entityTypeLabel, entityName, project.Name)
		}

		// Non-isolation is the default, so when isolation is required, the container must explicitly enable it.
		if requireIsolated && instType == instancetype.Container && util.IsFalseOrEmpty(config["security.idmap.isolated"]) {
			return fmt.Errorf(`Non-isolated containers are forbidden on %s %q of project %q ("security.idmap.isolated" must be set to "true")`, entityTypeLabel, entityName, project.Name)
		}

		// Container runtime state is restored by CRIU as root and may come from a backup or migration.
		if !allowContainerLowLevel && instType == instancetype.Container && util.IsTrue(config["migration.stateful"]) {
			return fmt.Errorf(`Stateful containers are forbidden on %s %q of project %q ("migration.stateful" must not be set to "true")`, entityTypeLabel, entityName, project.Name)
		}

		for key, value := range config {
			if ((isContainerOrProfile && !allowContainerLowLevel) || (isVMOrProfile && !allowVMLowLevel)) && key == "raw.idmap" {
				// If the low-level raw.idmap is used check whether the raw.idmap host IDs
				// are allowed based on the project's allowed ID map Host UIDs and GIDs.
				idmaps, err := idmap.NewSetFromIncusIDMap(value)
				if err != nil {
					return err
				}

				for i, entry := range idmaps.Entries {
					if !entry.HostIDsCoveredBy(allowedIDMapHostUIDs, allowedIDMapHostGIDs) {
						return fmt.Errorf(`Use of low-level "raw.idmap" element %d on %s %q of project %q is forbidden`, i, entityTypeLabel, entityName, project.Name)
					}

					// Container root must keep coming from the daemon's own allocation, otherwise a host
					// user mapped onto it would own the instance directory and its on-disk root files.
					if entry.NSID == 0 {
						return fmt.Errorf(`Use of low-level "raw.idmap" element %d on %s %q of project %q is forbidden`, i, entityTypeLabel, entityName, project.Name)
					}
				}

				// Skip the other checks.
				continue
			}

			// All of the interception options come with "full".
			intercept := allowContainerInterception && strings.HasPrefix(key, "security.syscalls.intercept")
			if isContainerOrProfile && !allowContainerLowLevel && !intercept && isContainerLowLevelOptionForbidden(key) {
				return fmt.Errorf("Use of low-level config %q on %s %q of project %q is forbidden", key, entityTypeLabel, entityName, project.Name)
			}

			// A percentage above 100 raises the CPU weight above every other instance's default.
			if isContainerOrProfile && !allowContainerLowLevel && key == "limits.cpu.allowance" {
				percent, isPercent := strings.CutSuffix(value, "%")
				if isPercent {
					n, err := strconv.Atoi(percent)
					if err == nil && n > 100 {
						return fmt.Errorf(`Use of "limits.cpu.allowance" above 100%% on %s %q of project %q is forbidden`, entityTypeLabel, entityName, project.Name)
					}
				}
			}

			if isVMOrProfile && !allowVMLowLevel && isVMLowLevelOptionForbidden(key) {
				return fmt.Errorf("Use of low-level config %q on %s %q of project %q is forbidden", key, entityTypeLabel, entityName, project.Name)
			}

			var checker func(value string) error
			if isContainerOrProfile {
				checker = containerConfigChecks[key]
			}

			if checker == nil {
				continue
			}

			err := checker(value)
			if err != nil {
				return fmt.Errorf("Invalid value %q for config %q on %s %q of project %q: %w", value, key, instType, entityName, project.Name, err)
			}
		}

		return nil
	}

	// Common devices check logic between instances and profiles.
	entityDevicesChecker := func(instType instancetype.Type, entityName string, devices map[string]map[string]string) error {
		entityTypeLabel := instType.String()
		if instType == instancetype.Any {
			entityTypeLabel = "profile"
		}

		for name, device := range devices {
			check, ok := devicesChecks[device["type"]]
			if !ok {
				continue
			}

			err := check(device)
			if err != nil {
				return fmt.Errorf("Invalid device %q on %s %q of project %q: %w", name, entityTypeLabel, entityName, project.Name, err)
			}
		}
		return nil
	}

	for _, inst := range instances {
		instType, err := instancetype.New(inst.Type)
		if err != nil {
			return err
		}

		err = entityConfigChecker(instType, inst.Name, inst.Config)
		if err != nil {
			return err
		}

		err = entityDevicesChecker(instType, inst.Name, inst.Devices)
		if err != nil {
			return err
		}
	}

	for _, profile := range profiles {
		err := entityConfigChecker(instancetype.Any, profile.Name, profile.Config)
		if err != nil {
			return err
		}

		err = entityDevicesChecker(instancetype.Any, profile.Name, profile.Devices)
		if err != nil {
			return err
		}
	}

	return nil
}

// CheckRestrictedDevicesDiskPaths checks whether the disk's source path is within the allowed paths specified in
// the project's restricted.devices.disk.paths config setting.
// If no allowed paths are specified in project, then it allows all paths, and returns true and empty string.
// If allowed paths are specified, and one matches, returns true and the matching allowed parent source path.
// Otherwise if sourcePath not allowed returns false and empty string.
func CheckRestrictedDevicesDiskPaths(projectConfig map[string]string, sourcePath string) (bool, string) {
	if projectConfig["restricted.devices.disk.paths"] == "" {
		return true, ""
	}

	// Clean, then add trailing slash, to ensure we are prefix matching on whole path.
	sourcePath = fmt.Sprintf("%s/", filepath.Clean(sourcePath))
	for parentSourcePath := range strings.SplitSeq(projectConfig["restricted.devices.disk.paths"], ",") {
		// Clean, then add trailing slash, to ensure we are prefix matching on whole path.
		parentSourcePathTrailing := fmt.Sprintf("%s/", filepath.Clean(parentSourcePath))
		if strings.HasPrefix(sourcePath, parentSourcePathTrailing) {
			return true, parentSourcePath
		}
	}

	return false, ""
}

var allAggregateLimits = []string{
	"limits.cpu",
	"limits.disk",
	"limits.memory",
	"limits.processes",
}

// allRestrictions lists all available 'restrict.*' config keys along with their default setting.
var allRestrictions = map[string]string{
	"restricted.backups":                   "block",
	"restricted.backups.servers":           "",
	"restricted.cluster.groups":            "",
	"restricted.cluster.target":            "block",
	"restricted.containers.nesting":        "block",
	"restricted.containers.interception":   "block",
	"restricted.containers.lowlevel":       "block",
	"restricted.containers.privilege":      "unprivileged",
	"restricted.virtual-machines.lowlevel": "block",
	"restricted.virtual-machines.nesting":  "allow",
	"restricted.devices.unix-char":         "block",
	"restricted.devices.unix-block":        "block",
	"restricted.devices.unix-hotplug":      "block",
	"restricted.devices.infiniband":        "block",
	"restricted.devices.gpu":               "block",
	"restricted.devices.usb":               "block",
	"restricted.devices.pci":               "block",
	"restricted.devices.proxy":             "block",
	"restricted.devices.nic":               "managed",
	"restricted.devices.disk":              "managed",
	"restricted.devices.disk.paths":        "",
	"restricted.idmap.uid":                 "",
	"restricted.idmap.gid":                 "",
	"restricted.images.servers":            "",
	"restricted.migrations.servers":        "",
	"restricted.networks.access":           "",
	"restricted.snapshots":                 "block",
	"restricted.storage-pools.access":      "",
}

// allowableIntercept lists all syscall interception keys which may be allowed.
var allowableIntercept = []string{
	"security.syscalls.intercept.bpf",
	"security.syscalls.intercept.bpf.devices",
	"security.syscalls.intercept.mknod",
	"security.syscalls.intercept.mount",
	"security.syscalls.intercept.mount.fuse",
	"security.syscalls.intercept.setxattr",
	"security.syscalls.intercept.sysinfo",
}

// Return true if a low-level container option is forbidden.
func isContainerLowLevelOptionForbidden(key string) bool {
	if strings.HasPrefix(key, "security.syscalls.intercept") && !slices.Contains(allowableIntercept, key) {
		return true
	}

	if strings.HasPrefix(key, "security.bpffs") {
		return true
	}

	if slices.Contains([]string{
		"boot.autostart.delay",
		"boot.host_shutdown_action",
		"boot.host_shutdown_timeout",
		"linux.kernel_modules",
		"limits.memory.swap",
		"limits.memory.oom_priority",
		"raw.apparmor",
		"raw.idmap",
		"raw.lxc",
		"raw.seccomp",
		"security.guestapi.images",
		"security.idmap.base",
		"security.idmap.size",
		"security.selinux.domain",
		"security.selinux.label_rootfs",
		"security.selinux.level",
		"security.selinux.type",
	},
		key) {
		return true
	}

	return false
}

// Return true if a low-level VM option is forbidden.
func isVMLowLevelOptionForbidden(key string) bool {
	return slices.Contains([]string{
		"boot.autostart.delay",
		"boot.host_shutdown_action",
		"boot.host_shutdown_timeout",
		"limits.memory.hugepages",
		"limits.memory.oom_priority",
		"raw.apparmor",
		"raw.idmap",
		"raw.qemu",
		"raw.qemu.conf",
		"raw.qemu.qmp.early",
		"raw.qemu.qmp.post-start",
		"raw.qemu.qmp.pre-start",
		"raw.qemu.scriptlet",
		"security.selinux.domain",
		"security.selinux.label_rootfs",
		"security.selinux.level",
		"security.selinux.type",
	},
		key)
}

// AllowInstanceUpdate returns an error if any project-specific limit or
// restriction is violated when updating an existing instance.
// The check fails if the name no longer belongs to the instance with the given ID.
// Unsafe volatile.* keys missing from req.Config are added back in restricted projects.
func AllowInstanceUpdate(tx *db.ClusterTx, projectName, instanceName string, instanceID int, req api.InstancePut) error {
	return allowInstanceUpdate(tx, projectName, instanceName, instanceID, req, false)
}

// AllowSnapshotRestore checks project limits and restrictions for a snapshot restore, replacing unsafe volatile.* keys in req.Config.
func AllowSnapshotRestore(tx *db.ClusterTx, projectName, instanceName string, instanceID int, req api.InstancePut) error {
	return allowInstanceUpdate(tx, projectName, instanceName, instanceID, req, true)
}

func allowInstanceUpdate(tx *db.ClusterTx, projectName, instanceName string, instanceID int, req api.InstancePut, restore bool) error {
	// The checks below use the type of the named instance, so it must be the one being updated.
	id, err := tx.GetInstanceID(context.Background(), projectName, instanceName)
	if err != nil {
		return err
	}

	if id != instanceID {
		return api.StatusErrorf(http.StatusConflict, "Instance %q was replaced by another instance", instanceName)
	}

	var updatedInstance *api.Instance
	var currentConfig map[string]string
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	// Change the instance being updated.
	for i, inst := range info.Instances {
		if inst.Name != instanceName {
			continue
		}

		// Keep the recorded config to compare the volatile.* keys against.
		currentConfig = inst.Config

		info.Instances[i].Profiles = req.Profiles
		info.Instances[i].Config = req.Config
		info.Instances[i].Devices = req.Devices
		updatedInstance = &info.Instances[i]
	}

	// The instance may have been renamed or deleted since the caller loaded it.
	if updatedInstance == nil {
		return api.StatusErrorf(http.StatusNotFound, "Instance %q not found", instanceName)
	}

	instType, err := instancetype.New(updatedInstance.Type)
	if err != nil {
		return err
	}

	// Snapshots carry server-generated volatile.* keys that legitimately differ from the instance.
	if restore {
		restoreRestrictedVolatileConfig(info.Project, instType, req.Config, currentConfig)
	} else {
		keepRestrictedVolatileConfig(info.Project, instType, req.Config, currentConfig)
	}

	// Special case restriction checks on volatile.* keys, since we want to
	// detect if they were changed or added.
	err = checkRestrictionsOnVolatileConfig(
		info.Project, instType, updatedInstance.Name, req.Config, currentConfig, false, false,
	)
	if err != nil {
		return err
	}

	err = checkRestrictionsAndAggregateLimits(tx, info)
	if err != nil {
		return fmt.Errorf("Failed checking if instance update allowed: %w", err)
	}

	return nil
}

// checkRestrictedVolumeConfig returns an error if a restricted project attempts to set
// low-level volume options that are passed to filesystem or storage tooling running as root.
// Such projects may only use the pool's configured default or keep the volume's current value.
func checkRestrictedVolumeConfig(tx *db.ClusterTx, info *projectInfo, poolName string, config map[string]string, currentConfig map[string]string) error {
	if !util.IsTrue(info.Project.Config["restricted"]) {
		return nil
	}

	// Find the low-level options being changed.
	changed := map[string]string{}
	for key, value := range config {
		if key != "block.create_options" && !strings.HasPrefix(key, "linstor.raw.") {
			continue
		}

		currentValue, ok := currentConfig[key]
		if (ok && value == currentValue) || (key == "block.create_options" && value == "") {
			continue
		}

		changed[key] = value
	}

	// Raw LINSTOR properties can't be removed either.
	for key := range currentConfig {
		_, ok := config[key]
		if !ok && strings.HasPrefix(key, "linstor.raw.") {
			changed[key] = ""
		}
	}

	if len(changed) == 0 {
		return nil
	}

	_, pool, _, err := tx.GetStoragePool(context.Background(), poolName)
	if err != nil {
		return err
	}

	for key, value := range changed {
		if value == "" || value != pool.Config["volume."+key] {
			return fmt.Errorf("Storage volume option %q cannot be set in a restricted project", key)
		}
	}

	return nil
}

// AllowVolumeConfig returns an error if any project-specific restriction is
// violated by the effective config of a volume being created or updated.
func AllowVolumeConfig(tx *db.ClusterTx, projectName string, poolName string, config map[string]string, currentConfig map[string]string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	return checkRestrictedVolumeConfig(tx, info, poolName, config, currentConfig)
}

// hasDiskLimit returns whether the project sets limits.disk or a pool-specific disk limit.
func hasDiskLimit(config map[string]string) bool {
	if config["limits.disk"] != "" {
		return true
	}

	for key := range config {
		if strings.HasPrefix(key, projectLimitDiskPool) {
			return true
		}
	}

	return false
}

// AllowVolumeUpdate returns an error if any project-specific limit or
// restriction is violated when updating an existing custom volume.
func AllowVolumeUpdate(tx *db.ClusterTx, projectName string, poolName string, volumeName string, req api.StorageVolumePut, currentConfig map[string]string) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	err = checkRestrictedVolumeConfig(tx, info, poolName, req.Config, currentConfig)
	if err != nil {
		return err
	}

	// Without a disk limit there's nothing to do.
	if !hasDiskLimit(info.Project.Config) {
		return nil
	}

	// Change the volume being updated.
	for i, volume := range info.Volumes {
		if volume.Name != volumeName {
			continue
		}

		info.Volumes[i].Config = req.Config
	}

	err = checkRestrictionsAndAggregateLimits(tx, info)
	if err != nil {
		return fmt.Errorf("Failed checking if volume update allowed: %w", err)
	}

	return nil
}

// AllowProfileCreation checks that project limits and restrictions are not
// violated when creating a profile.
func AllowProfileCreation(tx *db.ClusterTx, projectName string, req api.ProfilesPost) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil {
		return nil
	}

	// Add the profile being created.
	info.Profiles = append(info.Profiles, api.Profile{
		Name:       req.Name,
		ProfilePut: req.ProfilePut,
	})

	err = checkRestrictionsAndAggregateLimits(tx, info)
	if err != nil {
		return fmt.Errorf("Failed checking if profile creation allowed: %w", err)
	}

	return nil
}

// AllowProfileUpdate checks that project limits and restrictions are not
// violated when changing a profile.
func AllowProfileUpdate(tx *db.ClusterTx, projectName, profileName string, req api.ProfilePut) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info != nil {
		// Change the profile being updated.
		found := false
		for i, profile := range info.Profiles {
			if profile.Name != profileName {
				continue
			}

			info.Profiles[i].Config = req.Config
			info.Profiles[i].Devices = req.Devices
			found = true
		}

		// Refuse rather than pass an update we couldn't check (profile renamed or deleted meanwhile).
		if !found {
			return api.StatusErrorf(http.StatusNotFound, "Profile %q not found", profileName)
		}

		err = checkRestrictionsAndAggregateLimits(tx, info)
		if err != nil {
			return fmt.Errorf("Failed checking if profile update allowed: %w", err)
		}
	}

	// The default project's profiles also apply to the projects without their own.
	if projectName != api.ProjectDefaultName {
		return nil
	}

	ctx := context.Background()

	projects, err := cluster.GetProjects(ctx, tx.Tx())
	if err != nil {
		return err
	}

	for _, p := range projects {
		if p.Name == api.ProjectDefaultName {
			continue
		}

		err = allowInheritedProfileUpdate(tx, p.Name, profileName, req)
		if err != nil {
			return err
		}
	}

	return nil
}

// allowInheritedProfileUpdate checks a default project profile change against a project using it.
func allowInheritedProfileUpdate(tx *db.ClusterTx, projectName string, profileName string, req api.ProfilePut) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil || util.IsTrue(info.Project.Config["features.profiles"]) {
		return nil
	}

	// Only consider the profiles applied to the project's instances.
	used := []string{}
	for _, inst := range info.Instances {
		used = append(used, inst.Profiles...)
	}

	if !slices.Contains(used, profileName) {
		return nil
	}

	profiles := make([]api.Profile, 0, len(info.Profiles))
	for _, profile := range info.Profiles {
		if !slices.Contains(used, profile.Name) {
			continue
		}

		if profile.Name == profileName {
			profile.Config = req.Config
			profile.Devices = req.Devices
		}

		profiles = append(profiles, profile)
	}

	info.Profiles = profiles

	err = checkRestrictionsAndAggregateLimits(tx, info)
	if err != nil {
		// Don't expose the details of another project.
		return api.StatusErrorf(http.StatusForbidden, "Profile update isn't allowed by the limits or restrictions of a project using it")
	}

	return nil
}

// AllowProjectUpdate checks the new config to be set on a project is valid.
func AllowProjectUpdate(tx *db.ClusterTx, projectName string, config map[string]string, changed []string) error {
	info, err := fetchProject(tx, projectName, false)
	if err != nil {
		return err
	}

	info.Instances, err = expandInstancesConfigAndDevices(info.Instances, info.Profiles)
	if err != nil {
		return err
	}

	// List of keys that need to check aggregate values across all project
	// instances.
	aggregateKeys := []string{}

	// Restrictions only apply to restricted projects, so only check them there.
	if util.IsTrue(config["restricted"]) {
		for _, key := range changed {
			// Turning restrictions on checks the existing content too.
			if !strings.HasPrefix(key, "restricted.") && key != "restricted" {
				continue
			}

			project := api.Project{
				Name: projectName,
				ProjectPut: api.ProjectPut{
					Config: config,
				},
			}

			err := checkRestrictions(project, info.Instances, info.Profiles)
			if err != nil {
				return fmt.Errorf("Conflict detected when changing %q in project %q: %w", key, projectName, err)
			}

			break
		}
	}

	for _, key := range changed {
		switch key {
		case "limits.instances":
			err := validateTotalInstanceCountLimit(info.Instances, config[key], projectName)
			if err != nil {
				return fmt.Errorf("Can't change limits.instances in project %q: %w", projectName, err)
			}

		case "limits.containers":
			fallthrough
		case "limits.virtual-machines":
			err := validateInstanceCountLimit(info.Instances, key, config[key], projectName)
			if err != nil {
				return fmt.Errorf("Can't change %q in project %q: %w", key, projectName, err)
			}

		case "limits.processes":
			fallthrough
		case "limits.cpu":
			fallthrough
		case "limits.memory":
			fallthrough
		case "limits.disk":
			aggregateKeys = append(aggregateKeys, key)
		}
	}

	if len(aggregateKeys) > 0 {
		totals, err := getTotalsAcrossProjectEntities(info, aggregateKeys, false)
		if err != nil {
			return err
		}

		for _, key := range aggregateKeys {
			err := validateAggregateLimit(totals, key, config[key])
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// Check that limits.instances, i.e. the total limit of containers/virtual machines allocated
// to the user is equal to or above the current count.
func validateTotalInstanceCountLimit(instances []api.Instance, value, project string) error {
	if value == "" {
		return nil
	}

	limit, err := strconv.Atoi(value)
	if err != nil {
		return err
	}

	count := len(instances)

	if limit < count {
		return fmt.Errorf(`"limits.instances" is too low: there currently are %d total instances in project %q`, count, project)
	}

	return nil
}

// Check that limits.containers or limits.virtual-machines is equal or above
// the current count.
func validateInstanceCountLimit(instances []api.Instance, key, value, project string) error {
	if value == "" {
		return nil
	}

	instanceType := countConfigInstanceType[key]
	limit, err := strconv.Atoi(value)
	if err != nil {
		return err
	}

	dbType, err := instancetype.New(string(instanceType))
	if err != nil {
		return err
	}

	count := 0
	for _, inst := range instances {
		if inst.Type == dbType.String() {
			count++
		}
	}

	if limit < count {
		return fmt.Errorf(`%q is too low: there currently are %d instances of type %s in project %q`, key, count, instanceType, project)
	}

	return nil
}

var countConfigInstanceType = map[string]api.InstanceType{
	"limits.containers":       api.InstanceTypeContainer,
	"limits.virtual-machines": api.InstanceTypeVM,
}

// Validates an aggregate limit, checking that the new value is not below the
// current total amount.
func validateAggregateLimit(totals map[string]int64, key, value string) error {
	if value == "" {
		return nil
	}

	keyName := key

	// Handle pool-specific limits.
	if strings.HasPrefix(key, projectLimitDiskPool) {
		keyName = "limits.disk"
	}

	parser := aggregateLimitConfigValueParsers[keyName]
	limit, err := parser(value)
	if err != nil {
		return fmt.Errorf("Invalid value %q for limit %q: %w", value, key, err)
	}

	total := totals[key]
	if limit < total {
		keyName := key

		// Handle pool-specific limits.
		if strings.HasPrefix(key, projectLimitDiskPool) {
			keyName = "limits.disk"
		}

		printer := aggregateLimitConfigValuePrinters[keyName]
		return fmt.Errorf("%q is too low: current total is %q", key, printer(total))
	}

	return nil
}

// Return true if the project has some limits or restrictions set.
func projectHasLimitsOrRestrictions(project api.Project) bool {
	for k, v := range project.Config {
		if strings.HasPrefix(k, "limits.") {
			return true
		}

		if k == "restricted" && util.IsTrue(v) {
			return true
		}
	}

	return false
}

// Hold information associated with the project, such as profiles and
// instances.
type projectInfo struct {
	Project    api.Project
	Profiles   []api.Profile
	Instances  []api.Instance
	Volumes    []db.StorageVolumeArgs
	ImagesSize int64
}

// Fetch the given project from the database along with its profiles, instances
// and possibly custom volumes.
//
// If the skipIfNoLimits flag is true, then profiles, instances and volumes
// won't be loaded if the profile has no limits set on it, and nil will be
// returned.
func fetchProject(tx *db.ClusterTx, projectName string, skipIfNoLimits bool) (*projectInfo, error) {
	ctx := context.Background()
	dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
	if err != nil {
		return nil, fmt.Errorf("Fetch project database object: %w", err)
	}

	project, err := dbProject.ToAPI(ctx, tx.Tx())
	if err != nil {
		return nil, err
	}

	if skipIfNoLimits && !projectHasLimitsOrRestrictions(*project) {
		return nil, nil
	}

	profilesFilter := cluster.ProfileFilter{}

	// If the project has the profiles feature enabled, we use its own
	// profiles to expand the instances configs, otherwise we use the
	// profiles from the default project.
	defaultProject := api.ProjectDefaultName
	if projectName == api.ProjectDefaultName || util.IsTrue(project.Config["features.profiles"]) {
		profilesFilter.Project = &projectName
	} else {
		profilesFilter.Project = &defaultProject
	}

	dbProfiles, err := cluster.GetProfiles(ctx, tx.Tx(), profilesFilter)
	if err != nil {
		return nil, fmt.Errorf("Fetch profiles from database: %w", err)
	}

	dbProfileConfigs, err := cluster.GetReferencedProfileConfigs(ctx, tx.Tx(), dbProfiles)
	if err != nil {
		return nil, fmt.Errorf("Fetch profile configs from database: %w", err)
	}

	dbProfileDevices, err := cluster.GetReferencedProfileDevices(ctx, tx.Tx(), dbProfiles)
	if err != nil {
		return nil, fmt.Errorf("Fetch profile devices from database: %w", err)
	}

	profiles := make([]api.Profile, 0, len(dbProfiles))
	for _, profile := range dbProfiles {
		apiProfile, err := profile.ToAPI(ctx, tx.Tx(), dbProfileConfigs, dbProfileDevices)
		if err != nil {
			return nil, err
		}

		profiles = append(profiles, *apiProfile)
	}

	dbInstances, err := cluster.GetInstances(ctx, tx.Tx(), cluster.InstanceFilter{Project: &projectName})
	if err != nil {
		return nil, fmt.Errorf("Fetch project instances from database: %w", err)
	}

	dbInstanceIDs := make([]int, 0, len(dbInstances))
	for _, dbInstance := range dbInstances {
		dbInstanceIDs = append(dbInstanceIDs, dbInstance.ID)
	}

	dbInstanceConfigs, err := cluster.GetConfig(ctx, tx.Tx(), "instances", "instance", cluster.ConfigFilter{ReferenceID: dbInstanceIDs})
	if err != nil {
		return nil, fmt.Errorf("Fetch instance configs from database: %w", err)
	}

	dbInstanceDevices, err := cluster.GetDevices(ctx, tx.Tx(), "instances", "instance", cluster.DeviceFilter{ReferenceID: dbInstanceIDs})
	if err != nil {
		return nil, fmt.Errorf("Fetch instance devices from database: %w", err)
	}

	dbInstanceProfiles, err := cluster.GetAllInstanceProfiles(ctx, tx.Tx())
	if err != nil {
		return nil, fmt.Errorf("Fetch instance profiles from database: %w", err)
	}

	instances := make([]api.Instance, 0, len(dbInstances))
	for _, inst := range dbInstances {
		apiInstance, err := inst.ToAPI(ctx, tx.Tx(), dbInstanceConfigs, dbInstanceDevices, dbInstanceProfiles, dbProfileConfigs, dbProfileDevices)
		if err != nil {
			return nil, fmt.Errorf("Failed to get API data for instance %q in project %q: %w", inst.Name, inst.Project, err)
		}

		instances = append(instances, *apiInstance)
	}

	volumes, err := tx.GetCustomVolumesInProject(ctx, projectName)
	if err != nil {
		return nil, fmt.Errorf("Fetch project custom volumes from database: %w", err)
	}

	info := &projectInfo{
		Project:   *project,
		Profiles:  profiles,
		Instances: instances,
		Volumes:   volumes,
	}

	// The project's own images count against its disk limit.
	if projectName == api.ProjectDefaultName || util.IsTrue(project.Config["features.images"]) {
		images, err := cluster.GetImages(ctx, tx.Tx(), cluster.ImageFilter{Project: &projectName})
		if err != nil {
			return nil, fmt.Errorf("Fetch project images from database: %w", err)
		}

		for _, image := range images {
			info.ImagesSize, err = addLimit(info.ImagesSize, image.Size)
			if err != nil {
				return nil, fmt.Errorf("Invalid size for image %q in project %q: %w", image.Fingerprint, projectName, err)
			}
		}
	}

	return info, nil
}

// Expand the configuration and devices of the given instances, taking the give
// project profiles into account.
func expandInstancesConfigAndDevices(instances []api.Instance, profiles []api.Profile) ([]api.Instance, error) {
	expandedInstances := make([]api.Instance, len(instances))

	// Index of all profiles by name.
	profilesByName := map[string]api.Profile{}
	for _, profile := range profiles {
		profilesByName[profile.Name] = profile
	}

	for i, inst := range instances {
		apiProfiles := make([]api.Profile, len(inst.Profiles))

		for j, name := range inst.Profiles {
			profile := profilesByName[name]
			apiProfiles[j] = profile
		}

		expandedInstances[i] = inst
		expandedInstances[i].Config = db.ExpandInstanceConfig(inst.Config, apiProfiles)
		expandedInstances[i].Devices = db.ExpandInstanceDevices(deviceconfig.NewDevices(inst.Devices), apiProfiles).CloneNative()
	}

	return expandedInstances, nil
}

// addLimit adds a value to a running total, refusing an overflow.
func addLimit(total int64, value int64) (int64, error) {
	if value < 0 || total > math.MaxInt64-value {
		return 0, errors.New("Value too large")
	}

	return total + value, nil
}

// Sum of the effective values for the given limits across all project
// entities (instances and custom volumes).
func getTotalsAcrossProjectEntities(info *projectInfo, keys []string, skipUnset bool) (map[string]int64, error) {
	totals := map[string]int64{}

	for _, key := range keys {
		totals[key] = 0
		if key == "limits.disk" {
			totals[key] = info.ImagesSize
		}

		if key == "limits.disk" || strings.HasPrefix(key, projectLimitDiskPool) {
			poolName := ""
			fields := strings.SplitN(key, projectLimitDiskPool, 2)
			if len(fields) == 2 {
				poolName = fields[1]
			}

			for _, volume := range info.Volumes {
				if poolName != "" && volume.PoolName != poolName {
					continue
				}

				value, ok := volume.Config["size"]
				if !ok || value == "" {
					if skipUnset {
						continue
					}

					return nil, fmt.Errorf(`Custom volume %q in project %q has no "size" config set`, volume.Name, info.Project.Name)
				}

				limit, err := units.ParseByteSizeString(value)
				if err != nil {
					return nil, fmt.Errorf(`Parse "size" for custom volume %q in project %q: %w`, volume.Name, info.Project.Name, err)
				}

				// The storage layer treats a zero size as unset.
				if limit == 0 {
					if skipUnset {
						continue
					}

					return nil, fmt.Errorf(`Custom volume %q in project %q has no "size" config set`, volume.Name, info.Project.Name)
				}

				totals[key], err = addLimit(totals[key], limit)
				if err != nil {
					return nil, fmt.Errorf(`Invalid "size" for custom volume %q in project %q: %w`, volume.Name, info.Project.Name, err)
				}
			}
		}
	}

	for _, inst := range info.Instances {
		limits, err := getInstanceLimits(inst, keys, skipUnset)
		if err != nil {
			return nil, err
		}

		for _, key := range keys {
			totals[key], err = addLimit(totals[key], limits[key])
			if err != nil {
				return nil, fmt.Errorf("Invalid %q for instance %q in project %q: %w", key, inst.Name, inst.Project, err)
			}
		}
	}

	return totals, nil
}

// Return the effective instance-level values for the limits with the given keys.
func getInstanceLimits(inst api.Instance, keys []string, skipUnset bool) (map[string]int64, error) {
	var err error
	limits := map[string]int64{}

	for _, key := range keys {
		var limit int64
		keyName := key

		// Handle pool-specific limits.
		if strings.HasPrefix(key, projectLimitDiskPool) {
			keyName = "limits.disk"
		}

		parser := aggregateLimitConfigValueParsers[keyName]

		if key == "limits.disk" || strings.HasPrefix(key, projectLimitDiskPool) {
			poolName := ""
			fields := strings.SplitN(key, projectLimitDiskPool, 2)
			if len(fields) == 2 {
				poolName = fields[1]
			}

			_, device, err := instance.GetRootDiskDevice(inst.Devices)
			if err != nil {
				return nil, fmt.Errorf("Failed getting root disk device for instance %q in project %q: %w", inst.Name, inst.Project, err)
			}

			if poolName != "" && device["pool"] != poolName {
				continue
			}

			value, ok := device["size"]
			if !ok || value == "" {
				if skipUnset {
					continue
				}

				return nil, fmt.Errorf(`Instance %q in project %q has no "size" config set on the root device either directly or via a profile`, inst.Name, inst.Project)
			}

			limit, err = parser(value)
			if err != nil {
				if skipUnset {
					continue
				}

				return nil, fmt.Errorf("Failed parsing %q for instance %q in project %q", key, inst.Name, inst.Project)
			}

			// The storage layer treats a zero size as unset.
			if limit == 0 {
				if skipUnset {
					continue
				}

				return nil, fmt.Errorf(`Instance %q in project %q has no "size" config set on the root device either directly or via a profile`, inst.Name, inst.Project)
			}

			// Add size.state accounting for VM root disks.
			if inst.Type == instancetype.VM.String() {
				sizeStateValue, ok := device["size.state"]
				if !ok {
					// TODO: In case the VMs storage drivers config drive size isn't the default,
					// the limits accounting will be incorrect.
					sizeStateValue = deviceconfig.DefaultVMBlockFilesystemSize
				}

				sizeStateLimit, err := parser(sizeStateValue)
				if err != nil {
					if skipUnset {
						continue
					}

					return nil, fmt.Errorf("Failed parsing %q for instance %q in project %q", "size.state", inst.Name, inst.Project)
				}

				limit, err = addLimit(limit, sizeStateLimit)
				if err != nil {
					return nil, fmt.Errorf("Invalid %q for instance %q in project %q: %w", "size.state", inst.Name, inst.Project, err)
				}
			}
		} else {
			// Skip processing for 'limits.processes' if the instance type is VM,
			// as this limit is only applicable to containers.
			if key == "limits.processes" && inst.Type == instancetype.VM.String() {
				continue
			}

			value, ok := inst.Config[key]
			if !ok || value == "" {
				if skipUnset {
					continue
				}

				return nil, fmt.Errorf("Instance %q in project %q has no %q config, either directly or via a profile", inst.Name, inst.Project, key)
			}

			limit, err = parser(value)
			if err != nil {
				if skipUnset {
					continue
				}

				return nil, fmt.Errorf("Failed parsing %q for instance %q in project %q", key, inst.Name, inst.Project)
			}
		}

		limits[key] = limit
	}

	return limits, nil
}

var aggregateLimitConfigValueParsers = map[string]func(string) (int64, error){
	"limits.memory": func(value string) (int64, error) {
		if strings.HasSuffix(value, "%") {
			return -1, errors.New("Value can't be a percentage")
		}

		return units.ParseByteSizeString(value)
	},
	"limits.processes": func(value string) (int64, error) {
		limit, err := strconv.Atoi(value)
		if err != nil {
			return -1, err
		}

		// A negative value disables the instance limit and would lower the total.
		if limit < 0 {
			return -1, fmt.Errorf("Invalid value %q", value)
		}

		return int64(limit), nil
	},
	"limits.cpu": func(value string) (int64, error) {
		if strings.Contains(value, ",") || strings.Contains(value, "-") {
			return -1, errors.New("CPUs can't be pinned if project limits are used")
		}

		limit, err := strconv.Atoi(value)
		if err != nil {
			return -1, err
		}

		return int64(limit), nil
	},
	"limits.disk": func(value string) (int64, error) {
		return units.ParseByteSizeString(value)
	},
}

var aggregateLimitConfigValuePrinters = map[string]func(int64) string{
	"limits.memory": func(limit int64) string {
		return units.GetByteSizeStringIEC(limit, 1)
	},
	"limits.processes": func(limit int64) string {
		return fmt.Sprintf("%d", limit)
	},
	"limits.cpu": func(limit int64) string {
		return fmt.Sprintf("%d", limit)
	},
	"limits.disk": func(limit int64) string {
		return units.GetByteSizeStringIEC(limit, 1)
	},
}

// FilterUsedBy filters a UsedBy list based on project access.
func FilterUsedBy(authorizer auth.Authorizer, r *http.Request, entries []string) []string {
	// Filter the entries.
	usedBy := []string{}
	for _, entry := range entries {
		var object auth.Object

		entityType, projectName, location, pathArgs, err := cluster.URLToEntityType(entry)
		if err != nil {
			// Network peers and zones aren't entity types.
			zoneName, zoneProject, isZone := networkZoneURL(entry)
			if isZone {
				err = authorizer.CheckPermission(r.Context(), r, auth.ObjectNetworkZone(zoneProject, zoneName), auth.EntitlementCanView)
				if err == nil {
					usedBy = append(usedBy, entry)
				}

				continue
			}

			// Peers follow their network.
			networkName, networkProject, ok := networkPeerURL(entry)
			if !ok {
				continue
			}

			entityType = cluster.TypeNetwork
			projectName = networkProject
			pathArgs = []string{networkName}
		}

		switch entityType {
		case cluster.TypeImage:
			object = auth.ObjectImage(projectName, pathArgs[0])
		case cluster.TypeInstance:
			object = auth.ObjectInstance(projectName, pathArgs[0])
		case cluster.TypeNetwork:
			object = auth.ObjectNetwork(projectName, pathArgs[0])
		case cluster.TypeNetworkACL:
			object = auth.ObjectNetworkACL(projectName, pathArgs[0])
		case cluster.TypeProfile:
			object = auth.ObjectProfile(projectName, pathArgs[0])
		case cluster.TypeProject:
			object = auth.ObjectProject(pathArgs[0])
		case cluster.TypeStoragePool:
			object = auth.ObjectStoragePool(pathArgs[0])
		case cluster.TypeStorageVolume:
			object = auth.ObjectStorageVolume(projectName, pathArgs[0], pathArgs[1], pathArgs[2], location)
		case cluster.TypeStorageBucket:
			object = auth.ObjectStorageBucket(projectName, pathArgs[0], pathArgs[1], location)
		case cluster.TypeServer:
			object = auth.ObjectServer()
		default:
			continue
		}

		err = authorizer.CheckPermission(r.Context(), r, object, auth.EntitlementCanView)
		if err != nil {
			continue
		}

		usedBy = append(usedBy, entry)
	}

	return usedBy
}

// networkPeerURL returns the network and project of a network peer URL.
func networkPeerURL(entry string) (string, string, bool) {
	u, err := url.Parse(entry)
	if err != nil {
		return "", "", false
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 5 || parts[1] != "networks" || parts[3] != "peers" {
		return "", "", false
	}

	projectName := u.Query().Get("project")
	if projectName == "" {
		projectName = api.ProjectDefaultName
	}

	return parts[2], projectName, true
}

// networkZoneURL returns the name and project of a network zone URL.
func networkZoneURL(entry string) (string, string, bool) {
	u, err := url.Parse(entry)
	if err != nil {
		return "", "", false
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || parts[1] != "network-zones" {
		return "", "", false
	}

	projectName := u.Query().Get("project")
	if projectName == "" {
		projectName = api.ProjectDefaultName
	}

	return parts[2], projectName, true
}

// Return true if particular restriction in project is violated.
func projectHasRestriction(project *api.Project, restrictionKey string, blockValue string) bool {
	if util.IsFalseOrEmpty(project.Config["restricted"]) {
		return false
	}

	// An empty value is the same as an unset key.
	restrictionValue := project.Config[restrictionKey]
	if restrictionValue == "" {
		restrictionValue = allRestrictions[restrictionKey]
	}

	if restrictionValue == blockValue {
		return true
	}

	return false
}

// CheckClusterTargetRestriction check if user is allowed to use cluster member targeting.
func CheckClusterTargetRestriction(authorizer auth.Authorizer, r *http.Request, project *api.Project, targetFlag string) error {
	// Internal callers have no request and aren't subject to the restriction.
	if r == nil {
		return nil
	}

	if projectHasRestriction(project, "restricted.cluster.target", "block") && targetFlag != "" {
		// Allow server administrators to move instances around even when restricted (node evacuation, ...)
		err := authorizer.CheckPermission(r.Context(), r, auth.ObjectServer(), auth.EntitlementCanOverrideClusterTargetRestriction)
		if err != nil && api.StatusErrorCheck(err, http.StatusForbidden) {
			return api.StatusErrorf(http.StatusForbidden, "This project doesn't allow cluster member targeting")
		} else if err != nil {
			return err
		}
	}

	return nil
}

// AllowBackupCreation returns an error if any project-specific restriction is violated
// when creating a new backup in a project.
func AllowBackupCreation(tx *db.ClusterTx, projectName string) error {
	ctx := context.Background()
	dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
	if err != nil {
		return err
	}

	project, err := dbProject.ToAPI(ctx, tx.Tx())
	if err != nil {
		return err
	}

	if projectHasRestriction(project, "restricted.backups", "block") {
		return fmt.Errorf("Project %q doesn't allow for backup creation", projectName)
	}

	return nil
}

// AllowBackupTarget returns an error if the project is restricted, as the server would upload the
// backup to an arbitrary remote URL.
func AllowBackupTarget(tx *db.ClusterTx, projectName string) error {
	ctx := context.Background()
	dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
	if err != nil {
		return err
	}

	project, err := dbProject.ToAPI(ctx, tx.Tx())
	if err != nil {
		return err
	}

	if util.IsTrue(project.Config["restricted"]) {
		return api.StatusErrorf(http.StatusForbidden, "Restricted projects aren't allowed to upload backups to a remote target")
	}

	return nil
}

// AllowSnapshotImport checks the project's restrictions against a snapshot received through a copy or migration.
func AllowSnapshotImport(tx *db.ClusterTx, projectName string, args db.InstanceArgs) error {
	info, err := fetchProject(tx, projectName, true)
	if err != nil {
		return err
	}

	if info == nil || !util.IsTrue(info.Project.Config["restricted"]) {
		return nil
	}

	profiles := make([]string, 0, len(args.Profiles))
	for _, profile := range args.Profiles {
		profiles = append(profiles, profile.Name)
	}

	snap := api.Instance{
		Name:    args.Name,
		Project: projectName,
		Type:    args.Type.String(),
		InstancePut: api.InstancePut{
			Config:   args.Config,
			Devices:  args.Devices.CloneNative(),
			Profiles: profiles,
		},
	}

	return checkRestrictions(info.Project, []api.Instance{snap}, nil)
}

// AllowSnapshotCreation returns an error if any project-specific restriction is violated
// when creating a new snapshot in a project.
func AllowSnapshotCreation(p *api.Project) error {
	if projectHasRestriction(p, "restricted.snapshots", "block") {
		return fmt.Errorf("Project %q doesn't allow for snapshot creation", p.Name)
	}

	return nil
}

// GetRestrictedClusterGroups returns the cluster groups a restricted project is limited to.
func GetRestrictedClusterGroups(p *api.Project) []string {
	if util.IsFalseOrEmpty(p.Config["restricted"]) {
		return nil
	}

	return util.SplitNTrimSpace(p.Config["restricted.cluster.groups"], ",", -1, true)
}

// NoCandidateMemberError returns the error for an instance that couldn't be placed on any cluster member.
func NoCandidateMemberError(p *api.Project) error {
	clusterGroupsAllowed := GetRestrictedClusterGroups(p)
	if len(clusterGroupsAllowed) > 1 {
		return api.StatusErrorf(http.StatusBadRequest, "Couldn't find a cluster member for the instance, target one of the project's cluster groups: %s", strings.Join(clusterGroupsAllowed, ", "))
	}

	return api.StatusErrorf(http.StatusInternalServerError, "Couldn't find a cluster member for the instance")
}

// AllowClusterMember returns nil if the given project is allowed to use the cluster member.
func AllowClusterMember(p *api.Project, member *db.NodeInfo) error {
	clusterGroupsAllowed := GetRestrictedClusterGroups(p)
	if len(clusterGroupsAllowed) > 0 {
		for _, memberGroupName := range member.Groups {
			if slices.Contains(clusterGroupsAllowed, memberGroupName) {
				return nil
			}
		}

		return fmt.Errorf("Project isn't allowed to use this cluster member: %q", member.Name)
	}

	return nil
}

// AllowClusterGroup returns nil if the given project is allowed to use the cluster groupName.
func AllowClusterGroup(p *api.Project, groupName string) error {
	clusterGroupsAllowed := GetRestrictedClusterGroups(p)
	if len(clusterGroupsAllowed) > 0 && !slices.Contains(clusterGroupsAllowed, groupName) {
		return fmt.Errorf("Project isn't allowed to use this cluster group: %q", groupName)
	}

	return nil
}

// CheckMemberAllowed returns an error if the project isn't allowed to use the named cluster member.
func CheckMemberAllowed(ctx context.Context, tx *db.ClusterTx, projectName string, memberName string) error {
	dbProject, err := cluster.GetProject(ctx, tx.Tx(), projectName)
	if err != nil {
		return err
	}

	p, err := dbProject.ToAPI(ctx, tx.Tx())
	if err != nil {
		return err
	}

	if util.IsFalseOrEmpty(p.Config["restricted"]) || len(GetRestrictedClusterGroups(p)) == 0 {
		return nil
	}

	member, err := tx.GetNodeByName(ctx, memberName)
	if err != nil {
		return err
	}

	err = AllowClusterMember(p, &member)
	if err != nil {
		return api.StatusErrorf(http.StatusForbidden, "%s", err.Error())
	}

	return nil
}

// CheckTargetMember checks if the given targetMemberName is present in allMembers
// and is allowed for the project.
// If the target member is allowed it returns the resolved node information.
func CheckTargetMember(p *api.Project, targetMemberName string, allMembers []db.NodeInfo) (*db.NodeInfo, error) {
	// Find target member.
	for _, potentialMember := range allMembers {
		if potentialMember.Name == targetMemberName {
			// If restricted groups are specified then check member is in at least one of them.
			err := AllowClusterMember(p, &potentialMember)
			if err != nil {
				return nil, api.StatusErrorf(http.StatusForbidden, "%s", err.Error())
			}

			return &potentialMember, nil
		}
	}

	return nil, api.StatusErrorf(http.StatusNotFound, "Cluster member %q not found", targetMemberName)
}

// CheckTargetGroup checks if the given groupName is allowed for the project.
func CheckTargetGroup(ctx context.Context, tx *db.ClusterTx, p *api.Project, groupName string) error {
	// If restricted groups are specified then check the requested group is in the list.
	err := AllowClusterGroup(p, groupName)
	if err != nil {
		return api.StatusErrorf(http.StatusForbidden, "%s", err.Error())
	}

	// Check if the target group exists.
	targetGroupExists, err := cluster.ClusterGroupExists(ctx, tx.Tx(), groupName)
	if err != nil {
		return err
	}

	if !targetGroupExists {
		return api.StatusErrorf(http.StatusBadRequest, "Cluster group %q doesn't exist", groupName)
	}

	return nil
}

// CheckTarget checks if the given cluster target (member or group) is allowed.
// If target is a cluster member and is found in allMembers it returns the resolved node information object.
// If target is a cluster group it returns the cluster group name.
// In case of error, neither node information nor cluster group name gets returned.
func CheckTarget(ctx context.Context, authorizer auth.Authorizer, r *http.Request, tx *db.ClusterTx, p *api.Project, target string, allMembers []db.NodeInfo) (*db.NodeInfo, string, error) {
	// Extract the target.
	var targetGroupName string
	var targetMemberName string
	after, ok := strings.CutPrefix(target, "@")
	if ok {
		targetGroupName = after
	} else {
		targetMemberName = target
	}

	// A project restricted to a single cluster group targets it by default.
	if target == "" {
		clusterGroupsAllowed := GetRestrictedClusterGroups(p)
		if len(clusterGroupsAllowed) == 1 {
			targetGroupName = clusterGroupsAllowed[0]
		}
	}

	// Check manual cluster member targeting restrictions.
	err := CheckClusterTargetRestriction(authorizer, r, p, target)
	if err != nil {
		return nil, "", err
	}

	if targetMemberName != "" {
		member, err := CheckTargetMember(p, targetMemberName, allMembers)
		if err != nil {
			return nil, "", err
		}

		return member, "", nil
	} else if targetGroupName != "" {
		err := CheckTargetGroup(ctx, tx, p, targetGroupName)
		if err != nil {
			return nil, "", err
		}

		return nil, targetGroupName, nil
	}

	return nil, "", nil
}
