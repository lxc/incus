package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	incus "github.com/lxc/incus/v7/client"
	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/cluster"
	clusterRequest "github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/operationtype"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance"
	instanceDrivers "github.com/lxc/incus/v7/internal/server/instance/drivers"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/instance/operationlock"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/scriptlet"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	apiScriptlet "github.com/lxc/incus/v7/shared/api/scriptlet"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/util"
)

// swagger:operation POST /1.0/instances/{name} instances instance_post
//
//	Rename or move/migrate an instance
//
//	Renames, moves an instance between pools or migrates an instance to another server.
//
//	The returned operation metadata will vary based on what's requested.
//	For rename or move within the same server, this is a simple background operation with progress data.
//	For migration, in the push case, this will similarly be a background
//	operation with progress data, for the pull case, it will be a websocket
//	operation with a number of secrets to be passed to the target server.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Instance name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: body
//	    name: migration
//	    description: Migration request
//	    schema:
//	      $ref: "#/definitions/InstancePost"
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
func instancePost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// Don't mess with instance while in setup mode.
	<-d.waitReady.Done()

	// Parse the request URL.
	projectName := request.ProjectParam(r)
	target := request.QueryParam(r, "target")

	name, err := pathVar(r, "name")
	if err != nil {
		return response.SmartError(err)
	}

	// Quick checks.
	if internalInstance.IsSnapshot(name) {
		return response.BadRequest(errors.New("Invalid instance name"))
	}

	if target != "" && !s.ServerClustered {
		return response.BadRequest(errors.New("Target only allowed when clustered"))
	}

	// Check if the server the instance is running on is currently online.
	var sourceMemberInfo *db.NodeInfo
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Load source node.
		sourceAddress, err := tx.GetNodeAddressOfInstance(ctx, projectName, name)
		if err != nil {
			return fmt.Errorf("Failed to get address of instance's member: %w", err)
		}

		if sourceAddress == "" {
			// Local node.
			return nil
		}

		info, err := tx.GetNodeByAddress(ctx, sourceAddress)
		if err != nil {
			return fmt.Errorf("Failed to get source member for %q: %w", sourceAddress, err)
		}

		sourceMemberInfo = &info

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// More checks.
	if target == "" && sourceMemberInfo != nil && sourceMemberInfo.IsOffline(s.GlobalConfig.OfflineThreshold()) {
		return response.BadRequest(errors.New("Can't perform action as server is currently offline"))
	}

	// Handle request forwarding.
	if sourceMemberInfo != nil && sourceMemberInfo.IsOffline(s.GlobalConfig.OfflineThreshold()) {
		// Current location of the instance isn't available and we've been asked to relocate it, forward to target.
		resp := forwardedResponseIfTargetIsRemote(s, r)
		if resp != nil {
			return resp
		}
	} else if target == "" || sourceMemberInfo == nil || !sourceMemberInfo.IsOffline(s.GlobalConfig.OfflineThreshold()) {
		// Forward the request to the instance's current location (if not local).
		resp, err := forwardedResponseIfInstanceIsRemote(s, r, projectName, name)
		if err != nil {
			return response.SmartError(err)
		}

		if resp != nil {
			return resp
		}
	}

	// Parse the request.
	req := api.InstancePost{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Target instance properties.
	instProject := projectName
	instLocation := target

	// Clear instance name if it's the same.
	if req.Name != "" && req.Name == name {
		req.Name = ""
	}

	// Validate the new target project (if provided).
	if req.Project != "" {
		// Confirm access to target project.
		err := s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectProject(req.Project), auth.EntitlementCanCreateInstances)
		if err != nil {
			return response.SmartError(err)
		}

		instProject = req.Project
	}

	// Validate the new instance name (if provided).
	if req.Name != "" {
		// Check the new instance name is valid.
		err = instance.ValidName(req.Name, false)
		if err != nil {
			return response.BadRequest(err)
		}

		// Check that the new isn't already in use.
		var id int
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Check that the name isn't already in use.
			id, _ = tx.GetInstanceID(ctx, projectName, req.Name)
			if id > 0 || instProject == projectName {
				return nil
			}

			// The rename happens in the current project ahead of the move, so check the target project too.
			id, _ = tx.GetInstanceID(ctx, instProject, req.Name)

			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}

		if id > 0 {
			return response.Conflict(fmt.Errorf("Name %q already in use", req.Name))
		}
	}

	// Load the local instance.
	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	// Check access to the profiles and volumes the request attaches.
	curProfiles := make([]string, 0, len(inst.Profiles()))
	for _, profile := range inst.Profiles() {
		curProfiles = append(curProfiles, profile.Name)
	}

	curDevices := inst.LocalDevices().CloneNative()
	attachedProfiles := req.Profiles
	attachedDevices := req.Devices

	if instProject != projectName {
		// Everything gets resolved again in the target project.
		if attachedProfiles == nil {
			attachedProfiles = curProfiles
		}

		attachedDevices = inst.LocalDevices().CloneNative()
		maps.Copy(attachedDevices, req.Devices)

		curProfiles = nil
		curDevices = nil
	}

	// Dependent volumes created by the move don't exist yet.
	attachedDevices, err = checkCreatedDependentVolumes(s, r, inst, instProject, attachedDevices)
	if err != nil {
		return response.SmartError(err)
	}

	err = checkAttachedAccess(s, r, instProject, attachedProfiles, curProfiles, attachedDevices, curDevices)
	if err != nil {
		return response.SmartError(err)
	}

	// Pool and project changes are always migrations.
	if req.Pool != "" || req.Project != "" {
		req.Migration = true

		// Those are done by copying the instance, along with its dependent volumes.
		if inst.HasDependentDisk() {
			err = checkDependentVolumesAccess(s, r, instProject)
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	// Handle simple instance renaming.
	if !req.Migration {
		run := func(op *operations.Operation) error {
			inst.SetOperation(op)
			return inst.Rename(req.Name, true)
		}

		resources := map[string][]api.URL{}
		resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", name)}

		op, err := operations.OperationCreate(s, projectName, operations.OperationClassTask, operationtype.InstanceRename, resources, nil, run, nil, nil, r)
		if err != nil {
			return response.InternalError(err)
		}

		return operations.OperationResponse(op)
	}

	// Start handling migrations.
	if inst.IsSnapshot() {
		return response.BadRequest(errors.New("Instance snapshots cannot be moved on their own"))
	}

	if req.Refresh && req.Live {
		return response.BadRequest(errors.New("Refresh migration can't be used with a stateful migration"))
	}

	// Checks for running instances.
	if inst.IsRunning() {
		if req.Pool != "" || req.Project != "" || target != "" {
			if !req.Live && req.Refresh {
				err := nearLiveMigrationSupported(s, inst, req, target)
				if err != nil {
					return response.BadRequest(err)
				}
			}

			// A stateless move to another member would leave the instance running on the source.
			if target != "" && target != inst.Location() && !req.Live && !req.Refresh {
				return response.BadRequest(errors.New("Instance must be stopped for a stateless move to another cluster member"))
			}

			// Storage pool changes require a target flag.
			if req.Pool != "" {
				if inst.Type() != instancetype.VM {
					return response.BadRequest(errors.New("Live storage pool changes aren't supported for containers"))
				}

				if !s.ServerClustered {
					return response.BadRequest(errors.New("Live storage pool changes aren't supported on standalone systems"))
				}

				if target == "" {
					return response.BadRequest(errors.New("Live storage pool changes require the VM be moved to another cluster member"))
				}
			}

			if req.Project != "" {
				if !req.Live {
					return response.BadRequest(errors.New("Instance must be stopped for a stateless move across projects"))
				}

				if !s.ServerClustered {
					return response.BadRequest(errors.New("Live project changes aren't supported on standalone systems"))
				}

				if target == "" {
					return response.BadRequest(errors.New("Live project changes require the instance be moved to another cluster member"))
				}

				err := checkProjectMoveLive(r.Context(), s, inst, req.Project, req)
				if err != nil {
					return response.BadRequest(err)
				}
			}

			// Name changes require a stopped instance.
			if req.Name != "" {
				return response.BadRequest(errors.New("Instance must be stopped to change their names"))
			}
		}
	} else {
		// Clear Live flag if instance isn't running.
		req.Live = false
	}

	// Check for offline sources.
	if sourceMemberInfo != nil && sourceMemberInfo.IsOffline(s.GlobalConfig.OfflineThreshold()) && (req.Pool != "" || req.Project != "" || req.Name != "") {
		return response.BadRequest(errors.New("Instance server is currently offline"))
	}

	// When in a cluster, default to keeping current location.
	if instLocation == "" && inst.Location() != "" {
		instLocation = inst.Location()
	}

	// If clustered, consider a new location for the instance.
	var targetMemberInfo *db.NodeInfo
	var targetCandidates []db.NodeInfo
	var targetProject *api.Project
	if s.ServerClustered && (target != "" || req.Project != "") {
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			var targetGroupName string

			// Load the target project.
			p, err := dbCluster.GetProject(ctx, tx.Tx(), instProject)
			if err != nil {
				return err
			}

			targetProject, err = p.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			// Load the cluster members.
			allMembers, err := tx.GetNodes(ctx)
			if err != nil {
				return fmt.Errorf("Failed getting cluster members: %w", err)
			}

			// Check if the current location is fine.
			targetMemberInfo, _, err = project.CheckTarget(ctx, s.Authorizer, r, tx, targetProject, instLocation, allMembers)
			if err == nil && targetMemberInfo != nil {
				return nil
			}

			// If we must change location, validate access to requested member/group (if provided).
			targetMemberInfo, targetGroupName, err = project.CheckTarget(ctx, s.Authorizer, r, tx, targetProject, target, allMembers)
			if err != nil {
				return err
			}

			// If no specific server, get a list of allowed candidates.
			if targetMemberInfo == nil {
				clusterGroupsAllowed := project.GetRestrictedClusterGroups(targetProject)

				targetCandidates, err = tx.GetCandidateMembers(ctx, allMembers, []int{inst.Architecture()}, targetGroupName, clusterGroupsAllowed, s.GlobalConfig.OfflineThreshold())
				if err != nil {
					return err
				}
			}

			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}

		// Run instance placement scriptlet if enabled.
		if s.GlobalConfig.InstancesPlacementScriptlet() != "" {
			// If a target was specified, limit the list of candidates to that target.
			if targetMemberInfo != nil {
				targetCandidates = []db.NodeInfo{*targetMemberInfo}
			}

			leaderAddress, err := s.Cluster.LeaderAddress()
			if err != nil {
				return response.InternalError(err)
			}

			// Load profiles.
			profileNames := make([]string, 0, len(inst.Profiles()))
			for _, profile := range inst.Profiles() {
				profileNames = append(profileNames, profile.Name)
			}

			profiles := make([]api.Profile, 0, len(profileNames))
			if len(profileNames) > 0 {
				err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
					profileFilters := make([]dbCluster.ProfileFilter, 0, len(profileNames))
					for _, profileName := range profileNames {
						profileFilters = append(profileFilters, dbCluster.ProfileFilter{
							Project: &instProject,
							Name:    &profileName,
						})
					}

					dbProfiles, err := dbCluster.GetProfiles(ctx, tx.Tx(), profileFilters...)
					if err != nil {
						return err
					}

					dbProfileConfigs, err := dbCluster.GetReferencedProfileConfigs(ctx, tx.Tx(), dbProfiles)
					if err != nil {
						return err
					}

					dbProfileDevices, err := dbCluster.GetReferencedProfileDevices(ctx, tx.Tx(), dbProfiles)
					if err != nil {
						return err
					}

					profilesByName := make(map[string]dbCluster.Profile, len(dbProfiles))
					for _, dbProfile := range dbProfiles {
						profilesByName[dbProfile.Name] = dbProfile
					}

					for _, profileName := range profileNames {
						profile, found := profilesByName[profileName]
						if !found {
							return fmt.Errorf("Requested profile %q doesn't exist", profileName)
						}

						apiProfile, err := profile.ToAPI(ctx, tx.Tx(), dbProfileConfigs, dbProfileDevices)
						if err != nil {
							return err
						}

						profiles = append(profiles, *apiProfile)
					}

					return nil
				})
				if err != nil {
					return response.SmartError(err)
				}
			}

			// Prepare the placement scriptlet context.
			req := apiScriptlet.InstancePlacement{
				InstancesPost: api.InstancesPost{
					Name: name,
					Type: api.InstanceTypeAny,
					InstancePut: api.InstancePut{
						Config:   db.ExpandInstanceConfig(inst.LocalConfig(), profiles),
						Devices:  db.ExpandInstanceDevices(deviceConfig.NewDevices(inst.LocalDevices().CloneNative()), profiles).CloneNative(),
						Profiles: profileNames,
					},
				},
				Project: instProject,
				Reason:  apiScriptlet.InstancePlacementReasonRelocation,
			}

			if targetMemberInfo == nil {
				// Get a new target.
				targetMemberInfo, err = scriptlet.InstancePlacementRun(r.Context(), logger.Log, s, &req, targetCandidates, leaderAddress)
				if err != nil {
					logger.Warn("Instance placement scriptlet refused the move", logger.Ctx{"project": instProject, "instance": name, "err": err})
					return response.BadRequest(fmt.Errorf("Failed instance placement scriptlet: %w", err))
				}
			} else {
				// Validate the current target.
				_, err = scriptlet.InstancePlacementRun(r.Context(), logger.Log, s, &req, targetCandidates, leaderAddress)
				if err != nil {
					logger.Warn("Instance placement scriptlet refused the move", logger.Ctx{"project": instProject, "instance": name, "err": err})
					return response.BadRequest(fmt.Errorf("Failed instance placement scriptlet: %w", err))
				}
			}
		}

		// If no member was selected yet, pick the member with the least number of instances.
		if targetMemberInfo == nil {
			var filteredCandidateMembers []db.NodeInfo

			// The instance might already be placed on the node with least number of instances.
			// Therefore remove it from the list of possible candidates if existent.
			for _, candidateMember := range targetCandidates {
				if candidateMember.Name != inst.Location() {
					filteredCandidateMembers = append(filteredCandidateMembers, candidateMember)
				}
			}

			if len(filteredCandidateMembers) == 0 {
				return response.SmartError(project.NoCandidateMemberError(targetProject))
			}

			targetMemberInfo = &filteredCandidateMembers[0]
		}

		if targetMemberInfo.IsOffline(s.GlobalConfig.OfflineThreshold()) {
			return response.BadRequest(errors.New("Target cluster member is offline"))
		}
	}

	// If the user requested a specific server group, make sure we can have it recorded.
	var targetGroupName string
	after, ok := strings.CutPrefix(target, targetGroupPrefix)
	if ok {
		targetGroupName = after
	}

	// Check that we're not requested to move to the same location we're currently on.
	if target != "" && targetMemberInfo.Name == inst.Location() {
		return response.BadRequest(errors.New("Requested target server is the same as current server"))
	}

	if req.Project != "" {
		memberChange := targetMemberInfo != nil && targetMemberInfo.Name != inst.Location()

		err = checkProjectMove(s, inst, req.Project, memberChange)
		if err != nil {
			return response.BadRequest(err)
		}
	}

	// If the instance needs to move, make sure it doesn't have backups.
	if req.Project != "" || (targetMemberInfo != nil && targetMemberInfo.Name != inst.Location()) {
		// Check if instance has backups.
		var backups []string
		err := s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			backups, err = tx.GetInstanceBackups(ctx, projectName, name)
			return err
		})
		if err != nil {
			err = fmt.Errorf("Failed to fetch instance's backups: %w", err)
			return response.SmartError(err)
		}

		if len(backups) > 0 {
			return response.BadRequest(errors.New("Instances with backups cannot be moved"))
		}
	}

	// Server-side instance migration.
	if req.Pool != "" || req.Project != "" || target != "" {
		// Clear targetMemberInfo if no target change required.
		if targetMemberInfo != nil && inst.Location() == targetMemberInfo.Name {
			targetMemberInfo = nil
		}

		// Setup the instance move operation.
		run := func(op *operations.Operation) error {
			inst.SetOperation(op)
			return migrateInstance(context.TODO(), s, inst, req, sourceMemberInfo, targetMemberInfo, targetGroupName, op, nil)
		}

		resources := map[string][]api.URL{}
		resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", name)}
		op, err := operations.OperationCreate(s, projectName, operations.OperationClassTask, operationtype.InstanceMigrate, resources, nil, run, nil, nil, r)
		if err != nil {
			return response.InternalError(err)
		}

		return operations.OperationResponse(op)
	}

	// Cross-server instance migration.
	if req.Target != nil {
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			return project.AllowMigrationTarget(tx, projectName, req.Target.Operation)
		})
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Let an ongoing snapshot finish before the target starts waiting on us.
	err = instanceDrivers.SnapshotWait(r.Context(), projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	ws, err := newMigrationSource(inst, req.Live, req.InstanceOnly, req.AllowInconsistent, "", "", req.Devices, nil, req.Target)
	if err != nil {
		return response.InternalError(err)
	}

	ws.keepPaused = req.KeepPaused

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", name)}
	run := func(op *operations.Operation) error {
		return ws.do(op)
	}

	cancel := func(op *operations.Operation) error {
		ws.disconnect()
		return nil
	}

	if req.Target != nil {
		// Push mode.
		op, err := operations.OperationCreate(s, projectName, operations.OperationClassTask, operationtype.InstanceMigrate, resources, nil, run, cancel, nil, r)
		if err != nil {
			return response.InternalError(err)
		}

		return operations.OperationResponse(op)
	}

	// Pull mode.
	op, err := operations.OperationCreate(s, projectName, operations.OperationClassWebsocket, operationtype.InstanceMigrate, resources, ws.Metadata(), run, cancel, ws.Connect, r)
	if err != nil {
		return response.InternalError(err)
	}

	return operations.OperationResponse(op)
}

