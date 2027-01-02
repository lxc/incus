package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"

	petname "github.com/dustinkirkland/golang-petname"
	"github.com/gorilla/websocket"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	internalIO "github.com/lxc/incus/v7/internal/io"
	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/backup"
	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/operationtype"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/instance/operationlock"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	localMigration "github.com/lxc/incus/v7/internal/server/migration"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/scriptlet"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	storageDrivers "github.com/lxc/incus/v7/internal/server/storage/drivers"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	apiScriptlet "github.com/lxc/incus/v7/shared/api/scriptlet"
	"github.com/lxc/incus/v7/shared/cancel"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/util"
)

func ensureDownloadedImageFitWithinBudget(ctx context.Context, s *state.State, r *http.Request, op *operations.Operation, p api.Project, imgAlias string, source api.InstanceSource, imgType string) (*api.Image, error) {
	var autoUpdate bool
	var err error
	if p.Config["images.auto_update_cached"] != "" {
		autoUpdate = util.IsTrue(p.Config["images.auto_update_cached"])
	} else {
		autoUpdate = s.GlobalConfig.ImagesAutoUpdateCached()
	}

	var budget int64
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		budget, err = project.GetImageSpaceBudget(tx, p.Name)
		return err
	})
	if err != nil {
		return nil, err
	}

	imgDownloaded, created, err := imageDownload(ctx, r, s, op, &imageDownloadArgs{
		Server:       source.Server,
		Protocol:     source.Protocol,
		Certificate:  source.Certificate,
		Secret:       source.Secret,
		Alias:        imgAlias,
		SetCached:    true,
		Type:         imgType,
		AutoUpdate:   autoUpdate,
		Public:       false,
		PreferCached: true,
		ProjectName:  p.Name,
		Budget:       budget,
	})
	if err != nil {
		return nil, err
	}

	if created {
		// Add the image to the authorizer.
		err = s.Authorizer.AddImage(s.ShutdownCtx, p.Name, imgDownloaded.Fingerprint)
		if err != nil {
			logger.Error("Failed to add image to authorizer", logger.Ctx{"fingerprint": imgDownloaded.Fingerprint, "project": p.Name, "error": err})
		}

		s.Events.SendLifecycle(p.Name, lifecycle.ImageCreated.Event(imgDownloaded.Fingerprint, p.Name, op.Requestor(), logger.Ctx{"type": imgDownloaded.Type}))
	}

	return imgDownloaded, nil
}

func createFromImage(s *state.State, r *http.Request, p api.Project, profiles []api.Profile, img *api.Image, imgAlias string, req *api.InstancesPost) response.Response {
	if s.ServerClustered && s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	run := func(op *operations.Operation) error {
		devices := deviceConfig.NewDevices(req.Devices)

		args := db.InstanceArgs{
			Project:     p.Name,
			Config:      req.Config,
			Type:        dbType,
			Description: req.Description,
			Devices:     deviceConfig.ApplyDeviceInitialValues(devices, profiles),
			Ephemeral:   req.Ephemeral,
			Name:        req.Name,
			Profiles:    profiles,
		}

		if req.Source.Server != "" {
			img, err = ensureDownloadedImageFitWithinBudget(context.TODO(), s, r, op, p, imgAlias, req.Source, string(req.Type))
			if err != nil {
				return err
			}
		} else if img != nil {
			err := ensureImageIsLocallyAvailable(context.TODO(), s, r, img, args.Project)
			if err != nil {
				return err
			}
		} else {
			return errors.New("Image not provided for instance creation")
		}

		args.Architecture, err = osarch.ArchitectureID(img.Architecture)
		if err != nil {
			return err
		}

		// Actually create the instance.
		err = instanceCreateFromImage(context.TODO(), s, img, args, op)
		if err != nil {
			return err
		}

		return instanceCreateFinish(s, req, args, op)
	}

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", req.Name)}

	op, err := operations.OperationCreate(s, p.Name, operations.OperationClassTask, operationtype.InstanceCreate, resources, nil, run, nil, nil, r)
	if err != nil {
		return response.InternalError(err)
	}

	return operations.OperationResponse(op)
}

func createFromNone(s *state.State, r *http.Request, projectName string, profiles []api.Profile, req *api.InstancesPost) response.Response {
	if s.ServerClustered && s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	devices := deviceConfig.NewDevices(req.Devices)

	args := db.InstanceArgs{
		Project:     projectName,
		Config:      req.Config,
		Type:        dbType,
		Description: req.Description,
		Devices:     deviceConfig.ApplyDeviceInitialValues(devices, profiles),
		Ephemeral:   req.Ephemeral,
		Name:        req.Name,
		Profiles:    profiles,
	}

	if req.Architecture != "" {
		architecture, err := osarch.ArchitectureID(req.Architecture)
		if err != nil {
			return response.InternalError(err)
		}

		args.Architecture = architecture
	}

	run := func(op *operations.Operation) error {
		// Actually create the instance.
		_, err := instanceCreateAsEmpty(s, args, op)
		if err != nil {
			return err
		}

		return instanceCreateFinish(s, req, args, op)
	}

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", req.Name)}

	op, err := operations.OperationCreate(s, projectName, operations.OperationClassTask, operationtype.InstanceCreate, resources, nil, run, nil, nil, r)
	if err != nil {
		return response.InternalError(err)
	}

	return operations.OperationResponse(op)
}

// migrationClusterMoveSource returns the source instance name if the request is an internal cluster move.
func migrationClusterMoveSource(r *http.Request, req *api.InstancesPost) string {
	if r == nil || !isClusterNotification(r) {
		return ""
	}

	// Requests forwarded for a client also come as notifications, but carry the client's protocol.
	forwardedProtocol, ok := r.Context().Value(request.CtxForwardedProtocol).(string)
	if !ok || forwardedProtocol != "" {
		return ""
	}

	return req.Source.Source
}

// checkDependentVolumesAccess checks that the requestor may create custom volumes for an instance in the project.
func checkDependentVolumesAccess(s *state.State, r *http.Request, projectName string) error {
	volProjectName, err := project.StorageVolumeProject(s.DB.Cluster, projectName, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	// Access to the instance's own project was checked already.
	if volProjectName == projectName {
		return nil
	}

	// Authorize against the project the volumes are actually created in.
	return s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectProject(volProjectName), auth.EntitlementCanCreateStorageVolumes)
}

// checkCreatedDependentVolumes checks access for the dependent volumes a move or copy creates and returns the other devices.
func checkCreatedDependentVolumes(s *state.State, r *http.Request, inst instance.Instance, projectName string, devices map[string]map[string]string) (map[string]map[string]string, error) {
	volProjectName, err := project.StorageVolumeProject(s.DB.Cluster, projectName, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return nil, err
	}

	remaining := maps.Clone(devices)

	err = inst.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
		device, ok := devices[dev.Name]
		if !ok || device["pool"] == "" || device["source"] == "" {
			return nil
		}

		// An unknown pool is left to the attach check.
		pool, err := storagePools.LoadByName(s, device["pool"])
		if err != nil {
			return nil
		}

		volName, _ := internalInstance.SplitVolumeSource(device["source"])

		_, err = storagePools.VolumeDBGet(pool, volProjectName, volName, storageDrivers.VolumeTypeCustom)
		if err == nil {
			return nil
		}

		if !response.IsNotFoundError(err) {
			return err
		}

		delete(remaining, dev.Name)

		return nil
	})
	if err != nil {
		return nil, err
	}

	if len(remaining) == len(devices) {
		return devices, nil
	}

	err = s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectProject(volProjectName), auth.EntitlementCanCreateStorageVolumes)
	if err != nil {
		return nil, err
	}

	return remaining, nil
}

// refreshRepointedVolume returns the pool and volume a refresh request moves a dependent disk to, if any.
func refreshRepointedVolume(device map[string]string, reqDevice map[string]string) (string, string, bool) {
	newDevice := maps.Clone(device)
	maps.Copy(newDevice, reqDevice)

	// The device no longer refers to a volume.
	if newDevice["pool"] == "" || newDevice["source"] == "" {
		return "", "", false
	}

	volName, _ := internalInstance.SplitVolumeSource(device["source"])
	newVolName, _ := internalInstance.SplitVolumeSource(newDevice["source"])

	return newDevice["pool"], newVolName, newDevice["pool"] != device["pool"] || newVolName != volName
}

