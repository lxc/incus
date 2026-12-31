package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cowsql/go-cowsql/cluster/membership"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/operationtype"
	"github.com/lxc/incus/v7/internal/server/instance"
	instanceDrivers "github.com/lxc/incus/v7/internal/server/instance/drivers"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/scriptlet"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	"github.com/lxc/incus/v7/internal/server/task"
	"github.com/lxc/incus/v7/shared/api"
	apiScriptlet "github.com/lxc/incus/v7/shared/api/scriptlet"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/subprocess"
)

type (
	evacuateStopFunc    func(s *state.State, inst instance.Instance, action string) error
	evacuateMigrateFunc func(ctx context.Context, s *state.State, inst instance.Instance, sourceMemberInfo *db.NodeInfo, targetMemberInfo *db.NodeInfo, action string, startInstance bool, op *operations.Operation) error
)

// evacuationProgressHandler allows wrapping progress data with a prefix string (instance identifier).
func evacuationProgressHandler(op *operations.Operation, prefix string) func(newOp api.Operation) {
	return func(newOp api.Operation) {
		msg := prefix

		for key, value := range newOp.Metadata {
			if !strings.HasSuffix(key, "_progress") {
				continue
			}

			str, ok := value.(string)
			if !ok || str == "" {
				continue
			}

			msg = fmt.Sprintf("%s: %s", prefix, str)
			break
		}

		_ = op.ExtendMetadata(map[string]any{"evacuation_progress": msg})
	}
}

type evacuateOpts struct {
	s               *state.State
	instances       []instance.Instance
	mode            string
	srcMemberName   string
	stopInstance    evacuateStopFunc
	migrateInstance evacuateMigrateFunc
	op              *operations.Operation
}

// evacuateReconcileState reverts the transient state left on a member by an interrupted evacuation or restore.
func evacuateReconcileState(s *state.State, name string) error {
	return s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		node, err := tx.GetNodeByName(ctx, name)
		if err != nil {
			return fmt.Errorf("Failed to get cluster member by name: %w", err)
		}

		// Match what the operation's own reverter would have done.
		var newState int
		switch node.State {
		case db.ClusterMemberStateEvacuating:
			newState = db.ClusterMemberStateCreated
		case db.ClusterMemberStateRestoring:
			newState = db.ClusterMemberStateEvacuated
		default:
			return nil
		}

		logger.Warn("Reverting cluster member state left by an interrupted operation", logger.Ctx{"server": name, "state": node.State, "newState": newState})

		err = tx.UpdateNodeStatus(node.ID, newState)
		if err != nil {
			return fmt.Errorf("Failed to update cluster member status: %w", err)
		}

		return nil
	})
}

func evacuateClusterSetState(s *state.State, name string, newState int) error {
	return s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the node.
		node, err := tx.GetNodeByName(ctx, name)
		if err != nil {
			return fmt.Errorf("Failed to get cluster member by name: %w", err)
		}

		if node.State == db.ClusterMemberStatePending {
			return errors.New("Cannot evacuate or restore a pending cluster member")
		}

		// Do nothing if the node is already in expected state.
		if node.State == newState {
			switch newState {
			case db.ClusterMemberStateEvacuated:
				return errors.New("Cluster member is already evacuated")
			case db.ClusterMemberStateCreated:
				return errors.New("Cluster member is already restored")
			}

			return errors.New("Cluster member is already in requested state")
		}

		// Set node status to requested value.
		err = tx.UpdateNodeStatus(node.ID, newState)
		if err != nil {
			return fmt.Errorf("Failed to update cluster member status: %w", err)
		}

		return nil
	})
}

func evacuateStopInstance(s *state.State, inst instance.Instance, action string) error {
	l := logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})

	switch action {
	case "force-stop":
		// Handle forced shutdown.
		err := inst.Stop(false)
		if err != nil && !errors.Is(err, instanceDrivers.ErrInstanceIsStopped) {
			return fmt.Errorf("Failed to force stop instance %q in project %q: %w", inst.Name(), inst.Project().Name, err)
		}

	case "stateful-stop":
		// Handle stateful stop.
		err := inst.Stop(true)
		if err != nil && !errors.Is(err, instanceDrivers.ErrInstanceIsStopped) {
			return fmt.Errorf("Failed to stateful stop instance %q in project %q: %w", inst.Name(), inst.Project().Name, err)
		}

	default:
		// Clean shutdown, falling back to a forced stop.
		err := instanceShutdownOrForceStop(s, inst, "evacuation")
		if err != nil {
			return err
		}
	}

	// Mark the instance as RUNNING in volatile so its state can be properly restored.
	err := inst.VolatileSet(map[string]string{"volatile.last_state.power": instance.PowerStateRunning})
	if err != nil {
		l.Warn("Failed to set instance state to RUNNING", logger.Ctx{"err": err})
	}

	return nil
}