// errInstanceStorageInUse is returned when the storage of an instance may still be in use by another cluster member.
var errInstanceStorageInUse = errors.New("Instance storage may still be in use by another cluster member")

// Perform the server-side migration.
func migrateInstance(ctx context.Context, s *state.State, inst instance.Instance, req api.InstancePost, sourceMemberInfo *db.NodeInfo, targetMemberInfo *db.NodeInfo, targetGroupName string, op *operations.Operation, progressHandler func(newOp api.Operation)) error {
	if progressHandler == nil {
		progressHandler = func(newOp api.Operation) {
			_ = op.UpdateMetadata(newOp.Metadata)
		}
	}

	// Let an in-flight start, stop or restart finish before deciding how to migrate.
	instOp := operationlock.Get(inst.Project().Name, inst.Name())
	if instOp != nil && instOp.ActionMatch(operationlock.ActionStart, operationlock.ActionStop, operationlock.ActionRestart) {
		_ = instOp.Wait(ctx)
	}

	// A stopped instance can't be migrated live.
	if req.Live && !inst.IsRunning() {
		req.Live = false
	}

	// Load the instance storage pool.
	sourcePool, err := storagePools.LoadByInstance(s, inst)
	if err != nil {
		return fmt.Errorf("Failed loading instance storage pool: %w", err)
	}

	// Check that we're not requested to move to the same storage pool we're currently use.
	if req.Pool != "" && req.Pool == sourcePool.Name() {
		return errors.New("Requested storage pool is the same as current pool")
	}

	// Get the DB volume type for the instance.
	volType, err := storagePools.InstanceTypeToVolumeType(inst.Type())
	if err != nil {
		return err
	}

	volDBType, err := storagePools.VolumeTypeToDBType(volType)
	if err != nil {
		return err
	}

	// Handle migration of an instance away from an offline server (on shared storage).
	if targetMemberInfo != nil && sourceMemberInfo != nil && sourceMemberInfo.IsOffline(s.GlobalConfig.OfflineThreshold()) && sourcePool.Driver().Info().Remote {
		// The offline member may still be running the instance.
		locked, err := sourcePool.IsInstanceLocked(inst, nil)
		if err != nil {
			return err
		}

		if locked {
			return errInstanceStorageInUse
		}

		// Update the database records.
		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			err := tx.UpdateInstanceNode(ctx, inst.Project().Name, inst.Name(), inst.Name(), targetMemberInfo.Name, sourcePool.ID(), volDBType)
			if err != nil {
				return fmt.Errorf("Failed updating cluster member to %q for instance %q: %w", targetMemberInfo.Name, inst.Name(), err)
			}

			return nil
		})
		if err != nil {
			return fmt.Errorf("Failed to relink instance database data: %w", err)
		}

		// Import the instance into the storage.
		_, err = sourcePool.ImportInstance(inst, nil, nil)
		if err != nil {
			return fmt.Errorf("Failed creating mount point of instance on target node: %w", err)
		}

		// Perform any remaining instance rename.
		if req.Name != "" {
			err = inst.Rename(req.Name, true)
			if err != nil {
				return err
			}
		}

		// Record the new group name if needed.
		if targetGroupName != "" {
			err = inst.VolatileSet(map[string]string{"volatile.cluster.group": targetGroupName})
			if err != nil {
				return err
			}
		}

		return nil
	}

	// Save the original value of the "volatile.apply_template" config key,
	// since we'll want to preserve it in the copied container.
	instVolatileApplyTemplate := inst.LocalConfig()["volatile.apply_template"]

	// Get the current instance info.
	instInfoRaw, _, err := inst.Render()
	if err != nil {
		return fmt.Errorf("Failed getting source instance info: %w", err)
	}

	targetInstInfo, ok := instInfoRaw.(*api.Instance)
	if !ok {
		return fmt.Errorf("Unexpected result from source instance render: %w", err)
	}

	// Apply the config overrides.
	maps.Copy(targetInstInfo.Config, req.Config)

	// If "security.secureboot" is overridden with a new value, force an NVRAM reset (VMs only).
	secureBoot, ok := req.Config["security.secureboot"]
	if ok && inst.Type() == instancetype.VM && util.IsTrueOrEmpty(inst.ExpandedConfig()["security.secureboot"]) != util.IsTrueOrEmpty(secureBoot) {
		targetInstInfo.Config["volatile.apply_nvram"] = "true"
	}

	// Apply the device overrides.
	maps.Copy(targetInstInfo.Devices, req.Devices)

	// Apply the profile overrides.
	if req.Profiles != nil {
		targetInstInfo.Profiles = req.Profiles
	}

	// Handle storage pool override.
	if req.Pool != "" {
		err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			_, err := tx.GetStoragePoolID(ctx, req.Pool)

			return err
		})
		if response.IsNotFoundError(err) {
			return fmt.Errorf("Can't find a storage pool '%s' for the instance to use", req.Pool)
		}

		rootDevKey, rootDev, err := internalInstance.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
		if err != nil {
			return err
		}

		// Apply the override.
		rootDev["pool"] = req.Pool

		// Add the device to local config.
		targetInstInfo.Devices[rootDevKey] = rootDev
	}

	// Enforce project restrictions against the overridden config, including the
	// pool override, as the target member doesn't check cluster notifications.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowInstanceUpdate(tx, inst.Project().Name, inst.Name(), inst.ID(), targetInstInfo.Writable())
	})
	if err != nil {
		return err
	}

	// Handle local changes (name, project, storage).

	// Handle the renames first.
	if req.Name != "" {
		err := inst.Rename(req.Name, true)
		if err != nil {
			return err
		}

		inst, err = instance.LoadByProjectAndName(s, inst.Project().Name, req.Name)
		if err != nil {
			return err
		}

		// Keep the template trigger set by the rename.
		instVolatileApplyTemplate = inst.LocalConfig()["volatile.apply_template"]

		// Clear the rename part of the request.
		req.Name = ""
	}

	// Handle pool and project moves for stopped instances.
	sameMember := targetMemberInfo == nil || inst.Location() == targetMemberInfo.Name
	if !req.Live && (req.Project != "" || (req.Pool != "" && sameMember)) {
		// Get a local client.
		args := &incus.ConnectionArgs{
			SkipGetServer: true,
			UserAgent:     clusterRequest.UserAgentClient,
		}

		target, err := incus.ConnectIncusUnix(s.OS.GetUnixSocket(), args)
		if err != nil {
			return err
		}

		if targetMemberInfo != nil {
			target = target.UseTarget(targetMemberInfo.Name)
		} else if s.ServerClustered {
			target = target.UseTarget(inst.Location())
		}

		targetProject := inst.Project().Name
		if req.Project != "" {
			targetProject = req.Project
		}

		target = target.UseProject(targetProject)

		// The copy gets a new instance record, so its cluster group is set after the move.
		instGroupName := targetInstInfo.Config["volatile.cluster.group"]
		delete(targetInstInfo.Config, "volatile.cluster.group")

		// Check if we have a root disk in local config.
		_, _, err = internalInstance.GetRootDiskDevice(targetInstInfo.Devices)
		if err != nil && req.Project != "" {
			// If not and we're dealing with project copy, let's get one.
			var newRootDev map[string]string

			// Get current root disk.
			currentRootDevKey, currentRootDev, err := internalInstance.GetRootDiskDevice(inst.ExpandedDevices().CloneNative())
			if err != nil {
				return err
			}

			// Load the profiles.
			profiles := []api.Profile{}

			err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				rawProfiles, err := dbCluster.GetProfilesIfEnabled(ctx, tx.Tx(), targetProject, targetInstInfo.Profiles)
				if err != nil {
					return err
				}

				profileConfigs, err := dbCluster.GetReferencedProfileConfigs(ctx, tx.Tx(), rawProfiles)
				if err != nil {
					return err
				}

				profileDevices, err := dbCluster.GetReferencedProfileDevices(ctx, tx.Tx(), rawProfiles)
				if err != nil {
					return err
				}

				for _, profile := range rawProfiles {
					apiProfile, err := profile.ToAPI(ctx, tx.Tx(), profileConfigs, profileDevices)
					if err != nil {
						return err
					}

					profiles = append(profiles, *apiProfile)
				}

				return nil
			})
			if err != nil {
				return err
			}

			// Go through expected profiles and look for a root disk.
			for _, profile := range profiles {
				_, dev, err := internalInstance.GetRootDiskDevice(profile.Devices)
				if err != nil {
					continue
				}

				newRootDev = dev
				break
			}

			// Check if root disk coming from profiles is suitable, if not, copy the current one.
			if newRootDev == nil ||
				newRootDev["pool"] != currentRootDev["pool"] ||
				newRootDev["size"] != currentRootDev["size"] ||
				newRootDev["size.state"] != currentRootDev["size.state"] {
				targetInstInfo.Devices[currentRootDevKey] = currentRootDev
			}
		}

		// Use a temporary instance name if needed.
		targetInstName := inst.Name()
		if req.Project == "" {
			targetInstName, err = instance.MoveTemporaryName(inst)
			if err != nil {
				return err
			}
		}

		// Connect the event handler.
		_, err = target.GetEvents()
		if err != nil {
			return err
		}

		defer target.Disconnect()

		// Keep the snapshots from changing while the instance gets copied.
		// A copy to another member goes through a migration which holds its own lock.
		var moveOp *operationlock.InstanceOperation
		if sameMember {
			moveOp, err = operationlock.Create(inst.Project().Name, inst.Name(), op, operationlock.ActionMigrate, false, false)
			if err != nil {
				return err
			}

			// Let an ongoing snapshot finish first.
			err = instanceDrivers.SnapshotWait(ctx, inst.Project().Name, inst.Name())
			if err != nil {
				moveOp.Done(nil)
				return err
			}
		}

		// Create the target instance.
		destOp, err := target.CreateInstance(api.InstancesPost{
			Name:        targetInstName,
			InstancePut: targetInstInfo.Writable(),
			Type:        api.InstanceType(targetInstInfo.Type),
			Source: api.InstanceSource{
				Type:         "copy",
				Source:       inst.Name(),
				Project:      inst.Project().Name,
				InstanceOnly: req.InstanceOnly,
			},
		})
		if err != nil {
			moveOp.Done(nil)

			return fmt.Errorf("Failed requesting instance create on destination: %w", err)
		}

		// Setup a progress handler.
		_, err = destOp.AddHandler(progressHandler)
		if err != nil {
			moveOp.Done(nil)

			return err
		}

		// Wait for the migration to complete.
		err = destOp.Wait()
		moveOp.Done(nil)
		if err != nil {
			return fmt.Errorf("Instance move to destination failed: %w", err)
		}

		// Hand the backups over to the copy, the rename below puts them back under the instance name.
		if targetInstName != inst.Name() {
			err = moveInstanceBackups(s, inst, targetInstName)
			if err != nil {
				return fmt.Errorf("Failed moving instance backups: %w", err)
			}
		}

		// Delete the source instance.
		err = inst.Delete(true, false)
		if err != nil {
			return err
		}

		// If using a temporary name, rename it.
		if targetInstName != inst.Name() {
			op, err := target.RenameInstance(targetInstName, api.InstancePost{Name: inst.Name()})
			if err != nil {
				return err
			}

			err = op.Wait()
			if err != nil {
				return err
			}
		}

		err = cleanupDependentDisks(s, inst, req.Devices, req.Project, sameMember, op)
		if err != nil {
			return fmt.Errorf("Failed deleting instance dependent volumes on source member: %w", err)
		}

		// Reload the instance.
		inst, err = instance.LoadByProjectAndName(s, targetProject, inst.Name())
		if err != nil {
			return err
		}

		// Keep the recorded cluster group only if the new member is still part of it.
		if targetGroupName != "" {
			instGroupName = targetGroupName
		} else if instGroupName != "" && targetMemberInfo != nil {
			var groupMembers []string

			err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				var err error

				groupMembers, err = tx.GetClusterGroupNodes(ctx, instGroupName)

				return err
			})
			if err != nil {
				return err
			}

			if !slices.Contains(groupMembers, targetMemberInfo.Name) {
				instGroupName = ""
			}
		}

		if instGroupName != "" {
			err = inst.VolatileSet(map[string]string{"volatile.cluster.group": instGroupName})
			if err != nil {
				return err
			}
		}

		// The copy and rename are internal, so restore the original template trigger.
		if inst.LocalConfig()["volatile.apply_template"] != instVolatileApplyTemplate {
			err = inst.VolatileSet(map[string]string{"volatile.apply_template": instVolatileApplyTemplate})
			if err != nil {
				return err
			}
		}

		// Clear the pool and project part of the request.
		req.Pool = ""
		req.Project = ""
	}

	// Handle remote migrations (location and storage pool changes).
	if targetMemberInfo != nil && inst.Location() != targetMemberInfo.Name {
		// Get the client.
		networkCert := s.Endpoints.NetworkCert()
		target, err := cluster.Connect(targetMemberInfo.Address, networkCert, s.ServerCert(), nil, true)
		if err != nil {
			return fmt.Errorf("Failed to connect to destination server %q: %w", targetMemberInfo.Address, err)
		}

		// A project change can't reuse the instance record, so it goes over as a new instance.
		targetProject := inst.Project().Name
		clusterMoveSourceName := inst.Name()
		if req.Project != "" {
			targetProject = req.Project
			clusterMoveSourceName = ""
		}

		target = target.UseProject(targetProject)
		target = target.UseTarget(targetMemberInfo.Name)

		// Get the source member info if missing.
		if sourceMemberInfo == nil {
			err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				// Get the source member info.
				srcMember, err := tx.GetNodeByName(ctx, inst.Location())
				if err != nil {
					return fmt.Errorf("Failed getting current cluster member of instance %q", inst.Name())
				}

				sourceMemberInfo = &srcMember
				return nil
			})
			if err != nil {
				return err
			}
		}

		// Let an ongoing snapshot finish before the target starts waiting on us.
		err = instanceDrivers.SnapshotWait(ctx, inst.Project().Name, inst.Name())
		if err != nil {
			return err
		}

		// Get the current instance snapshot list.
		snapshots, err := inst.Snapshots()
		if err != nil {
			return fmt.Errorf("Failed getting source instance snapshots: %w", err)
		}

		// A requested stateless move of a running container is performed as a near-live migration.
		nearLiveRestart := false
		nearLiveReverter := revert.New()
		defer nearLiveReverter.Fail()

		// Copy of the instance's dependent volumes on local storage, only started for a
		// near-live migration onto shared storage.
		localDiskTransfer := dependentDiskTransfer{s: s, inst: inst, target: target, sourceMemberInfo: sourceMemberInfo, op: op}

		if req.Refresh && !req.Live && inst.IsRunning() {
			err := nearLiveMigrationSupported(s, inst, req, targetMemberInfo.Name)
			if err != nil {
				return err
			}

			// On shared storage there is nothing to pre-copy.
			if !sourcePool.Driver().Info().Remote {
				return migrateInstanceNearLive(ctx, s, inst, target, targetInstInfo, sourceMemberInfo, req.Devices, op, progressHandler)
			}

			// Copy the dependent volumes on local storage while the instance runs.
			err = localDiskTransfer.start(ctx, nearLiveReverter)
			if err != nil {
				return err
			}

			err = instanceShutdownOrForceStop(s, inst, "cluster move")
			if err != nil {
				return err
			}

			nearLiveRestart = true

			nearLiveReverter.Add(func() {
				err := inst.Start(false)
				if err != nil {
					logger.Error("Failed restarting instance after failed near-live migration", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "err": err})
				}
			})

			// Final transfer of local disks, with the instance stopped.
			err = localDiskTransfer.finalTransfer(ctx)
			if err != nil {
				return err
			}

			// Prevent target instance start at this moment.
			delete(targetInstInfo.Config, "volatile.last_state.power")
		}

		// Keep the instance stopped until its record and storage are gone from this member.
		var moveOp *operationlock.InstanceOperation
		if !req.Live {
			moveOp, err = operationlock.Create(inst.Project().Name, inst.Name(), op, operationlock.ActionMigrate, false, false)
			if err != nil {
				return fmt.Errorf("Failed getting exclusive access to instance: %w", err)
			}

			defer moveOp.Done(nil)

			if inst.IsRunning() {
				return errors.New("Instance must be stopped for a stateless move to another cluster member")
			}
		}

		// Setup a new migration source.
		sourceMigration, err := newMigrationSource(inst, req.Live, false, req.AllowInconsistent, clusterMoveSourceName, req.Pool, req.Devices, localDiskTransfer.diskNames(), nil)
		if err != nil {
			return fmt.Errorf("Failed setting up instance migration on source: %w", err)
		}

		sourceMigration.instOp = moveOp

		run := func(_ *operations.Operation) error {
			return sourceMigration.do(op)
		}

		cancel := func(op *operations.Operation) error {
			sourceMigration.disconnect()
			return nil
		}

		resources := map[string][]api.URL{}
		resources["instances"] = []api.URL{*api.NewURL().Path(version.APIVersion, "instances", inst.Name())}
		sourceOp, err := operations.OperationCreate(s, inst.Project().Name, operations.OperationClassWebsocket, operationtype.InstanceMigrate, resources, sourceMigration.Metadata(), run, cancel, sourceMigration.Connect, nil)
		if err != nil {
			return err
		}

		sourceOp.CopyRequestor(op)

		// Start the migration source.
		err = sourceOp.Start()
		if err != nil {
			return fmt.Errorf("Failed starting migration source operation: %w", err)
		}

		// Extract the migration secrets.
		sourceSecrets := make(map[string]string, len(sourceMigration.conns))
		for connName, conn := range sourceMigration.conns {
			sourceSecrets[connName] = conn.Secret()
		}

		// Connect the event handler.
		_, err = target.GetEvents()
		if err != nil {
			return err
		}

		defer target.Disconnect()

		// Create the target instance.
		destOp, err := target.CreateInstance(api.InstancesPost{
			Name:        inst.Name(),
			InstancePut: targetInstInfo.Writable(),
			Type:        api.InstanceType(targetInstInfo.Type),
			Source: api.InstanceSource{
				Type:        "migration",
				Mode:        "pull",
				Operation:   fmt.Sprintf("https://%s%s", sourceMemberInfo.Address, sourceOp.URL()),
				Websockets:  sourceSecrets,
				Certificate: string(networkCert.PublicKey()),
				Live:        req.Live,
				Source:      clusterMoveSourceName,
			},
		})
		if err != nil {
			return fmt.Errorf("Failed requesting instance create on destination: %w", err)
		}

		// Setup a progress handler.
		_, err = destOp.AddHandler(progressHandler)
		if err != nil {
			return err
		}

		// Wait for the migration to complete, letting the destination clean up after a source failure.
		err = sourceOp.Wait(context.Background())
		if err != nil {
			_ = destOp.Wait()

			return fmt.Errorf("Instance move to destination failed on source: %w", err)
		}

		// A live migration on the same shared storage is handed over once the source succeeds,
		// so the database record must follow the instance even if the destination reported an error.
		destErr := destOp.Wait()
		if destErr != nil && (!req.Live || !sourcePool.Driver().Info().Remote || req.Pool != "" || req.Project != "") {
			return fmt.Errorf("Instance move to destination failed: %w", destErr)
		}

		// Update the database post-migration.
		err = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
			if req.Project == "" {
				// Update instance DB record to indicate its location on the new cluster member.
				err = tx.UpdateInstanceNode(ctx, inst.Project().Name, inst.Name(), inst.Name(), targetMemberInfo.Name, sourcePool.ID(), volDBType)
				if err != nil {
					return fmt.Errorf("Failed updating cluster member to %q for instance %q: %w", targetMemberInfo.Name, inst.Name(), err)
				}
			}

			id, err := dbCluster.GetInstanceID(ctx, tx.Tx(), targetProject, inst.Name())
			if err != nil {
				return fmt.Errorf("Failed to get ID of moved instance: %w", err)
			}

			// Set the cluster group record if needed.
			if targetGroupName != "" {
				err = tx.DeleteInstanceConfigKey(ctx, id, "volatile.cluster.group")
				if err != nil {
					return fmt.Errorf("Failed to remove volatile.cluster.group config key: %w", err)
				}

				err = tx.CreateInstanceConfig(ctx, int(id), map[string]string{"volatile.cluster.group": targetGroupName})
				if err != nil {
					return fmt.Errorf("Failed to set volatile.cluster.group config key: %w", err)
				}
			} else if targetMemberInfo != nil {
				config, err := dbCluster.GetInstanceConfig(ctx, tx.Tx(), inst.ID())
				if err != nil {
					return err
				}

				// Remove 'volatile.cluster.group' if the instance is on a node outside the specified cluster group.
				group := config["volatile.cluster.group"]
				if group != "" {
					groupMembers, err := tx.GetClusterGroupNodes(ctx, group)
					if err != nil {
						return err
					}

					if !slices.Contains(groupMembers, targetMemberInfo.Name) {
						err = tx.DeleteInstanceConfigKey(ctx, id, "volatile.cluster.group")
						if err != nil {
							return fmt.Errorf("Failed to remove volatile.cluster.group config key: %w", err)
						}
					}
				}
			}

			// Restore the original value of "volatile.apply_template".
			err = tx.DeleteInstanceConfigKey(ctx, id, "volatile.apply_template")
			if err != nil {
				return fmt.Errorf("Failed to remove volatile.apply_template config key: %w", err)
			}

			if instVolatileApplyTemplate != "" {
				config := map[string]string{
					"volatile.apply_template": instVolatileApplyTemplate,
				}

				err = tx.CreateInstanceConfig(ctx, int(id), config)
				if err != nil {
					return fmt.Errorf("Failed to set volatile.apply_template config key: %w", err)
				}
			}

			return nil
		})
		if err != nil {
			return err
		}

		// The instance now belongs to the target member, so restarting the source is no longer the right thing to do on failure.
		nearLiveReverter.Success()

		// A project change leaves a full instance record behind on the source member.
		if req.Project != "" {
			// The instance runs on the target member now, so the source is only a left-over copy.
			if inst.IsRunning() {
				err = inst.Stop(false)
				if err != nil {
					return fmt.Errorf("Failed stopping instance on source member: %w", err)
				}
			}

			err = inst.Delete(true, false)
			if err != nil {
				return fmt.Errorf("Failed deleting instance on source member: %w", err)
			}
		} else if sourcePool.Driver().Info().Remote && req.Pool == "" {
			// Cleanup instance paths on source member if using remote shared storage
			// and there was no storage pool change.
			// The instance already belongs to the target, so leftovers here can't fail the move.
			err = sourcePool.CleanupInstancePaths(inst, nil)
			if err != nil {
				logger.Warn("Failed cleaning up instance paths on source member", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "err": err})
			}
		} else {
			// Delete the instance on source member if pool isn't remote shared storage.
			// We cannot use the normal delete process, as that would remove the instance DB record.
			// So instead we need to delete just the local storage volume(s) for the instance.
			snapshotCount := len(snapshots)
			for k := range snapshots {
				// Delete the snapshots in reverse order.
				k = snapshotCount - 1 - k

				err = sourcePool.DeleteInstanceSnapshot(snapshots[k], false, nil)
				if err != nil {
					return fmt.Errorf("Failed delete instance snapshot %q on source member: %w", snapshots[k].Name(), err)
				}
			}

			err = sourcePool.DeleteInstance(inst, nil)
			if err != nil {
				return fmt.Errorf("Failed deleting instance on source member: %w", err)
			}
		}

		err = cleanupDependentDisks(s, inst, req.Devices, req.Project, false, op)
		if err != nil {
			return fmt.Errorf("Failed deleting instance dependent volumes on source member: %w", err)
		}

		// The volumes following the instance were only transferred on a cluster move.
		if clusterMoveSourceName != "" {
			err = cleanupFollowingDisks(s, inst, op)
			if err != nil {
				return fmt.Errorf("Failed deleting instance following volumes on source member: %w", err)
			}
		}

		localDiskTransfer.deleteSnapshots()

		// Start the target instance for a near-live migration onto shared storage.
		if nearLiveRestart {
			startOp, err := target.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "start"}, "")
			if err == nil {
				err = startOp.Wait()
			}

			if err != nil {
				return fmt.Errorf("Failed starting instance on target member: %w", err)
			}
		}

		if destErr != nil {
			return fmt.Errorf("Instance moved to %q but destination reported an error: %w", targetMemberInfo.Name, destErr)
		}
	}

	return nil
}