// checkRefreshVolumeMissing checks that the custom volume a refresh is to create doesn't exist yet.
func checkRefreshVolumeMissing(s *state.State, projectName string, poolName string, volName string) error {
	volProjectName, err := project.StorageVolumeProject(s.DB.Cluster, projectName, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	pool, err := storagePools.LoadByName(s, poolName)
	if err != nil {
		return fmt.Errorf("Failed loading storage pool %q: %w", poolName, err)
	}

	_, err = storagePools.VolumeDBGet(pool, volProjectName, volName, storageDrivers.VolumeTypeCustom)
	if err == nil {
		return api.StatusErrorf(http.StatusConflict, "Refresh can't move a dependent disk to existing volume %q on pool %q", volName, poolName)
	}

	if !response.IsNotFoundError(err) {
		return err
	}

	return nil
}

// migrationBaseImageAllowed returns whether the requestor may view the base image of a migrated instance.
func migrationBaseImageAllowed(ctx context.Context, s *state.State, r *http.Request, inst instance.Instance) (bool, error) {
	fingerprint := inst.ExpandedConfig()["volatile.base_image"]
	if fingerprint == "" {
		return false, nil
	}

	projectName := inst.Project().Name

	var img *api.Image

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		_, img, err = tx.GetImage(ctx, fingerprint, dbCluster.ImageFilter{Project: &projectName})

		return err
	})
	if err != nil {
		if response.IsNotFoundError(err) {
			return false, nil
		}

		return false, err
	}

	if img.Public {
		return true, nil
	}

	err = s.Authorizer.CheckPermission(ctx, r, auth.ObjectImage(projectName, img.Fingerprint), auth.EntitlementCanView)
	if err != nil {
		if auth.IsDenied(err) {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

func createFromMigration(ctx context.Context, s *state.State, r *http.Request, projectName string, profiles []api.Profile, req *api.InstancesPost, internal bool) response.Response {
	if s.ServerClustered && !internal && r.Context().Value(request.CtxProtocol) != "cluster" && s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	// Validate migration mode.
	if req.Source.Mode != "pull" && req.Source.Mode != "push" {
		return response.NotImplemented(fmt.Errorf("Mode %q not implemented", req.Source.Mode))
	}

	// Parse the architecture name
	architecture, err := osarch.ArchitectureID(req.Architecture)
	if err != nil {
		return response.BadRequest(err)
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	if dbType != instancetype.Container && dbType != instancetype.VM {
		return response.BadRequest(fmt.Errorf("Instance type not supported %q", req.Type))
	}

	// Prepare the instance creation request.
	args := db.InstanceArgs{
		Project:      projectName,
		Architecture: architecture,
		BaseImage:    req.Source.BaseImage,
		Config:       req.Config,
		Type:         dbType,
		Devices:      deviceConfig.NewDevices(req.Devices),
		Description:  req.Description,
		Ephemeral:    req.Ephemeral,
		Name:         req.Name,
		Profiles:     profiles,
		Stateful:     req.Stateful,
	}

	storagePool, storagePoolProfile, localRootDiskDeviceKey, localRootDiskDevice, resp := instanceFindStoragePool(ctx, s, projectName, req)
	if resp != nil {
		return resp
	}

	if storagePool == "" {
		return response.BadRequest(errors.New("Can't find a storage pool for the instance to use"))
	}

	if localRootDiskDeviceKey == "" && storagePoolProfile == "" {
		// Give the container it's own local root disk device with a pool property.
		rootDev := map[string]string{}
		rootDev["type"] = "disk"
		rootDev["path"] = "/"
		rootDev["pool"] = storagePool
		if args.Devices == nil {
			args.Devices = deviceConfig.Devices{}
		}

		// Make sure that we do not overwrite a device the user is currently using under the
		// name "root".
		rootDevName := "root"
		for i := range 100 {
			if args.Devices[rootDevName] == nil {
				break
			}

			rootDevName = fmt.Sprintf("root%d", i)
			continue
		}

		args.Devices[rootDevName] = rootDev
	} else if localRootDiskDeviceKey != "" && localRootDiskDevice["pool"] == "" {
		args.Devices[localRootDiskDeviceKey]["pool"] = storagePool
	}

	var inst instance.Instance
	var instOp *operationlock.InstanceOperation
	var cleanup revert.Hook

	// Decide if this is an internal cluster move request.
	clusterMoveSourceName := ""
	if !internal {
		clusterMoveSourceName = migrationClusterMoveSource(r, req)
	}

	// Early check for refresh and cluster same name move to check instance exists.
	if req.Source.Refresh || (clusterMoveSourceName != "" && clusterMoveSourceName == req.Name) {
		if clusterMoveSourceName != "" {
			inst, err = instance.LoadByProjectAndName(s, projectName, req.Name)
		} else {
			inst, err = loadRefreshTarget(s, projectName, req.Name)
		}

		if err != nil {
			if !response.IsNotFoundError(err) {
				return response.SmartError(err)
			}

			if clusterMoveSourceName != "" {
				// Cluster move doesn't allow renaming as part of migration so fail here.
				return response.SmartError(errors.New("Cluster move doesn't allow renaming"))
			}

			req.Source.Refresh = false
		}
	}

	// Refuse to migrate onto an existing instance of a different type.
	if inst != nil && inst.Type() != dbType {
		return response.Conflict(fmt.Errorf("Instance %q already exists with a different type", req.Name))
	}

	reverter := revert.New()
	defer reverter.Fail()

	instanceOnly := req.Source.InstanceOnly

	if inst == nil {
		_, err := storagePools.LoadByName(s, storagePool)
		if err != nil {
			return response.InternalError(err)
		}

		// Create the instance DB record for main instance.
		// Note: At this stage we do not yet know if snapshots are going to be received and so we cannot
		// create their DB records. This will be done if needed in the migrationSink.do() function called
		// as part of the operation below.
		inst, instOp, cleanup, err = instance.CreateInternal(s, args, nil, true, false, true)
		if err != nil {
			return response.InternalError(fmt.Errorf("Failed creating instance record: %w", err))
		}

		reverter.Add(cleanup)
	} else {
		instOp, err = inst.LockExclusive()
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed getting exclusive access to instance: %w", err))
		}
	}

	reverter.Add(func() { instOp.Done(err) })

	push := false
	var dialer *websocket.Dialer

	if req.Source.Mode == "push" {
		push = true
	} else {
		dialer, err = setupWebsocketDialer(req.Source.Certificate)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed setting up websocket dialer for migration sink connections: %w", err))
		}
	}

	// A refresh may only point a dependent disk at a volume it creates, cluster moves keep their volumes.
	checkRepointed := req.Source.Refresh && clusterMoveSourceName == ""
	repointedDisks := []string{}
	createdDisks := []string{}

	// Override existing devices with values provided in the request.
	devs := inst.LocalDevices().CloneNative()
	if req.Devices != nil {
		err = inst.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
			reqDevice, ok := req.Devices[dev.Name]
			if !ok {
				return nil
			}

			// Skip devices that aren't local to the instance.
			localDevice, ok := devs[dev.Name]
			if !ok {
				return nil
			}

			poolName, volName, repointed := refreshRepointedVolume(localDevice, reqDevice)
			if checkRepointed && repointed {
				err := checkRefreshVolumeMissing(s, projectName, poolName, volName)
				if err != nil {
					return fmt.Errorf("Invalid device %q: %w", dev.Name, err)
				}

				repointedDisks = append(repointedDisks, dev.Name)
			}

			maps.Copy(localDevice, reqDevice)

			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Update devices for the target instance without saving changes to the database,
	// as the same instance is still being used by the source.
	err = inst.UpdateDevices(deviceConfig.NewDevices(devs))
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed to update instance %q: %w", inst.Name(), err))
	}

	// The source picks the dependent volumes, so record whether the requestor may create any.
	// An internal request is a cluster copy, which createFromCopy has checked already.
	allowDependentVolumes := true
	if !internal {
		err = checkDependentVolumesAccess(s, r, projectName)
		if err != nil && !auth.IsDenied(err) {
			return response.SmartError(err)
		}

		allowDependentVolumes = err == nil
	}

	// The base image is unpacked ahead of an rsync transfer, so record whether the requestor may view it.
	allowBaseImage := true
	if !internal {
		allowBaseImage, err = migrationBaseImageAllowed(ctx, s, r, inst)
		if err != nil {
			return response.SmartError(err)
		}
	}

	migrationArgs := migrationSinkArgs{
		URL:                   req.Source.Operation,
		Dialer:                dialer,
		Instance:              inst,
		Secrets:               req.Source.Websockets,
		Push:                  push,
		Live:                  req.Source.Live,
		InstanceOnly:          instanceOnly,
		ClusterMoveSourceName: clusterMoveSourceName,
		Refresh:               req.Source.Refresh,
		RefreshExcludeOlder:   req.Source.RefreshExcludeOlder,
		AllowDependentVolumes: allowDependentVolumes,
		AllowBaseImage:        allowBaseImage,
		StoragePool:           storagePool,
		DependentVolumeCreated: func(deviceName string) {
			createdDisks = append(createdDisks, deviceName)
		},
	}

	// Check if the pool is changing at all.
	if !internal && isClusterNotification(r) && inst != nil {
		_, currentPool, _ := internalInstance.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
		if currentPool["pool"] == storagePool {
			migrationArgs.StoragePool = ""
		}
	}

	sink, err := newMigrationSink(&migrationArgs)
	if err != nil {
		return response.InternalError(err)
	}

	// Copy reverter so far so we can use it inside run after this function has finished.
	runReverter := reverter.Clone()

	run := func(op *operations.Operation) error {
		defer runReverter.Fail()

		sink.instance.SetOperation(op)

		// And finally run the migration.
		err = sink.do(instOp)
		if err != nil {
			err = fmt.Errorf("Error transferring instance data: %w", err)
			instOp.Done(err) // Complete operation that was created earlier, to release lock.

			return err
		}

		instOp.Done(nil) // Complete operation that was created earlier, to release lock.

		// The source picks what it sends, don't record a new volume this migration didn't create.
		for _, devName := range repointedDisks {
			if !slices.Contains(createdDisks, devName) {
				return fmt.Errorf("Dependent volume of device %q wasn't created by the refresh", devName)
			}
		}

		if migrationArgs.StoragePool != "" || req.Devices != nil {
			// Reload the instance as its devices may have changed during the transfer.
			inst, err = instance.LoadByProjectAndName(s, projectName, req.Name)
			if err != nil {
				return fmt.Errorf("Failed loading instance: %w", err)
			}

			// Update root device for the instance if needed.
			updateNeeded := false

			devs := inst.LocalDevices().CloneNative()
			rootDevKey, _, err := internalInstance.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
			if err != nil {
				if !errors.Is(err, internalInstance.ErrNoRootDisk) {
					return err
				}

				rootDev := map[string]string{}
				rootDev["type"] = "disk"
				rootDev["path"] = "/"
				rootDev["pool"] = storagePool

				devs["root"] = rootDev

				updateNeeded = true
			} else {
				// Copy the device if not a local device.
				_, ok := devs[rootDevKey]
				if !ok {
					devs[rootDevKey] = inst.ExpandedDevices().CloneNative()[rootDevKey]
				}

				// Apply the override, a refresh leaves the volume on its current pool.
				if !migrationArgs.Refresh && devs[rootDevKey]["pool"] != storagePool {
					devs[rootDevKey]["pool"] = storagePool
					updateNeeded = true
				}
			}

			if req.Devices != nil {
				err = inst.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
					reqDevice, ok := req.Devices[dev.Name]
					if !ok {
						return nil
					}

					// Skip devices that aren't local to the instance.
					localDevice, ok := devs[dev.Name]
					if !ok {
						return nil
					}

					// Only update the device if the request changes it.
					for k, v := range reqDevice {
						if localDevice[k] != v {
							localDevice[k] = v
							updateNeeded = true
						}
					}

					return nil
				})
				if err != nil {
					return err
				}

				// On a cluster move onto a differently named instance, as done by near-live
				// migration, dependent volumes on shared storage aren't transferred, they're taken
				// over from the source once its last transfer has landed. That's when their devices
				// appear in the request. A same-name move needs none of this as the devices already
				// belong to the very record being received into.
				if clusterMoveSourceName != "" && clusterMoveSourceName != req.Name {
					for devName, devConfig := range req.Devices {
						if devConfig["type"] != "disk" || util.IsFalseOrEmpty(devConfig["dependent"]) || devConfig["path"] == "/" || devConfig["pool"] == "" {
							continue
						}

						_, ok := devs[devName]
						if ok {
							continue
						}

						devs[devName] = devConfig
						updateNeeded = true
					}
				}
			}

			if updateNeeded {
				devices, err := dbCluster.APIToDevices(devs)
				if err != nil {
					return err
				}

				err = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
					id, err := dbCluster.GetInstanceID(ctx, tx.Tx(), inst.Project().Name, inst.Name())
					if err != nil {
						return fmt.Errorf("Failed to get ID of moved instance: %w", err)
					}

					// Check the project restrictions and limits.
					profileNames := make([]string, 0, len(inst.Profiles()))
					for _, profile := range inst.Profiles() {
						profileNames = append(profileNames, profile.Name)
					}

					err = project.AllowInstanceUpdate(tx, inst.Project().Name, inst.Name(), inst.ID(), api.InstancePut{
						Config:   inst.LocalConfig(),
						Devices:  devs,
						Profiles: profileNames,
					})
					if err != nil {
						return err
					}

					err = dbCluster.UpdateInstanceDevices(ctx, tx.Tx(), int64(id), devices)
					if err != nil {
						return err
					}

					return nil
				})
				if err != nil {
					return err
				}
			}
		}

		runReverter.Success()

		return instanceCreateFinish(s, req, args, op)
	}

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", req.Name)}

	var op *operations.Operation
	if push {
		op, err = operations.OperationCreate(s, projectName, operations.OperationClassWebsocket, operationtype.InstanceCreate, resources, sink.Metadata(), run, sink.Cancel, sink.Connect, r)
		if err != nil {
			return response.InternalError(err)
		}
	} else {
		op, err = operations.OperationCreate(s, projectName, operations.OperationClassTask, operationtype.InstanceCreate, resources, nil, run, sink.Cancel, nil, r)
		if err != nil {
			return response.InternalError(err)
		}
	}

	reverter.Success()
	return operations.OperationResponse(op)
}