func evacuateMigrateInstance(r *http.Request) evacuateMigrateFunc {
	return func(ctx context.Context, s *state.State, inst instance.Instance, sourceMemberInfo *db.NodeInfo, targetMemberInfo *db.NodeInfo, action string, startInstance bool, op *operations.Operation) error {
		// Migrate the instance.
		req := api.InstancePost{
			Migration: true,
			Live:      action == "live-migrate",
			Refresh:   action == "refresh-migrate",
		}

		progressHandler := evacuationProgressHandler(op, fmt.Sprintf("Migrating %q in project %q to %q", inst.Name(), inst.Project().Name, targetMemberInfo.Name))

		err := migrateInstance(ctx, s, inst, req, sourceMemberInfo, targetMemberInfo, "", op, progressHandler)
		if err != nil {
			return fmt.Errorf("Failed to migrate instance %q in project %q: %w", inst.Name(), inst.Project().Name, err)
		}

		if !startInstance || action == "live-migrate" || action == "refresh-migrate" {
			return nil
		}

		// Start it back up on target.
		dest, err := cluster.Connect(targetMemberInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), r, true)
		if err != nil {
			return fmt.Errorf("Failed to connect to destination %q for instance %q in project %q: %w", targetMemberInfo.Address, inst.Name(), inst.Project().Name, err)
		}

		dest = dest.UseProject(inst.Project().Name)

		if op != nil {
			_ = op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Starting %q in project %q", inst.Name(), inst.Project().Name)})
		}

		startOp, err := dest.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "start"}, "")
		if err != nil {
			return err
		}

		err = startOp.Wait()
		if err != nil {
			return err
		}

		return nil
	}
}