// cleanupDependentDisks removes dependent volumes from the source after migration if needed.
// With moveBackups, the backups of a volume which got copied on this member are handed over to its copy.
func cleanupDependentDisks(s *state.State, inst instance.Instance, deviceOverrides api.DevicesMap, targetProject string, moveBackups bool, op *operations.Operation) error {
	volProject, err := project.StorageVolumeProject(s.DB.Cluster, inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	// A volume only left the source project if the two projects have separate storage volumes.
	targetVolProject := volProject
	if targetProject != "" {
		targetVolProject, err = project.StorageVolumeProject(s.DB.Cluster, targetProject, db.StoragePoolVolumeTypeCustom)
		if err != nil {
			return err
		}
	}

	volumeProjectChanged := targetVolProject != volProject

	err = inst.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
		diskPool, err := storagePools.LoadByName(s, dev.Config["pool"])
		if err != nil {
			return fmt.Errorf("Failed loading storage pool: %w", err)
		}

		volName, _ := internalInstance.SplitVolumeSource(dev.Config["source"])

		// If new disk was created than delete source volume.
		override, ok := deviceOverrides[dev.Name]
		if ok {
			overrideVolName, _ := internalInstance.SplitVolumeSource(override["source"])
			if (override["source"] != "" && overrideVolName != volName) || (override["pool"] != "" && override["pool"] != dev.Config["pool"]) {
				if moveBackups {
					newPoolName := dev.Config["pool"]
					if override["pool"] != "" {
						newPoolName = override["pool"]
					}

					newVolName := volName
					if override["source"] != "" {
						newVolName = overrideVolName
					}

					err = moveVolumeBackups(s, diskPool, volProject, volName, newPoolName, targetVolProject, newVolName)
					if err != nil {
						return fmt.Errorf("Failed moving the backups of volume %q: %w", volName, err)
					}
				}

				_ = diskPool.DeleteCustomVolume(volProject, volName, op)
			}
		}

		// Volumes on remote pools cannot be removed, unless they were copied into another project.
		if diskPool.Driver().Info().Remote && !volumeProjectChanged {
			return nil
		}

		_ = diskPool.DeleteCustomVolume(volProject, volName, op)

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// moveInstanceBackups hands the backups of an instance over to its copy on the same member.
func moveInstanceBackups(s *state.State, inst instance.Instance, targetName string) error {
	backups, err := inst.Backups()
	if err != nil {
		return err
	}

	if len(backups) == 0 {
		return nil
	}

	target, err := instance.LoadByProjectAndName(s, inst.Project().Name, targetName)
	if err != nil {
		return err
	}

	for _, b := range backups {
		_, backupName, _ := api.GetParentAndSnapshotName(b.Name())

		err = b.Rename(targetName + "/" + backupName)
		if err != nil {
			return err
		}
	}

	return s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.MoveInstanceBackups(ctx, inst.ID(), target.ID())
	})
}