// validateDependentVolumes validates dependent volumes during copy.
func validateDependentVolumes(s *state.State, source instance.Instance, targetProject string, req *api.InstancesPost) error {
	srcVolProject, err := project.StorageVolumeProject(s.DB.Cluster, source.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	dstVolProject, err := project.StorageVolumeProject(s.DB.Cluster, targetProject, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	// Volume names can't collide when the two projects have separate storage volumes.
	if srcVolProject != dstVolProject {
		return nil
	}

	// Fetch all dependent devices belonging to the instance.
	dependentVolumes := []string{}
	err = source.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
		dependentVolumes = append(dependentVolumes, dev.Name)
		return nil
	})
	if err != nil {
		return err
	}

	sourceDevices := source.LocalDevices()
	for _, key := range dependentVolumes {
		newDevice, exists := req.Devices[key]
		if !exists {
			return fmt.Errorf("Missing device %s in request", key)
		}

		oldDevice, exists := sourceDevices[key]
		if !exists {
			return fmt.Errorf("Missing device %s on source", key)
		}

		if newDevice["pool"] != "" && oldDevice["pool"] != newDevice["pool"] {
			continue
		}

		// Check if the source was overridden.
		oldVolName, _ := internalInstance.SplitVolumeSource(oldDevice["source"])
		newVolName, _ := internalInstance.SplitVolumeSource(newDevice["source"])
		if oldVolName == newVolName {
			return fmt.Errorf("Device source name should be different during copy for dependent disk: %s", key)
		}
	}

	return nil
}

// ErrPoolNotRemote indicates the pool is not remote.
var ErrPoolNotRemote = errors.New("Pool is not remote")

// instanceRunningOnMember asks the member hosting the instance whether it's running, an offline member counts as stopped.
func instanceRunningOnMember(r *http.Request, s *state.State, inst instance.Instance) (bool, error) {
	var member db.NodeInfo
	err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		member, err = tx.GetNodeByName(ctx, inst.Location())

		return err
	})
	if err != nil {
		return false, fmt.Errorf("Failed loading instance's member: %w", err)
	}

	if member.IsOffline(s.GlobalConfig.OfflineThreshold()) {
		return false, nil
	}

	client, err := cluster.Connect(member.Address, s.Endpoints.NetworkCert(), s.ServerCert(), r, false)
	if err != nil {
		return false, err
	}

	instState, _, err := client.UseProject(inst.Project().Name).GetInstanceState(inst.Name())
	if err != nil {
		return false, err
	}

	return instState.StatusCode != api.Stopped, nil
}