// evacuateWaitForOperations waits for local instance operations that would block a migration to complete.
func evacuateWaitForOperations(ctx context.Context, op *operations.Operation) error {
	// Bounded operations that hold the instance lock (exec, console and stop are excluded).
	blockingTypes := []operationtype.Type{
		operationtype.InstanceCreate,
		operationtype.InstanceUpdate,
		operationtype.InstanceRename,
		operationtype.InstanceMigrate,
		operationtype.InstanceLiveMigrate,
		operationtype.InstanceFreeze,
		operationtype.InstanceUnfreeze,
		operationtype.InstanceDelete,
		operationtype.InstanceStart,
		operationtype.InstanceRestart,
		operationtype.InstanceRebuild,
		operationtype.SnapshotCreate,
		operationtype.SnapshotRename,
		operationtype.SnapshotRestore,
		operationtype.SnapshotTransfer,
		operationtype.SnapshotUpdate,
		operationtype.SnapshotDelete,
		operationtype.BackupCreate,
		operationtype.BackupRestore,
	}

	lastCount := -1

	for {
		count := 0
		for _, localOp := range operations.Clone() {
			if slices.Contains(blockingTypes, localOp.Type()) && !localOp.Status().IsFinal() {
				count++
			}
		}

		if count == 0 {
			return nil
		}

		if op != nil && count != lastCount {
			lastCount = count
			_ = op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Waiting for %d instance operations to complete", count)})
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func evacuateClusterMember(ctx context.Context, s *state.State, op *operations.Operation, name string, mode string, stopInstance evacuateStopFunc, migrateInstance evacuateMigrateFunc) error {
	// Setup a reverter.
	reverter := revert.New()
	defer reverter.Fail()

	// Set cluster member status to EVACUATING to prevent any new instance from being placed on it.
	err := evacuateClusterSetState(s, name, db.ClusterMemberStateEvacuating)
	if err != nil {
		return err
	}

	reverter.Add(func() {
		_ = evacuateClusterSetState(s, name, db.ClusterMemberStateCreated)
	})

	// Wait for ongoing instance operations to complete (skipped when healing an offline member).
	if mode != "heal" {
		err = evacuateWaitForOperations(ctx, op)
		if err != nil {
			return err
		}
	}

	// Get the instance list for the server being evacuated.
	var dbInstances []dbCluster.Instance
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		dbInstances, err = dbCluster.GetInstances(ctx, tx.Tx(), dbCluster.InstanceFilter{Node: &name})
		if err != nil {
			return fmt.Errorf("Failed to get instances: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Load the instance structs, skipping any deleted since the listing.
	instances := make([]instance.Instance, 0, len(dbInstances))
	for _, dbInst := range dbInstances {
		inst, err := instance.LoadByProjectAndName(s, dbInst.Project, dbInst.Name)
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			continue
		}

		if err != nil {
			return fmt.Errorf("Failed to load instance: %w", err)
		}

		instances = append(instances, inst)
	}

	// Perform the evacuation.
	opts := evacuateOpts{
		s:               s,
		instances:       instances,
		mode:            mode,
		srcMemberName:   name,
		stopInstance:    stopInstance,
		migrateInstance: migrateInstance,
		op:              op,
	}

	err = evacuateInstances(ctx, opts)
	if err != nil {
		return err
	}

	// Stop networks after evacuation.
	if mode != "heal" {
		networkShutdown(s)
	}

	// Set cluster member status to EVACUATED.
	err = evacuateClusterSetState(s, name, db.ClusterMemberStateEvacuated)
	if err != nil {
		return err
	}

	reverter.Success()

	if mode != "heal" {
		s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterMemberEvacuated.Event(name, op.Requestor(), nil))
	}

	return nil
}

// evacuateInstancePlan is what was decided for an instance before acting on it.
type evacuateInstancePlan struct {
	action    string
	isRunning bool
}

// evacuateInstanceAction returns the action for the instance, empty if it must be left as it is.
func evacuateInstanceAction(inst instance.Instance, mode string) string {
	// An explicit mode overrides the instance's policy.
	if mode != "" && mode != "auto" && mode != "heal" {
		return mode
	}

	// Check if migratable.
	action := inst.CanMigrate()
	if mode != "heal" {
		return action
	}

	// Source server is dead, live-migration isn't an option.
	if action == "live-migrate" || action == "refresh-migrate" {
		return "migrate"
	}

	// We can only migrate instances or leave them as they are.
	if action != "migrate" {
		return ""
	}

	return action
}

func evacuateInstances(ctx context.Context, opts evacuateOpts) error {
	if opts.migrateInstance == nil {
		return errors.New("Missing migration callback function")
	}

	limit := newInstanceLimiter(max(runtime.NumCPU()/16, 1))

	// Instances staying on the member may provide services to the others, so stop them last.
	var moving, staying []instance.Instance
	for _, inst := range opts.instances {
		if evacuateActionStays(evacuateInstanceAction(inst, opts.mode)) {
			staying = append(staying, inst)
		} else {
			moving = append(moving, inst)
		}
	}

	for _, instances := range [][]instance.Instance{moving, staying} {
		err := instancesPerProject(instances, func(projectInstances []instance.Instance) error {
			return evacuateProjectInstances(ctx, limit, projectInstances, opts)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// evacuateProjectInstances evacuates the instances of a single project.
func evacuateProjectInstances(ctx context.Context, limit *instanceLimiter, instances []instance.Instance, opts evacuateOpts) error {
	// Decide on all actions first, only instances going through a stop or start get ordered.
	plans := make(map[instance.Instance]evacuateInstancePlan, len(instances))
	var ordered, unordered []instance.Instance
	for _, inst := range instances {
		action := evacuateInstanceAction(inst, opts.mode)
		if action == "" {
			continue
		}

		isRunning := inst.IsRunning()
		plans[inst] = evacuateInstancePlan{action: action, isRunning: isRunning}

		isLive := (action == "live-migrate" || action == "refresh-migrate") && isRunning
		willStart := !evacuateActionStays(action) && instanceShouldAutoStart(inst)
		if !isLive && (isRunning || willStart) {
			ordered = append(ordered, inst)
		} else {
			unordered = append(unordered, inst)
		}
	}

	evacuate := func(inst instance.Instance) error {
		err := evacuateStopInstanceStep(inst, plans[inst], opts)
		if err != nil {
			return err
		}

		return evacuateMoveInstanceStep(ctx, inst, plans[inst], opts)
	}

	// Keep everything in parallel unless the order was configured.
	isConfigured := func(inst instance.Instance) bool {
		config := inst.ExpandedConfig()

		return config["boot.stop.priority"] != "" || config["boot.autostart.priority"] != "" || config["boot.autostart.delay"] != ""
	}

	if !slices.ContainsFunc(ordered, isConfigured) {
		return concurrentInstanceActions(limit, append(ordered, unordered...), "Failed to evacuate instances", evacuate)
	}

	// Instances outside of the order don't wait for it.
	var wg sync.WaitGroup
	var unorderedErr error
	wg.Go(func() {
		unorderedErr = concurrentInstanceActions(limit, unordered, "Failed to evacuate instances", evacuate)
	})

	// Stop everything first, then move and start, to match a regular shutdown and startup.
	var movingLock sync.Mutex
	var moving []instance.Instance
	stopErr := instancesInStopOrder(limit, ordered, "Failed to stop instances", func(inst instance.Instance) error {
		err := evacuateStopInstanceStep(inst, plans[inst], opts)
		if err != nil {
			return err
		}

		if !evacuateActionStays(plans[inst].action) {
			movingLock.Lock()
			moving = append(moving, inst)
			movingLock.Unlock()
		}

		return nil
	})

	moveErr := instancesInStartOrder(ctx, limit, moving, "Failed to evacuate instances", func(inst instance.Instance) (bool, error) {
		err := evacuateMoveInstanceStep(ctx, inst, plans[inst], opts)

		return err == nil, err
	})

	wg.Wait()

	return errors.Join(stopErr, moveErr, unorderedErr)
}

// evacuateActionStays returns whether the action leaves the instance on its member.
func evacuateActionStays(action string) bool {
	return action == "stop" || action == "stateful-stop" || action == "force-stop"
}

// evacuateReloadInstance reloads the instance, returning nil if it was deleted since the evacuation started.
func evacuateReloadInstance(s *state.State, inst instance.Instance) (instance.Instance, error) {
	current, err := instance.LoadByProjectAndName(s, inst.Project().Name, inst.Name())
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		logger.Info("Instance was deleted during its evacuation", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})
		return nil, nil
	}

	return current, err
}

// evacuateStopInstanceStep stops the instance if its action requires it.
func evacuateStopInstanceStep(inst instance.Instance, plan evacuateInstancePlan, opts evacuateOpts) error {
	if plan.action == "live-migrate" || plan.action == "refresh-migrate" || opts.stopInstance == nil || !plan.isRunning {
		return nil
	}

	_ = opts.op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Stopping %q in project %q", inst.Name(), inst.Project().Name)})

	err := opts.stopInstance(opts.s, inst, plan.action)
	if err == nil {
		return nil
	}

	current, loadErr := evacuateReloadInstance(opts.s, inst)
	if loadErr == nil && current == nil {
		return nil
	}

	return err
}

// evacuateMoveInstanceStep moves the instance to another member if its action requires it.
func evacuateMoveInstanceStep(ctx context.Context, inst instance.Instance, plan evacuateInstancePlan, opts evacuateOpts) error {
	instProject := inst.Project()
	l := logger.AddContext(logger.Ctx{"project": instProject.Name, "instance": inst.Name()})

	action := plan.action
	if action != "migrate" && action != "live-migrate" && action != "refresh-migrate" {
		// Done with this instance.
		return nil
	}

	// The instance may have been stopped or deleted since the plan was made.
	inst, err := evacuateReloadInstance(opts.s, inst)
	if err != nil {
		return err
	}

	if inst == nil {
		return nil
	}

	isRunning := plan.isRunning
	if action != "migrate" {
		// Not stopped by us, so it may have stopped on its own.
		isRunning = inst.IsRunning()
		if !isRunning {
			action = "migrate"
		}
	}

	// Find a new location for the instance.
	sourceMemberInfo, targetMemberInfo, err := evacuateClusterSelectTarget(ctx, opts.s, inst)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			// No target was available, so stop the instance in place instead.
			l.Warn("No migration target available for instance, stopping it in place")

			if opts.stopInstance != nil && inst.IsRunning() {
				_ = opts.op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Stopping %q in project %q", inst.Name(), instProject.Name)})

				return opts.stopInstance(opts.s, inst, "")
			}

			return nil
		}

		return err
	}

	defer scriptlet.InstancePlacementPendingClear(instProject.Name, inst.Name())

	// Start migrating the instance.
	_ = opts.op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Migrating %q in project %q to %q", inst.Name(), instProject.Name, targetMemberInfo.Name)})

	// Set origin server (but skip if already set as that suggests more than one server being evacuated).
	if inst.LocalConfig()["volatile.evacuate.origin"] == "" {
		_ = inst.VolatileSet(map[string]string{"volatile.evacuate.origin": opts.srcMemberName})
	}

	start := isRunning || instanceShouldAutoStart(inst)
	err = opts.migrateInstance(ctx, opts.s, inst, sourceMemberInfo, targetMemberInfo, action, start, opts.op)
	if err == nil {
		return nil
	}

	// The instance may have been deleted, stopped or restarted on its own during the migration.
	current, loadErr := evacuateReloadInstance(opts.s, inst)
	if loadErr == nil && current == nil {
		return nil
	}

	if loadErr != nil || action == "migrate" {
		return err
	}

	running := current.IsRunning()
	if running {
		// A reboot handled by the stop hook interrupts a live migration, retry it once.
		if !current.LastUsedDate().After(inst.LastUsedDate()) {
			return err
		}

		l.Warn("Live migration failed on an instance that restarted, retrying", logger.Ctx{"err": err})
	} else {
		action = "migrate"
		l.Warn("Live migration failed on an instance that stopped, migrating it stopped", logger.Ctx{"err": err})
	}

	err = opts.migrateInstance(ctx, opts.s, current, sourceMemberInfo, targetMemberInfo, action, running || instanceShouldAutoStart(current), opts.op)
	if err == nil {
		return nil
	}

	current, loadErr = evacuateReloadInstance(opts.s, current)
	if loadErr == nil && current == nil {
		return nil
	}

	return err
}

// evacuateShutdown performs an evacuation of the local cluster member as part of the daemon shutdown sequence.
func evacuateShutdown(ctx context.Context, s *state.State, name string) error {
	run := func(op *operations.Operation) error {
		return evacuateClusterMember(ctx, s, op, name, "", evacuateStopInstance, evacuateMigrateInstance(nil))
	}

	op, err := operations.OperationCreate(s, "", operations.OperationClassTask, operationtype.ClusterMemberEvacuate, nil, nil, run, nil, nil, nil)
	if err != nil {
		return fmt.Errorf("Failed creating cluster member evacuate operation: %w", err)
	}

	err = op.Start()
	if err != nil {
		return fmt.Errorf("Failed starting cluster member evacuate operation: %w", err)
	}

	err = op.Wait(ctx)
	if err != nil {
		return fmt.Errorf("Failed to evacuate cluster member: %w", err)
	}

	return nil
}

func restoreClusterMember(d *Daemon, r *http.Request, skipInstances bool) response.Response {
	s := d.State()

	originName, err := pathVar(r, "name")
	if err != nil {
		return response.SmartError(err)
	}

	// Handle instances.
	instances := make([]instance.Instance, 0)
	localInstances := make([]instance.Instance, 0)

	if !skipInstances {
		var dbInstances []dbCluster.Instance
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			dbInstances, err = dbCluster.GetInstances(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed to get instances: %w", err)
			}

			return nil
		})
		if err != nil {
			return response.SmartError(err)
		}

		for _, dbInst := range dbInstances {
			inst, err := instance.LoadByProjectAndName(s, dbInst.Project, dbInst.Name)
			if err != nil {
				return response.SmartError(fmt.Errorf("Failed to load instance: %w", err))
			}

			if dbInst.Node == originName {
				localInstances = append(localInstances, inst)
				continue
			}

			// Only consider instances where volatile.evacuate.origin is set to the node which needs to be restored.
			val, ok := inst.LocalConfig()["volatile.evacuate.origin"]
			if !ok || val != originName {
				continue
			}

			instances = append(instances, inst)
		}
	}

	run := func(op *operations.Operation) error {
		// Setup a reverter.
		reverter := revert.New()
		defer reverter.Fail()

		// Set node status to RESTORING.
		err := evacuateClusterSetState(s, originName, db.ClusterMemberStateRestoring)
		if err != nil {
			return err
		}

		// Ensure node is put into its previous state if anything fails.
		reverter.Add(func() {
			_ = evacuateClusterSetState(s, originName, db.ClusterMemberStateEvacuated)
		})

		// Restart the networks.
		err = networkStartup(d.State, d.stateReady.Done())
		if err != nil {
			return err
		}

		// Restart the local instances and migrate back the remote ones.
		restoring := slices.Clone(instances)
		for _, inst := range localInstances {
			// Don't start instances which were stopped by the user or are already running.
			if inst.LocalConfig()["volatile.last_state.power"] == instance.PowerStateRunning && !inst.IsRunning() {
				restoring = append(restoring, inst)
			}
		}

		limit := newInstanceLimiter(max(runtime.NumCPU()/16, 1))

		// Instances that can't be restored get reported at the end, they don't keep the member out of service.
		restoreErr := instancesPerProject(restoring, func(projectInstances []instance.Instance) error {
			return restoreProjectInstances(s, r, op, originName, limit, projectInstances, localInstances)
		})

		// Set node status to CREATED.
		err = evacuateClusterSetState(s, originName, db.ClusterMemberStateCreated)
		if err != nil {
			return err
		}

		reverter.Success()

		s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterMemberRestored.Event(originName, op.Requestor(), nil))

		return restoreErr
	}

	op, err := operations.OperationCreate(s, "", operations.OperationClassTask, operationtype.ClusterMemberRestore, nil, nil, run, nil, nil, r)
	if err != nil {
		return response.InternalError(err)
	}

	return operations.OperationResponse(op)
}