// moveVolumeBackups hands the backups of a custom volume over to its copy on the same member.
func moveVolumeBackups(s *state.State, pool storagePools.Pool, projectName string, volName string, newPoolName string, newProjectName string, newVolName string) error {
	var backups []db.StoragePoolVolumeBackup
	var newVol *db.StorageVolume

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		backups, err = tx.GetStoragePoolVolumeBackups(ctx, projectName, volName, pool.ID())
		if err != nil || len(backups) == 0 {
			return err
		}

		newPoolID, err := tx.GetStoragePoolID(ctx, newPoolName)
		if err != nil {
			return err
		}

		newVol, err = tx.GetStoragePoolVolume(ctx, newPoolID, newProjectName, db.StoragePoolVolumeTypeCustom, newVolName, true)

		return err
	})
	if err != nil {
		return err
	}

	for _, b := range backups {
		_, backupName, _ := api.GetParentAndSnapshotName(b.Name)
		newName := newVolName + "/" + backupName

		oldPath := internalUtil.VarPath("backups", "custom", pool.Name(), project.StorageVolume(projectName, b.Name))
		newPath := internalUtil.VarPath("backups", "custom", newPoolName, project.StorageVolume(newProjectName, newName))

		err = os.MkdirAll(filepath.Dir(newPath), 0o700)
		if err != nil {
			return err
		}

		err = os.Rename(oldPath, newPath)
		if err != nil {
			return err
		}

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.MoveVolumeBackup(ctx, b.ID, newVol.ID, newName)
		})
		if err != nil {
			_ = os.Rename(newPath, oldPath)

			return err
		}
	}

	return nil
}