// checkVolumesOnRemoteStorage checks whether root and dependent disks are located on remote storage.
func checkVolumesOnRemoteStorage(s *state.State, pool *api.StoragePool, inst instance.Instance) error {
	if !slices.Contains(db.StorageRemoteDriverNames(), pool.Driver) {
		return ErrPoolNotRemote
	}

	err := inst.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
		diskPool, err := storagePools.LoadByName(s, dev.Config["pool"])
		if err != nil {
			return fmt.Errorf("Failed loading storage pool: %w", err)
		}

		if !slices.Contains(db.StorageRemoteDriverNames(), diskPool.Driver().Name()) {
			return ErrPoolNotRemote
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

func createFromCopy(ctx context.Context, s *state.State, r *http.Request, projectName string, profiles []api.Profile, req *api.InstancesPost) response.Response {
	if s.ServerClustered && r.Context().Value(request.CtxProtocol) != "cluster" && s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	if req.Source.Source == "" {
		return response.BadRequest(errors.New("Must specify a source instance"))
	}

	sourceProject := req.Source.Project
	if sourceProject == "" {
		sourceProject = projectName
	}

	targetProject := projectName

	source, err := instance.LoadByProjectAndName(s, sourceProject, req.Source.Source)
	if err != nil {
		return response.SmartError(err)
	}

	// If "security.secureboot" is overridden with a new value, force an NVRAM reset (VMs only).
	secureBoot, ok := req.Config["security.secureboot"]
	if ok && source.Type() == instancetype.VM && util.IsTrueOrEmpty(source.ExpandedConfig()["security.secureboot"]) != util.IsTrueOrEmpty(secureBoot) {
		req.Config["volatile.apply_nvram"] = "true"
	}

	// When refreshing, the target keeps its own dependent volumes unless the request overrides them.
	if req.Source.Refresh {
		target, err := loadRefreshTarget(s, targetProject, req.Name)
		if err != nil && !response.IsNotFoundError(err) {
			return response.SmartError(err)
		}

		if err != nil {
			req.Source.Refresh = false
		} else {
			sourceDevices := source.LocalDevices()
			targetDevices := target.LocalDevices()

			err = source.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
				targetDevice, ok := targetDevices[dev.Name]
				if !ok {
					return nil
				}

				reqDevice := req.Devices[dev.Name]
				if reqDevice != nil && (reqDevice["source"] != sourceDevices[dev.Name]["source"] || reqDevice["pool"] != sourceDevices[dev.Name]["pool"]) {
					return nil
				}

				if req.Devices == nil {
					req.Devices = map[string]map[string]string{}
				}

				req.Devices[dev.Name] = maps.Clone(targetDevice)

				return nil
			})
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	err = validateDependentVolumes(s, source, targetProject, req)
	if err != nil {
		return response.SmartError(err)
	}

	// The source's dependent volumes get copied along with the instance.
	if source.HasDependentDisk() {
		err = checkDependentVolumesAccess(s, r, targetProject)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// When clustered, use the node name, otherwise use the hostname.
	if s.ServerClustered {
		serverName := s.ServerName

		if serverName != source.Location() {
			// Check if we are copying from a remote storage instance.
			_, rootDevice, _ := internalInstance.GetRootDiskDevice(source.ExpandedDevices().CloneNative())
			sourcePoolName := rootDevice["pool"]

			destPoolName, _, _, _, resp := instanceFindStoragePool(r.Context(), s, targetProject, req)
			if resp != nil {
				return resp
			}

			if sourcePoolName != destPoolName {
				// Redirect to migration
				return clusterCopyContainerInternal(ctx, s, r, source, projectName, profiles, req)
			}

			var pool *api.StoragePool

			err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
				_, pool, _, err = tx.GetStoragePoolInAnyState(ctx, sourcePoolName)

				return err
			})
			if err != nil {
				err = fmt.Errorf("Failed to fetch instance's pool info: %w", err)
				return response.SmartError(err)
			}

			err = checkVolumesOnRemoteStorage(s, pool, source)
			if err != nil {
				if errors.Is(err, ErrPoolNotRemote) {
					// Redirect to migration
					return clusterCopyContainerInternal(ctx, s, r, source, projectName, profiles, req)
				}

				return response.SmartError(err)
			}

			// Copying the volumes of a running instance here would mount them on two members at once.
			if !source.IsSnapshot() {
				running, err := instanceRunningOnMember(r, s, source)
				if err != nil {
					return response.SmartError(err)
				}

				if running {
					// Redirect to migration
					return clusterCopyContainerInternal(ctx, s, r, source, projectName, profiles, req)
				}
			}
		}
	}

	// Config override
	sourceConfig := source.LocalConfig()
	if req.Config == nil {
		req.Config = make(map[string]string)
	}

	for key, value := range sourceConfig {
		if !internalInstance.InstanceIncludeWhenCopying(key, false, req.Stateful) {
			logger.Debug("Skipping key from copy source", logger.Ctx{"key": key, "sourceProject": source.Project().Name, "sourceInstance": source.Name(), "project": targetProject, "instance": req.Name})
			continue
		}

		_, exists := req.Config[key]
		if exists {
			continue
		}

		req.Config[key] = value
	}

	// Devices override
	sourceDevices := source.LocalDevices()

	if req.Devices == nil {
		req.Devices = make(map[string]map[string]string)
	}

	for key, value := range sourceDevices {
		_, exists := req.Devices[key]
		if exists {
			continue
		}

		req.Devices[key] = value
	}

	// Re-check project restrictions against the fully merged config, as the source
	// instance's config and devices (including restricted keys) are only merged in above.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowInstanceCreation(tx, targetProject, *req)
	})
	if err != nil {
		return response.SmartError(err)
	}

	if req.Stateful {
		sourceName, _, _ := api.GetParentAndSnapshotName(source.Name())
		if sourceName != req.Name {
			return response.BadRequest(fmt.Errorf("Instance name cannot be changed during stateful copy (%q to %q)", sourceName, req.Name))
		}
	}

	dbType, err := instancetype.New(string(req.Type))
	if err != nil {
		return response.BadRequest(err)
	}

	// If type isn't specified, match the source type.
	if req.Type == "" {
		dbType = source.Type()
	}

	if dbType != instancetype.Any && dbType != source.Type() {
		return response.BadRequest(errors.New("Instance type should not be specified or should match source type"))
	}

	args := db.InstanceArgs{
		Project:      targetProject,
		Architecture: source.Architecture(),
		BaseImage:    req.Source.BaseImage,
		Config:       req.Config,
		Type:         source.Type(),
		Description:  req.Description,
		Devices:      deviceConfig.NewDevices(req.Devices),
		Ephemeral:    req.Ephemeral,
		Name:         req.Name,
		Profiles:     profiles,
		Stateful:     req.Stateful,
	}

	run := func(op *operations.Operation) error {
		// Actually create the instance.
		_, err := instanceCreateAsCopy(s, instanceCreateAsCopyOpts{
			sourceInstance:       source,
			targetInstance:       args,
			instanceOnly:         req.Source.InstanceOnly,
			refresh:              req.Source.Refresh,
			refreshExcludeOlder:  req.Source.RefreshExcludeOlder,
			applyTemplateTrigger: true,
			allowInconsistent:    req.Source.AllowInconsistent,
		}, op)
		if err != nil {
			return err
		}

		return instanceCreateFinish(s, req, args, op)
	}

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", req.Name), *api.NewURL().Path(version.APIVersion, "instances", req.Source.Source)}

	op, err := operations.OperationCreate(s, targetProject, operations.OperationClassTask, operationtype.InstanceCreate, resources, nil, run, nil, nil, r)
	if err != nil {
		return response.InternalError(err)
	}

	return operations.OperationResponse(op)
}

// instanceBackupOverrides are the changes requested on an imported instance backup.
type instanceBackupOverrides struct {
	pool    string
	name    string
	config  map[string]string
	devices map[string]map[string]string
	copy    bool
}

// instanceBackupOverridesFromHeaders reads the overrides sent along a backup upload.
func instanceBackupOverridesFromHeaders(r *http.Request) (*instanceBackupOverrides, error) {
	overrides := &instanceBackupOverrides{
		pool:    r.Header.Get("X-Incus-pool"),
		name:    r.Header.Get("X-Incus-name"),
		config:  map[string]string{},
		devices: map[string]map[string]string{},
		copy:    util.IsTrue(r.Header.Get("X-Incus-copy")),
	}

	config := r.Header.Get("X-Incus-config")
	if config != "" {
		for entry := range strings.SplitSeq(config, " ") {
			key, value, found := strings.Cut(entry, "=")
			if !found {
				return nil, api.StatusErrorf(http.StatusBadRequest, "Failed to parse config <key>=<value>: %q", entry)
			}

			overrides.config[key] = value
		}
	}

	device := r.Header.Get("X-Incus-devices")
	if device != "" {
		for entry := range strings.SplitSeq(device, " ") {
			if !strings.Contains(entry, "=") || !strings.Contains(entry, ",") {
				return nil, api.StatusErrorf(http.StatusBadRequest, "Failed to parse device <device>,<key>=<value>: %q", entry)
			}

			deviceFields := strings.SplitN(entry, ",", 2)
			keyFields := strings.SplitN(deviceFields[1], "=", 2)

			if overrides.devices[deviceFields[0]] == nil {
				overrides.devices[deviceFields[0]] = map[string]string{}
			}

			overrides.devices[deviceFields[0]][keyFields[0]] = keyFields[1]
		}
	}

	return overrides, nil
}

// validateBackupOverrides rejects overrides that can be checked before the backup is read.
func validateBackupOverrides(overrides *instanceBackupOverrides) error {
	if overrides.name != "" {
		err := instance.ValidName(overrides.name, false)
		if err != nil {
			return api.StatusErrorf(http.StatusBadRequest, "%s", err.Error())
		}
	}

	_, ok := overrides.config["volatile.uuid"]
	if ok {
		return api.StatusErrorf(http.StatusBadRequest, `Overriding "volatile.uuid" isn't supported, import the backup as a copy instead`)
	}

	return nil
}

// checkBackupImportMember checks that a backup can be restored on this member.
func checkBackupImportMember(ctx context.Context, s *state.State, projectName string) error {
	if !s.ServerClustered {
		return nil
	}

	if s.DB.Cluster.LocalNodeIsEvacuated() {
		return api.StatusErrorf(http.StatusForbidden, "Cluster member is evacuated")
	}

	// The instance is restored on this member, so the project must be allowed to use it.
	return s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.CheckMemberAllowed(ctx, tx, projectName, s.ServerName)
	})
}