// restoreProjectInstances restores the instances of a single project.
func restoreProjectInstances(s *state.State, r *http.Request, op *operations.Operation, originName string, limit *instanceLimiter, instances []instance.Instance, localInstances []instance.Instance) error {
	restore := func(inst instance.Instance) error {
		if slices.Contains(localInstances, inst) {
			return restoreStartInstance(inst, op, limit)
		}

		return restoreClusterMemberFunc(inst, op, originName, r, s, limit)
	}

	// Only the instances getting started follow the boot order.
	var ordered, unordered []instance.Instance
	for _, inst := range instances {
		action := inst.CanMigrate()
		isLive := action == "live-migrate" || action == "refresh-migrate"
		if slices.Contains(localInstances, inst) || (!isLive && inst.LocalConfig()["volatile.last_state.power"] == instance.PowerStateRunning) {
			ordered = append(ordered, inst)
		} else {
			unordered = append(unordered, inst)
		}
	}

	// Instances outside of the order don't wait for it.
	var wg sync.WaitGroup
	var unorderedErr error
	wg.Go(func() {
		unorderedErr = concurrentInstanceActions(limit, unordered, "Failed to restore instances", restore)
	})

	orderedErr := instancesInStartOrder(s.ShutdownCtx, limit, ordered, "Failed to restore instances", func(inst instance.Instance) (bool, error) {
		err := restore(inst)

		return err == nil, err
	})

	wg.Wait()

	return errors.Join(orderedErr, unorderedErr)
}