// cleanupFollowingDisks removes the volumes that followed the instance from the source member.
func cleanupFollowingDisks(s *state.State, inst instance.Instance, op *operations.Operation) error {
	volProject, err := project.StorageVolumeProject(s.DB.Cluster, inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	return storagePools.ForEachFollowingDisk(s, inst, func(dev deviceConfig.DeviceNamed, pool storagePools.Pool, dbVol *db.StorageVolume) error {
		_ = pool.DeleteCustomVolume(volProject, dbVol.Name, op)

		return nil
	})
}

// checkProjectMove validates that an instance can be moved to the given project.
func checkProjectMove(s *state.State, inst instance.Instance, targetProject string, memberChange bool) error {
	srcVolProject, err := project.StorageVolumeProject(s.DB.Cluster, inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	dstVolProject, err := project.StorageVolumeProject(s.DB.Cluster, targetProject, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	sharedVolumes := srcVolProject == dstVolProject

	dependentDisks := []string{}
	err = inst.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
		dependentDisks = append(dependentDisks, dev.Name)

		if !sharedVolumes {
			return nil
		}

		// With a shared volume project, only a volume on a local pool can follow, onto another member.
		diskPool, err := storagePools.LoadByName(s, dev.Config["pool"])
		if err != nil {
			return fmt.Errorf("Failed loading storage pool: %w", err)
		}

		if diskPool.Driver().Info().Remote || !memberChange {
			return fmt.Errorf("Dependent disk %q can't follow the instance, as both projects share their storage volumes", dev.Name)
		}

		return nil
	})
	if err != nil {
		return err
	}

	if sharedVolumes {
		return nil
	}

	// Other attached custom volumes are left behind when the volume project changes.
	for _, dev := range inst.ExpandedDevices().Sorted() {
		if dev.Config["type"] != "disk" || dev.Config["path"] == "/" || dev.Config["pool"] == "" || dev.Config["source"] == "" {
			continue
		}

		if slices.Contains(dependentDisks, dev.Name) {
			continue
		}

		return fmt.Errorf("Device %q uses a custom volume which isn't available in project %q", dev.Name, targetProject)
	}

	return nil
}

// checkProjectMoveLive validates that a running instance can be handed over to the target project unchanged.
func checkProjectMoveLive(ctx context.Context, s *state.State, inst instance.Instance, targetProject string, req api.InstancePost) error {
	profileNames := req.Profiles
	if profileNames == nil {
		profileNames = make([]string, 0, len(inst.Profiles()))
		for _, profile := range inst.Profiles() {
			profileNames = append(profileNames, profile.Name)
		}
	}

	profiles := make([]api.Profile, 0, len(profileNames))

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		dbProfiles, err := dbCluster.GetProfilesIfEnabled(ctx, tx.Tx(), targetProject, profileNames)
		if err != nil {
			return err
		}

		profileConfigs, err := dbCluster.GetReferencedProfileConfigs(ctx, tx.Tx(), dbProfiles)
		if err != nil {
			return err
		}

		profileDevices, err := dbCluster.GetReferencedProfileDevices(ctx, tx.Tx(), dbProfiles)
		if err != nil {
			return err
		}

		profilesByName := make(map[string]dbCluster.Profile, len(dbProfiles))
		for _, dbProfile := range dbProfiles {
			profilesByName[dbProfile.Name] = dbProfile
		}

		// Expansion is order sensitive, so follow the instance's own profile order.
		for _, profileName := range profileNames {
			dbProfile, found := profilesByName[profileName]
			if !found {
				return fmt.Errorf("Requested profile %q doesn't exist in project %q", profileName, targetProject)
			}

			apiProfile, err := dbProfile.ToAPI(ctx, tx.Tx(), profileConfigs, profileDevices)
			if err != nil {
				return err
			}

			profiles = append(profiles, *apiProfile)
		}

		return nil
	})
	if err != nil {
		return err
	}

	localDevices := inst.LocalDevices().CloneNative()
	maps.Copy(localDevices, req.Devices)

	// A live hand-over can't apply a different device set to the running instance.
	targetDevices := db.ExpandInstanceDevices(deviceConfig.NewDevices(localDevices), profiles)
	currentDevices := inst.ExpandedDevices()

	for name, dev := range targetDevices {
		current, ok := currentDevices[name]
		if !ok {
			return fmt.Errorf("Device %q is only present in project %q, which a live migration can't apply", name, targetProject)
		}

		if !maps.Equal(current, dev) {
			return fmt.Errorf("Device %q differs in project %q, which a live migration can't apply", name, targetProject)
		}
	}

	for name := range currentDevices {
		_, ok := targetDevices[name]
		if !ok {
			return fmt.Errorf("Device %q is missing from project %q, which a live migration can't apply", name, targetProject)
		}
	}

	// The target member skips this check, as it receives the instance as a cluster notification.
	localConfig := maps.Clone(inst.LocalConfig())
	maps.Copy(localConfig, req.Config)

	return s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowInstanceCreation(tx, targetProject, api.InstancesPost{
			Name: inst.Name(),
			Type: inst.Type().ToAPI(),
			InstancePut: api.InstancePut{
				Config:   localConfig,
				Devices:  localDevices,
				Profiles: profileNames,
			},
		})
	})
}