func createFromBackup(s *state.State, r *http.Request, projectName string, data io.Reader, overrides *instanceBackupOverrides) response.Response {
	err := validateBackupOverrides(overrides)
	if err != nil {
		return response.SmartError(err)
	}

	err = checkBackupImportMember(r.Context(), s, projectName)
	if err != nil {
		return response.SmartError(err)
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Create temporary file to store uploaded backup data.
	backupFile, err := os.CreateTemp(internalUtil.VarPath("backups"), fmt.Sprintf("%s_", backup.WorkingDirPrefix))
	if err != nil {
		return response.InternalError(err)
	}

	defer func() { _ = os.Remove(backupFile.Name()) }()
	reverter.Add(func() { _ = backupFile.Close() })

	// Get disk budget for the project if any.
	var budget int64

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		budget, err = project.GetSpaceBudget(tx, projectName, overrides.pool)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Stream uploaded backup data into temporary file.
	_, err = util.SafeCopy(internalIO.NewQuotaWriter(backupFile, budget), data)
	if err != nil {
		return response.InternalError(err)
	}

	tarFile, err := convertSquashfsBackup(backupFile, budget)
	if err != nil {
		return response.InternalError(err)
	}

	backupFile = tarFile

	bInfo, err := parseInstanceBackupInfo(r.Context(), s, r, projectName, backupFile, budget, overrides)
	if err != nil {
		return response.SmartError(err)
	}

	run := func(op *operations.Operation) error {
		defer logger.WarnOnError(backupFile.Close, "Failed to close backup file")

		return restoreInstanceFromBackup(s, op, projectName, bInfo, backupFile, overrides)
	}

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", bInfo.Name)}

	op, err := operations.OperationCreate(s, bInfo.Project, operations.OperationClassTask, operationtype.BackupRestore, resources, nil, run, nil, nil, r)
	if err != nil {
		return response.InternalError(err)
	}

	reverter.Success()
	return operations.OperationResponse(op)
}

// createFromBackupSource has the server download an instance backup and restore it.
func createFromBackupSource(s *state.State, r *http.Request, projectName string, req *api.InstancesPost) response.Response {
	err := validateBackupSource(req.Source.Backup)
	if err != nil {
		return response.BadRequest(err)
	}

	// The backup defines the instance, overrides come from the same headers as on an upload.
	sourceOnly := api.InstancesPost{Source: api.InstanceSource{Type: req.Source.Type, Backup: req.Source.Backup}}
	if !reflect.DeepEqual(*req, sourceOnly) {
		return response.BadRequest(errors.New("Only the backup source can be set in the request body when importing a backup"))
	}

	// Like an upload, the backup is restored on the member receiving the request.
	if request.QueryParam(r, "target") != "" {
		return response.BadRequest(errors.New("Target isn't supported when importing a backup"))
	}

	overrides, err := instanceBackupOverridesFromHeaders(r)
	if err != nil {
		return response.SmartError(err)
	}

	// The name is needed upfront to detect a conflict ahead of the download.
	if overrides.name == "" {
		return response.BadRequest(errors.New("The instance name is required when importing a backup from a URL"))
	}

	err = validateBackupOverrides(overrides)
	if err != nil {
		return response.SmartError(err)
	}

	err = checkBackupImportMember(r.Context(), s, projectName)
	if err != nil {
		return response.SmartError(err)
	}

	// Restricted projects only import from their allowed servers.
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
		if err != nil {
			return err
		}

		projectConfig, err := dbCluster.GetProjectConfig(ctx, tx.Tx(), dbProject.ID)
		if err != nil {
			return err
		}

		u, err := url.Parse(req.Source.Backup.URL)
		if err != nil {
			return err
		}

		err = project.CheckBackupSourceURL(projectConfig, u)
		if err != nil {
			return err
		}

		// Fail ahead of the download, both are checked again before the restore.
		_, err = tx.GetInstanceID(ctx, projectName, overrides.name)
		if err == nil {
			return api.StatusErrorf(http.StatusConflict, "Instance %q already exists", overrides.name)
		}

		if !response.IsNotFoundError(err) {
			return err
		}

		if overrides.pool == "" {
			return nil
		}

		_, _, _, err = tx.GetStoragePoolInAnyState(ctx, overrides.pool)
		if response.IsNotFoundError(err) {
			return api.StatusErrorf(http.StatusNotFound, "Storage pool %q not found", overrides.pool)
		}

		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	sourceURL := req.Source.Backup.URL

	// Only the download can be cancelled, as the restore can't be interrupted.
	canceler := cancel.NewHTTPRequestCanceller()

	run := func(op *operations.Operation) error {
		backupFile, budget, err := downloadBackup(s.ShutdownCtx, s, op, canceler, projectName, overrides.pool, sourceURL)
		if err != nil {
			return err
		}

		defer func() {
			_ = backupFile.Close()
			_ = os.Remove(backupFile.Name())
		}()

		tarFile, err := convertSquashfsBackup(backupFile, budget)
		if err != nil {
			return err
		}

		backupFile = tarFile

		bInfo, err := parseInstanceBackupInfo(s.ShutdownCtx, s, r, projectName, backupFile, budget, overrides)
		if err != nil {
			return err
		}

		// Refuse any further cancellation, then stop if one came in as the download completed.
		_ = canceler.Cancel()
		if op.Status() == api.Cancelling {
			return context.Canceled
		}

		return restoreInstanceFromBackup(s, op, projectName, bInfo, backupFile, overrides)
	}

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", overrides.name)}

	op, err := operations.OperationCreate(s, projectName, operations.OperationClassTask, operationtype.BackupRestore, resources, nil, run, nil, nil, r)
	if err != nil {
		return response.InternalError(err)
	}

	op.SetCanceler(canceler)

	return operations.OperationResponse(op)
}

// parseInstanceBackupInfo reads an instance backup and checks it against the project before anything is restored.
func parseInstanceBackupInfo(ctx context.Context, s *state.State, r *http.Request, projectName string, backupFile *os.File, budget int64, overrides *instanceBackupOverrides) (*backup.Info, error) {
	// Parse the backup information.
	_, err := backupFile.Seek(0, io.SeekStart)
	if err != nil {
		return nil, err
	}

	bInfo, err := backup.GetInfo(backupFile, s.OS, backupFile.Name(), budget)
	if err != nil {
		return nil, api.StatusErrorf(http.StatusBadRequest, "%s", err.Error())
	}

	// Detect broken legacy backups.
	if bInfo.Config == nil || bInfo.Config.Container == nil {
		return nil, api.StatusErrorf(http.StatusBadRequest, "Backup file is missing required information")
	}

	// Early project permissions check (pre-override and pre-backup.yaml).
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		req := api.InstancesPost{
			InstancePut: bInfo.Config.Container.InstancePut,
			Name:        bInfo.Name,
			Source:      api.InstanceSource{Type: "backup"},
			Type:        api.InstanceType(bInfo.Config.Container.Type),
		}

		return project.AllowInstanceCreation(tx, projectName, req)
	})
	if err != nil {
		return nil, err
	}

	bInfo.Project = projectName

	// Dependent volumes are created in the effective storage project, check that's allowed.
	if len(bInfo.Config.DependentVolumes) > 0 {
		storageProjectName, err := project.StorageVolumeProject(s.DB.Cluster, projectName, db.StoragePoolVolumeTypeCustom)
		if err != nil {
			return nil, err
		}

		err = s.Authorizer.CheckPermission(ctx, r, auth.ObjectProject(storageProjectName), auth.EntitlementCanCreateStorageVolumes)
		if err != nil {
			return nil, err
		}
	}

	// Override pool.
	if overrides.pool != "" {
		bInfo.Pool = overrides.pool
	}

	// Override instance name.
	if overrides.name != "" {
		bInfo.Name = overrides.name
	}

	// Validate the instance and snapshot names to avoid path traversal when used as path segments.
	err = instance.ValidName(bInfo.Name, false)
	if err != nil {
		return nil, api.StatusErrorf(http.StatusBadRequest, "%s", err.Error())
	}

	for _, snapName := range bInfo.Snapshots {
		err = instance.ValidName(bInfo.Name+internalInstance.SnapshotDelimiter+snapName, true)
		if err != nil {
			return nil, api.StatusErrorf(http.StatusBadRequest, "%s", err.Error())
		}
	}

	// Snapshots may not be allowed in the project.
	if len(bInfo.Snapshots) > 0 {
		err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
			if err != nil {
				return err
			}

			p, err := dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			return project.AllowSnapshotCreation(p)
		})
		if err != nil {
			return nil, err
		}
	}

	// Fail before unpacking, backup.yaml is checked again at import as it can differ from the index.
	if !overrides.copy {
		instanceType, err := instancetype.New(bInfo.Config.Container.Type)
		if err != nil {
			return nil, api.StatusErrorf(http.StatusBadRequest, "%s", err.Error())
		}

		err = importCheckUUID(ctx, s, projectName, instanceType, bInfo.Config.Container.Config)
		if err != nil {
			return nil, err
		}
	}

	logger.Debug("Backup file info loaded", logger.Ctx{
		"type":      bInfo.Type,
		"name":      bInfo.Name,
		"project":   bInfo.Project,
		"backend":   bInfo.Backend,
		"pool":      bInfo.Pool,
		"optimized": *bInfo.OptimizedStorage,
		"snapshots": bInfo.Snapshots,
	})

	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Check storage pool exists.
		_, _, _, err = tx.GetStoragePoolInAnyState(ctx, bInfo.Pool)

		return err
	})
	if response.IsNotFoundError(err) {
		// The storage pool doesn't exist. If backup is in binary format (so we cannot alter
		// the backup.yaml) or the pool has been specified directly from the user restoring
		// the backup then we cannot proceed so return an error.
		if *bInfo.OptimizedStorage || overrides.pool != "" {
			return nil, api.StatusErrorf(http.StatusNotFound, "Storage pool %q not found", bInfo.Pool)
		}

		var profile *api.Profile

		err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			// Otherwise try and restore to the project's default profile pool.
			_, profile, err = tx.GetProfile(ctx, bInfo.Project, "default")

			return err
		})
		if err != nil {
			return nil, fmt.Errorf("Failed to get default profile: %w", err)
		}

		_, v, err := internalInstance.GetRootDiskDevice(profile.Devices)
		if err != nil {
			return nil, fmt.Errorf("Failed to get root disk device: %w", err)
		}

		// Use the default-profile's root pool.
		bInfo.Pool = v["pool"]
	} else if err != nil {
		return nil, err
	}

	return bInfo, nil
}