// restoreStartInstance starts an instance left on the member being restored.
func restoreStartInstance(inst instance.Instance, op *operations.Operation, limit *instanceLimiter) error {
	_ = op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Starting %q in project %q", inst.Name(), inst.Project().Name)})

	// If configured for stateful stop, try restoring its state.
	stateful := inst.CanMigrate() == "stateful-stop"

	err := restoreRetry(inst, limit, func() error { return inst.Start(stateful) })
	if err != nil {
		return fmt.Errorf("Failed to start instance %q: %w", inst.Name(), err)
	}

	return nil
}

// restoreRetry runs an instance action a few times, as storage may still be coming up after a reboot.
// The limit is released between attempts.
func restoreRetry(inst instance.Instance, limit *instanceLimiter, action func() error) error {
	attempt := 0
	for {
		attempt++

		err := action()
		if err == nil {
			return nil
		}

		// Don't retry errors that another attempt can't fix.
		if attempt >= 3 || api.StatusErrorCheck(err, http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound) {
			return err
		}

		logger.Warn("Failed restoring instance, retrying", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "attempt": attempt, "err": err})

		limit.release()
		time.Sleep(5 * time.Second)
		limit.acquire(inst.Project().Name)
	}
}

func restoreClusterMemberFunc(inst instance.Instance, op *operations.Operation, originName string, r *http.Request, s *state.State, limit *instanceLimiter) error {
	var err error
	var source incus.InstanceServer
	var sourceNode db.NodeInfo

	l := logger.AddContext(logger.Ctx{"project": inst.Project().Name, "instance": inst.Name()})

	// Check the action.
	action := inst.CanMigrate()
	live := action == "live-migrate"
	liveOrNearLive := live || action == "refresh-migrate"

	_ = op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Migrating %q in project %q from %q", inst.Name(), inst.Project().Name, inst.Location())})

	err = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		sourceNode, err = tx.GetNodeByName(ctx, inst.Location())
		if err != nil {
			return fmt.Errorf("Failed to get node %q: %w", inst.Location(), err)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed to get node: %w", err)
	}

	source, err = cluster.Connect(sourceNode.Address, s.Endpoints.NetworkCert(), s.ServerCert(), r, true)
	if err != nil {
		return fmt.Errorf("Failed to connect to source: %w", err)
	}

	// Close the event listener connections once done.
	defer source.Disconnect()

	source = source.UseProject(inst.Project().Name)

	apiInst, _, err := source.GetInstance(inst.Name())
	if err != nil {
		return fmt.Errorf("Failed to get instance %q: %w", inst.Name(), err)
	}

	// Check for broken instances.
	if apiInst.StatusCode == api.Error {
		return fmt.Errorf("Instance %q in project %q is in error state", inst.Name(), inst.Project().Name)
	}

	// Anything other than a Stopped status needs the instance to be cleanly stopped first.
	isRunning := apiInst.StatusCode != api.Stopped
	if isRunning && !liveOrNearLive {
		_ = op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Stopping %q in project %q", inst.Name(), inst.Project().Name)})

		timeout := inst.ExpandedConfig()["boot.host_shutdown_timeout"]
		val, err := strconv.Atoi(timeout)
		if err != nil {
			val = instanceShutdownDefaultTimeout
		}

		// Attempt a clean stop.
		stopOp, err := source.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "stop", Force: false, Timeout: val}, "")
		if err != nil {
			return fmt.Errorf("Failed to stop instance %q: %w", inst.Name(), err)
		}

		// Wait for the stop operation to complete or timeout.
		err = stopOp.Wait()
		if err != nil {
			l.Warn("Failed shutting down instance, forcing stop", logger.Ctx{"timeout": time.Duration(val) * time.Second, "err": err})
			instanceForcedStopWarn(s, inst, fmt.Sprintf("Didn't shut down within %s during cluster member restore", time.Duration(val)*time.Second))

			// On failure, attempt a forceful stop.
			stopOp, err = source.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "stop", Force: true}, "")
			if err != nil {
				// If this fails too, fail the whole operation.
				return fmt.Errorf("Failed to stop instance %q: %w", inst.Name(), err)
			}

			// Wait for the forceful stop to complete.
			err = stopOp.Wait()
			if err != nil && !strings.Contains(err.Error(), "The instance is already stopped") {
				return fmt.Errorf("Failed to stop instance %q: %w", inst.Name(), err)
			}
		} else {
			instanceForcedStopResolve(s, inst)
		}
	}

	req := api.InstancePost{
		Name:      inst.Name(),
		Migration: true,
		Live:      live,
		Refresh:   action == "refresh-migrate",
	}

	source = source.UseTarget(originName)

	_, err = source.GetEvents()
	if err != nil {
		return fmt.Errorf("Failed to connect to source events: %w", err)
	}

	migrationOp, err := source.MigrateInstance(inst.Name(), req)
	if err != nil {
		return fmt.Errorf("Migration API failure: %w", err)
	}

	_, err = migrationOp.AddHandler(evacuationProgressHandler(op, fmt.Sprintf("Migrating %q in project %q from %q", inst.Name(), inst.Project().Name, inst.Location())))
	if err != nil {
		return fmt.Errorf("Failed to setup migration progress handler: %w", err)
	}

	err = migrationOp.Wait()
	if err != nil {
		return fmt.Errorf("Failed to wait for migration to finish: %w", err)
	}

	// Reload the instance after migration.
	inst, err = instance.LoadByProjectAndName(s, inst.Project().Name, inst.Name())
	if err != nil {
		return fmt.Errorf("Failed to load instance: %w", err)
	}

	config := inst.LocalConfig()
	delete(config, "volatile.evacuate.origin")

	args := db.InstanceArgs{
		Architecture: inst.Architecture(),
		Config:       config,
		Description:  inst.Description(),
		Devices:      inst.LocalDevices(),
		Ephemeral:    inst.IsEphemeral(),
		Profiles:     inst.Profiles(),
		Project:      inst.Project().Name,
		ExpiryDate:   inst.ExpiryDate(),
	}

	err = restoreRetry(inst, limit, func() error { return inst.Update(args, false) })
	if err != nil {
		return fmt.Errorf("Failed to update instance %q: %w", inst.Name(), err)
	}

	// A live migrated instance is still running.
	if isRunning && liveOrNearLive {
		return nil
	}

	// Also start instances that a failed evacuation left stopped.
	if !isRunning && config["volatile.last_state.power"] != instance.PowerStateRunning {
		return nil
	}

	_ = op.ExtendMetadata(map[string]any{"evacuation_progress": fmt.Sprintf("Starting %q in project %q", inst.Name(), inst.Project().Name)})

	err = restoreRetry(inst, limit, func() error { return inst.Start(false) })
	if err != nil {
		return fmt.Errorf("Failed to start instance %q: %w", inst.Name(), err)
	}

	return nil
}

// evacuatePlacementMu serializes target selection so each placement sees the moves already decided.
var evacuatePlacementMu sync.Mutex

func evacuateClusterSelectTarget(ctx context.Context, s *state.State, inst instance.Instance) (*db.NodeInfo, *db.NodeInfo, error) {
	var sourceMemberInfo *db.NodeInfo
	var targetMemberInfo *db.NodeInfo

	evacuatePlacementMu.Lock()
	defer evacuatePlacementMu.Unlock()

	// Get candidate cluster members to move instances to.
	var candidateMembers []db.NodeInfo
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the source member info.
		srcMember, err := tx.GetNodeByName(ctx, inst.Location())
		if err != nil {
			return fmt.Errorf("Failed loading location details %q for instance %q in project %q: %w", inst.Location(), inst.Name(), inst.Project().Name, err)
		}

		sourceMemberInfo = &srcMember

		allMembers, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		// Filter candidates by the instance's cluster group and offline servers.
		group := inst.LocalConfig()["volatile.cluster.group"]
		instProject := inst.Project()
		clusterGroupsAllowed := project.GetRestrictedClusterGroups(&instProject)
		candidateMembers, err = tx.GetCandidateMembers(ctx, allMembers, []int{inst.Architecture()}, group, clusterGroupsAllowed, s.GlobalConfig.OfflineThreshold())
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// Nothing for the scriptlet to choose from, so stop the instance in place.
	if len(candidateMembers) == 0 {
		return nil, nil, api.StatusErrorf(http.StatusNotFound, "Couldn't find a cluster member for instance %q in project %q", inst.Name(), inst.Project().Name)
	}

	// Run instance placement scriptlet if enabled.
	if s.GlobalConfig.InstancesPlacementScriptlet() != "" {
		leaderAddress, err := s.Cluster.LeaderAddress()
		if err != nil {
			return nil, nil, err
		}

		// Copy request so we don't modify it when expanding the config.
		reqExpanded := apiScriptlet.InstancePlacement{
			InstancesPost: api.InstancesPost{
				Name: inst.Name(),
				Type: api.InstanceType(inst.Type().String()),
				InstancePut: api.InstancePut{
					Config:  inst.ExpandedConfig(),
					Devices: inst.ExpandedDevices().CloneNative(),
				},
			},
			Project: inst.Project().Name,
			Reason:  apiScriptlet.InstancePlacementReasonEvacuation,
		}

		reqExpanded.Architecture, err = osarch.ArchitectureName(inst.Architecture())
		if err != nil {
			return nil, nil, fmt.Errorf("Failed getting architecture for instance %q in project %q: %w", inst.Name(), inst.Project().Name, err)
		}

		for _, p := range inst.Profiles() {
			reqExpanded.Profiles = append(reqExpanded.Profiles, p.Name)
		}

		ctx, cancel := context.WithTimeout(ctx, time.Second*10)
		targetMemberInfo, err = scriptlet.InstancePlacementRun(ctx, logger.Log, s, &reqExpanded, candidateMembers, leaderAddress)
		if err != nil {
			cancel()
			return nil, nil, fmt.Errorf("Failed instance placement scriptlet for instance %q in project %q: %w", inst.Name(), inst.Project().Name, err)
		}

		cancel()
	}

	// If target member not specified yet, then find the least loaded cluster member which
	// supports the instance's architecture.
	if targetMemberInfo == nil {
		targetMemberInfo = &candidateMembers[0]
	}

	// Let later placements account for this move until it completes.
	scriptlet.InstancePlacementPendingSet(inst.Project().Name, inst.Name(), sourceMemberInfo.Name, targetMemberInfo.Name)

	return sourceMemberInfo, targetMemberInfo, nil
}