// restoreInstanceFromBackup unpacks a parsed instance backup and creates the instance.
func restoreInstanceFromBackup(s *state.State, op *operations.Operation, projectName string, bInfo *backup.Info, backupFile *os.File, overrides *instanceBackupOverrides) error {
	reverter := revert.New()
	defer reverter.Fail()

	pool, err := storagePools.LoadByName(s, bInfo.Pool)
	if err != nil {
		return err
	}

	// Check if the backup is optimized that the source pool driver matches the target pool driver.
	if *bInfo.OptimizedStorage && pool.Driver().Info().Name != bInfo.Backend {
		return fmt.Errorf("Optimized backup storage driver %q differs from the target storage pool driver %q", bInfo.Backend, pool.Driver().Info().Name)
	}

	// Check that the instance name isn't already in use before touching storage.
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		_, err := tx.GetInstanceID(ctx, bInfo.Project, bInfo.Name)

		return err
	})
	if err != nil && !response.IsNotFoundError(err) {
		return err
	}

	if err == nil {
		return fmt.Errorf("Instance %q already exists", bInfo.Name)
	}

	// Dump tarball to storage. Because the backup file is unpacked and restored onto the storage
	// device before the instance is created in the database it is necessary to return two functions;
	// a post hook that can be run once the instance has been created in the database to run any
	// storage layer finalisations, and a revert hook that can be run if the instance database load
	// process fails that will remove anything created thus far.
	postHook, revertHook, err := pool.CreateInstanceFromBackup(*bInfo, backupFile, nil)
	if err != nil {
		return fmt.Errorf("Create instance from backup: %w", err)
	}

	reverter.Add(revertHook)

	err = internalImportFromBackup(context.TODO(), s, bInfo.Project, bInfo.Name, overrides.name != "", overrides.devices, overrides.config, overrides.copy)
	if err != nil {
		return fmt.Errorf("Failed importing backup: %w", err)
	}

	// Load the newly imported instance.
	inst, err := instance.LoadByProjectAndName(s, bInfo.Project, bInfo.Name)
	if err != nil {
		return fmt.Errorf("Failed loading instance: %w", err)
	}

	// Only the dependent volumes created from the backup belong to the import.
	importedVolumes := []localMigration.DependentVolumeArgs{}
	for _, vol := range bInfo.Config.DependentVolumes {
		importedVolumes = append(importedVolumes, localMigration.DependentVolumeArgs{Pool: vol.Pool.Name, Name: vol.Volume.Name})
	}

	// Access to the other attached volumes needs checking.
	attachedDevices := func(devices map[string]map[string]string) map[string]map[string]string {
		attached := map[string]map[string]string{}
		for name, dev := range devices {
			volName, _, _ := api.GetParentAndSnapshotName(dev["source"])
			imported := slices.ContainsFunc(importedVolumes, func(vol localMigration.DependentVolumeArgs) bool {
				return vol.Pool == dev["pool"] && vol.Name == volName
			})

			if !imported {
				attached[name] = dev
			}
		}

		return attached
	}

	// Clean up created instance if the post hook fails below.
	reverter.Add(func() {
		_ = inst.Delete(true, false)

		storageProjectName, err := project.StorageVolumeProject(s.DB.Cluster, bInfo.Project, db.StoragePoolVolumeTypeCustom)
		if err == nil {
			storagePools.DeleteDependentVolumes(s, storageProjectName, importedVolumes)
		}
	})

	// Run a late project restriction check on the instance.
	instState, _, err := inst.Render()
	if err != nil {
		return fmt.Errorf("Failed loading instance state: %w", err)
	}

	instStateAPI, ok := instState.(*api.Instance)
	if !ok {
		return fmt.Errorf("Unexpected instance state type %T", instStateAPI)
	}

	// The profiles and devices come from the backup, check access to them.
	err = checkAttachedAccess(s, op.Request(), projectName, instStateAPI.Profiles, nil, attachedDevices(instStateAPI.Devices), nil)
	if err != nil {
		return err
	}

	var req api.InstancesPost
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		req = api.InstancesPost{
			InstancePut: instStateAPI.Writable(),
			Name:        inst.Name(),
			Source:      api.InstanceSource{Type: "backup"},
			Type:        inst.Type().ToAPI(),
		}

		return project.AllowInstanceCreation(tx, projectName, req)
	})
	if err != nil {
		return err
	}

	// Run any post hook for the instance.
	if postHook != nil {
		err = postHook(inst)
		if err != nil {
			return fmt.Errorf("Post hook failed: %w", err)
		}
	}

	// Drop any metadata image from the backup as its bitmaps may not match the restored disk content.
	err = instanceDropImageMetadata(pool, inst, op)
	if err != nil {
		return err
	}

	// And wrap up validation by running a check on all snapshots too.
	snaps, err := inst.Snapshots()
	if err != nil {
		return fmt.Errorf("Failed loading instance snapshots: %w", err)
	}

	for _, snap := range snaps {
		snapState, _, err := snap.Render()
		if err != nil {
			return fmt.Errorf("Failed loading instance snapshot state: %w", err)
		}

		snapStateAPI, ok := snapState.(*api.InstanceSnapshot)
		if !ok {
			return fmt.Errorf("Unexpected snapshot type %T", snapStateAPI)
		}

		err = checkAttachedAccess(s, op.Request(), projectName, snapStateAPI.Profiles, nil, attachedDevices(snapStateAPI.Devices), nil)
		if err != nil {
			return err
		}

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			req = api.InstancesPost{
				InstancePut: api.InstancePut{
					Architecture: snapStateAPI.Architecture,
					Config:       snapStateAPI.Config,
					Description:  snapStateAPI.Description,
					Devices:      snapStateAPI.Devices,
					Ephemeral:    snapStateAPI.Ephemeral,
					Profiles:     snapStateAPI.Profiles,
				},
				Name:   inst.Name(),
				Source: api.InstanceSource{Type: "backup"},
				Type:   inst.Type().ToAPI(),
			}

			return project.AllowInstanceCreation(tx, projectName, req)
		})
		if err != nil {
			return err
		}
	}

	reverter.Success()

	return instanceCreateFinish(s, &req, db.InstanceArgs{Name: bInfo.Name, Project: bInfo.Project}, op)
}