// findMembersToHeal returns the members offline for longer than the healing threshold which also fail a ping.
func findMembersToHeal(ctx context.Context, s *state.State, healingThreshold time.Duration) ([]db.NodeInfo, error) {
	var members []db.NodeInfo
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		members, err = tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	var offlineMembers []db.NodeInfo
	for _, member := range members {
		// Ignore members which have been evacuated, and those which haven't exceeded the
		// healing offline trigger threshold.
		if member.State == db.ClusterMemberStateEvacuated || !member.IsOffline(healingThreshold) {
			continue
		}

		// As an extra safety net, make sure the dead system doesn't still respond on the network.
		hostAddress, _, err := net.SplitHostPort(member.Address)
		if err == nil {
			_, err := subprocess.RunCommand("ping", "-w1", "-c1", "-n", "-q", hostAddress)
			if err == nil {
				// Server isn't fully dead, not risking auto-healing.
				continue
			}
		}

		offlineMembers = append(offlineMembers, member)
	}

	return offlineMembers, nil
}

func autoHealClusterTask(d *Daemon) (task.Func, task.Schedule) {
	f := func(ctx context.Context) {
		s := d.State()
		healingThreshold := s.GlobalConfig.ClusterHealingThreshold()
		if healingThreshold == 0 {
			return // Skip healing if it's disabled.
		}

		leader, err := s.Cluster.LeaderAddress()
		if err != nil {
			if errors.Is(err, membership.ErrNodeIsNotClustered) {
				return // Skip healing if not clustered.
			}

			logger.Error("Failed to get leader cluster member address", logger.Ctx{"err": err})
			return
		}

		if s.LocalConfig.ClusterAddress() != leader {
			return // Skip healing if not cluster leader.
		}

		offlineMembers, err := findMembersToHeal(ctx, s, healingThreshold)
		if err != nil {
			logger.Error("Failed healing cluster instances", logger.Ctx{"err": err})
			return
		}

		if len(offlineMembers) == 0 {
			return // Skip healing if there are no cluster members to evacuate.
		}

		// Announce the offline members so external tooling can power them off before the evacuation.
		healingDelay := s.GlobalConfig.ClusterHealingDelay()
		for _, member := range offlineMembers {
			logger.Warn("Cluster member detected as offline, scheduling healing", logger.Ctx{"server": member.Name, "delay": healingDelay})
			s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterMemberOffline.Event(member.Name, nil, map[string]any{"healing_delay": int64(healingDelay.Seconds())}))
		}

		if healingDelay > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(healingDelay):
			}

			// Only heal the members which are still offline after the delay.
			stillOffline, err := findMembersToHeal(ctx, s, healingThreshold)
			if err != nil {
				logger.Error("Failed healing cluster instances", logger.Ctx{"err": err})
				return
			}

			offlineMembers = slices.DeleteFunc(offlineMembers, func(member db.NodeInfo) bool {
				return !slices.ContainsFunc(stillOffline, func(m db.NodeInfo) bool { return m.Name == member.Name })
			})

			if len(offlineMembers) == 0 {
				return
			}
		}

		opRun := func(op *operations.Operation) error {
			for _, member := range offlineMembers {
				err := healClusterMember(d, op, member.Name)
				if err != nil {
					// The error comes back from the target member over the API, so errors.Is can't match it.
					if strings.Contains(err.Error(), errInstanceStorageInUse.Error()) {
						continue
					}

					logger.Error("Failed healing cluster instances", logger.Ctx{"server": member.Name, "err": err})
					return err
				}
			}

			return nil
		}

		op, err := operations.OperationCreate(s, "", operations.OperationClassTask, operationtype.ClusterHeal, nil, nil, opRun, nil, nil, nil)
		if err != nil {
			logger.Error("Failed creating cluster instances heal operation", logger.Ctx{"err": err})
			return
		}

		err = op.Start()
		if err != nil {
			logger.Error("Failed starting cluster instances heal operation", logger.Ctx{"err": err})
			return
		}

		err = op.Wait(ctx)
		if err != nil {
			logger.Error("Failed healing cluster instances", logger.Ctx{"err": err})
			return
		}
	}

	return f, task.Every(time.Minute)
}

func healClusterMember(d *Daemon, op *operations.Operation, name string) error {
	s := d.State()

	logger.Info("Starting cluster healing", logger.Ctx{"server": name})
	defer logger.Info("Completed cluster healing", logger.Ctx{"server": name})

	migrateFunc := func(ctx context.Context, s *state.State, inst instance.Instance, sourceMemberInfo *db.NodeInfo, targetMemberInfo *db.NodeInfo, action string, startInstance bool, op *operations.Operation) error {
		// This returns an error if the instance's storage pool is local.
		// Since we only care about remote backed instances, this can be ignored and return nil instead.
		poolName, err := inst.StoragePool()
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				return nil // We only care about remote backed instances.
			}

			return err
		}

		pool, err := storagePools.LoadByName(s, poolName)
		if err != nil {
			return err
		}

		// Ignore anything using a local storage pool.
		if !pool.Driver().Info().Remote {
			return nil
		}

		// Ignore instances with additional disks on local storage, which can't be recovered either.
		for _, dev := range inst.ExpandedDevices() {
			if dev["type"] != "disk" || dev["path"] == "/" || dev["pool"] == "" {
				continue
			}

			diskPool, err := storagePools.LoadByName(s, dev["pool"])
			if err != nil {
				return err
			}

			if !diskPool.Driver().Info().Remote {
				return nil
			}
		}

		// Migrate the instance.
		req := api.InstancePost{
			Migration: true,
		}

		dest, err := cluster.Connect(targetMemberInfo.Address, s.Endpoints.NetworkCert(), s.ServerCert(), nil, true)
		if err != nil {
			return err
		}

		dest = dest.UseProject(inst.Project().Name)
		dest = dest.UseTarget(targetMemberInfo.Name)

		migrateOp, err := dest.MigrateInstance(inst.Name(), req)
		if err != nil {
			return err
		}

		err = migrateOp.Wait()
		if err != nil {
			return err
		}

		if !startInstance {
			return nil
		}

		// Start it back up on target, retrying while the dead member's storage locks expire.
		startCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()

		for {
			startOp, err := dest.UpdateInstanceState(inst.Name(), api.InstanceStatePut{Action: "start"}, "")
			if err == nil {
				err = startOp.Wait()
				if err == nil {
					return nil
				}
			}

			logger.Warn("Failed starting healed instance, retrying", logger.Ctx{"instance": inst.Name(), "err": err})

			select {
			case <-startCtx.Done():
				return err
			case <-time.After(10 * time.Second):
			}
		}
	}

	// The member may have died in the middle of its own evacuation or restore.
	err := evacuateReconcileState(s, name)
	if err != nil {
		logger.Error("Failed to heal cluster member", logger.Ctx{"server": name, "err": err})
		return err
	}

	// Attempt up to 5 evacuations.
	for range 5 {
		err = evacuateClusterMember(context.Background(), s, op, name, "heal", nil, migrateFunc)
		if err == nil {
			s.Events.SendLifecycle(api.ProjectDefaultName, lifecycle.ClusterMemberHealed.Event(name, op.Requestor(), nil))

			return nil
		}

		// Retry on a later healing run once the member's storage locks are released.
		// The error comes back from the target member over the API, so errors.Is can't match it.
		if strings.Contains(err.Error(), errInstanceStorageInUse.Error()) {
			logger.Warn("Some instances couldn't be healed as their storage is still in use, retrying on the next run", logger.Ctx{"server": name, "err": err})
			return err
		}
	}

	logger.Error("Failed to heal cluster member", logger.Ctx{"server": name, "err": err})
	return err
}