// swagger:operation POST /1.0/instances instances instances_post
//
//	Create a new instance
//
//	Creates a new instance.
//	Depending on the source, this can create an instance from an existing
//	local image, remote image, existing local instance or snapshot, remote
//	migration stream or backup file.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: query
//	    name: target
//	    description: Cluster member
//	    type: string
//	    x-example: default
//	  - in: body
//	    name: instance
//	    description: Instance request (or raw backup file)
//	    required: false
//	    schema:
//	      $ref: "#/definitions/InstancesPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instancesPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	targetProjectName := request.ProjectParam(r)
	clusterNotification := isClusterNotification(r)
	clusterInternal := isClusterInternal(r)

	logger.Debug("Responding to instance create")

	// If we're getting binary content, process separately
	if r.Header.Get("Content-Type") == "application/octet-stream" {
		overrides, err := instanceBackupOverridesFromHeaders(r)
		if err != nil {
			return response.SmartError(err)
		}

		return createFromBackup(s, r, targetProjectName, r.Body, overrides)
	}

	// Parse the request, applying the usual size limit to the JSON body.
	req := api.InstancesPost{}
	err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1024*1024)).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// The backup defines the instance, so its import skips the placement below like an upload does.
	if req.Source.Type == "backup" {
		return createFromBackupSource(s, r, targetProjectName, &req)
	}

	if req.Source.Backup != nil {
		return response.BadRequest(errors.New("A backup can only be set for a backup source"))
	}

	// Set type from URL if missing
	if req.Type == "" {
		req.Type = api.InstanceTypeContainer // Default to container if not specified.
	}

	if req.Devices == nil {
		req.Devices = map[string]map[string]string{}
	}

	if req.Config == nil {
		req.Config = map[string]string{}
	}

	var instanceTypeDisk int64

	if req.InstanceType != "" {
		conf, disk, err := instanceParseType(req.InstanceType)
		if err != nil {
			return response.BadRequest(err)
		}

		for k, v := range conf {
			if req.Config[k] == "" {
				req.Config[k] = v
			}
		}

		instanceTypeDisk = disk
	}

	// A refresh overwrites an existing instance, which requires edit access to it.
	if req.Source.Refresh && req.Name != "" {
		var exists bool

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			id, err := tx.GetInstanceID(ctx, targetProjectName, req.Name)
			if err != nil && !response.IsNotFoundError(err) {
				return err
			}

			exists = err == nil && id > 0

			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}

		if exists {
			err = s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectInstance(targetProjectName, req.Name), auth.EntitlementCanEdit)
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	// Special handling for instance refresh.
	// For all other situations, we're headed towards the scheduler, but for this case, we can short circuit it.
	localRefresh := false
	if s.ServerClustered && !clusterNotification && (req.Source.Type == "migration" || req.Source.Type == "copy") && req.Source.Refresh {
		if req.Source.Type == "migration" {
			// The regular path checks this through AllowInstanceCreation, which isn't run here.
			err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
				return project.AllowInstanceMigrationSource(tx, targetProjectName, req)
			})
			if err != nil {
				return response.SmartError(err)
			}
		}

		// A refresh has to run on the member holding the instance, or the data lands in the wrong pool.
		client, err := cluster.ConnectIfInstanceIsRemote(s, targetProjectName, req.Name, r)
		if err != nil && !response.IsNotFoundError(err) {
			return response.SmartError(err)
		}

		if client != nil {
			// The request needs to be forwarded to the correct server.
			op, err := client.CreateInstance(req)
			if err != nil {
				return response.SmartError(err)
			}

			opAPI := op.Get()
			return operations.ForwardedOperationResponse(&opAPI)
		}

		if err == nil && req.Source.Type == "migration" {
			// The instance is valid and the request wasn't forwarded, so the instance is local.
			return createFromMigration(r.Context(), s, r, targetProjectName, nil, &req, false)
		}

		// A copy goes through the regular path but must stay on this member.
		localRefresh = err == nil
	}

	var targetProject *api.Project
	var profiles []api.Profile
	var sourceInst *dbCluster.Instance
	var sourceImage *api.Image
	var sourceImageRef string
	var candidateMembers []db.NodeInfo
	var targetMemberInfo *db.NodeInfo
	var targetGroupName string

	target := request.QueryParam(r, "target")
	if !s.ServerClustered && target != "" {
		return response.BadRequest(errors.New("Target only allowed when clustered"))
	}

	// A refresh can only run where the instance is.
	if localRefresh {
		target = ""
	}

	// A copy hands out the data of the source instance, check for edit access before any of its details are loaded.
	if req.Source.Type == "copy" && req.Source.Source != "" {
		sourceProject := req.Source.Project
		if sourceProject == "" {
			sourceProject = targetProjectName
		}

		sourceName, _, _ := api.GetParentAndSnapshotName(req.Source.Source)
		err = s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectInstance(sourceProject, sourceName), auth.EntitlementCanEdit)
		if err != nil {
			return response.SmartError(err)
		}
	}

	var allMembers []db.NodeInfo

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), targetProjectName)
		if err != nil {
			return fmt.Errorf("Failed loading project: %w", err)
		}

		targetProject, err = dbProject.ToAPI(ctx, tx.Tx())
		if err != nil {
			return err
		}

		if s.ServerClustered && !clusterNotification {
			allMembers, err = tx.GetNodes(ctx)
			if err != nil {
				return fmt.Errorf("Failed getting cluster members: %w", err)
			}

			// Check if the given target is allowed and try to resolve the right member or group
			targetMemberInfo, targetGroupName, err = project.CheckTarget(ctx, s.Authorizer, r, tx, targetProject, target, allMembers)
			if err != nil {
				return err
			}
		}

		profileProject := project.ProfileProjectFromRecord(targetProject)

		switch req.Source.Type {
		case "copy":
			if req.Source.Source == "" {
				return api.StatusErrorf(http.StatusBadRequest, "Must specify a source instance")
			}

			if req.Source.Project == "" {
				req.Source.Project = targetProjectName
			}

			sourceInst, err = instance.LoadInstanceDatabaseObject(ctx, tx, req.Source.Project, req.Source.Source)
			if err != nil {
				return err
			}

			req.Type = api.InstanceType(sourceInst.Type.String())

			// Use source instance's profiles if no profile override.
			if req.Profiles == nil {
				sourceInstArgs, err := tx.InstancesToInstanceArgs(ctx, true, *sourceInst)
				if err != nil {
					return err
				}

				req.Profiles = make([]string, 0, len(sourceInstArgs[sourceInst.ID].Profiles))
				for _, profile := range sourceInstArgs[sourceInst.ID].Profiles {
					req.Profiles = append(req.Profiles, profile.Name)
				}
			}

		case "image":
			// Check if the image has an entry in the database but fail only if the error
			// is different than the image not being found.
			sourceImage, err = getSourceImageFromInstanceSource(ctx, s, tx, targetProject.Name, req.Source, &sourceImageRef, string(req.Type))
			if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
				return err
			}

			// If image has an entry in the database then use its profiles if no override provided.
			if sourceImage != nil && req.Profiles == nil {
				req.Architecture = sourceImage.Architecture
				req.Profiles = sourceImage.Profiles
			}
		}

		// Use default profile if no profile list specified (not even an empty list).
		// This mirrors the logic in instance.CreateInternal() that would occur anyway.
		if req.Profiles == nil {
			req.Profiles = []string{"default"}
		}

		// Initialize the profile info list (even if an empty list is provided so this isn't left as nil).
		// This way instances can still be created without any profiles by providing a non-nil empty list.
		profiles = make([]api.Profile, 0, len(req.Profiles))

		// Load profiles.
		if len(req.Profiles) > 0 {
			// Load all profiles of the project rather than building a query from the client provided list.
			dbProjectProfiles, err := dbCluster.GetProfiles(ctx, tx.Tx(), dbCluster.ProfileFilter{Project: &profileProject})
			if err != nil {
				return err
			}

			profilesByName := make(map[string]dbCluster.Profile, len(dbProjectProfiles))
			for _, dbProfile := range dbProjectProfiles {
				profilesByName[dbProfile.Name] = dbProfile
			}

			// Validate the requested profiles.
			dbProfiles := make([]dbCluster.Profile, 0, len(dbProjectProfiles))
			checkedProfiles := map[string]bool{}
			for _, profileName := range req.Profiles {
				profile, found := profilesByName[profileName]
				if !found {
					return fmt.Errorf("Requested profile %q doesn't exist", profileName)
				}

				if checkedProfiles[profileName] {
					return api.StatusErrorf(http.StatusBadRequest, "Duplicate profile found in request")
				}

				checkedProfiles[profileName] = true
				dbProfiles = append(dbProfiles, profile)
			}

			dbProfileConfigs, err := dbCluster.GetReferencedProfileConfigs(ctx, tx.Tx(), dbProfiles)
			if err != nil {
				return err
			}

			dbProfileDevices, err := dbCluster.GetReferencedProfileDevices(ctx, tx.Tx(), dbProfiles)
			if err != nil {
				return err
			}

			for _, profile := range dbProfiles {
				apiProfile, err := profile.ToAPI(ctx, tx.Tx(), dbProfileConfigs, dbProfileDevices)
				if err != nil {
					return err
				}

				profiles = append(profiles, *apiProfile)
			}
		}

		// Apply the instance type's disk size to the root disk device.
		if instanceTypeDisk > 0 {
			size := fmt.Sprintf("%dB", instanceTypeDisk)

			_, rootDev, rootErr := internalInstance.GetRootDiskDevice(req.Devices)
			if rootErr == nil {
				if rootDev["size"] == "" {
					rootDev["size"] = size
				}
			} else {
				// Take over the root disk device from the profiles.
				for _, profile := range slices.Backward(profiles) {
					devName, dev, rootErr := internalInstance.GetRootDiskDevice(profile.Devices)
					if rootErr != nil {
						continue
					}

					newDev := map[string]string{}
					maps.Copy(newDev, dev)
					newDev["size"] = size
					req.Devices[devName] = newDev
					break
				}
			}
		}

		// Generate automatic instance name if not specified.
		if req.Name == "" {
			names, err := tx.GetInstanceNames(ctx, targetProjectName)
			if err != nil {
				return err
			}

			i := 0
			for {
				i++
				req.Name = strings.ToLower(petname.Generate(2, "-"))
				if !slices.Contains(names, req.Name) {
					break
				}

				if i > 100 {
					return errors.New("Couldn't generate a new unique name after 100 tries")
				}
			}

			logger.Debug("No name provided for new instance, using auto-generated name", logger.Ctx{"project": targetProjectName, "instance": req.Name})
		} else if req.Source.Type != "migration" && !req.Source.Refresh {
			// Check if the instance name is already in use.
			id, err := tx.GetInstanceID(ctx, targetProjectName, req.Name)
			if err == nil && id > 0 {
				return fmt.Errorf("Instance %q already exists", req.Name)
			}
		}

		if !clusterNotification {
			// Check that the project's limits are not violated. Note this check is performed after
			// automatically generated config values (such as ones from an InstanceType) have been set.
			err = project.AllowInstanceCreation(tx, targetProjectName, req)
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Contact the image server outside of the transaction, after the project checks.
	if s.ServerClustered && !clusterNotification && targetMemberInfo == nil {
		architectures, err := instance.SuitableArchitectures(r.Context(), s, targetProjectName, sourceInst, sourceImageRef, req)
		if err != nil {
			return response.SmartError(err)
		}

		// Use the default architecture from project or global config when the source
		// doesn't dictate one or offers several (multi-architecture image aliases).
		defaultArch := targetProject.Config["images.default_architecture"]
		if defaultArch == "" {
			defaultArch = s.GlobalConfig.ImagesDefaultArchitecture()
		}

		if defaultArch != "" {
			defaultArchID, err := osarch.ArchitectureID(defaultArch)
			if err != nil {
				return response.SmartError(err)
			}

			if len(architectures) < 1 || slices.Contains(architectures, defaultArchID) {
				architectures = []int{defaultArchID}
			}
		} else if len(architectures) < 1 {
			architectures = nil // Don't exclude candidate members based on architecture.
		}

		clusterGroupsAllowed := project.GetRestrictedClusterGroups(targetProject)

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			candidateMembers, err = tx.GetCandidateMembers(ctx, allMembers, architectures, targetGroupName, clusterGroupsAllowed, s.GlobalConfig.OfflineThreshold())

			return err
		})
		if err != nil {
			return response.SmartError(err)
		}
	}

	// A local image may only be used by a caller allowed to view it.
	if sourceImage != nil && req.Source.Server == "" {
		err = s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectImage(targetProjectName, sourceImage.Fingerprint), auth.EntitlementCanView)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Dependent volumes created by a copy don't exist yet.
	attachedDevices := req.Devices
	if req.Source.Type == "copy" && len(req.Devices) > 0 {
		source, err := instance.LoadByProjectAndName(s, req.Source.Project, req.Source.Source)
		if err != nil {
			return response.SmartError(err)
		}

		attachedDevices, err = checkCreatedDependentVolumes(s, r, source, targetProjectName, req.Devices)
		if err != nil {
			return response.SmartError(err)
		}
	}

	err = checkAttachedAccess(s, r, targetProjectName, nil, nil, attachedDevices, nil)
	if err != nil {
		return response.SmartError(err)
	}

	err = instance.ValidName(req.Name, false)
	if err != nil {
		return response.BadRequest(err)
	}

	if s.ServerClustered && !clusterNotification && !clusterInternal && !localRefresh {
		// If a target was specified, limit the list of candidates to that target.
		if targetMemberInfo != nil {
			candidateMembers = []db.NodeInfo{*targetMemberInfo}
		}

		// Run instance placement scriptlet if enabled.
		if s.GlobalConfig.InstancesPlacementScriptlet() != "" {
			leaderAddress, err := s.Cluster.LeaderAddress()
			if err != nil {
				return response.InternalError(err)
			}

			// Copy request so we don't modify it when expanding the config.
			reqExpanded := apiScriptlet.InstancePlacement{
				InstancesPost: req,
				Project:       targetProjectName,
				Reason:        apiScriptlet.InstancePlacementReasonNew,
			}

			reqExpanded.Config = db.ExpandInstanceConfig(reqExpanded.Config, profiles)
			reqExpanded.Devices = db.ExpandInstanceDevices(deviceConfig.NewDevices(reqExpanded.Devices), profiles).CloneNative()

			targetMemberInfo, err = scriptlet.InstancePlacementRun(r.Context(), logger.Log, s, &reqExpanded, candidateMembers, leaderAddress)
			if err != nil {
				logger.Warn("Instance placement scriptlet refused the instance", logger.Ctx{"project": targetProjectName, "instance": req.Name, "err": err})
				return response.SmartError(fmt.Errorf("Failed instance placement scriptlet: %w", err))
			}
		}

		// If no target member was selected yet, pick the member with the least number of instances.
		if targetMemberInfo == nil && len(candidateMembers) > 0 {
			targetMemberInfo = &candidateMembers[0]
		}

		if targetMemberInfo == nil {
			return response.SmartError(project.NoCandidateMemberError(targetProject))
		}
	}

	// Record the cluster group as a volatile config key if present.
	if !clusterNotification && !clusterInternal && targetGroupName != "" {
		req.Config["volatile.cluster.group"] = targetGroupName
	}

	if targetMemberInfo != nil && targetMemberInfo.Address != "" && targetMemberInfo.Name != s.ServerName {
		client, err := cluster.Connect(targetMemberInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), r, true)
		if err != nil {
			return response.SmartError(err)
		}

		client = client.UseProject(targetProjectName)
		client = client.UseTarget(targetMemberInfo.Name)

		logger.Debug("Forward instance post request", logger.Ctx{"local": s.ServerName, "target": targetMemberInfo.Name, "targetAddress": targetMemberInfo.Address})
		op, err := client.CreateInstance(req)
		if err != nil {
			return response.SmartError(err)
		}

		opAPI := op.Get()
		return operations.ForwardedOperationResponse(&opAPI)
	}

	switch req.Source.Type {
	case "image":
		return createFromImage(s, r, *targetProject, profiles, sourceImage, sourceImageRef, &req)
	case "none":
		return createFromNone(s, r, targetProjectName, profiles, &req)
	case "migration":
		return createFromMigration(r.Context(), s, r, targetProjectName, profiles, &req, false)
	case "copy":
		return createFromCopy(r.Context(), s, r, targetProjectName, profiles, &req)
	default:
		return response.BadRequest(fmt.Errorf("Unknown source type %s", req.Source.Type))
	}
}

func instanceFindStoragePool(ctx context.Context, s *state.State, projectName string, req *api.InstancesPost) (string, string, string, map[string]string, response.Response) {
	// Grab the container's root device if one is specified
	storagePool := ""
	storagePoolProfile := ""

	localRootDiskDeviceKey, localRootDiskDevice, _ := internalInstance.GetRootDiskDevice(req.Devices)
	if localRootDiskDeviceKey != "" {
		storagePool = localRootDiskDevice["pool"]
	}

	// Handle copying/moving between two storage-api instances.
	if storagePool != "" {
		err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			_, err := tx.GetStoragePoolID(ctx, storagePool)

			return err
		})
		if response.IsNotFoundError(err) {
			storagePool = ""
			// Unset the local root disk device storage pool if not
			// found.
			localRootDiskDevice["pool"] = ""
		}
	}

	// If we don't have a valid pool yet, look through profiles
	if storagePool == "" {
		err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			for _, pName := range req.Profiles {
				_, p, err := tx.GetProfile(ctx, projectName, pName)
				if err != nil {
					return err
				}

				k, v, _ := internalInstance.GetRootDiskDevice(p.Devices)
				if k != "" && v["pool"] != "" {
					// Keep going as we want the last one in the profile chain
					storagePool = v["pool"]
					storagePoolProfile = pName
				}
			}

			return nil
		})
		if err != nil {
			return "", "", "", nil, response.SmartError(err)
		}
	}

	// If there is just a single pool in the database, use that
	if storagePool == "" {
		logger.Debug("No valid storage pool in the container's local root disk device and profiles found")

		var pools []string

		err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			pools, err = tx.GetStoragePoolNames(ctx)

			return err
		})
		if err != nil {
			if response.IsNotFoundError(err) {
				return "", "", "", nil, response.BadRequest(errors.New("This instance does not have any storage pools configured"))
			}

			return "", "", "", nil, response.SmartError(err)
		}

		if len(pools) == 1 {
			storagePool = pools[0]
		}
	}

	return storagePool, storagePoolProfile, localRootDiskDeviceKey, localRootDiskDevice, nil
}

func clusterCopyContainerInternal(ctx context.Context, s *state.State, r *http.Request, source instance.Instance, projectName string, profiles []api.Profile, req *api.InstancesPost) response.Response {
	// Default to the architecture and root disk of the source, as a local copy does.
	if req.Architecture == "" {
		architecture, err := osarch.ArchitectureName(source.Architecture())
		if err != nil {
			return response.SmartError(err)
		}

		req.Architecture = architecture
	}

	poolName, _, reqRootName, reqRootDevice, resp := instanceFindStoragePool(ctx, s, projectName, req)
	if resp != nil {
		return resp
	}

	if poolName == "" {
		rootName, rootDevice, err := internalInstance.GetRootDiskDevice(source.ExpandedDevices().CloneNative())
		if err != nil {
			return response.SmartError(err)
		}

		if reqRootName != "" {
			// Keep the requested root disk, only take the pool from the source.
			reqRootDevice["pool"] = rootDevice["pool"]
		} else {
			if req.Devices == nil {
				req.Devices = map[string]map[string]string{}
			}

			req.Devices[rootName] = rootDevice
		}
	}

	// Locate the source of the container
	var nodeAddress string
	err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Load source node.
		nodeAddress, err = tx.GetNodeAddressOfInstance(ctx, source.Project().Name, source.Name())
		if err != nil {
			return fmt.Errorf("Failed to get address of instance's member: %w", err)
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	if nodeAddress == "" {
		return response.BadRequest(errors.New("The source instance is currently offline"))
	}

	// Connect to the container source
	client, err := cluster.Connect(nodeAddress, s.Endpoints.NetworkCert(), s.ServerCert(), r, false)
	if err != nil {
		return response.SmartError(err)
	}

	client = client.UseProject(source.Project().Name)

	// Setup websockets
	var opAPI api.Operation
	if internalInstance.IsSnapshot(req.Source.Source) {
		cName, sName, _ := api.GetParentAndSnapshotName(req.Source.Source)

		pullReq := api.InstanceSnapshotPost{
			Migration: true,
			Live:      req.Source.Live,
		}

		op, err := client.MigrateInstanceSnapshot(cName, sName, pullReq)
		if err != nil {
			return response.SmartError(err)
		}

		opAPI = op.Get()
	} else {
		instanceOnly := req.Source.InstanceOnly
		pullReq := api.InstancePost{
			Migration:    true,
			Live:         req.Source.Live,
			InstanceOnly: instanceOnly,
			Devices:      req.Devices,
		}

		op, err := client.MigrateInstance(req.Source.Source, pullReq)
		if err != nil {
			return response.SmartError(err)
		}

		opAPI = op.Get()
	}

	websockets := map[string]string{}
	for k, v := range opAPI.Metadata {
		vStr, ok := v.(string)
		if !ok {
			continue
		}

		websockets[k] = vStr
	}

	// Reset the source for a migration
	req.Source.Type = "migration"
	req.Source.Certificate = string(s.Endpoints.NetworkCert().PublicKey())
	req.Source.Mode = "pull"
	req.Source.Operation = fmt.Sprintf("https://%s/%s/operations/%s", nodeAddress, version.APIVersion, opAPI.ID)
	req.Source.Websockets = websockets
	req.Source.Source = ""
	req.Source.Project = ""

	// Run the migration (internally, keeping the request for the requestor).
	return createFromMigration(ctx, s, r, projectName, profiles, req, true)
}

// loadRefreshTarget loads the instance a refresh is for, removing a record left behind by an interrupted copy.
// Volume records are member specific, so only the member holding the instance can tell.
func loadRefreshTarget(s *state.State, projectName string, name string) (instance.Instance, error) {
	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return nil, err
	}

	if s.ServerClustered && inst.Location() != s.ServerName {
		return inst, nil
	}

	_, err = inst.StoragePool()
	if err == nil {
		return inst, nil
	}

	if !response.IsNotFoundError(err) {
		return nil, err
	}

	logger.Warn("Removing instance record left without a storage volume", logger.Ctx{"project": projectName, "instance": name})

	err = inst.Delete(true, false)
	if err != nil {
		return nil, fmt.Errorf("Failed removing instance record left without a storage volume: %w", err)
	}

	return nil, api.StatusErrorf(http.StatusNotFound, "Instance not found")
}

func instanceCreateFinish(s *state.State, req *api.InstancesPost, args db.InstanceArgs, op *operations.Operation) error {
	if req == nil || !req.Start {
		return nil
	}

	// Start the instance.
	inst, err := instance.LoadByProjectAndName(s, args.Project, args.Name)
	if err != nil {
		return fmt.Errorf("Failed to load the instance: %w", err)
	}

	inst.SetOperation(op)

	return inst.Start(false)
}
