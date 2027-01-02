package drivers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/flosch/pongo2/v6"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/kballard/go-shellquote"
	"github.com/klauspost/pgzip"
	"github.com/mdlayher/vsock"
	"github.com/pkg/sftp"
	"go.yaml.in/yaml/v4"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	incus "github.com/lxc/incus/v7/client"
	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/instancewriter"
	"github.com/lxc/incus/v7/internal/jmap"
	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/migration"
	"github.com/lxc/incus/v7/internal/ports"
	"github.com/lxc/incus/v7/internal/server/apparmor"
	"github.com/lxc/incus/v7/internal/server/cgroup"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/device"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/device/nictype"
	pcidev "github.com/lxc/incus/v7/internal/server/device/pci"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/cfg"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/edk2"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/qemudefault"
	"github.com/lxc/incus/v7/internal/server/instance/drivers/qmp"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/instance/operationlock"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/locking"
	"github.com/lxc/incus/v7/internal/server/metrics"
	localMigration "github.com/lxc/incus/v7/internal/server/migration"
	"github.com/lxc/incus/v7/internal/server/mirror"
	"github.com/lxc/incus/v7/internal/server/network"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/scriptlet"
	scriptletLoad "github.com/lxc/incus/v7/internal/server/scriptlet/load"
	"github.com/lxc/incus/v7/internal/server/selinux"
	"github.com/lxc/incus/v7/internal/server/state"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	storageDrivers "github.com/lxc/incus/v7/internal/server/storage/drivers"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	localvsock "github.com/lxc/incus/v7/internal/server/vsock"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	agentAPI "github.com/lxc/incus/v7/shared/api/agent"
	"github.com/lxc/incus/v7/shared/archive"
	"github.com/lxc/incus/v7/shared/ioprogress"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/osinfo"
	"github.com/lxc/incus/v7/shared/resources"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/subprocess"
	localtls "github.com/lxc/incus/v7/shared/tls"
	"github.com/lxc/incus/v7/shared/uefi"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
)

// incus-agent files
//
//go:embed agent-loader/*
var incusAgentLoader embed.FS

// qemuSerialChardevName is used to communicate state with QEMU via QMP.
const qemuSerialChardevName = "qemu_serial-chardev"

// qemuDeviceIDPrefix used as part of the name given QEMU devices generated from user added devices.
const qemuDeviceIDPrefix = "dev-incus_"

// qemuNetDevIDPrefix used as part of the name given QEMU netdevs generated from user added devices.
const qemuNetDevIDPrefix = "incus_"

// qemuBlockDevIDPrefix used as part of the name given QEMU blockdevs generated from user added devices.
const qemuBlockDevIDPrefix = "incus_"

// qemuDiskMaxWriteZeroes caps guest write-zeroes requests so the I/O limits get to pace them.
const qemuDiskMaxWriteZeroes = 64 * 1024 * 1024

// qemuAgentMaxResponseSize bounds the replies read from the agent, which the guest controls.
const qemuAgentMaxResponseSize = 16 * 1024 * 1024

// qemuBitmapMaxPerDisk is the maximum number of dirty bitmaps on a disk, QEMU keeps each of them in host memory.
const qemuBitmapMaxPerDisk = 16

// qemuBitmapMinGranularity is the smallest dirty bitmap granularity in bytes, also the smallest QEMU picks by default.
const qemuBitmapMinGranularity = 4096

// qemuMetadataImageClusterSize is the qcow2 cluster size of the metadata images, qemu-img's default.
const qemuMetadataImageClusterSize = 65536

// qemuMetadataImageMinMaxSize is the smallest size limit applied to a metadata image.
const qemuMetadataImageMinMaxSize = 8 * 1024 * 1024

// qemuMountTagMaxLength defines the maximum number of characters allowed for the mount tag added to the QEMU configuration.
const qemuMountTagMaxLength = 30

// qemuMountTag9pMaxLength defines the maximum number of characters allowed for the mount tag added to the QEMU configuration when using 9p.
const qemuMountTag9pMaxLength = 25

// qemuMountTagPrefix is the prefix used for QEMU mount tags for directory shares.
const qemuMountTagPrefix = "incus_"

// qemuAgentCertMaxSize is the maximum size of an agent certificate or key file.
const qemuAgentCertMaxSize = 64 * 1024

// qemuSparseUSBPorts is the amount of sparse USB ports for VMs.
// 4 are reserved, and the other 4 can be used for any USB device.
const qemuSparseUSBPorts = 8

var errQemuAgentOffline = errors.New("VM agent isn't currently running")

// errQemuPIDMismatch is returned when the recorded PID no longer belongs to this instance's QEMU.
var errQemuPIDMismatch = errors.New("PID doesn't match the running process")

// errQemuCPURemovalPending is returned while the guest still holds a vCPU whose removal was requested.
var errQemuCPURemovalPending = errors.New("A vCPU removal is still pending")

// monitorGoneErrors are the errors caused by QEMU having gone away, as happens during a restart.
var monitorGoneErrors = []error{qmp.ErrMonitorDisconnect, unix.ECONNREFUSED, fs.ErrNotExist, errQemuPIDMismatch}

// isMonitorGoneError returns true when the error is one of monitorGoneErrors.
func isMonitorGoneError(err error) bool {
	for _, target := range monitorGoneErrors {
		if errors.Is(err, target) {
			return true
		}
	}

	return false
}

// qemuStopHook is a running stop hook, done is closed once err is set.
type qemuStopHook struct {
	done chan struct{}
	err  error
}

// qemuStopHooks tracks instances with a stop hook in progress.
var (
	qemuStopHooks   = map[string]*qemuStopHook{}
	qemuStopHooksMu sync.Mutex
)

// qemuLiveMigration is a live migration send, abortable until handedOver is closed, done is closed after its cleanup.
type qemuLiveMigration struct {
	cancel     context.CancelCauseFunc
	handedOver chan struct{}
	done       chan struct{}
}

// qemuOverlayLimit tracks the size limit of a temporary overlay.
type qemuOverlayLimit struct {
	mu      sync.Mutex
	reached func()
	paused  bool
	removed bool
}

// qemuOverlayLimits tracks the temporary overlays with a size limit, by instance and file node.
var (
	qemuOverlayLimits   = map[string]map[string]*qemuOverlayLimit{}
	qemuOverlayLimitsMu sync.Mutex
)

// qemuMigrationTargetError is a failure reported by the migration target itself.
type qemuMigrationTargetError struct {
	message string
}

// Error returns the failure reported by the target.
func (e qemuMigrationTargetError) Error() string {
	return fmt.Sprintf("Error from migration control target: %s", e.message)
}

// qemuMigrationIncoming describes a guest that a live migration is still receiving.
type qemuMigrationIncoming struct {
	Project  string            `json:"project"`
	Name     string            `json:"name"`
	Created  bool              `json:"created"`
	Volatile map[string]string `json:"volatile,omitempty"`
}

// qemuLiveHandOver tracks the hand-over of a live migration to its target.
type qemuLiveHandOver struct {
	committed  bool            // Set once the guest may run on the target.
	keepPaused bool            // Whether to wait for the target's result with the guest paused.
	asked      <-chan struct{} // Closed once the target asks to run the guest, nil when it doesn't ask.
	grant      func() error    // Lets the target run the guest.
	result     <-chan error    // Receives what the target made of the migration.
}

// qemuLiveMigrations tracks instances with a live migration send in progress.
var (
	qemuLiveMigrations   = map[string]*qemuLiveMigration{}
	qemuLiveMigrationsMu sync.Mutex
)

type monitorHook func(m *qmp.Monitor) error

// qemuLoad creates a Qemu instance from the supplied InstanceArgs.
func qemuLoad(s *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, error) {
	// Create the instance struct.
	d := qemuInstantiate(s, args, nil, p)

	// Expand config and devices.
	err := d.expandConfig()
	if err != nil {
		return nil, err
	}

	return d, nil
}

// qemuInstantiate creates a Qemu struct without expanding config. The expandedDevices argument is
// used during device config validation when the devices have already been expanded and we do not
// have access to the profiles used to do it. This can be safely passed as nil if not required.
func qemuInstantiate(s *state.State, args db.InstanceArgs, expandedDevices deviceConfig.Devices, p api.Project) *qemu {
	d := &qemu{
		common: common{
			state: s,

			architecture: args.Architecture,
			creationDate: args.CreationDate,
			dbType:       args.Type,
			description:  args.Description,
			ephemeral:    args.Ephemeral,
			expiryDate:   args.ExpiryDate,
			id:           args.ID,
			lastUsedDate: args.LastUsedDate,
			localConfig:  args.Config,
			localDevices: args.Devices,
			logger:       logger.AddContext(logger.Ctx{"instanceType": args.Type, "instance": args.Name, "project": args.Project}),
			name:         args.Name,
			node:         args.Node,
			profiles:     args.Profiles,
			project:      p,
			isSnapshot:   args.Snapshot,
			stateful:     args.Stateful,
		},
	}

	// Get the architecture name.
	archName, err := osarch.ArchitectureName(d.architecture)
	if err == nil {
		d.architectureName = archName
	}

	// Cleanup the zero values.
	if d.expiryDate.Unix() <= 0 {
		d.expiryDate = time.Time{}
	}

	if d.creationDate.IsZero() {
		d.creationDate = time.Time{}
	}

	if d.lastUsedDate.IsZero() {
		d.lastUsedDate = time.Time{}
	}

	// This is passed during expanded config validation.
	if expandedDevices != nil {
		d.expandedDevices = expandedDevices
	}

	return d
}

// qemuCreate creates a new storage volume record and returns an initialized Instance.
// Returns a revert fail function that can be used to undo this function if a subsequent step fails.
func qemuCreate(s *state.State, args db.InstanceArgs, p api.Project, partialDeviceValidation bool, op *operations.Operation) (instance.Instance, revert.Hook, error) {
	reverter := revert.New()
	defer reverter.Fail()

	// Create the instance struct.
	d := &qemu{
		common: common{
			state: s,
			op:    op,

			architecture: args.Architecture,
			creationDate: args.CreationDate,
			dbType:       args.Type,
			description:  args.Description,
			ephemeral:    args.Ephemeral,
			expiryDate:   args.ExpiryDate,
			id:           args.ID,
			lastUsedDate: args.LastUsedDate,
			localConfig:  args.Config,
			localDevices: args.Devices,
			logger:       logger.AddContext(logger.Ctx{"instanceType": args.Type, "instance": args.Name, "project": args.Project}),
			name:         args.Name,
			node:         args.Node,
			profiles:     args.Profiles,
			project:      p,
			isSnapshot:   args.Snapshot,
			stateful:     args.Stateful,
		},
	}

	// Get the architecture name.
	archName, err := osarch.ArchitectureName(d.architecture)
	if err == nil {
		d.architectureName = archName
	}

	// Cleanup the zero values.
	if d.expiryDate.Unix() <= 0 {
		d.expiryDate = time.Time{}
	}

	if d.creationDate.IsZero() {
		d.creationDate = time.Time{}
	}

	if d.lastUsedDate.IsZero() {
		d.lastUsedDate = time.Time{}
	}

	if args.Snapshot {
		d.logger.Info("Creating instance snapshot", logger.Ctx{"ephemeral": d.ephemeral})
	} else {
		d.logger.Info("Creating instance", logger.Ctx{"ephemeral": d.ephemeral})
	}

	// Load the config.
	err = d.init()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to expand config: %w", err)
	}

	// When not a snapshot, perform full validation.
	if !args.Snapshot {
		// Validate expanded config (allows mixed instance types for profiles).
		err = instance.ValidConfig(s.OS, d.expandedConfig, true, instancetype.Any)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid config: %w", err)
		}

		err = instance.ValidDevices(s, d.project, d.Type(), d.localDevices, d.expandedDevices)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid devices: %w", err)
		}
	}

	// Retrieve the instance's storage pool.
	_, rootDiskDevice, err := d.getRootDiskDevice()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed getting root disk: %w", err)
	}

	if rootDiskDevice["pool"] == "" {
		return nil, nil, errors.New("The instance's root device is missing the pool property")
	}

	// Initialize the storage pool.
	d.storagePool, err = storagePools.LoadByName(d.state, rootDiskDevice["pool"])
	if err != nil {
		return nil, nil, fmt.Errorf("Failed loading storage pool: %w", err)
	}

	volType, err := storagePools.InstanceTypeToVolumeType(d.Type())
	if err != nil {
		return nil, nil, err
	}

	storagePoolSupported := slices.Contains(d.storagePool.Driver().Info().VolumeTypes, volType)

	if !storagePoolSupported {
		return nil, nil, errors.New("Storage pool does not support instance type")
	}

	if !d.IsSnapshot() {
		// Add devices to instance.
		cleanup, err := d.devicesAdd(d, false, partialDeviceValidation)
		if err != nil {
			return nil, nil, err
		}

		reverter.Add(cleanup)
	}

	if d.isSnapshot {
		d.logger.Info("Created instance snapshot", logger.Ctx{"ephemeral": d.ephemeral})
	} else {
		d.logger.Info("Created instance", logger.Ctx{"ephemeral": d.ephemeral})
	}

	if d.isSnapshot {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotCreated.Event(d, nil))
	} else {
		err = d.state.Authorizer.AddInstance(d.state.ShutdownCtx, d.project.Name, d.Name())
		if err != nil {
			logger.Error("Failed to add instance to authorizer", logger.Ctx{"name": d.Name(), "project": d.project.Name, "error": err})
		}

		reverter.Add(func() { _ = d.state.Authorizer.DeleteInstance(d.state.ShutdownCtx, d.project.Name, d.Name()) })

		// Add the security tags to the authorizer.
		tags := util.SplitNTrimSpace(d.expandedConfig["security.tags"], ",", -1, true)
		if len(tags) > 0 {
			err = d.state.Authorizer.SetInstanceSecurityTags(d.state.ShutdownCtx, d.project.Name, d.Name(), tags)
			if err != nil {
				logger.Error("Failed to add instance security tags to authorizer", logger.Ctx{"name": d.Name(), "project": d.project.Name, "error": err})
			}
		}

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceCreated.Event(d, map[string]any{
			"type":         api.InstanceTypeVM,
			"storage-pool": d.storagePool.Name(),
			"location":     d.Location(),
		}))
	}

	cleanup := reverter.Clone().Fail
	reverter.Success()

	return d, cleanup, err
}

// qemu is the QEMU virtual machine driver.
type qemu struct {
	common

	// Cached handles.
	// Do not use these variables directly, instead use their associated get functions so they
	// will be initialized on demand.
	architectureName string

	// Stateful migration streams.
	migrationReceiveStateful   map[string]io.ReadWriteCloser
	migrationReceiveStateExtra []io.ReadWriteCloser
	migrationReceiveDiskConns  []io.ReadWriteCloser
	migrationDirtyBitmaps      bool

	// Cancelled if the migration source fails partway through.
	migrationReceiveCtx context.Context

	// Asks the migration source before running the guest.
	migrationReceiveHandOver func() error

	// Whether the migration being received creates the instance.
	migrationReceiveCreated bool

	// The volatile config of the source of a cluster move.
	migrationReceiveVolatile map[string]string

	// Indicate whether the root disk will be live-migrated.
	migrationRootDisk bool
	disksToMigrate    []localMigration.DependentVolumeArgs

	// Indicates whether this is an inner-cluster or cross-cluster move.
	migrationClusterMove bool

	// Indicates that the source still has the config volume mounted.
	migrationSharedConfig bool

	// Keep a reference to the console socket when switching backends, so we can properly cleanup when switching back to a ring buffer.
	consoleSocket     *net.UnixListener
	consoleSocketFile *os.File

	// Keep a record of QEMU configuration.
	cmdArgs []string
	conf    []cfg.Section
}

// qmpConnect connects to the QMP monitor.
func (d *qemu) qmpConnect() (*qmp.Monitor, error) {
	return qmp.Connect(d.monitorPath(), qemuSerialChardevName, d.getMonitorEventHandler(), d.QMPLogFilePath(), qemuDetachDisk(d.state, d.id))
}

// getAgentClient returns the current agent client handle.
// Callers should check that the instance is running (and therefore mounted) before calling this function,
// otherwise the qmp.Connect call will fail to use the monitor socket file.
func (d *qemu) getAgentClient() (*http.Client, error) {
	return d.agentClient(true)
}

// agentClient returns a client for the agent, checkStarted skips VMs whose agent hasn't reported in yet.
func (d *qemu) agentClient(checkStarted bool) (*http.Client, error) {
	// Check that the VM is in a state where the agent may be reachable.
	status := d.statusCode()
	if !d.isRunningStatusCode(status) || status == api.Frozen {
		return nil, errQemuAgentOffline
	}

	// Only Linux and Windows support VirtIO vsock.
	if slices.Contains([]osinfo.OSType{osinfo.FreeBSD, osinfo.MacOS, osinfo.NetBSD}, d.GuestOS()) {
		// Get known network details.
		networks, err := d.getNetworkState()
		if err != nil {
			return nil, errQemuAgentOffline
		}

		// The connection uses mutual authentication, so use the server's key & cert for client.
		agentCert, _, clientCert, clientKey, err := d.generateAgentCert()
		if err != nil {
			return nil, err
		}

		// Get the TLS configuration.
		tlsConfig, err := localtls.GetTLSConfigMem(clientCert, clientKey, "", agentCert, false)
		if err != nil {
			return nil, err
		}

		// Setup an HTTPS client.
		client := &http.Client{}
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			// Replicate the headers.
			req.Header = via[len(via)-1].Header

			return nil
		}

		for _, netInterface := range networks {
			for _, address := range netInterface.Addresses {
				if address.Scope != "global" {
					continue
				}

				networkAddress := net.JoinHostPort(address.Address, strconv.Itoa(ports.HTTPSDefaultPort))

				client.Transport = &http.Transport{
					TLSClientConfig: tlsConfig,
					DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
						return net.DialTimeout("tcp", networkAddress, 100*time.Millisecond)
					},
					DisableKeepAlives:     true,
					ExpectContinueTimeout: time.Second * 3,
					ResponseHeaderTimeout: time.Second * 3600,
					TLSHandshakeTimeout:   time.Second * 3,
				}

				// The guest answers the probe, don't let it hold the caller or the connection.
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://agent/", nil)
				if err != nil {
					cancel()
					return nil, err
				}

				resp, err := client.Do(req)
				cancel()
				if err == nil {
					_ = resp.Body.Close()

					return client, nil
				}
			}
		}

		return nil, errQemuAgentOffline
	}

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, err
	}

	if checkStarted && (!monitor.AgenStarted() || monitor.GetInstanceState() != nil) {
		return nil, errQemuAgentOffline
	}

	// The connection uses mutual authentication, so use the server's key & cert for client.
	agentCert, _, clientCert, clientKey, err := d.generateAgentCert()
	if err != nil {
		return nil, err
	}

	// Existing vsock ID from volatile.
	vsockID, err := d.getVsockID()
	if err != nil {
		return nil, err
	}

	agent, err := localvsock.HTTPClient(vsockID, ports.HTTPSDefaultPort, clientCert, clientKey, agentCert)
	if err != nil {
		return nil, err
	}

	return agent, nil
}

func (d *qemu) getMonitorEventHandler() func(event string, data map[string]any) {
	// Create local variables from instance properties we need so as not to keep references to instance around
	// after we have returned the callback function.
	instProject := d.Project()
	instanceName := d.Name()
	s := d.state

	return func(event string, data map[string]any) {
		if event == qmp.EventBlockWriteThreshold {
			fileNode, ok := data["node-name"].(string)
			if ok {
				overlayLimitReached(project.Instance(instProject.Name, instanceName), fileNode)
			}

			return
		}

		if event == qmp.EventDeviceDeleted {
			devID, ok := data["device"].(string)
			if !ok || (!strings.HasPrefix(devID, "cpu") && !strings.HasPrefix(devID, qemuDeviceIDPrefix)) {
				return // Only vCPU and instance device removals are tracked.
			}
		} else if !slices.Contains([]string{qmp.EventVMShutdown, qmp.EventVMReset, qmp.EventAgentStarted, qmp.EventAgentStopped, qmp.EventAgentTemplated, qmp.EventRTCChange}, event) {
			return // Don't bother loading the instance from DB if we aren't going to handle the event.
		}

		var err error
		var d *qemu // Redefine d as local variable inside callback to avoid keeping references around.

		inst := instanceRefGet(instProject.Name, instanceName)
		if inst == nil {
			inst, err = instance.LoadByProjectAndName(s, instProject.Name, instanceName)
			if err != nil {
				l := logger.AddContext(logger.Ctx{"project": instProject.Name, "instance": instanceName})
				// If DB not available, try loading from backup file.
				l.Warn("Failed loading instance from database to handle monitor event, trying backup file", logger.Ctx{"err": err})

				instancePath := filepath.Join(internalUtil.VarPath("virtual-machines"), project.Instance(instProject.Name, instanceName))
				inst, err = instance.LoadFromBackup(s, instProject.Name, instancePath, false)
				if err != nil {
					l.Error("Failed loading instance to handle monitor event", logger.Ctx{"err": err})
					return
				}
			}
		}

		d, ok := inst.(*qemu)
		if !ok {
			return
		}

		switch event {
		case qmp.EventDeviceDeleted:
			// The guest may release a vCPU or a device long after its removal was requested.
			monitor, err := d.qmpConnect()
			if err != nil {
				break
			}

			devID, ok := data["device"].(string)
			if ok && strings.HasPrefix(devID, qemuDeviceIDPrefix) {
				err = d.saveDeviceAddresses(monitor)
				if err != nil {
					d.logger.Warn("Failed recording device addresses", logger.Ctx{"err": err})
				}

				break
			}

			err = d.saveCPUCount(monitor)
			if err != nil && !errors.Is(err, errQemuCPURemovalPending) {
				d.logger.Warn("Failed recording vCPUs", logger.Ctx{"err": err})
			}

		case qmp.EventAgentStarted:
			d.logger.Debug("Instance agent started")

			volatileSet := make(map[string]string)
			localConfig := d.LocalConfig()
			if localConfig["volatile.last_state.agent"] != instance.AgentStateStarted {
				volatileSet["volatile.last_state.agent"] = instance.AgentStateStarted
			}

			// At that point, we consider that the agent has applied the template if it was provided. This
			// is ignored if the agent has already been started and not rebooted since.
			if util.IsFalseOrEmpty(localConfig["volatile.last_state.agent.once"]) {
				volatileSet["volatile.last_state.agent.once"] = "true"
				if localConfig["volatile.apply_template"] != "" {
					// Record that the instance devices got modified and a full reset will be needed to get a
					// consistent state.
					volatileSet["volatile.apply_template"] = ""
					volatileSet["volatile.vm.needs_reset"] = "true"
				}
			}

			if len(volatileSet) > 0 {
				err = d.VolatileSet(volatileSet)
				if err != nil {
					d.logger.Error("Failed recording last agent state", logger.Ctx{"err": err})
				}
			}

			err := d.advertiseVsockAddress()
			if err != nil {
				d.logger.Warn("Failed to advertise vsock address to instance agent", logger.Ctx{"err": err})
			}

			s.Events.SendLifecycle(instProject.Name, lifecycle.InstanceAgentStarted.Event(d, nil))

		case qmp.EventAgentTemplated:
			d.logger.Debug("Instance agent applied templates")

			// Record it now and force a full restart so the coming reboot regenerates the config drive.
			if d.LocalConfig()["volatile.apply_template"] != "" {
				err = d.VolatileSet(map[string]string{
					"volatile.apply_template": "",
					"volatile.vm.needs_reset": "true",
				})
				if err != nil {
					d.logger.Error("Failed recording template application", logger.Ctx{"err": err})
				}
			}

		case qmp.EventAgentStopped:
			d.logger.Debug("Instance agent stopped")

			err = d.VolatileSet(map[string]string{"volatile.last_state.agent": instance.AgentStateStopped})
			if err != nil {
				d.logger.Error("Failed recording last agent state", logger.Ctx{"err": err})
			}

			s.Events.SendLifecycle(instProject.Name, lifecycle.InstanceAgentStopped.Event(d, nil))

		case qmp.EventVMReset:
			monitor, err := d.qmpConnect()
			if err == nil {
				if monitor.HandleReset() {
					// This RESET corresponds to a deliberate system_reset we triggered
					// (e.g. the boot-config rebuild during startup), so let QEMU handle
					// it internally rather than tearing the VM down.
					break
				}

				if !d.needsFullRestart() {
					// If a quick restart is possible, let QEMU handle it.
					d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRestarted.Event(d, nil))

					break
				}
			}

			fallthrough
		case qmp.EventVMShutdown:
			var reason string

			target := "stop"
			entry, ok := data["reason"]
			if ok {
				entryStr, ok := entry.(string)
				if ok {
					reason = entryStr
				}
			}

			if reason == "guest-reset" {
				target = "reboot"
			}

			if reason == qmp.EventVMShutdownReasonDisconnect {
				d.logger.Warn("Instance stopped", logger.Ctx{"target": target, "reason": data["reason"]})
			} else {
				d.logger.Debug("Instance stopped", logger.Ctx{"target": target, "reason": data["reason"]})
			}

			err = d.onStop(target, reason)
			if err != nil {
				d.logger.Error("Failed to cleanly stop instance", logger.Ctx{"err": err})
				return
			}

		case qmp.EventRTCChange:
			val, ok := data["offset"].(float64)
			if !ok {
				d.logger.Debug("No offset in data", logger.Ctx{"data": data})
				return
			}

			err = d.onRTCChange(int(val))
			if err != nil {
				d.logger.Error("Failed to apply rtc change", logger.Ctx{"offset": val, "err": err})
			}
		}
	}
}

// mount the instance's config volume if needed.
func (d *qemu) mount() (*storagePools.MountInfo, error) {
	var pool storagePools.Pool
	pool, err := d.getStoragePool()
	if err != nil {
		return nil, err
	}

	if d.IsSnapshot() {
		mountInfo, err := pool.MountInstanceSnapshot(d, nil)
		if err != nil {
			return nil, err
		}

		return mountInfo, nil
	}

	// Nothing may be written to the volume until the source hands it over.
	if d.migrationSharedConfig {
		return pool.MountInstanceReadOnly(d, nil)
	}

	mountInfo, err := pool.MountInstance(d, nil)
	if err != nil {
		return nil, err
	}

	return mountInfo, nil
}

// migrationTakeOverConfig makes the config volume writable once the source has handed it over.
func (d *qemu) migrationTakeOverConfig() error {
	d.migrationSharedConfig = false

	err := linux.SetMountReadOnly(d.Path(), false)
	if err != nil {
		return fmt.Errorf("Failed making config volume writable: %w", err)
	}

	// Write what was held back during the migration.
	err = mirror.Resume(d.RunPath())
	if err != nil {
		return fmt.Errorf("Failed saving local instance state: %w", err)
	}

	err = d.UpdateBackupFile()
	if err != nil {
		return fmt.Errorf("Failed updating backup file: %w", err)
	}

	return nil
}

// unmount the instance's config volume if needed.
func (d *qemu) unmount() error {
	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	if d.IsSnapshot() {
		return pool.UnmountInstanceSnapshot(d, nil)
	}

	return pool.UnmountInstance(d, nil)
}

// generateAgentCert creates the necessary server key and certificate if needed.
func (d *qemu) generateAgentCert() (string, string, string, string, error) {
	agentCertFile := filepath.Join(d.Path(), "agent.crt")
	agentKeyFile := filepath.Join(d.Path(), "agent.key")
	clientCertFile := filepath.Join(d.Path(), "agent-client.crt")
	clientKeyFile := filepath.Join(d.Path(), "agent-client.key")

	// Create server certificate.
	err := localtls.FindOrGenCert(agentCertFile, agentKeyFile, false, false)
	if err != nil {
		return "", "", "", "", err
	}

	// Create client certificate.
	err = localtls.FindOrGenCert(clientCertFile, clientKeyFile, true, false)
	if err != nil {
		return "", "", "", "", err
	}

	// Read all the files
	agentCert, err := readAgentCertFile(agentCertFile)
	if err != nil {
		return "", "", "", "", err
	}

	agentKey, err := readAgentCertFile(agentKeyFile)
	if err != nil {
		return "", "", "", "", err
	}

	clientCert, err := readAgentCertFile(clientCertFile)
	if err != nil {
		return "", "", "", "", err
	}

	clientKey, err := readAgentCertFile(clientKeyFile)
	if err != nil {
		return "", "", "", "", err
	}

	// Existing files may have come with an image or backup.
	err = validateAgentClientKey(clientKey)
	if err != nil {
		return "", "", "", "", err
	}

	return string(agentCert), string(agentKey), string(clientCert), string(clientKey), nil
}

// readAgentCertFile reads an agent certificate or key file, refusing oversized ones.
func readAgentCertFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	content, err := io.ReadAll(localUtil.MaxBytesReader(f, qemuAgentCertMaxSize))
	if err != nil {
		return nil, fmt.Errorf("Failed reading %q: %w", path, err)
	}

	return content, nil
}

// validateAgentClientKey only accepts the kind of key we generate (EC) as loading others can be very expensive.
func validateAgentClientKey(key []byte) error {
	block, _ := pem.Decode(key)
	if block == nil || block.Type != "EC PRIVATE KEY" {
		return errors.New("Agent client key isn't an EC private key")
	}

	_, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("Invalid agent client key: %w", err)
	}

	return nil
}

// Freeze freezes the instance.
func (d *qemu) Freeze() error {
	// Connect to the monitor.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	// Send the stop command.
	err = monitor.Pause()
	if err != nil {
		return err
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstancePaused.Event(d, nil))
	return nil
}

// configDriveMountPath returns the path for the config drive bind mount.
func (d *qemu) configDriveMountPath() string {
	return filepath.Join(d.DevicesPath(), "config.mount")
}

// configDriveMountPathClear attempts to unmount the config drive bind mount and remove the directory.
func (d *qemu) configDriveMountPathClear() error {
	return device.DiskMountClear(d.configDriveMountPath())
}

// pidWait waits for the QEMU process to exit. Does this in a way that doesn't require the process to be a
// parent of the QEMU process (in order to allow for the daemon to be restarted after the VM was started).
// Returns true if process stopped, false if timeout was exceeded.
func (d *qemu) pidWait(timeout time.Duration) bool {
	waitUntil := time.Now().Add(timeout)
	for {
		pid, _ := d.pid()
		if pid <= 0 {
			// Don't trust a missing or stale pid file, look for the process itself.
			pid = d.findQemuPID()
		}

		if pid <= 0 {
			break
		}

		if time.Now().After(waitUntil) {
			return false
		}

		time.Sleep(time.Millisecond * time.Duration(250))
	}

	return true
}

// onStop is run when the instance stops.
func (d *qemu) onStop(target string, reason string) error {
	// Only run one stop hook at a time, a duplicate would race the cleanup and restart.
	hookKey := project.Instance(d.Project().Name, d.Name())

	qemuStopHooksMu.Lock()
	hook, running := qemuStopHooks[hookKey]
	if !running {
		hook = &qemuStopHook{done: make(chan struct{})}
		qemuStopHooks[hookKey] = hook
	}

	qemuStopHooksMu.Unlock()

	if running {
		// Wait for the running hook so a forced stop reports its outcome rather than a success.
		d.logger.Warn("Waiting for running stop hook", logger.Ctx{"target": target, "reason": reason})
		<-hook.done
		return hook.err
	}

	hook.err = d.runStopHook(target, reason)

	qemuStopHooksMu.Lock()
	delete(qemuStopHooks, hookKey)
	qemuStopHooksMu.Unlock()

	close(hook.done)

	return hook.err
}

// waitStopHook waits for a stop hook in progress on the instance, if any.
func (d *qemu) waitStopHook() {
	qemuStopHooksMu.Lock()
	hook, running := qemuStopHooks[project.Instance(d.Project().Name, d.Name())]
	qemuStopHooksMu.Unlock()

	if running {
		<-hook.done
	}
}

// liveMigrationTrack registers a live migration send so a stopping guest can abort it.
func (d *qemu) liveMigrationTrack(cancel context.CancelCauseFunc) *qemuLiveMigration {
	m := &qemuLiveMigration{cancel: cancel, handedOver: make(chan struct{}), done: make(chan struct{})}

	qemuLiveMigrationsMu.Lock()
	qemuLiveMigrations[project.Instance(d.Project().Name, d.Name())] = m
	qemuLiveMigrationsMu.Unlock()

	return m
}

// liveMigrationHandedOver marks the live migration send as no longer abortable.
func (d *qemu) liveMigrationHandedOver() {
	qemuLiveMigrationsMu.Lock()
	defer qemuLiveMigrationsMu.Unlock()

	m, ok := qemuLiveMigrations[project.Instance(d.Project().Name, d.Name())]
	if ok {
		close(m.handedOver)
	}
}

// liveMigrationDone unregisters the live migration send once its cleanup is complete.
func (d *qemu) liveMigrationDone(m *qemuLiveMigration) {
	qemuLiveMigrationsMu.Lock()
	delete(qemuLiveMigrations, project.Instance(d.Project().Name, d.Name()))
	qemuLiveMigrationsMu.Unlock()

	close(m.done)
}

// liveMigrationFail cancels a live migration send still owning the guest state, without waiting for its cleanup.
func (d *qemu) liveMigrationFail(cause error) {
	qemuLiveMigrationsMu.Lock()
	m, ok := qemuLiveMigrations[project.Instance(d.Project().Name, d.Name())]
	qemuLiveMigrationsMu.Unlock()

	if !ok {
		return
	}

	select {
	case <-m.handedOver:
	default:
		m.cancel(cause)
	}
}

// overlayLimitSet limits the size of a temporary overlay.
// onLimit runs once the overlay reaches limit, the guest is then paused should it reach hardLimit before it is gone.
func (d *qemu) overlayLimitSet(monitor *qmp.Monitor, overlayNode string, limit int64, hardLimit int64, onLimit func()) error {
	fileNode := ephemeralSnapshotFileName(overlayNode)
	entry := &qemuOverlayLimit{}

	entry.reached = func() {
		entry.mu.Lock()
		defer entry.mu.Unlock()

		if entry.removed {
			return
		}

		if onLimit != nil {
			d.logger.Warn("Temporary storage snapshot reached its size limit", logger.Ctx{"overlay": overlayNode, "limit": limit})

			go onLimit()
			onLimit = nil

			if hardLimit > limit {
				err := monitor.BlockSetWriteThreshold(fileNode, hardLimit)
				if err == nil {
					return
				}
			}
		}

		// Nothing else keeps the overlay from filling up the host.
		d.logger.Warn("Temporary storage snapshot is out of room, pausing the instance until it is merged", logger.Ctx{"overlay": overlayNode, "limit": hardLimit})

		err := monitor.Pause()
		if err != nil {
			d.logger.Error("Failed pausing instance", logger.Ctx{"err": err})
			return
		}

		entry.paused = true
	}

	instKey := project.Instance(d.Project().Name, d.Name())

	qemuOverlayLimitsMu.Lock()
	if qemuOverlayLimits[instKey] == nil {
		qemuOverlayLimits[instKey] = map[string]*qemuOverlayLimit{}
	}

	qemuOverlayLimits[instKey][fileNode] = entry
	qemuOverlayLimitsMu.Unlock()

	if onLimit == nil {
		limit = hardLimit
	}

	return monitor.BlockSetWriteThreshold(fileNode, limit)
}

// overlayLimitRelease forgets the size limit of a temporary overlay that is gone, resuming a guest it had paused.
func (d *qemu) overlayLimitRelease(monitor *qmp.Monitor, overlayNode string) {
	instKey := project.Instance(d.Project().Name, d.Name())
	fileNode := ephemeralSnapshotFileName(overlayNode)

	qemuOverlayLimitsMu.Lock()
	entry := qemuOverlayLimits[instKey][fileNode]
	delete(qemuOverlayLimits[instKey], fileNode)
	qemuOverlayLimitsMu.Unlock()

	if entry == nil {
		return
	}

	entry.mu.Lock()
	entry.removed = true
	paused := entry.paused
	entry.mu.Unlock()

	if !paused {
		return
	}

	err := d.resumeGuest(monitor)
	if err != nil {
		d.logger.Error("Failed resuming instance", logger.Ctx{"err": err})
	}
}

// overlayLimitPaused returns whether the guest is paused because of a temporary overlay that is out of room.
func (d *qemu) overlayLimitPaused() bool {
	qemuOverlayLimitsMu.Lock()
	defer qemuOverlayLimitsMu.Unlock()

	for _, entry := range qemuOverlayLimits[project.Instance(d.Project().Name, d.Name())] {
		entry.mu.Lock()
		paused := entry.paused
		entry.mu.Unlock()

		if paused {
			return true
		}
	}

	return false
}

// overlayLimitReached handles a temporary overlay growing past its write threshold.
func overlayLimitReached(instKey string, fileNode string) {
	qemuOverlayLimitsMu.Lock()
	entry := qemuOverlayLimits[instKey][fileNode]
	qemuOverlayLimitsMu.Unlock()

	if entry != nil {
		entry.reached()
	}
}

// liveMigrationAbort cancels a live migration send still owning the guest state and waits for its cleanup.
func (d *qemu) liveMigrationAbort() {
	qemuLiveMigrationsMu.Lock()
	m, ok := qemuLiveMigrations[project.Instance(d.Project().Name, d.Name())]
	qemuLiveMigrationsMu.Unlock()

	if !ok {
		return
	}

	select {
	case <-m.handedOver:
		return
	default:
	}

	d.logger.Warn("Aborting the live migration of a stopping instance")
	m.cancel(errors.New("Instance stopped during the live migration"))

	select {
	case <-m.done:
	case <-m.handedOver:
	case <-time.After(5 * time.Minute):
		d.logger.Error("Timed out waiting for the aborted live migration to clean up")
	}
}

// runStopHook performs the cleanup and restart handling of a stopped instance.
func (d *qemu) runStopHook(target string, reason string) error {
	d.logger.Debug("onStop hook started", logger.Ctx{"target": target, "reason": reason})
	defer d.logger.Debug("onStop hook finished", logger.Ctx{"target": target, "reason": reason})

	// Create/pick up operation.
	op, err := d.onStopOperationSetup(target)
	if err != nil {
		return err
	}

	// Unlock on return
	defer op.Done(nil)

	// Set operation if missing.
	if d.op == nil {
		d.op = op.GetOperation()
	}

	// A guest stopping during its own live migration aborts it, let the transfer clean up first.
	d.liveMigrationAbort()

	// Let temporary disk overlays be merged back before QEMU goes away.
	d.diskOverlaysWait()

	qemuOverlayLimitsMu.Lock()
	delete(qemuOverlayLimits, project.Instance(d.Project().Name, d.Name()))
	qemuOverlayLimitsMu.Unlock()

	// If QEMU is still running, stop it (handles reboot).
	monitor, err := qmp.Connect(d.monitorPath(), qemuSerialChardevName, nil, d.QMPLogFilePath(), qemuDetachDisk(d.state, d.id))
	if err == nil {
		_ = monitor.Quit()
	}

	// Wait for QEMU process to end (to avoiding racing start when restarting).
	// Wait up to 5 minutes to allow for flushing any pending data to disk.
	d.logger.Debug("Waiting for VM process to finish")
	waitTimeout := time.Minute * 5
	if !d.pidWait(waitTimeout) {
		// Leave the runtime state alone while the process is still alive.
		err = fmt.Errorf("VM process failed to stop after %s", waitTimeout)
		d.logger.Error("VM process failed to stop", logger.Ctx{"timeout": waitTimeout})

		if monitor != nil {
			monitor.Disconnect()
		}

		op.Done(err)
		return err
	}

	d.logger.Debug("VM process finished")

	// Fully cleanup the existing QEMU monitor.
	if monitor != nil {
		monitor.Disconnect()
	}

	// A guest that kept running here after its record moved to another server is only cleaned up.
	if d.volatileLocalStop() {
		err = d.cleanupDiscarded()
		if err != nil {
			op.Done(err)
		}

		return err
	}

	// Record power state, keeping it on server shutdown so the instance gets started back.
	volatile := map[string]string{"volatile.last_state.ready": "false"}
	if d.state.HostShutdownCtx.Err() == nil {
		volatile["volatile.last_state.power"] = instance.PowerStateStopped
	}

	err = d.VolatileSet(volatile)
	if err != nil {
		// Don't return an error here as we still want to cleanup the instance even if DB not available.
		d.logger.Error("Failed recording last power state", logger.Ctx{"err": err})
	}

	// Cleanup.
	d.numaReservationClear()
	d.cleanupDevices() // Must be called before unmount.

	err = d.stopNvramMirror()
	if err != nil {
		d.logger.Error("Failed saving UEFI variables", logger.Ctx{"err": err})
	}

	err = d.saveImageMetadata()
	if err != nil {
		d.logger.Error("Failed saving metadata images", logger.Ctx{"err": err})
	}

	_ = os.Remove(d.pidFilePath())
	_ = os.Remove(d.monitorPath())
	_ = os.Remove(d.spicePath())
	_ = os.Remove(d.volatileLocalPath())

	// Stop the storage for the instance.
	err = d.unmount()
	if err != nil && !errors.Is(err, storageDrivers.ErrInUse) {
		err = fmt.Errorf("Failed unmounting instance: %w", err)
		op.Done(err)
		return err
	}

	// Unload the apparmor profile
	err = apparmor.InstanceUnload(d.state.OS, d)
	if err != nil {
		op.Done(err)
		return err
	}

	// Determine if instance should be auto-restarted.
	cleanShutdown := reason == qmp.EventVMShutdownReasonGuestShutdown || reason == qmp.EventVMShutdownReasonQuit

	var autoRestart bool
	if target != "reboot" && !cleanShutdown && op.GetInstanceInitiated() && d.shouldAutoRestart() {
		autoRestart = true

		// Mark current shutdown as complete.
		op.Done(nil)

		// Create a new restart operation, kept private so that other requests can't join it.
		op, err = operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionRestart, nil, false, false)
		if err == nil {
			op.SetInstanceInitiated(true)
			defer op.Done(nil)
		} else {
			d.logger.Error("Failed to setup new restart operation", logger.Ctx{"err": err})
		}
	}

	// Log and emit lifecycle if not user triggered.
	if target != "reboot" && !autoRestart && op.Action() != operationlock.ActionMigrate && op.Action() != operationlock.ActionRestart {
		if op.GetInstanceInitiated() {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceShutdown.Event(d, nil))
		} else {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStopped.Event(d, nil))
		}

		// Only trigger if agent state not stopped and update accordingly
		if d.LocalConfig()["volatile.last_state.agent"] == instance.AgentStateStarted {
			err = d.VolatileSet(map[string]string{"volatile.last_state.agent": instance.AgentStateStopped})
			if err != nil {
				d.logger.Error("Failed recording last ready state", logger.Ctx{"err": err})
			}

			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceAgentStopped.Event(d, nil))
		}
	}

	// Reboot the instance on our own lock, other requests must not join it.
	if target == "reboot" || autoRestart {
		err = d.start(false, op)
		if err != nil {
			op.Done(err)
			return err
		}

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRestarted.Event(d, nil))
	} else if d.ephemeral {
		// Destroy ephemeral virtual machines.
		err = d.delete(true, true)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	return nil
}

// Shutdown shuts the instance down.
func (d *qemu) Shutdown(timeout time.Duration) error {
	d.logger.Debug("Shutdown started", logger.Ctx{"timeout": timeout})
	defer d.logger.Debug("Shutdown finished", logger.Ctx{"timeout": timeout})

	// Must be run prior to creating the operation lock.
	statusCode := d.statusCode()
	if !d.isRunningStatusCode(statusCode) {
		if statusCode == api.Error {
			return fmt.Errorf("The instance cannot be cleanly shutdown as in %s status", statusCode)
		}

		return ErrInstanceIsStopped
	}

	// Save the console log from ring buffer before the instance is shutdown. Must be run prior to creating the operation lock.
	_, err := d.ConsoleLog()
	if err != nil {
		return err
	}

	// Setup a new operation.
	// Allow inheriting of ongoing restart operation (we are called from restartCommon).
	// Allow reuse when creating a new stop operation. This allows the Stop() function to inherit operation.
	// Allow reuse of a reusable ongoing stop operation as Shutdown() may be called earlier, which allows reuse
	// of its operations. This allow for multiple Shutdown() attempts.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionStop, []operationlock.Action{operationlock.ActionRestart}, true, true)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
			// An existing matching operation has now succeeded, return.
			return nil
		}

		return err
	}

	// If frozen, resume so the signal can be handled.
	if d.IsFrozen() {
		err := d.Unfreeze()
		if err != nil {
			return err
		}
	}

	// Connect to the monitor.
	monitor, err := d.qmpConnect()
	if err != nil {
		op.Done(err)
		return err
	}

	// Indicate to the onStop hook that if the VM stops it was due to a clean shutdown because the VM responded
	// to the powerdown request.
	op.SetInstanceInitiated(true)

	// Send the system_powerdown command.
	err = monitor.Powerdown()
	if err != nil {
		if errors.Is(err, qmp.ErrMonitorDisconnect) {
			op.Done(nil)
			return nil
		}

		op.Done(err)
		return err
	}

	// Wait 500ms for the first event to be received by the guest.
	time.Sleep(500 * time.Millisecond)

	// Attempt to send a second system_powerdown command (required to get Windows to shutdown).
	_ = monitor.Powerdown()

	d.logger.Debug("Shutdown request sent to instance")

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Wait for operation lock to be Done or context to timeout. The operation lock is normally completed by
	// onStop which picks up the same lock and then marks it as Done after the instance stops and the devices
	// have been cleaned up. However if the operation has failed for another reason we collect the error here.
	err = op.Wait(ctx)
	status := d.statusCode()
	if status != api.Stopped {
		errPrefix := fmt.Errorf("Failed shutting down instance, status is %q", status)

		if err != nil {
			return fmt.Errorf("%s: %w", errPrefix.Error(), err)
		}

		return errPrefix
	}

	// Now handle errors from shutdown sequence and return to caller if wasn't completed cleanly.
	if err != nil {
		return err
	}

	return nil
}

// Restart restart the instance.
func (d *qemu) Restart(timeout time.Duration) error {
	return d.restartCommon(d, timeout)
}

// Rebuild rebuilds the instance using the supplied image fingerprint as source.
func (d *qemu) Rebuild(img *api.Image, op *operations.Operation) error {
	return d.rebuildCommon(d, img, op)
}

// killQemuProcess kills specified process. Optimistically attempts to wait for the process to fully exit, but does
// not return an error if the Wait call fails. This is because this function is used in scenarios where the daemon has
// been restarted after the VM has been started and is no longer the parent of the QEMU process.
// The caller should use another method to ensure that the QEMU process has fully exited instead.
// Returns an error if the Kill signal couldn't be sent to the process (for any other reason apart from the process
// not existing).
func (d *qemu) killQemuProcess(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}

		return err
	}

	err = proc.Kill()
	if err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}

		return err
	}

	// Wait for process to exit, but don't return an error if this fails as it may be called when the daemon isn't
	// the parent of the process, and we have still sent the kill signal as per the function's description.
	_, err = proc.Wait()
	if err != nil {
		if strings.Contains(err.Error(), "no child processes") {
			return nil
		}

		d.logger.Warn("Failed to collect VM process exit status", logger.Ctx{"pid": pid, "err": err})
	}

	return nil
}

// restoreState restores the VM state from a file handle.
func (d *qemu) restoreStateHandle(ctx context.Context, monitor *qmp.Monitor, f *os.File) error {
	// Emit MIGRATION events so the VM resumes as soon as the transfer completes rather than on the next poll.
	err := monitor.MigrateSetCapabilities(map[string]bool{"events": true, "dirty-bitmaps": d.migrationDirtyBitmaps})
	if err != nil {
		return fmt.Errorf("Failed setting migration capabilities: %w", err)
	}

	err = monitor.SendFile("migration", f)
	if err != nil {
		return err
	}

	err = monitor.MigrateIncoming("migration")
	if err != nil {
		return err
	}

	return d.restoreStateWait(ctx, monitor)
}

// socketsPath returns the directory QEMU binds its runtime sockets in.
func (d *qemu) socketsPath() string {
	return filepath.Join(d.RunPath(), "sockets")
}

// ensureSocketsDir creates the sockets directory, owned by root and only traversable by QEMU.
// Keeping it root owned means QEMU can't swap entries under us while we create or connect to sockets in it.
func (d *qemu) ensureSocketsDir() error {
	path := d.socketsPath()

	err := os.MkdirAll(path, 0o711)
	if err != nil {
		return fmt.Errorf("Failed creating sockets directory: %w", err)
	}

	// Reset ownership and mode as QEMU may have been handed the directory by an earlier migration.
	err = os.Chown(path, 0, 0)
	if err != nil {
		return fmt.Errorf("Failed to chown sockets directory: %w", err)
	}

	err = os.Chmod(path, 0o711)
	if err != nil {
		return fmt.Errorf("Failed to chmod sockets directory: %w", err)
	}

	return nil
}

// openSocketsDir hands the sockets directory to QEMU as an fd and returns the path QEMU reaches it through.
// The run directory stays root only, QEMU gets to the directory through /proc/self/fd rather than by path.
// When writable, the directory is handed over to QEMU so it can bind its own sockets in it.
func (d *qemu) openSocketsDir(monitor *qmp.Monitor, name string, writable bool) (string, func(), error) {
	path := d.socketsPath()

	err := d.ensureSocketsDir()
	if err != nil {
		return "", nil, err
	}

	if writable {
		// Hand the directory over to QEMU and close it to everyone else.
		err = os.Chmod(path, 0o700)
		if err != nil {
			return "", nil, fmt.Errorf("Failed to chmod sockets directory: %w", err)
		}

		uid, err := d.qemuUID()
		if err != nil {
			return "", nil, err
		}

		err = os.Chown(path, int(uid), -1)
		if err != nil {
			return "", nil, fmt.Errorf("Failed to chown sockets directory: %w", err)
		}
	}

	dir, err := os.Open(path)
	if err != nil {
		return "", nil, fmt.Errorf("Failed opening sockets directory: %w", err)
	}

	defer func() { _ = dir.Close() }()

	info, err := monitor.SendFileWithFDSet(name, dir, false)
	if err != nil {
		return "", nil, fmt.Errorf("Failed sending sockets directory: %w", err)
	}

	cleanup := func() {
		_ = monitor.RemoveFDFromFDSet(name)
	}

	return fmt.Sprintf("/proc/self/fd/%d", info.FD), cleanup, nil
}

// dialQemuSocket connects to a socket QEMU bound in the sockets directory.
// The directory belongs to QEMU at that point, so pin the entry first and check it really is QEMU's socket.
func (d *qemu) dialQemuSocket(sockPath string) (net.Conn, error) {
	fd, err := unix.Open(sockPath, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening %q: %w", sockPath, err)
	}

	defer func() { _ = unix.Close(fd) }()

	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	if err != nil {
		return nil, fmt.Errorf("Failed to stat %q: %w", sockPath, err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return nil, fmt.Errorf("%q isn't a socket", sockPath)
	}

	uid, err := d.qemuUID()
	if err != nil {
		return nil, err
	}

	if st.Uid != uid {
		return nil, fmt.Errorf("%q isn't owned by QEMU", sockPath)
	}

	return net.Dial("unix", fmt.Sprintf("/proc/self/fd/%d", fd))
}

// restoreStateMultifd receives the VM state over several connections, each fed to QEMU through a unix socket.
func (d *qemu) restoreStateMultifd(ctx context.Context, monitor *qmp.Monitor, conns []io.ReadWriteCloser) error {
	qemuDir, cleanup, err := d.openSocketsDir(monitor, "migration", true)
	if err != nil {
		return err
	}

	defer cleanup()

	sockPath := filepath.Join(d.socketsPath(), "migration.sock")

	err = os.Remove(sockPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Failed to remove stale socket %q: %w", sockPath, err)
	}

	defer func() { _ = os.Remove(sockPath) }()

	// A channel failing to reach QEMU would otherwise stall the transfer until the source gives up.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Emit MIGRATION events so the VM resumes as soon as the transfer completes rather than on the next poll.
	err = monitor.MigrateSetCapabilities(map[string]bool{"multifd": true, "events": true, "dirty-bitmaps": d.migrationDirtyBitmaps})
	if err != nil {
		return fmt.Errorf("Failed setting migration capabilities: %w", err)
	}

	err = monitor.MigrateSetParameters(map[string]any{"multifd-channels": len(conns) - 1})
	if err != nil {
		return fmt.Errorf("Failed setting migration parameters: %w", err)
	}

	vfioMigration := d.hasVFIOMigration()
	if vfioMigration {
		err = monitor.MigrateSetCapabilities(map[string]bool{"return-path": true, "switchover-ack": true})
		if err != nil {
			return fmt.Errorf("Failed setting switchover parameters: %w", err)
		}
	}

	err = monitor.MigrateIncomingUnix(filepath.Join(qemuDir, "migration.sock"))
	if err != nil {
		return err
	}

	for _, conn := range conns {
		go func(conn io.ReadWriteCloser) {
			// QEMU blocks its main loop while it peeks at a new channel, so only connect once data is available.
			buf := make([]byte, 64*1024)
			n, err := conn.Read(buf)
			if err != nil {
				cancel(fmt.Errorf("Failed reading from migration channel: %w", err))
				return
			}

			qemuConn, err := d.dialQemuSocket(sockPath)
			if err != nil {
				cancel(fmt.Errorf("Failed connecting to the migration socket: %w", err))
				return
			}

			if vfioMigration {
				go func() { _, _ = util.SafeCopy(conn, qemuConn) }()
			}

			_, err = qemuConn.Write(buf[:n])
			if err == nil {
				_, _ = util.SafeCopy(qemuConn, conn)
			}

			_ = qemuConn.Close()
		}(conn)
	}

	return d.restoreStateWait(ctx, monitor)
}

// restoreStateWait waits for the incoming migration to complete, reporting a QEMU crash with its output.
func (d *qemu) restoreStateWait(ctx context.Context, monitor *qmp.Monitor) error {
	err := monitor.MigrateIncomingWait(ctx)
	if err != nil {
		// Report what cancelled the wait rather than the bare cancellation.
		if errors.Is(err, context.Canceled) && context.Cause(ctx) != nil {
			return context.Cause(ctx)
		}

		if errors.Is(err, qmp.ErrMonitorDisconnect) {
			// Crash output goes to stderr (early log), -D only captures QEMU's internal logging.
			qemuError, readErr := os.ReadFile(d.EarlyLogFilePath())
			if readErr != nil || len(strings.TrimSpace(string(qemuError))) == 0 {
				qemuError, _ = os.ReadFile(d.LogFilePath())
			}

			return fmt.Errorf("QEMU crashed on VM restore: %s", strings.TrimSpace(string(qemuError)))
		}

		return err
	}

	return nil
}

// startMigrationSnapshotExport starts the NBD server an incoming disk snapshot gets written through.
func (d *qemu) startMigrationSnapshotExport(monitor *qmp.Monitor, blockExport string) (net.Conn, error) {
	nbdConns, err := d.startMigrationSnapshotExports(monitor, []string{blockExport})
	if err != nil {
		return nil, err
	}

	return nbdConns[0], nil
}

// startMigrationSnapshotExports starts the NBD server incoming disk snapshots get written through.
// It returns a connection to it per export, as the source picks the export on each connection.
func (d *qemu) startMigrationSnapshotExports(monitor *qmp.Monitor, blockExports []string) ([]net.Conn, error) {
	nbdConn, err := monitor.NBDServerStart(d.nbdPath(), len(blockExports))
	if err != nil {
		return nil, fmt.Errorf("Failed starting NBD server: %w", err)
	}

	d.logger.Debug("Migration NBD server started")

	nbdConns := []net.Conn{nbdConn}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() {
		for _, conn := range nbdConns {
			_ = conn.Close()
		}

		_ = monitor.NBDServerStop()
	})

	for range len(blockExports) - 1 {
		conn, err := linux.DialUnix(d.nbdPath())
		if err != nil {
			return nil, fmt.Errorf("Failed connecting to NBD server: %w", err)
		}

		nbdConns = append(nbdConns, conn)
	}

	for _, blockExport := range blockExports {
		err = monitor.NBDBlockExportAdd(blockExport, blockExport, true, "", nil)
		if err != nil {
			return nil, fmt.Errorf("Failed adding disk to NBD server: %w", err)
		}
	}

	reverter.Success()

	return nbdConns, nil
}

// receiveMigrationSnapshot handles an incoming disk snapshot during migration.
// The NBD server is started here unless the caller already did.
func (d *qemu) receiveMigrationSnapshot(monitor *qmp.Monitor, blockExport string, filesystemConn io.ReadWriteCloser, nbdConn net.Conn) error {
	if nbdConn == nil {
		var err error

		nbdConn, err = d.startMigrationSnapshotExport(monitor, blockExport)
		if err != nil {
			return err
		}
	}

	defer func() { _ = monitor.NBDServerStop() }()

	d.forwardMigrationSnapshot(filesystemConn, nbdConn)

	return nil
}

// receiveMigrationSnapshots exports the root disk and all dependent volumes at once, each over its own
// connection, so the source can keep them in sync while the guest runs.
func (d *qemu) receiveMigrationSnapshots(monitor *qmp.Monitor, filesystemConn io.ReadWriteCloser) error {
	diskNames, err := d.migrationDependentDiskNames()
	if err != nil {
		return err
	}

	if len(diskNames) != len(d.migrationReceiveDiskConns) {
		return fmt.Errorf("Expected %d disk transfer connections, got %d", len(diskNames), len(d.migrationReceiveDiskConns))
	}

	blockExports := diskNames
	conns := d.migrationReceiveDiskConns

	if d.migrationRootDisk {
		rootDevName, _, err := internalInstance.GetRootDiskDevice(d.expandedDevices.CloneNative())
		if err != nil {
			return fmt.Errorf("Failed getting instance root disk: %w", err)
		}

		blockExports = append([]string{d.blockNodeName(linux.PathNameEncode(rootDevName))}, diskNames...)
		conns = append([]io.ReadWriteCloser{filesystemConn}, conns...)
	}

	// Exporting freshly received disks can hold the monitor for a while on slow storage,
	// so have it done before the state transfer commands are sent.
	nbdConns, err := d.startMigrationSnapshotExports(monitor, blockExports)
	if err != nil {
		return err
	}

	go func() {
		var wg sync.WaitGroup

		for i, nbdConn := range nbdConns {
			wg.Go(func() { d.forwardMigrationSnapshot(conns[i], nbdConn) })
		}

		wg.Wait()
		_ = monitor.NBDServerStop()
	}()

	return nil
}

// migrationDependentDiskNames returns the block node names of the dependent volumes being migrated.
func (d *qemu) migrationDependentDiskNames() ([]string, error) {
	if len(d.disksToMigrate) == 0 {
		return nil, nil
	}

	pool, err := d.getStoragePool()
	if err != nil {
		return nil, fmt.Errorf("Failed fetching instance storage pool: %w", err)
	}

	config, err := pool.GenerateInstanceBackupConfig(d, false, true, nil)
	if err != nil {
		return nil, fmt.Errorf("Failed generating instance backup config: %w", err)
	}

	devicesMap := storagePools.DevicesMapFromBackupConfig(config)

	diskNames := make([]string, 0, len(d.disksToMigrate))
	for _, vol := range d.disksToMigrate {
		deviceName := storagePools.DeviceByPoolAndVolume(devicesMap, vol.Pool, vol.Name)
		if deviceName == "" {
			return nil, fmt.Errorf("Failed to find device for volume %q on pool %q", vol.Name, vol.Pool)
		}

		diskNames = append(diskNames, d.blockNodeName(linux.PathNameEncode(deviceName)))
	}

	return diskNames, nil
}

// forwardMigrationSnapshot relays an incoming disk snapshot between the source and the local NBD server.
func (d *qemu) forwardMigrationSnapshot(filesystemConn io.ReadWriteCloser, nbdConn net.Conn) {
	defer func() { _ = nbdConn.Close() }()

	d.logger.Debug("Migration storage NBD export starting")

	forwarded := make(chan struct{})
	go func() {
		_, _ = util.SafeCopy(filesystemConn, nbdConn)
		close(forwarded)
	}()

	_, _ = util.SafeCopy(nbdConn, filesystemConn)

	// Let the server close its side and forward its last replies, or they'd land in the next transfer.
	unixConn, ok := nbdConn.(*net.UnixConn)
	if ok {
		_ = unixConn.CloseWrite()
	}

	select {
	case <-forwarded:
	case <-time.After(30 * time.Second):
		d.logger.Warn("Timed out waiting for the migration NBD server to finish")
	}

	filesystemConn.Close()
	d.logger.Debug("Migration storage NBD export finished")
}

// restoreState restores VM state from state file or from migration source if d.migrationReceiveStateful set.
func (d *qemu) restoreState(monitor *qmp.Monitor) error {
	if d.migrationReceiveStateful != nil {
		stateConn := d.migrationReceiveStateful[api.SecretNameState]
		if stateConn == nil {
			return errors.New("Migration state connection is not initialized")
		}

		// Perform non-shared storage transfer if requested.
		filesystemConn := d.migrationReceiveStateful[api.SecretNameFilesystem]
		if filesystemConn != nil && len(d.migrationReceiveDiskConns) > 0 {
			err := d.receiveMigrationSnapshots(monitor, filesystemConn)
			if err != nil {
				return err
			}
		} else if filesystemConn != nil {
			var rootDiskName string
			var rootNBDConn net.Conn

			if d.migrationRootDisk {
				rootDevName, _, err := internalInstance.GetRootDiskDevice(d.expandedDevices.CloneNative())
				if err != nil {
					return fmt.Errorf("Failed getting instance root disk: %w", err)
				}

				rootDiskName = d.blockNodeName(linux.PathNameEncode(rootDevName))

				// Exporting a freshly received disk can hold the monitor for a while on slow storage,
				// so have it done before the state transfer commands are sent.
				rootNBDConn, err = d.startMigrationSnapshotExport(monitor, rootDiskName)
				if err != nil {
					return err
				}
			}

			go func() {
				if d.migrationRootDisk {
					err := d.receiveMigrationSnapshot(monitor, rootDiskName, filesystemConn, rootNBDConn)
					if err != nil {
						d.logger.Error("Failed receiving migration snapshot", logger.Ctx{"err": err})
						return
					}
				}

				diskNames, err := d.migrationDependentDiskNames()
				if err != nil {
					d.logger.Error("Failed resolving dependent volumes", logger.Ctx{"err": err})
					return
				}

				for i, diskName := range diskNames {
					d.logger.Debug("Receiving dependent volume", logger.Ctx{"name": d.disksToMigrate[i].Name, "pool": d.disksToMigrate[i].Pool})

					err = d.receiveMigrationSnapshot(monitor, diskName, filesystemConn, nil)
					if err != nil {
						d.logger.Error("Failed receiving migration snapshot", logger.Ctx{"err": err})
					}
				}
			}()
		}

		ctx := d.migrationReceiveCtx
		if ctx == nil {
			ctx = context.Background()
		}

		// Receive checkpoint from QEMU process on source.
		d.logger.Debug("Stateful migration checkpoint receive starting")
		if len(d.migrationReceiveStateExtra) > 0 {
			err := d.restoreStateMultifd(ctx, monitor, append([]io.ReadWriteCloser{stateConn}, d.migrationReceiveStateExtra...))
			if err != nil {
				return fmt.Errorf("Failed restoring checkpoint from source: %w", err)
			}
		} else {
			pipeRead, pipeWrite, err := d.statePipe()
			if err != nil {
				return err
			}

			go func() {
				_, _ = util.SafeCopy(pipeWrite, stateConn)

				_ = pipeRead.Close()
				_ = pipeWrite.Close()
			}()

			err = d.restoreStateHandle(ctx, monitor, pipeRead)
			if err != nil {
				return fmt.Errorf("Failed restoring checkpoint from source: %w", err)
			}
		}

		d.logger.Debug("Stateful migration checkpoint receive finished")
	} else {
		statePath := d.StatePath()
		d.logger.Debug("Stateful checkpoint restore starting", logger.Ctx{"source": statePath})
		defer d.logger.Debug("Stateful checkpoint restore finished", logger.Ctx{"source": statePath})

		stateFile, err := os.Open(statePath)
		if err != nil {
			return fmt.Errorf("Failed opening state file %q: %w", statePath, err)
		}

		defer logger.WarnOnError(stateFile.Close, "Failed to close state file")

		uncompressedState, err := pgzip.NewReaderN(stateFile, 1<<20, archive.CompressionThreads())
		if err != nil {
			return fmt.Errorf("Failed opening state gzip reader: %w", err)
		}

		defer logger.WarnOnError(uncompressedState.Close, "Failed to close state reader")

		pipeRead, pipeWrite, err := d.statePipe()
		if err != nil {
			return err
		}

		go func() {
			_, err := util.SafeCopy(pipeWrite, uncompressedState)
			if err != nil {
				d.logger.Warn("Failed reading from state file", logger.Ctx{"path": statePath, "err": err})
			}

			_ = pipeRead.Close()
			_ = pipeWrite.Close()
		}()

		err = d.restoreStateHandle(context.Background(), monitor, pipeRead)
		if err != nil {
			return fmt.Errorf("Failed restoring state from %q: %w", stateFile.Name(), err)
		}
	}

	return nil
}

// saveStateHandle dumps the current VM state to a file handle.
// Once started, the VM is in a paused state and it's up to the caller to wait for the transfer to complete and
// resume or kill the VM guest.
func (d *qemu) saveStateHandle(monitor *qmp.Monitor, f *os.File) error {
	// Capabilities persist in QEMU, clear those left on by an incoming migration as they can't be used to write to a file.
	err := monitor.MigrateSetCapabilities(map[string]bool{
		"multifd":        false,
		"switchover-ack": false,
		"return-path":    false,
		"dirty-bitmaps":  false,
	})
	if err != nil {
		return fmt.Errorf("Failed setting migration capabilities: %w", err)
	}

	// Send the target file to qemu.
	err = monitor.SendFile("migration", f)
	if err != nil {
		return err
	}

	// Issue the migration command.
	err = monitor.Migrate("migration")
	if err != nil {
		return err
	}

	return nil
}

// saveStateMultifd streams the VM state over several connections, QEMU connects to a unix socket once per channel.
// The returned function releases the socket once the transfer is over.
func (d *qemu) saveStateMultifd(monitor *qmp.Monitor, conns []io.ReadWriteCloser) (func(), error) {
	pid, err := d.pid()
	if err != nil {
		return nil, err
	}

	// Create the socket before QEMU gets the directory so nothing can be swapped under us.
	err = d.ensureSocketsDir()
	if err != nil {
		return nil, err
	}

	sockPath := filepath.Join(d.socketsPath(), "migration.sock")

	err = os.Remove(sockPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("Failed to remove stale socket %q: %w", sockPath, err)
	}

	listener, err := linux.ListenUnix(sockPath)
	if err != nil {
		return nil, fmt.Errorf("Failed listening on the migration socket: %w", err)
	}

	// Let QEMU connect to the root created socket.
	uid, err := d.qemuUID()
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	err = os.Lchown(sockPath, int(uid), -1)
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("Failed to chown migration socket: %w", err)
	}

	qemuDir, cleanupDir, err := d.openSocketsDir(monitor, "migration", false)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	cleanup := func() {
		_ = listener.Close()
		_ = os.Remove(sockPath)
		cleanupDir()
	}

	// Pair each QEMU connection with one of the websockets, the target tells them apart by their content.
	vfioMigration := d.hasVFIOMigration()

	go func() {
		for i := 0; i < len(conns); {
			qemuConn, err := listener.AcceptUnix()
			if err != nil {
				return
			}

			// Only our QEMU process may feed the state stream.
			cred, err := linux.GetUcred(qemuConn)
			if err != nil || int(cred.Pid) != pid {
				d.logger.Warn("Rejected foreign connection on the migration socket", logger.Ctx{"err": err})
				_ = qemuConn.Close()
				continue
			}

			conn := conns[i]
			i++

			if vfioMigration {
				go func() { _, _ = util.SafeCopy(qemuConn, conn) }()
			}

			go func() {
				_, _ = util.SafeCopy(conn, qemuConn)
				_ = qemuConn.Close()
				_ = conn.Close()
			}()
		}
	}()

	err = monitor.MigrateUnix(filepath.Join(qemuDir, "migration.sock"))
	if err != nil {
		cleanup()
		return nil, err
	}

	return cleanup, nil
}

// qemuMigrationChannels returns how many parallel channels to use for the live state transfer.
func qemuMigrationChannels() uint32 {
	// Each channel keeps a thread busy on both ends, so keep small hosts at two.
	if runtime.NumCPU() < 8 {
		return 2
	}

	return 4
}

// saveState dumps the current VM state to the state file.
// Once dumped, the VM is in a paused state and it's up to the caller to resume or kill it.
func (d *qemu) saveState(monitor *qmp.Monitor) error {
	statePath := d.StatePath()
	d.logger.Debug("Stateful checkpoint starting", logger.Ctx{"target": statePath})
	defer d.logger.Debug("Stateful checkpoint finished", logger.Ctx{"target": statePath})

	// The restore needs the exact vCPUs the state is taken with.
	err := d.saveCPUCount(monitor)
	if err != nil {
		return err
	}

	// The same goes for where the devices sit.
	err = d.saveDeviceAddresses(monitor)
	if err != nil {
		return err
	}

	// Save the checkpoint to state file.
	_ = os.Remove(statePath)

	// Prepare the state file.
	stateFile, err := os.Create(statePath)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(stateFile.Close, "Failed to close state file")

	compressedState, err := pgzip.NewWriterLevel(stateFile, pgzip.BestSpeed)
	if err != nil {
		return err
	}

	err = compressedState.SetConcurrency(1<<20, archive.CompressionThreads())
	if err != nil {
		return err
	}

	defer logger.WarnOnError(compressedState.Close, "Failed to close state writer")

	pipeRead, pipeWrite, err := d.statePipe()
	if err != nil {
		return err
	}

	defer func() {
		_ = pipeRead.Close()
		_ = pipeWrite.Close()
	}()

	go func() { _, _ = util.SafeCopy(compressedState, pipeRead) }()

	err = d.saveStateHandle(monitor, pipeWrite)
	if err != nil {
		return fmt.Errorf("Failed initializing state save to %q: %w", stateFile.Name(), err)
	}

	err = monitor.MigrateWait(context.Background(), "completed")
	if err != nil {
		return fmt.Errorf("Failed saving state to %q: %w", stateFile.Name(), err)
	}

	return nil
}

// validateStartup checks any constraints that would prevent start up from succeeding under normal circumstances.
func (d *qemu) validateStartup(stateful bool, statusCode api.StatusCode) error {
	err := d.common.validateStartup(stateful, statusCode)
	if err != nil {
		return err
	}

	// Cannot perform stateful start unless config is appropriately set.
	// NOTE: We can't use CanLiveMigrate during instance startup as the boot state hasn't yet been recorded.
	if stateful && util.IsFalseOrEmpty(d.expandedConfig["migration.stateful"]) {
		return errors.New("Stateful start requires migration.stateful to be set to true")
	}

	// gendoc:generate(entity=image, group=requirements, key=requirements.secureboot)
	//
	// ---
	//  type: bool
	//  shortdesc: If set to `false`, indicates that the image cannot boot under secure boot.
	//
	// Ensure secureboot is turned off for images that are not secureboot enabled.
	if util.IsFalse(d.localConfig["image.requirements.secureboot"]) && util.IsTrueOrEmpty(d.expandedConfig["security.secureboot"]) {
		return errors.New("The image used by this instance is incompatible with secureboot. Please set security.secureboot=false on the instance")
	}

	// Ensure secureboot is turned off when CSM is on.
	if util.IsTrue(d.expandedConfig["security.csm"]) && util.IsTrueOrEmpty(d.expandedConfig["security.secureboot"]) {
		return errors.New("Secure boot can't be enabled while CSM is turned on. Please set security.secureboot=false on the instance")
	}

	// gendoc:generate(entity=image, group=requirements, key=requirements.cdrom_agent)
	//
	// ---
	//  type: bool
	//  shortdesc: If set to `true`, indicates that the VM requires an `agent:config` disk be added.
	//
	// Ensure an agent drive is present if the image requires it.
	if util.IsTrue(d.localConfig["image.requirements.cdrom_agent"]) {
		found := false
		for _, dev := range d.expandedDevices {
			if dev["type"] == "disk" && dev["source"] == "agent:config" {
				found = true
				break
			}
		}

		if !found {
			return errors.New("This virtual machine image requires an agent:config disk be added")
		}
	}

	// gendoc:generate(entity=image, group=requirements, key=requirements.cdrom_cloud_init)
	//
	// ---
	//  type: bool
	//  shortdesc: If set to `true`, indicates that the VM requires a `cloud-init:config` disk be present every time `cloud-init` should be run.
	//
	// Ensure a `cloud-init` drive is present if the image and the VM state require it.
	if util.IsTrue(d.localConfig["image.requirements.cdrom_cloud_init"]) && d.localConfig["volatile.apply_template"] != "" {
		found := false
		for _, dev := range d.expandedDevices {
			if dev["type"] == "disk" && dev["source"] == "cloud-init:config" {
				found = true
				break
			}
		}

		if !found {
			return errors.New("This virtual machine image requires a cloud-init:config disk be added")
		}
	}

	return nil
}

func (d *qemu) checkStateStorage() error {
	// For some operations, the "size.state" of the instance root disk device must be larger than the instance memory.
	// Otherwise, there will not be enough disk space to write the instance state to disk during any subsequent stops.
	// (Only check when migration.stateful is true, otherwise the memory won't be dumped when this instance stops).

	_, rootDiskDevice, err := d.getRootDiskDevice()
	if err != nil {
		return err
	}

	// Don't access d.storagePool directly since it isn't populated at this stage.
	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	stateDiskSizeStr := pool.Driver().Info().DefaultVMBlockFilesystemSize
	if rootDiskDevice["size.state"] != "" {
		stateDiskSizeStr = rootDiskDevice["size.state"]
	}

	stateDiskSize, err := units.ParseByteSizeString(stateDiskSizeStr)
	if err != nil {
		return err
	}

	memoryLimitStr := qemudefault.MemSize
	if d.expandedConfig["limits.memory"] != "" {
		memoryLimitStr = d.expandedConfig["limits.memory"]
	}

	memoryLimit, err := ParseMemoryStr(memoryLimitStr)
	if err != nil {
		return err
	}

	if stateDiskSize < memoryLimit {
		return errors.New("Stateful stop and snapshots require the instance limits.memory be less than or equal to the root disk size.state property")
	}

	return nil
}

// Start starts the instance.
func (d *qemu) Start(stateful bool) error {
	return d.start(stateful, nil)
}

// runStartupScriptlet runs startup scriptlets at config, early, pre-start and post-start stages.
func (d *qemu) runStartupScriptlet(monitor *qmp.Monitor, stage string) error {
	_, ok := d.expandedConfig["raw.qemu.scriptlet"]
	if ok {
		// Render cannot return errors here.
		render, _, _ := d.Render()
		instanceData, ok := render.(*api.Instance)
		if !ok {
			return errors.New("Unexpected instance type")
		}

		// Legacy BIOS firmwares (SeaBIOS) and unified images have no EDK2 variable store.
		var nvram *uefi.Store
		firmware, err := d.selectedFirmware()
		if err != nil {
			return err
		}

		if firmware.HasNVRAM() {
			nvram, err = d.getNVRAM()
			if err != nil {
				return fmt.Errorf("Failed reading the NVRAM at %s stage: %w", stage, err)
			}
		}

		err = scriptlet.QEMURun(logger.Log, instanceData, &d.cmdArgs, &d.conf, monitor, nvram, stage)
		if err != nil {
			return fmt.Errorf("Failed running QEMU scriptlet at %s stage: %w", stage, err)
		}

		if stage == "config" && nvram != nil {
			err = d.setNVRAM(nvram)
			if err != nil {
				return fmt.Errorf("Failed writing the NVRAM at %s stage: %w", stage, err)
			}
		}
	}

	return nil
}

// startupHook executes QMP commands and runs startup scriptlets at early, pre-start and post-start
// stages.
func (d *qemu) startupHook(monitor *qmp.Monitor, stage string) error {
	commands, ok := d.expandedConfig["raw.qemu.qmp."+stage]
	if ok {
		var commandList []map[string]any
		err := json.Unmarshal([]byte(commands), &commandList)
		if err != nil {
			err = fmt.Errorf("Failed to parse QMP commands at %s stage (expected JSON list of objects): %w", stage, err)
			return err
		}

		for _, command := range commandList {
			id := monitor.IncreaseID()
			command["id"] = id

			var jsonCommand []byte
			jsonCommand, err = json.Marshal(command)
			if err != nil {
				err = fmt.Errorf("Failed to marshal command at %s stage: %w", stage, err)
				return err
			}

			err = monitor.RunJSON(jsonCommand, nil, true, id)
			if err != nil {
				err = fmt.Errorf("Failed to run QMP command %s at %s stage: %w", jsonCommand, stage, err)
				return err
			}
		}
	}

	return d.runStartupScriptlet(monitor, stage)
}

// start starts the instance and can use an existing InstanceOperation lock.
func (d *qemu) start(stateful bool, op *operationlock.InstanceOperation) (err error) {
	d.logger.Debug("Start started", logger.Ctx{"stateful": stateful})
	defer d.logger.Debug("Start finished", logger.Ctx{"stateful": stateful})

	// Check that we are startable before creating an operation lock.
	// Must happen before creating operation Start lock to avoid the status check returning Stopped due to the
	// existence of a Start operation lock.
	err = d.validateStartup(stateful, d.statusCode())
	if err != nil {
		return err
	}

	// Setup a new operation if needed.
	if op == nil {
		op, err = operationlock.CreateWaitGetOwn(d.Project().Name, d.Name(), d.op, operationlock.ActionStart, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore}, false, false)
		if err != nil {
			if errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
				// An existing matching operation has now succeeded, return.
				return nil
			}

			return fmt.Errorf("Failed to create instance start operation: %w", err)
		}
	}

	defer func() { op.Done(err) }()

	// Record (or load) boot state.
	bs := &qemuBootState{
		Version:   qemuBootStateVersion,
		IOThreads: qemuIOThreadCount,
	}

	if stateful {
		bs, err = d.getBootState()
		if err != nil {
			return err
		}

		err = d.checkBootStateLimits(bs)
		if err != nil {
			return err
		}
	}

	// Ensure the correct vhost_vsock kernel module is loaded before establishing the vsock.
	err = linux.LoadModule("vhost_vsock")
	if err != nil {
		return err
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Assign NUMA node(s) if needed.
	if d.expandedConfig["limits.cpu.nodes"] == "balanced" {
		err = d.balanceNUMANodes()
		if err != nil {
			return err
		}

		reverter.Add(d.numaReservationClear)
	}

	// Refuse to start on top of a QEMU process that outlived its pid file.
	stalePID := d.findQemuPID()
	if stalePID > 0 {
		err = fmt.Errorf("QEMU process %d is still running for this instance", stalePID)
		return err
	}

	// Rotate the log files.
	for _, logfile := range []string{d.LogFilePath(), d.ConsoleBufferLogPath(), d.QMPLogFilePath()} {
		if util.PathExists(logfile) {
			_ = os.Remove(logfile + ".old")
			err = os.Rename(logfile, logfile+".old")
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}

	// Remove old pid file if needed.
	if util.PathExists(d.pidFilePath()) {
		err = os.Remove(d.pidFilePath())
		if err != nil {
			return fmt.Errorf("Failed removing old PID file %q: %w", d.pidFilePath(), err)
		}
	}

	// Cleanup old sockets.
	for _, socketPath := range []string{d.consolePath(), d.spicePath(), d.monitorPath(), d.nbdPath()} {
		_ = os.Remove(socketPath)
	}

	// Mount the instance's config volume.
	var mountInfo *storagePools.MountInfo
	mountInfo, err = d.mount()
	if err != nil {
		return err
	}

	reverter.Add(func() { _ = d.unmount() })

	// Hold back the writes to the config volume until the source hands it over.
	if d.migrationSharedConfig {
		mirror.Hold(d.RunPath())
		defer mirror.Release(d.RunPath())
	}

	// Define a set of files to open and pass their file descriptors to QEMU command.
	fdFiles := make([]*os.File, 0)

	// Ensure passed files are closed after start has returned (either because QEMU has started or on error).
	defer func() {
		for _, file := range fdFiles {
			_ = file.Close()
		}
	}()

	// New or existing vsock ID from volatile.
	var vsockID uint32
	var vsockF *os.File
	vsockID, vsockF, err = d.nextVsockID()
	if err != nil {
		return err
	}

	// Add allocated QEMU vhost file descriptor.
	vsockFD := d.addFileDescriptor(&fdFiles, vsockF)

	volatileSet := make(map[string]string)

	if !stateful {
		volatileSet["volatile.last_state.agent.once"] = ""
		volatileSet["volatile.vm.needs_reset"] = ""
	}

	// Update vsock ID in volatile if needed for recovery (do this before UpdateBackupFile() call).
	oldVsockID := d.localConfig["volatile.vsock_id"]
	newVsockID := strconv.FormatUint(uint64(vsockID), 10)
	if oldVsockID != newVsockID {
		volatileSet["volatile.vsock_id"] = newVsockID
	}

	// Generate UUID if not present (do this before UpdateBackupFile() call).
	instUUID := d.localConfig["volatile.uuid"]
	if instUUID == "" {
		instUUID = uuid.New().String()
		volatileSet["volatile.uuid"] = instUUID
	}

	// For a VM instance, we must also set the VM generation ID.
	vmGenUUID := d.localConfig["volatile.uuid.generation"]
	if vmGenUUID == "" {
		vmGenUUID = instUUID
		volatileSet["volatile.uuid.generation"] = vmGenUUID
	}

	// Generate the config drive. Skip this when starting as a live migration target as the
	// running guest relies on the current content and the source may still hold its own
	// mount of a shared config volume.
	if d.migrationReceiveStateful == nil {
		err = d.generateConfigShare()
		if err != nil {
			return err
		}
	}

	// Create all needed paths.
	err = os.MkdirAll(d.LogPath(), 0o700)
	if err != nil {
		return err
	}

	err = os.MkdirAll(d.RunPath(), 0o700)
	if err != nil {
		return err
	}

	err = d.volatileLocalSave()
	if err != nil {
		return err
	}

	// Disk shares stay mounted in there while the VM runs, keep other users out.
	err = os.MkdirAll(d.DevicesPath(), 0o700)
	if err != nil {
		return err
	}

	err = os.Chmod(d.DevicesPath(), 0o700)
	if err != nil {
		return err
	}

	err = os.MkdirAll(d.ShmountsPath(), 0o711)
	if err != nil {
		return err
	}

	// Copy EDK2 settings firmware to nvram file if needed.
	// Set up EDK2 NVRAM when on EFI.
	if d.architectureSupportsUEFI(d.architecture) {
		var fi os.FileInfo
		fi, err = os.Lstat(d.nvramPath())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		// Detect a symlink whose variables file is gone.
		_, err = os.Stat(d.nvramPath())
		dangling := fi != nil && errors.Is(err, fs.ErrNotExist)

		// Generate new NVRAM if missing, or if requested by the user or if the NVRAM file is of an invalid format (needs to be a valid symlink).
		if util.IsTrue(d.localConfig["volatile.apply_nvram"]) || fi == nil || fi.Mode()&os.ModeSymlink != os.ModeSymlink || dangling {
			err = d.setupNvram()
			if err != nil {
				return err
			}
		}
	}

	// Clear volatile.apply_nvram if set.
	if d.localConfig["volatile.apply_nvram"] != "" {
		volatileSet["volatile.apply_nvram"] = ""
	}

	// Run QEMU on a local copy of the UEFI variables so the instance volume sees no writes while running.
	if d.architectureSupportsUEFI(d.architecture) {
		err = d.startNvramMirror(true)
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = d.stopNvramMirror() })
	}

	// Apply any volatile changes that need to be made.
	err = d.VolatileSet(volatileSet)
	if err != nil {
		err = fmt.Errorf("Failed setting volatile keys: %w", err)
		return err
	}

	devConfs := make([]*deviceConfig.RunConfig, 0, len(d.expandedDevices))
	postStartHooks := []func() error{}
	runningHooks := []func() error{}

	sortedDevices := d.expandedDevices.Sorted()
	startDevices := make([]device.Device, 0, len(sortedDevices))

	// Load devices in sorted order, this ensures that device mounts are added in path order.
	// Loading all devices first means that validation of all devices occurs before starting any of them.
	for _, entry := range sortedDevices {
		var dev device.Device
		dev, err = d.deviceLoad(d, entry.Name, entry.Config, false)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			err = fmt.Errorf("Failed start validation for device %q: %w", entry.Name, err)
			return err
		}

		// Run pre-start of check all devices before starting any device to avoid expensive revert.
		err = dev.PreStartCheck()
		if err != nil {
			return fmt.Errorf("Failed pre-start check for device %q: %w", dev.Name(), err)
		}

		startDevices = append(startDevices, dev)
	}

	// Start devices in order.
	for i := range startDevices {
		dev := startDevices[i] // Local var for revert.

		// Start the device.
		var runConf *deviceConfig.RunConfig
		runConf, err = d.deviceStart(dev, false)
		if err != nil {
			err = fmt.Errorf("Failed to start device %q: %w", dev.Name(), err)
			return err
		}

		reverter.Add(func() {
			err := d.deviceStop(dev, false, "")
			if err != nil {
				d.logger.Error("Failed to cleanup device", logger.Ctx{"device": dev.Name(), "err": err})
			}
		})

		if runConf == nil {
			continue
		}

		if runConf.Revert != nil {
			reverter.Add(runConf.Revert)
		}

		// Add running and post-start hooks
		runningHooks = append(runningHooks, runConf.RunningHooks...)
		if len(runConf.PostHooks) > 0 {
			postStartHooks = append(postStartHooks, runConf.PostHooks...)
		}

		devConfs = append(devConfs, runConf)
	}

	err = checkIOMMUNeighbors(devConfs...)
	if err != nil {
		return err
	}

	// Setup the config drive readonly bind mount. Important that this come after the root disk device start.
	// in order to allow unmounts triggered by deferred resizes of the root volume.
	configMntPath := d.configDriveMountPath()
	err = d.configDriveMountPathClear()
	if err != nil {
		err = fmt.Errorf("Failed cleaning config drive mount path %q: %w", configMntPath, err)
		return err
	}

	err = os.Mkdir(configMntPath, 0o700)
	if err != nil {
		err = fmt.Errorf("Failed creating device mount path %q for config drive: %w", configMntPath, err)
		return err
	}

	reverter.Add(func() { _ = d.configDriveMountPathClear() })

	// Mount the config drive device as readonly. This way it will be readonly irrespective of whether its
	// exported via 9p for virtio-fs.
	configSrcPath := filepath.Join(d.Path(), "config")
	err = device.DiskMount(configSrcPath, configMntPath, false, "", []string{"ro"}, "none")
	if err != nil {
		err = fmt.Errorf("Failed mounting device mount path %q for config drive: %w", configMntPath, err)
		return err
	}

	// Get qemu configuration and check qemu is installed.
	var qemuPath, qemuBus string
	qemuPath, qemuBus, err = d.QemuArchConfig()
	if err != nil {
		return err
	}

	// Snapshot if needed.
	var snapName string
	var expiry *time.Time
	snapName, expiry, err = d.getStartupSnapNameAndExpiry(d)
	if err != nil {
		err = fmt.Errorf("Failed getting startup snapshot info: %w", err)
		return err
	}

	if snapName != "" && expiry != nil {
		err = d.snapshot(snapName, *expiry, false)
		if err != nil {
			err = fmt.Errorf("Failed taking startup snapshot: %w", err)
			return err
		}
	}

	// Setup the CPU.
	var cpuTopology *qemuCPUTopology
	if bs.CPUTopology == nil {
		// Get the CPU topology.
		cpuTopology, err = d.cpuTopology()
		if err != nil {
			return err
		}

		bs.CPUTopology = cpuTopology
	} else if !bs.CPUTopology.Explicit {
		// Re-compute the topology if the current configuration uses CPU pinning.
		// The pins are host-specific so may have changed, but the topology must keep the same shape.
		cpuTopology, err = d.cpuTopology()
		if err != nil {
			return err
		}

		if cpuTopology.VCPUs != nil {
			if cpuTopology.Sockets != bs.CPUTopology.Sockets || cpuTopology.Cores != bs.CPUTopology.Cores || cpuTopology.Threads != bs.CPUTopology.Threads {
				err = errors.New("Current CPU topology doesn't match the topology the instance was started with")
				return err
			}

			bs.CPUTopology = cpuTopology
		}
	}

	if bs.CPUType == "" {
		var cpuType string
		cpuType, err = d.cpuType(bs)
		if err != nil {
			return err
		}

		bs.CPUType = cpuType
	}

	if bs.MaxCPUs == 0 {
		var maxCPUs int
		maxCPUs, err = d.maxCPUs(bs.CPUTopology)
		if err != nil {
			return err
		}

		bs.MaxCPUs = maxCPUs
	}

	// Setup the memory.
	if bs.MemoryTopology == nil {
		// Get the memory topology.
		var memoryTopology *qemuMemoryTopology
		memoryTopology, err = d.memoryTopology(bs)
		if err != nil {
			return err
		}

		// Share the guest memory unless the instance prefers transparent huge pages and no device needs it.
		memoryTopology.Anonymous = !d.sharedMemoryPreferred() && !d.needsSharedMemory(devConfs)

		bs.MemoryTopology = memoryTopology
	}

	// Ensure SELinux context is generated and persisted.
	var contextIsNew bool
	contextIsNew, err = d.selinuxEnsureContext()
	if err != nil {
		return err
	}

	seCtx := d.localConfig["volatile.selinux.context"]

	var biosSet, kernelSet, isUKI bool
	var kernelPath, initrdPath string
	var kernel, initrd *os.File
	// First, look for a kernel.img file.
	kernel, err = os.Open(filepath.Join(d.Path(), "kernel.img"))
	if err == nil {
		// Make sure no kernel.uki file is there.
		_, err = os.Stat(filepath.Join(d.Path(), "kernel.uki"))
		if !errors.Is(err, fs.ErrNotExist) {
			if err == nil {
				err = errors.New("kernel.img and kernel.uki must not be present at the same time")
			} else {
				err = fmt.Errorf("Could not check for kernel UKI: %w", err)
			}

			return err
		}

		kernelSet = true
		kernelPath = fmt.Sprintf("/proc/self/fd/%d", d.addFileDescriptor(&fdFiles, kernel))
		initrd, err = os.Open(filepath.Join(d.Path(), "initrd.img"))
		if err == nil {
			initrdPath = fmt.Sprintf("/proc/self/fd/%d", d.addFileDescriptor(&fdFiles, initrd))
		} else if !errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("Failed to open initrd image: %w", err)
			return err
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		// Else fallback to kernel.uki.
		kernel, err = os.Open(filepath.Join(d.Path(), "kernel.uki"))
		if err == nil {
			// Make sure no initrd.img is there.
			_, err = os.Stat(filepath.Join(d.Path(), "initrd.img"))
			if !errors.Is(err, fs.ErrNotExist) {
				if err == nil {
					err = errors.New("initrd.img and kernel.uki must not be present at the same time")
				} else {
					err = fmt.Errorf("Could not check for initrd image: %w", err)
				}

				return err
			}

			kernelSet = true
			kernelPath = fmt.Sprintf("/proc/self/fd/%d", d.addFileDescriptor(&fdFiles, kernel))
			isUKI = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("Failed to open kernel UKI: %w", err)
			return err
		}
	} else {
		err = fmt.Errorf("Failed to open kernel image: %w", err)
		return err
	}

	var qemuArgsOverrides []string
	if d.expandedConfig["raw.qemu"] != "" {
		qemuArgsOverrides, err = shellquote.Split(d.expandedConfig["raw.qemu"])
		if err != nil {
			return err
		}

		biosSet = slices.Contains(qemuArgsOverrides, "-bios")
		kernelSet = kernelSet || slices.Contains(qemuArgsOverrides, "-kernel")
	}

	// Generate the QEMU configuration.
	var monHooks []monitorHook
	monHooks, err = d.generateQemuConfig(bs, mountInfo, qemuBus, vsockFD, devConfs, &fdFiles, biosSet, kernelSet, isUKI)
	if err != nil {
		return err
	}

	confFile := filepath.Join(d.RunPath(), "qemu.conf")
	// Start QEMU.
	qemuArgs := []string{
		"-S",
		"-name", d.Name(),
		"-uuid", instUUID,
		"-daemonize",
		"-cpu", bs.CPUType,
		"-nographic",
		"-serial", "chardev:console",
		"-qmp", "chardev:monitor",
		"-nodefaults",
		"-no-user-config",
		"-readconfig", confFile,
		"-pidfile", d.pidFilePath(),
		"-D", d.LogFilePath(),
	}

	if kernelPath != "" {
		qemuArgs = append(qemuArgs, "-kernel", kernelPath)
		if initrdPath != "" {
			qemuArgs = append(qemuArgs, "-initrd", initrdPath)
		}

		var cmdline []byte
		var cmdlineF *os.File
		cmdlineF, err = os.Open(filepath.Join(d.Path(), "kernel.cmdline"))
		if err == nil {
			if isUKI {
				_ = cmdlineF.Close()
				err = errors.New("kernel.cmdline and kernel.uki must not be present at the same time")
				return err
			}

			// Accept up to 4096 characters, fail if the file is bigger.
			cmdline, err = io.ReadAll(io.LimitReader(cmdlineF, 4097))
			_ = cmdlineF.Close()
			if err != nil {
				err = fmt.Errorf("Could not read kernel command-line arguments file: %w", err)
				return err
			}

			if len(cmdline) > 4096 {
				err = errors.New("kernel.cmdline exceeds 4096 bytes")
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("Could not open kernel command-line arguments file: %w", err)
			return err
		}

		if d.expandedConfig["boot.kernel.cmdline"] != "" {
			qemuArgs = append(qemuArgs, "-append", d.expandedConfig["boot.kernel.cmdline"])
		} else if cmdline != nil {
			qemuArgs = append(qemuArgs, "-append", strings.TrimSpace(string(cmdline)))
		}
	}

	// When a GPU is using virtio-gpu DRM native context, the guest needs a host-backed
	// GL display. Switch the default headless setup to egl-headless and point it at the
	// resolved render node (if any) so rendering is offloaded to the host GPU.
	nativeContext, rendernode, _ := d.gpuNativeContextConfig(devConfs)
	if nativeContext {
		display := "egl-headless,gl=on"
		if rendernode != "" {
			display += fmt.Sprintf(",rendernode=%s", rendernode)
		}

		qemuArgs = append(qemuArgs, "-display", display)
	}

	// If stateful, restore now.
	if stateful {
		if d.stateful {
			qemuArgs = append(qemuArgs, "-incoming", "defer")
		} else {
			// No state to restore, just start as normal.
			stateful = false
		}
	} else if d.stateful {
		// Stateless start requested but state is present, delete it.
		err = os.Remove(d.StatePath())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		d.stateful = false
		err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateInstanceStatefulFlag(ctx, d.id, false)
		})
		if err != nil {
			return fmt.Errorf("Error updating instance stateful flag: %w", err)
		}
	}

	// SMBIOS only on x86_64 and aarch64.
	if d.architectureSupportsUEFI(d.architecture) {
		qemuArgs = append(qemuArgs, "-smbios", "type=2,manufacturer=LinuxContainers,product=Incus")

		// We'll pass the values through a file to avoid needlessly long
		// command line arguments and the values being visible in the process list.
		smbios11 := filepath.Join(d.RunPath(), "smbios11")

		err = os.RemoveAll(smbios11)
		if err != nil {
			return err
		}

		err = os.Mkdir(smbios11, 0o700)
		if err != nil {
			return err
		}

		smbios11Idx := 0
		for k, v := range d.expandedConfig {
			var configPrefix, smbiosPrefix string
			if strings.HasPrefix(k, "smbios11.") {
				configPrefix = "smbios11."
				smbiosPrefix = ""
			} else if strings.HasPrefix(k, "systemd.credential.") {
				configPrefix = "systemd.credential."
				smbiosPrefix = "io.systemd.credential:"
			} else if strings.HasPrefix(k, "systemd.credential-binary.") {
				configPrefix = "systemd.credential-binary."
				smbiosPrefix = "io.systemd.credential.binary:"
				var data []byte
				data, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(v, "="))
				if err != nil {
					err = fmt.Errorf("Invalid base64 value for %q: %q", k, v)
					return err
				}

				v = base64.StdEncoding.EncodeToString(data)
			} else {
				continue
			}

			smbios11File := filepath.Join(smbios11, strconv.Itoa(smbios11Idx))

			content := fmt.Sprintf("%s%s=%s", smbiosPrefix, strings.TrimPrefix(k, configPrefix), v)
			err = os.WriteFile(smbios11File, []byte(content), 0o400)
			if err != nil {
				return err
			}

			qemuArgs = append(qemuArgs, "-smbios", fmt.Sprintf("type=11,path=%s", qemuEscapeCmdline(smbios11File)))

			smbios11Idx++
		}
	}

	// Attempt to drop privileges.
	dropPrivileges := d.state.OS.UnprivUser != ""
	if dropPrivileges && d.migrationSharedConfig && seCtx == "" {
		// The shared config volume is read-only, so only drop privileges if the source already did.
		var stat unix.Stat_t

		err = unix.Stat(d.Path(), &stat)
		if err != nil {
			return err
		}

		if int(stat.Uid) != int(d.state.OS.UnprivUID) {
			dropPrivileges = false
		}
	}

	if dropPrivileges {
		qemuUID := int(d.state.OS.UnprivUID)

		// SELinux policies don't let the confined QEMU domain switch user, the domain confines it instead.
		if seCtx != "" {
			qemuUID = 0
		} else {
			qemuVer, _ := d.version()
			qemuVer91, _ := version.NewDottedVersion("9.1.0")

			// Since QEMU 9.1 the parameter `runas` has been marked as deprecated.
			if qemuVer != nil && qemuVer.Compare(qemuVer91) >= 0 {
				qemuArgs = append(qemuArgs, "-run-with", fmt.Sprintf("user=%s", d.state.OS.UnprivUser))
			} else {
				qemuArgs = append(qemuArgs, "-runas", d.state.OS.UnprivUser)
			}
		}

		nvRAMPath, _ := d.nvramRunPath()
		if d.architectureSupportsUEFI(d.architecture) && util.PathExists(nvRAMPath) {
			// Ensure UEFI nvram file is writable by the QEMU process.
			// This is needed when doing stateful snapshots because the QEMU process will reopen the
			// file for writing.
			err = os.Chown(nvRAMPath, qemuUID, -1)
			if err != nil {
				return err
			}

			err = os.Chmod(nvRAMPath, 0o600)
			if err != nil {
				return err
			}
		}

		// A shared config volume is read-only here and was set up by the source.
		if !d.migrationSharedConfig {
			// Change ownership of main instance directory.
			err = os.Chown(d.Path(), qemuUID, -1)
			if err != nil {
				err = fmt.Errorf("Failed to chown instance path: %w", err)
				return err
			}

			// Change ownership of config directory files so they are accessible to the
			// unprivileged qemu process so that the 9p share can work.
			//
			// Security note: The 9P share will present the UID owner of these files on the host
			// to the VM. In order to ensure that non-root users in the VM cannot access these
			// files be sure to mount the 9P share in the VM with the "access=0" option to allow
			// only root user in VM to access the mounted share.
			err = filepath.Walk(filepath.Join(d.Path(), "config"),
				func(path string, info os.FileInfo, err error) error {
					if err != nil {
						return err
					}

					err = os.Chown(path, qemuUID, -1)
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

	// Apply the RTC configuration.
	// This needs to happen close to writing the config file or the time might drift in between.
	adjustment := d.getStartupRTCAdjustment()

	if d.GuestOS() == osinfo.Windows || adjustment != 0 {
		base := time.Now().Add(adjustment)
		if d.GuestOS() == osinfo.Windows {
			// set base to localtime on windows.
			base = base.Local()
		} else {
			// set base to UTC on !windows.
			base = base.UTC()
		}

		d.conf = append(d.conf, cfg.Section{
			Name:    "rtc",
			Comment: "Clock",
			Entries: map[string]string{"base": base.Format("2006-01-02T15:04:05")},
		})
	}

	d.cmdArgs = append(qemuArgs, qemuArgsOverrides...)

	// Precompile the QEMU scriptlet
	src, ok := d.expandedConfig["raw.qemu.scriptlet"]
	if ok {
		instanceName := d.Name()

		err = scriptletLoad.QEMUSet(src, instanceName)
		if err != nil {
			err = fmt.Errorf("Failed loading QEMU scriptlet: %w", err)
			return err
		}
	}

	// Config startup hook.
	err = d.runStartupScriptlet(nil, "config")
	if err != nil {
		return err
	}

	// Write the config file.
	err = d.writeQemuConfigFile(confFile)
	if err != nil {
		return err
	}

	// Label the files QEMU needs before it's started.
	err = d.selinuxLabelFiles(contextIsNew)
	if err != nil {
		return err
	}

	// Run the qemu command via forkqemu so we can selectively increase ulimits.
	forkQemuCmd := []string{
		"forkqemu",
	}

	if !d.state.OS.RunningInUserNS {
		// Required for PCI passthrough.
		forkQemuCmd = append(forkQemuCmd, "limit=memlock:unlimited:unlimited")
	}

	// On systems with heterogeneous CPU types, confine QEMU startup to a single
	// type as KVM vCPU initialization fails when scheduled across types.
	startupCPUs := d.startupCPUSet(bs.CPUTopology)
	if len(startupCPUs) > 0 {
		cpus := make([]string, 0, len(startupCPUs))
		for _, id := range startupCPUs {
			cpus = append(cpus, strconv.FormatInt(id, 10))
		}

		forkQemuCmd = append(forkQemuCmd, "cpus="+strings.Join(cpus, ","))
	}

	for i := range fdFiles {
		// Pass through any file descriptors as 3+i (as first 3 file descriptors are taken as standard).
		forkQemuCmd = append(forkQemuCmd, fmt.Sprintf("fd=%d", 3+i))
	}

	if seCtx != "" {
		forkQemuCmd = append(forkQemuCmd, "secontext="+seCtx)
	}

	// Log the QEMU command line.
	fullCmd := append(forkQemuCmd, "--", qemuPath)
	fullCmd = append(fullCmd, d.cmdArgs...)
	d.logger.Debug("Starting QEMU", logger.Ctx{"command": fullCmd})

	// Setup background process.
	var p *subprocess.Process
	p, err = subprocess.NewProcess(d.state.OS.ExecPath, fullCmd, d.EarlyLogFilePath(), d.EarlyLogFilePath())
	if err != nil {
		return err
	}

	// Load the AppArmor profile
	err = apparmor.InstanceLoad(d.state.OS, d, []string{qemuPath})
	if err != nil {
		return err
	}

	p.SetApparmor(apparmor.InstanceProfileName(d))

	// Update the backup.yaml file just before starting the instance process, but after all devices have been
	// setup, so that the backup file contains the volatile keys used for this instance start, so that they can
	// be used for instance cleanup.
	// This is done after the hand-over when the source still has the config volume mounted.
	if !d.migrationSharedConfig {
		err = d.UpdateBackupFile()
		if err != nil {
			err = fmt.Errorf("Failed updating backup file: %w", err)
			return err
		}
	}

	// Mark a guest received from a live migration until it runs, the source keeps it until then.
	_ = os.Remove(d.migrationIncomingPath())
	if d.migrationReceiveStateful != nil {
		var marker []byte
		marker, err = json.Marshal(qemuMigrationIncoming{
			Project:  d.project.Name,
			Name:     d.name,
			Created:  d.migrationReceiveCreated,
			Volatile: d.migrationReceiveVolatile,
		})
		if err != nil {
			return err
		}

		err = os.WriteFile(d.migrationIncomingPath(), marker, 0o600)
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = os.Remove(d.migrationIncomingPath()) })
	}

	err = p.StartWithFiles(context.Background(), fdFiles)
	if err != nil {
		return err
	}

	_, err = p.Wait(context.Background())
	if err != nil {
		stderr, _ := os.ReadFile(d.EarlyLogFilePath())
		err = fmt.Errorf("Failed to run: %s: %s: %w", strings.Join(p.Args, " "), string(stderr), err)
		return err
	}

	var pid int
	pid, err = d.pid()
	if err != nil || pid <= 0 {
		d.logger.Error("Failed to get VM process ID", logger.Ctx{"err": err, "pid": pid})
		return err
	}

	reverter.Add(func() {
		_ = d.killQemuProcess(pid)
	})

	// Start QMP monitoring.
	var monitor *qmp.Monitor
	monitor, err = d.qmpConnect()
	if err != nil {
		return err
	}

	// Record the QEMU machine definition.
	// NOTE: We can't use CanLiveMigrate during instance startup as the boot state hasn't yet been recorded.
	if !stateful && util.IsTrue(d.expandedConfig["migration.stateful"]) {
		var definition string
		definition, err = monitor.MachineDefinition()
		if err != nil {
			return err
		}

		bs.MachineType = definition
	}

	// Don't allow the monitor to trigger a disconnection shutdown event until cleanly started so that the
	// onStop hook isn't triggered prematurely (as this function's reverter will clean up on failure to start).
	monitor.SetInitialized(false)

	// Early startup hook
	err = d.startupHook(monitor, "early")
	if err != nil {
		return err
	}

	// Apply CPU pinning.
	if bs.CPUTopology.VCPUs == nil {
		if d.architectureSupportsCPUHotplug() && !bs.CPUTopology.Explicit {
			// Hotplug the CPUs, matching a recorded live change over the topology.
			count := bs.CPUTopology.Cores
			if bs.CPUCount > 0 {
				count = bs.CPUCount
			}

			err = d.setCPUs(monitor, count)
			if err != nil {
				err = fmt.Errorf("Failed to add CPUs: %w", err)
				return err
			}
		} else {
			// No hotplug, apply the NUMA restrictions to the boot-time vCPUs.
			err = d.postCPUHotplug(monitor)
			if err != nil {
				return err
			}
		}
	} else {
		// Get the list of PIDs from the VM.
		var pids []int
		pids, err = monitor.GetCPUs()
		if err != nil {
			return err
		}

		// Confirm nothing weird is going on.
		if len(bs.CPUTopology.VCPUs) != len(pids) {
			err = errors.New("QEMU has less vCPUs than configured")
			return err
		}

		// Apply the CPU pins.
		for i, pid := range pids {
			set := unix.CPUSet{}
			set.Set(int(bs.CPUTopology.VCPUs[uint64(i)]))

			// Apply the pin.
			err = unix.SchedSetaffinity(pid, &set)
			if err != nil {
				return err
			}
		}

		// Create a core scheduling group.
		err = d.setCoreSched(pids)
		if err != nil {
			err = fmt.Errorf("Failed to allocate new core scheduling domain for vCPU threads: %w", err)
			return err
		}
	}

	// After a constrained startup, let the non-vCPU threads spread across the system again.
	if len(startupCPUs) > 0 {
		err = d.resetSupportThreadsAffinity(monitor, pid)
		if err != nil {
			return err
		}
	}

	// Run monitor hooks from devices.
	for _, monHook := range monHooks {
		err = monHook(monitor)
		if err != nil {
			return fmt.Errorf("Failed setting up device via monitor: %w", err)
		}
	}

	// Pre-start startup hook
	err = d.startupHook(monitor, "pre-start")
	if err != nil {
		return err
	}

	// Due to a bug in QEMU, devices added using QMP's device_add command do not have their bootindex option
	// respected (even if added before emuation is started). To workaround this we must reset the VM in order
	// for it to rebuild its boot config and to take into account the devices bootindex settings.
	// This also means we cannot start the QEMU process with the -no-reboot flag, so we set the same reboot
	// action below after this call.
	// SEV-ES guests can't be reset as their CPU state is already encrypted at this point.
	if !util.IsTrue(d.expandedConfig["security.sev"]) || !util.IsTrue(d.expandedConfig["security.sev.policy.es"]) {
		err = monitor.Reset()
		if err != nil {
			err = fmt.Errorf("Failed resetting VM: %w", err)
			return err
		}
	}

	// Set our default actions. Those can still be overridden in the event handler when Incus is running.
	actions := map[string]string{
		"shutdown": "poweroff",
		"reboot":   "reset",
		"panic":    "exit-failure",
	}

	// Guests with encrypted CPU state can't be reset, have them go through a full restart instead.
	if d.sevEncryptedState() {
		actions["reboot"] = "shutdown"
	}

	err = monitor.SetAction(actions)
	if err != nil {
		err = fmt.Errorf("Failed setting reboot action: %w", err)
		return err
	}

	// Restore the state.
	if stateful {
		// Add back any memory hotplug slot.
		if bs.MemoryTopology != nil {
			for _, memSize := range bs.MemoryTopology.Extra {
				err = d.hotplugMemory(monitor, memSize)
				if err != nil {
					return err
				}
			}
		}

		// Receive the state.
		err = d.restoreState(monitor)
		if err != nil {
			return err
		}
	}

	// The source may still resume the guest, so only run it here once the source lets go of it.
	if stateful && d.migrationReceiveHandOver != nil {
		err = d.migrationReceiveHandOver()
		if err != nil {
			return err
		}
	}

	// The guest is ours from here on.
	_ = os.Remove(d.migrationIncomingPath())

	// Start the VM.
	err = monitor.Start()
	if err != nil {
		err = fmt.Errorf("Failed starting VM: %w", err)
		return err
	}

	// Run the hooks that must follow the guest as closely as possible, such as host routes that
	// attract its traffic. After a live migration, the guest runs from here on.
	err = d.runHooks(runningHooks)
	if err != nil {
		op.Done(err)
		return err
	}

	// Finish handling stateful start.
	if stateful {
		// Reconnect the agent right away so it can resync its clock.
		err = d.advertiseVsockAddress()
		if err != nil {
			d.logger.Debug("Failed to advertise vsock address to instance agent", logger.Ctx{"err": err})
		}

		// The guest already runs here, so don't fail the start over this.
		if d.migrationSharedConfig {
			err = d.migrationTakeOverConfig()
			if err != nil {
				d.logger.Warn("Failed taking over config volume", logger.Ctx{"err": err})
			}
		}

		// Cleanup state.
		_ = os.Remove(d.StatePath())
		d.stateful = false

		err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateInstanceStatefulFlag(ctx, d.id, false)
		})
		if err != nil {
			err = fmt.Errorf("Error updating instance stateful flag: %w", err)
			return err
		}
	}

	// Record last start state.
	err = d.recordLastState()
	if err != nil {
		return err
	}

	reverter.Success()

	// Post-start startup hook
	err = d.startupHook(monitor, "post-start")
	if err != nil {
		op.Done(err) // Must come before Stop() otherwise stop will not proceed.

		// Shut down the VM if the post-start commands fail.
		_ = d.Stop(false)
		return err
	}

	// Run any post-start hooks.
	err = d.runHooks(postStartHooks)
	if err != nil {
		op.Done(err) // Must come before Stop() otherwise stop will not proceed.

		// Shut down the VM if hooks fail.
		_ = d.Stop(false)
		return err
	}

	// Apply OOM priority after container is started and hooks completed.
	err = d.setOOMPriority(d.InitPID())
	if err != nil {
		d.logger.Warn("Failed to set OOM priority", logger.Ctx{
			"err":      err,
			"instance": d.Name(),
			"project":  d.Project().Name,
		})
	}

	if op.Action() == "start" {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceStarted.Event(d, nil))
	}

	// The VM started cleanly so now enable the unexpected disconnection event to ensure the onStop hook is
	// run if QMP unexpectedly disconnects.
	monitor.SetInitialized(true)
	op.Done(nil)

	// Record the final boot state data.
	return d.saveBootState(*bs)
}

func (d *qemu) setupSEV(fdFiles *[]*os.File) (*qemuSevOpts, error) {
	if d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
		return nil, errors.New("AMD SEV support is only available on x86_64 systems")
	}

	// Get the QEMU features to check if AMD SEV is supported.
	info := DriverStatuses()[instancetype.VM].Info
	_, smeFound := info.Features["sme"] // codespell:ignore sme
	sev, sevFound := info.Features["sev"]
	if !smeFound || !sevFound {
		return nil, errors.New("AMD SEV is not supported by the host")
	}

	// Get the SEV guest `cbitpos` and `reducedPhysBits`.
	sevCapabilities, ok := sev.(qmp.AMDSEVCapabilities)
	if !ok {
		return nil, errors.New(`Failed to get the guest "sev" capabilities`)
	}

	cbitpos := sevCapabilities.CBitPos
	reducedPhysBits := sevCapabilities.ReducedPhysBits

	sevOpts := &qemuSevOpts{}
	sevOpts.cbitpos = cbitpos
	sevOpts.reducedPhysBits = reducedPhysBits

	if util.IsTrue(d.expandedConfig["security.sev.policy.snp"]) {
		_, sevSNP := info.Features["sev-snp"]
		if !sevSNP {
			return nil, errors.New("AMD SEV-SNP is not supported by the host")
		}

		if util.IsTrue(d.expandedConfig["security.sev.policy.es"]) {
			return nil, errors.New("AMD SEV-SNP can't be combined with the SEV-ES policy")
		}

		if d.expandedConfig["security.sev.session.dh"] != "" || d.expandedConfig["security.sev.session.data"] != "" {
			return nil, errors.New("AMD SEV-SNP doesn't support session keys")
		}

		// Allow SMT and set the mandatory reserved bit.
		sevOpts.snp = true
		sevOpts.policy = "0x30000"

		return sevOpts, nil
	}

	// Write user's dh-cert and session-data to file descriptors.
	var dhCertFD, sessionDataFD int
	if d.expandedConfig["security.sev.session.dh"] != "" {
		dhCert, err := os.CreateTemp("", "incus_sev_dh_cert_")
		if err != nil {
			return nil, err
		}

		err = os.Remove(dhCert.Name())
		if err != nil {
			return nil, err
		}

		_, err = dhCert.WriteString(d.expandedConfig["security.sev.session.dh"])
		if err != nil {
			return nil, err
		}

		dhCertFD = d.addFileDescriptor(fdFiles, dhCert)
	}

	if d.expandedConfig["security.sev.session.data"] != "" {
		sessionData, err := os.CreateTemp("", "incus_sev_session_data_")
		if err != nil {
			return nil, err
		}

		err = os.Remove(sessionData.Name())
		if err != nil {
			return nil, err
		}

		_, err = sessionData.WriteString(d.expandedConfig["security.sev.session.data"])
		if err != nil {
			return nil, err
		}

		sessionDataFD = d.addFileDescriptor(fdFiles, sessionData)
	}

	if dhCertFD > 0 && sessionDataFD > 0 {
		sevOpts.dhCertFD = fmt.Sprintf("/proc/self/fd/%d", dhCertFD)
		sevOpts.sessionDataFD = fmt.Sprintf("/proc/self/fd/%d", sessionDataFD)
	}

	if util.IsTrue(d.expandedConfig["security.sev.policy.es"]) {
		_, sevES := info.Features["sev-es"]
		if !sevES {
			return nil, errors.New("AMD SEV-ES is not supported by the host")
		}

		// This bit mask is used to specify a guest policy. '0x5' is for SEV-ES. The details of the available policies can be found in the link below (see chapter 3)
		// https://www.amd.com/system/files/TechDocs/55766_SEV-KM_API_Specification.pdf
		sevOpts.policy = "0x5"
	} else {
		// '0x1' is for a regular SEV policy.
		sevOpts.policy = "0x1"
	}

	return sevOpts, nil
}

// getAgentConnectionInfo returns the connection info the agent needs to connect to the server.
func (d *qemu) getAgentConnectionInfo() (*agentAPI.API10Put, error) {
	addr := d.state.Endpoints.VsockAddress()
	if addr == nil {
		return nil, nil
	}

	vsockaddr, ok := addr.(*vsock.Addr)
	if !ok {
		return nil, errors.New("Listen address is not vsock.Addr")
	}

	req := agentAPI.API10Put{
		Certificate: string(d.state.Endpoints.NetworkCert().PublicKey()),
		DevIncus:    util.IsTrueOrEmpty(d.expandedConfig["security.guestapi"]),
		CID:         vsock.Host, // Always tell the agent to connect to the server using the Host Context ID to support nesting.
		Port:        vsockaddr.Port,
	}

	return &req, nil
}

// advertiseVsockAddress advertises the CID and port to the VM.
// After a stateful restore the agent is up before it has reported in, so don't wait for that.
func (d *qemu) advertiseVsockAddress() error {
	client, err := d.agentClient(false)
	if err != nil {
		return fmt.Errorf("Failed getting agent client handle: %w", err)
	}

	agentArgs := &incus.ConnectionArgs{
		SkipGetEvents:   true,
		SkipGetServer:   true,
		MaxResponseSize: qemuAgentMaxResponseSize,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	agent, err := incus.ConnectIncusHTTPWithContext(ctx, agentArgs, client)
	if err != nil {
		return fmt.Errorf("Failed connecting to the agent: %w", err)
	}

	defer agent.Disconnect()

	connInfo, err := d.getAgentConnectionInfo()
	if err != nil {
		return err
	}

	if connInfo == nil {
		return nil
	}

	// Let the agent catch its clock up after a migration or restore.
	connInfo.Time = time.Now()

	_, _, err = agent.RawQuery("PUT", "/1.0", connInfo, "")
	if err != nil {
		return fmt.Errorf("Failed sending host vsock information to the agent: %w", err)
	}

	return nil
}

// resyncAgentClock reconnects the agent in the background so it can catch its clock up after a pause.
func (d *qemu) resyncAgentClock() {
	go func() {
		err := d.advertiseVsockAddress()
		if err != nil {
			d.logger.Debug("Failed to advertise vsock address to instance agent", logger.Ctx{"err": err})
		}
	}()
}

// AgentCertificate returns the server certificate of the agent.
func (d *qemu) AgentCertificate() *x509.Certificate {
	agentCert := filepath.Join(d.Path(), "config", "agent.crt")
	if !util.PathExists(agentCert) {
		return nil
	}

	cert, err := localtls.ReadCert(agentCert)
	if err != nil {
		return nil
	}

	return cert
}

func (d *qemu) architectureSupportsUEFI(arch int) bool {
	return slices.Contains([]int{osarch.ARCH_64BIT_INTEL_X86, osarch.ARCH_64BIT_ARMV8_LITTLE_ENDIAN, osarch.ARCH_64BIT_LOONGARCH}, arch)
}

// firmwarePairs returns the candidate firmware pairs for the instance based on its configuration.
// When AMD SEV is enabled, a SEV-capable firmware is preferred but falls back to the regular firmware
// (GENERIC, SECUREBOOT or CSM) if no SEV build is available.
func (d *qemu) firmwarePairs() ([]edk2.FirmwarePair, error) {
	if util.IsTrue(d.expandedConfig["security.sev"]) {
		firmwares, err := edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.SEV)
		if err != nil {
			return nil, err
		}

		if len(firmwares) > 0 {
			return firmwares, nil
		}
	}

	switch {
	case util.IsTrue(d.expandedConfig["security.csm"]):
		return edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.CSM)
	case util.IsTrueOrEmpty(d.expandedConfig["security.secureboot"]):
		return edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.SECUREBOOT)
	default:
		return edk2.GetArchitectureFirmwarePairsForUsage(d.architecture, edk2.GENERIC)
	}
}

// selectedFirmware returns the firmware pair matching the instance's current NVRAM file.
func (d *qemu) selectedFirmware() (*edk2.FirmwarePair, error) {
	firmwares, err := d.firmwarePairs()
	if err != nil {
		return nil, err
	}

	for _, firmware := range firmwares {
		if firmware.Vars == "" {
			// Unified firmware image (e.g. AMD SEV) with no separate vars store.
			if util.PathExists(firmware.Code) {
				return &firmware, nil
			}
		} else if util.PathExists(filepath.Join(d.Path(), filepath.Base(firmware.Vars))) {
			return &firmware, nil
		}
	}

	return nil, fmt.Errorf("Unable to locate matching firmware: %+v", firmwares)
}

func (d *qemu) setupNvram() error {
	var err error

	d.logger.Debug("Generating NVRAM")

	// Cleanup existing variables.
	firmwares, err := edk2.GetArchitectureFirmwarePairs(d.architecture)
	if err != nil {
		return err
	}

	for _, firmwarePair := range firmwares {
		err := os.Remove(filepath.Join(d.Path(), filepath.Base(firmwarePair.Vars)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	// Drop the local copies too so the mirror doesn't restore the old variables on stop.
	err = d.removeNvramRunCopies()
	if err != nil {
		return err
	}

	// Determine expected firmware.
	firmwares, err = d.firmwarePairs()
	if err != nil {
		return err
	}

	// Get the configured NVRAM defaults.
	nvramDefaults := map[string]string{}
	for k, v := range d.expandedConfig {
		if strings.HasPrefix(k, "initial.nvram.") || strings.HasPrefix(k, "initial.nvram-binary.") || strings.HasPrefix(k, "initial.secureboot.") {
			nvramDefaults[k] = v
		}
	}

	// Unified firmware images (e.g. AMD SEV) carry their own variable store and need no NVRAM.
	needsNvram := false
	for _, firmware := range firmwares {
		if firmware.Vars != "" {
			needsNvram = true
			break
		}
	}

	if !needsNvram {
		if len(nvramDefaults) > 0 {
			return errors.New("The selected firmware doesn’t include an NVRAM but NVRAM modifications are required")
		}

		return nil
	}

	// Find the template file.
	var efiVarsPath string
	var efiVarsName string
	var efiVarsStore bool
	for _, firmware := range firmwares {
		if firmware.Vars == "" {
			continue
		}

		varsPath, err := filepath.EvalSymlinks(firmware.Vars)
		if err != nil {
			continue
		}

		if util.PathExists(varsPath) {
			efiVarsPath = varsPath
			efiVarsName = filepath.Base(firmware.Vars)
			efiVarsStore = firmware.HasNVRAM()
			break
		}
	}

	if efiVarsPath == "" {
		return fmt.Errorf("Couldn't find one of the required UEFI firmware files: %+v", firmwares)
	}

	if !efiVarsStore && len(nvramDefaults) > 0 {
		return errors.New("The selected firmware doesn’t include an NVRAM but NVRAM modifications are required")
	}

	// Copy the template.
	err = internalUtil.FileCopy(efiVarsPath, filepath.Join(d.Path(), efiVarsName))
	if err != nil {
		return err
	}

	nvramPath := d.nvramPath()

	if efiVarsName != filepath.Base(nvramPath) {
		// Generate a symlink.
		// This is so qemu.nvram can always be assumed to be the EDK2 vars file.
		// The real file name is then used to determine what firmware must be selected.
		_ = os.Remove(nvramPath)
		err = os.Symlink(efiVarsName, nvramPath)
		if err != nil {
			return err
		}
	}

	// Seed the local copy again when the VM runs on it.
	if mirror.Active(d.RunPath()) {
		err = mirror.CopyFile(filepath.Join(d.Path(), efiVarsName), filepath.Join(d.RunPath(), efiVarsName))
		if err != nil {
			return fmt.Errorf("Failed copying NVRAM file: %w", err)
		}
	}

	// Initialize the configured NVRAM defaults.
	if len(nvramDefaults) > 0 {
		nvram, err := d.getNVRAM()
		if err != nil {
			return err
		}

		for k, raw := range nvramDefaults {
			var v api.InstanceNVRAMVariable
			parts := strings.SplitN(k, ".", 4)
			var guid, varName string
			if strings.HasPrefix(k, "initial.nvram.") {
				if len(parts) != 4 {
					return fmt.Errorf("Unknown key %q", k)
				}

				guid = parts[2]
				varName = parts[3]
				var vPut api.InstanceNVRAMVariablePut
				err = json.Unmarshal([]byte(raw), &vPut)
				if err != nil {
					return err
				}

				v.InstanceNVRAMVariablePut = vPut
			} else if strings.HasPrefix(k, "initial.nvram-binary.") {
				if len(parts) != 4 {
					return fmt.Errorf("Unknown key %q", k)
				}

				guid = parts[2]
				varName = parts[3]
				varParts := strings.SplitN(raw, ":", 2)
				if len(varParts) == 1 {
					v.Attributes = []string{"NON_VOLATILE", "BOOTSERVICE_ACCESS", "RUNTIME_ACCESS"}
				} else {
					attributes, err := strconv.ParseUint(varParts[0], 0, 32)
					if err != nil {
						return fmt.Errorf("Invalid attribute value for %q: %q", k, varParts[0])
					}

					v.Attributes = uefi.ParseAttributes(uint32(attributes))
				}

				value := varParts[len(varParts)-1]
				v.Binary, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(value, "="))
				if err != nil {
					return fmt.Errorf("Invalid base64 value for %q: %q", k, value)
				}
			} else if strings.HasPrefix(k, "initial.secureboot.") {
				guid, varName = uefi.ESLGUIDVar(parts[2])
				var esl uefi.ESL
				if varName == "MokList" {
					v.Attributes = []string{"NON_VOLATILE", "BOOTSERVICE_ACCESS"}
				} else {
					now := time.Now().UTC()
					v.Attributes = []string{"NON_VOLATILE", "BOOTSERVICE_ACCESS", "RUNTIME_ACCESS", "TIME_BASED_AUTHENTICATED_WRITE_ACCESS"}
					v.Timestamp = &now
				}

				rest := []byte(raw)
				ok := false
				var block *pem.Block
				for {
					block, rest = pem.Decode(rest)
					if block == nil {
						break
					}

					switch block.Type {
					case "CERTIFICATE":
						cert, err := x509.ParseCertificate(block.Bytes)
						if err != nil {
							return fmt.Errorf("Invalid PEM certificate in %q: %w", k, err)
						}

						esl = append(esl, uefi.ESLNode{Entries: []uefi.ESLEntry{{Owner: uefi.IncusVendorGuid, Data: cert.Raw}}, Type: "x509"})
					case "SIGNATURE":
						eslNode := uefi.ESLNode{Entries: []uefi.ESLEntry{{Owner: uefi.IncusVendorGuid, Data: block.Bytes}}}
						switch len(block.Bytes) {
						case 32:
							eslNode.Type = "sha256"
						case 48:
							eslNode.Type = "sha384"
						case 64:
							eslNode.Type = "sha512"
						default:
							return fmt.Errorf("Unexpected signature length %d in %q", len(block.Bytes), k)
						}

						esl = append(esl, eslNode)
					default:
						return fmt.Errorf("Unknown armor %s in %q", block.Type, k)
					}

					ok = true
				}

				if !ok {
					return fmt.Errorf("Invalid PEM data in %q", k)
				}

				v.Data = esl
			}

			err = nvram.Set(guid, varName, v)
			if err != nil {
				return err
			}
		}

		err = d.setNVRAM(nvram)
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *qemu) qemuArchConfig(arch int) (string, string, error) {
	var bus string
	var qemuCmd string

	switch arch {
	case osarch.ARCH_64BIT_INTEL_X86:
		qemuCmd = "qemu-system-x86_64"
		bus = "pcie"
	case osarch.ARCH_64BIT_ARMV8_LITTLE_ENDIAN:
		qemuCmd = "qemu-system-aarch64"
		bus = "pcie"
	case osarch.ARCH_64BIT_LOONGARCH:
		qemuCmd = "qemu-system-loongarch64"
		bus = "pcie"
	case osarch.ARCH_64BIT_POWERPC_LITTLE_ENDIAN:
		qemuCmd = "qemu-system-ppc64"
		bus = "pci"
	case osarch.ARCH_64BIT_S390_BIG_ENDIAN:
		qemuCmd = "qemu-system-s390x"
		bus = "ccw"
	default:
		return "", "", errors.New("Architecture isn't supported for virtual machines")
	}

	qemuPath, err := exec.LookPath(qemuCmd)
	if err != nil {
		hostArch, archErr := osarch.ArchitectureGetLocalID()
		if archErr != nil {
			return "", "", err
		}

		if arch == hostArch && util.PathExists("/usr/libexec/qemu-kvm") {
			return "/usr/libexec/qemu-kvm", bus, nil
		}

		return "", "", err
	}

	return qemuPath, bus, nil
}

// QemuArchConfig returns the QEMU binary name and bus type for the instance architecture.
func (d *qemu) QemuArchConfig() (string, string, error) {
	return d.qemuArchConfig(d.architecture)
}

// RegisterDevices calls the Register() function on all of the instance's devices.
func (d *qemu) RegisterDevices() {
	d.devicesRegister(d)

	if d.IsRunning() {
		err := d.startNvramMirror(false)
		if err != nil {
			d.logger.Error("Failed mirroring UEFI variables", logger.Ctx{"err": err})
		}

		d.recoverEphemeralSnapshots()
	}
}

// RecoverIncomingMigrations stops the guests that an earlier daemon was still receiving from a live migration.
// Such a guest never ran here and its source kept it, so running it would have it run twice.
func RecoverIncomingMigrations(s *state.State) {
	markers, _ := filepath.Glob(internalUtil.RunPath("*", "migration.incoming"))
	for _, marker := range markers {
		content, err := os.ReadFile(marker)
		if err != nil {
			continue
		}

		incoming := qemuMigrationIncoming{}

		err = json.Unmarshal(content, &incoming)
		if err != nil {
			continue
		}

		inst, err := instance.LoadByProjectAndName(s, incoming.Project, incoming.Name)
		if err != nil {
			logger.Warn("Failed loading instance left over from a live migration", logger.Ctx{"project": incoming.Project, "instance": incoming.Name, "err": err})
			continue
		}

		vm, ok := inst.(*qemu)
		if !ok {
			continue
		}

		err = vm.recoverIncomingMigration(incoming.Volatile)
		if err != nil {
			vm.logger.Error("Failed stopping guest left over from a live migration", logger.Ctx{"err": err})
			continue
		}

		// An instance that the migration was creating goes away with it, as when the migration fails.
		if incoming.Created {
			err = vm.Delete(true, true)
			if err != nil {
				vm.logger.Error("Failed deleting instance left over from a live migration", logger.Ctx{"err": err})
			}
		}
	}
}

// recoverIncomingMigration stops a guest that an earlier daemon was still receiving from a live migration.
func (d *qemu) recoverIncomingMigration(volatile map[string]string) error {
	d.logger.Warn("Stopping guest left over from an interrupted live migration")

	// The source of a cluster move keeps running with its own volatile config.
	var restore map[string]string
	if volatile != nil {
		restore = d.volatileRestoreChanges(volatile)
	}

	// The record of an instance that lives on another server isn't ours to change.
	if d.state.ServerClustered && d.Location() != d.state.ServerName {
		d.volatileSetPersistDisable = true
	}

	err := d.forceStop()
	if err != nil {
		return err
	}

	if !d.pidWait(time.Minute) {
		return errors.New("VM process failed to stop")
	}

	// The local state was never used by a running guest.
	err = d.cleanupDiscarded()
	if err != nil {
		return err
	}

	if len(restore) > 0 {
		d.volatileSetPersistDisable = false

		err = d.VolatileSet(restore)
		if err != nil {
			return fmt.Errorf("Failed restoring volatile config: %w", err)
		}
	}

	return nil
}

// cleanupDiscarded cleans up after a stopped guest whose local state must not reach the instance volume.
func (d *qemu) cleanupDiscarded() error {
	mirror.Discard(d.RunPath())
	_ = d.removeNvramRunCopies()

	d.numaReservationClear()
	d.cleanupDevices()

	for _, path := range []string{d.pidFilePath(), d.monitorPath(), d.spicePath(), d.migrationIncomingPath(), d.volatileLocalPath()} {
		_ = os.Remove(path)
	}

	err := d.unmount()
	if err != nil && !errors.Is(err, storageDrivers.ErrInUse) {
		return fmt.Errorf("Failed unmounting instance: %w", err)
	}

	return apparmor.InstanceUnload(d.state.OS, d)
}

// recoverEphemeralSnapshots merges the temporary disk snapshots that an earlier daemon left on a running VM.
// A live migration redirects the guest writes to an ephemeral snapshot whose file is already unlinked, and only
// the migration merges it back. If the daemon stopped during the migration, the guest keeps writing to that
// snapshot: its writes are lost when the VM stops, and every later migration fails on the existing node.
func (d *qemu) recoverEphemeralSnapshots() {
	monitor, err := d.qmpConnect()
	if err != nil {
		return
	}

	nodes, err := monitor.QueryNamedBlockNodes()
	if err != nil {
		d.logger.Warn("Failed listing block nodes to find left over temporary snapshots", logger.Ctx{"err": err})
		return
	}

	// A temporary snapshot is named after the disk's node or its top qcow2 layer.
	snapshots := []string{}
	for _, dev := range d.expandedDevices.Sorted() {
		if dev.Config["type"] != "disk" {
			continue
		}

		nodeName := d.blockNodeName(linux.PathNameEncode(dev.Name))
		for _, layer := range filterAndSortQcow2Blockdevs(nodes, nodeName) {
			snapshot := ephemeralSnapshotName(layer)
			if slices.Contains(nodes, snapshot) {
				snapshots = append(snapshots, snapshot)
			}
		}
	}

	if len(snapshots) == 0 {
		return
	}

	// A temporary snapshot can only be left over from an earlier daemon, unless an operation runs now.
	op, err := operationlock.Create(d.Project().Name, d.Name(), nil, operationlock.ActionUpdate, false, false)
	if err != nil {
		return
	}

	// Merging can take minutes, so don't hold the daemon startup for it.
	go func() {
		defer op.Done(nil)

		d.mergeLeftOverSnapshots(monitor, nodes, snapshots)
	}()
}

// mergeLeftOverSnapshots merges or removes the given left over temporary disk snapshots.
func (d *qemu) mergeLeftOverSnapshots(monitor *qmp.Monitor, nodes []string, snapshots []string) {
	// The target can't run the guest before the migration completes, so abort it to get the guest back.
	migrateStatus, err := monitor.QueryMigrate()
	if err == nil && slices.Contains([]string{"setup", "active", "pre-switchover", "device", "wait-unplug"}, migrateStatus.Status) {
		d.logger.Warn("Cancelling left over migration", logger.Ctx{"status": migrateStatus.Status})

		err = monitor.MigrateCancel()
		if err != nil {
			d.logger.Warn("Failed cancelling left over migration", logger.Ctx{"err": err})
		}

		// Wait for QEMU to hand the guest back.
		for range 20 {
			migrateStatus, err = monitor.QueryMigrate()
			if err != nil || migrateStatus.Status == "cancelled" || migrateStatus.Status == "completed" {
				break
			}

			time.Sleep(500 * time.Millisecond)
		}
	}

	// A VM that is still paused may be the source of a live migration that its target already runs.
	// Resuming it for the merge would run the instance twice, so leave that decision to the user.
	status, err := monitor.Status()
	if err != nil {
		d.logger.Error("Failed checking the instance status to merge left over temporary disk snapshots", logger.Ctx{"snapshots": snapshots, "err": err})
		return
	}

	if status != "running" {
		d.logger.Error("Not merging left over temporary disk snapshots, the instance isn't running", logger.Ctx{"snapshots": snapshots, "status": status})
		return
	}

	// An NBD session of the earlier daemon keeps exporting its snapshot, which blocks the removal.
	exports, err := monitor.QueryNBDBlockExports()
	if err == nil && slices.ContainsFunc(exports, func(export qmp.BlockExport) bool { return slices.Contains(snapshots, export.NodeName) }) {
		d.logger.Warn("Stopping left over NBD server")

		err = monitor.NBDServerStop()
		if err != nil {
			d.logger.Warn("Failed stopping left over NBD server", logger.Ctx{"err": err})
		}
	}

	for _, snapshot := range snapshots {
		l := d.logger.AddContext(logger.Ctx{"snapshot": snapshot})
		l.Warn("Found left over temporary disk snapshot")

		// Stop a migration transfer or a backup job that still uses the snapshot, as it blocks the merge.
		err = monitor.BlockJobCancelWait(snapshot)
		if err != nil {
			l.Debug("No block job to cancel on left over temporary disk snapshot", logger.Ctx{"err": err})
		}

		nbdNode := strings.TrimSuffix(snapshot, "-snap") + "-nbd"
		if slices.Contains(nodes, nbdNode) {
			time.Sleep(time.Second) // Wait for the cancelled job to release it.

			err = monitor.RemoveBlockDevice(nbdNode)
			if err != nil {
				l.Warn("Failed removing left over NBD migration target", logger.Ctx{"node": nbdNode, "err": err})
			}
		}

		// The guest writes to the snapshot if it is the top node of a device. Otherwise it is a
		// copy-before-write overlay of a backup or export, which holds no guest data.
		inserted, err := monitor.InsertedBlockNodes()
		if err != nil {
			l.Error("Failed checking if the guest uses the left over temporary disk snapshot", logger.Ctx{"err": err})
			continue
		}

		if slices.Contains(inserted, snapshot) {
			err = d.mergeEphemeralSnapshot(monitor, snapshot)
			if err != nil {
				l.Error("Failed merging left over temporary disk snapshot, the guest writes stay in it until it is merged", logger.Ctx{"err": err})
				continue
			}

			l.Warn("Merged left over temporary disk snapshot back into the disk")
			continue
		}

		err = d.removeEphemeralOverlay(monitor, snapshot)
		if err != nil {
			l.Error("Failed removing left over temporary snapshot overlay", logger.Ctx{"err": err})
			continue
		}

		l.Warn("Removed left over temporary snapshot overlay")
	}

	// The migration keeps QEMU around on guest shutdown, so restore the default.
	err = monitor.SetAction(map[string]string{"shutdown": "poweroff"})
	if err != nil {
		d.logger.Warn("Failed restoring the shutdown action", logger.Ctx{"err": err})
	}
}

func (d *qemu) saveConnectionInfo(connInfo *agentAPI.API10Put) error {
	configDrivePath := filepath.Join(d.Path(), "config")

	f, err := os.Create(filepath.Join(configDrivePath, "agent.conf"))
	if err != nil {
		return err
	}

	defer func() {
		_ = f.Close()
	}()

	err = json.NewEncoder(f).Encode(connInfo)
	if err != nil {
		return err
	}

	return nil
}

// OnHook is the top-level hook handler.
func (d *qemu) OnHook(hookName string, args map[string]string) error {
	return instance.ErrNotImplemented
}

// deviceStart loads a new device and calls its Start() function.
func (d *qemu) deviceStart(dev device.Device, instanceRunning bool) (*deviceConfig.RunConfig, error) {
	configCopy := dev.Config()
	l := d.logger.AddContext(logger.Ctx{"device": dev.Name(), "type": configCopy["type"]})
	l.Debug("Starting device")

	reverter := revert.New()
	defer reverter.Fail()

	if instanceRunning && !dev.CanHotPlug() {
		return nil, errors.New("Device cannot be started when instance is running")
	}

	runConf, err := dev.Start()
	if err != nil {
		return nil, err
	}

	reverter.Add(func() {
		runConf, _ := dev.Stop()
		if runConf != nil {
			_ = d.runHooks(runConf.PostHooks)
		}
	})

	// If runConf supplied, perform any instance specific setup of device.
	if runConf != nil {
		// If instance is running and then live attach device.
		if instanceRunning {
			err = checkIOMMUNeighbors(runConf)
			if err != nil {
				return nil, err
			}

			// Attach NIC to running instance.
			if len(runConf.NetworkInterface) > 0 {
				err = d.deviceAttachNIC(dev.Name(), runConf)
				if err != nil {
					return nil, err
				}
			}

			// Attach disk to running instance.
			for _, mount := range runConf.Mounts {
				if mount.FSType == "9p" {
					err = d.deviceAttachPath(dev.Name(), configCopy, mount)
					if err != nil {
						return nil, err
					}
				} else if mount.TargetPath != "/" {
					err = d.deviceAttachBlockDevice(dev.Name(), configCopy, mount)
					if err != nil {
						return nil, err
					}
				}
			}

			// Attach USB to running instance.
			for _, usbDev := range runConf.USBDevice {
				err = d.deviceAttachUSB(usbDev)
				if err != nil {
					return nil, err
				}
			}

			// Attach PCI to running instance.
			if len(runConf.PCIDevice) > 0 {
				err = d.deviceAttachPCI(dev.Name(), configCopy, runConf.PCIDevice)
				if err != nil {
					return nil, err
				}
			}

			// If running, run running and post start hooks now (if not, they will be run
			// once the instance is started).
			err = d.runHooks(runConf.RunningHooks)
			if err != nil {
				return nil, err
			}

			err = d.runHooks(runConf.PostHooks)
			if err != nil {
				return nil, err
			}

			// Record where the device was plugged in, the device itself is in place by now.
			monitor, err := d.qmpConnect()
			if err == nil {
				err = d.saveDeviceAddresses(monitor)
			}

			if err != nil {
				l.Warn("Failed recording device addresses", logger.Ctx{"err": err})
			}
		}
	}

	reverter.Success()

	return runConf, nil
}

func (d *qemu) deviceAttachPath(deviceName string, configCopy map[string]string, mount deviceConfig.MountEntryItem) error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return fmt.Errorf("Failed to connect to QMP monitor: %w", err)
	}

	// virtiofs needs the guest memory to be shared, which is only set up when starting with a directory share.
	memDevs, err := monitor.GetMemdev()
	if err != nil {
		return fmt.Errorf("Failed to query memory backends: %w", err)
	}

	for _, memDev := range memDevs {
		if memDev.ID != "mem0" && memDev.ID != qemuDefaultRAMObject(d.architecture) {
			continue
		}

		if !memDev.Share {
			return errors.New("VM is currently running without shared memory, stop the VM before adding a virtiofs share")
		}
	}

	monHook, err := d.addDriveDirConfigVirtiofs(nil, nil, mount)
	if err != nil {
		return fmt.Errorf("Failed to add drive config: %w", err)
	}

	err = monHook(monitor)
	if err != nil {
		return fmt.Errorf("Failed to call monitor hook for block device: %w", err)
	}

	return nil
}

func (d *qemu) deviceAttachBlockDevice(deviceName string, configCopy map[string]string, mount deviceConfig.MountEntryItem) error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return fmt.Errorf("Failed to connect to QMP monitor: %w", err)
	}

	monHook, err := d.addDriveConfig(nil, nil, mount)
	if err != nil {
		return fmt.Errorf("Failed to add drive config: %w", err)
	}

	err = monHook(monitor)
	if err != nil {
		return fmt.Errorf("Failed to call monitor hook for block device: %w", err)
	}

	return nil
}

func (d *qemu) deviceDetachPath(deviceName string, rawConfig deviceConfig.Device) error {
	escapedDeviceName := linux.PathNameEncode(deviceName)
	deviceID := fmt.Sprintf("%s%s", qemuDeviceIDPrefix, escapedDeviceName)
	mountTag := d.mountTagName(deviceName, qemuMountTagMaxLength)

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return err
	}

	waitDuration := time.Duration(time.Second * time.Duration(10))
	waitUntil := time.Now().Add(waitDuration)
	for {
		err = monitor.RemoveCharDevice(mountTag)
		if err == nil {
			break
		}

		if api.StatusErrorCheck(err, http.StatusLocked) {
			time.Sleep(time.Second * time.Duration(2))
			continue
		}

		if time.Now().After(waitUntil) {
			return fmt.Errorf("Failed to detach path device after %v", waitDuration)
		}
	}

	return nil
}

func (d *qemu) deviceDetachBlockDevice(deviceName string, rawConfig deviceConfig.Device) error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	escapedDeviceName := linux.PathNameEncode(deviceName)
	deviceID := fmt.Sprintf("%s%s", qemuDeviceIDPrefix, escapedDeviceName)
	blockDevName := d.blockNodeName(escapedDeviceName)

	blockDevs, err := d.fetchBlockDeviceChain(monitor, blockDevName)
	if err != nil {
		return err
	}

	for i := len(blockDevs); i > 0; i-- {
		blockDev := blockDevs[i-1]
		err = monitor.RemoveFDFromFDSet(blockDev)
		if err != nil {
			return err
		}
	}

	// Release the data file of the metadata image, also under the name used by older servers.
	for _, name := range []string{derivedBlockNodeName(blockDevName, "raw"), blockDevName + "_raw"} {
		err = monitor.RemoveFDFromFDSet(name)
		if err != nil {
			return err
		}
	}

	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return err
	}

	if rawConfig["io.bus"] == "usb" {
		// When dealing with USB, remove the intermediate USB device too.
		err = monitor.RemoveDevice("usb_" + deviceID)
		if err != nil {
			return err
		}
	}

	for i := len(blockDevs); i > 0; i-- {
		blockDev := blockDevs[i-1]
		err = d.detachBlockDeviceAndWait(monitor, blockDev)
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *qemu) detachBlockDeviceAndWait(m *qmp.Monitor, blockDevName string) error {
	waitDuration := time.Duration(time.Second * time.Duration(10))
	waitUntil := time.Now().Add(waitDuration)
	for {
		err := m.RemoveBlockDevice(blockDevName)
		if err == nil {
			break
		}

		if api.StatusErrorCheck(err, http.StatusLocked) {
			time.Sleep(time.Second * time.Duration(2))
			continue
		}

		if time.Now().After(waitUntil) {
			return fmt.Errorf("Failed to detach block device after %v", waitDuration)
		}
	}

	return nil
}

// deviceAttachNIC live attaches a NIC device to the instance.
func (d *qemu) deviceAttachNIC(deviceName string, runConf *deviceConfig.RunConfig) error {
	hasFailover := len(runConf.FailoverNetworkInterface) > 0
	failover := deviceName + "/failover"
	if hasFailover {
		err := d.deviceAttachSingleNIC(failover, runConf.FailoverNetworkInterface, false, true)
		if err != nil {
			return err
		}
	}

	err := d.deviceAttachSingleNIC(deviceName, runConf.NetworkInterface, runConf.UseUSBBus, false)
	if err != nil && hasFailover {
		_ = d.deviceDetachNIC(failover)
	}

	return err
}

// deviceAttachSingleNIC live attaches a single NIC device to the instance.
func (d *qemu) deviceAttachSingleNIC(deviceName string, nicConfig []deviceConfig.RunConfigItem, useUSBBus bool, failover bool) error {
	devName := ""
	for _, dev := range nicConfig {
		if dev.Key == "link" {
			devName = dev.Value
			break
		}
	}

	if devName == "" {
		return errors.New("Device didn't provide a link property to use")
	}

	_, qemuBus, err := d.QemuArchConfig()
	if err != nil {
		return err
	}

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	qemuDev := make(map[string]any)
	if useUSBBus {
		qemuBus = "usb"
		qemuDev["bus"] = "qemu_usb.0"
	} else if slices.Contains([]string{"pcie", "pci"}, qemuBus) {
		// Try to get a PCI address for hotplugging.
		pciDeviceName, err := d.getPCIHotplug()
		if err != nil {
			return err
		}

		d.logger.Debug("Using PCI bus device to hotplug NIC into", logger.Ctx{"device": deviceName, "port": pciDeviceName})
		qemuDev["bus"] = pciDeviceName
		qemuDev["addr"] = "00.0"
	}

	// Size the NIC queues like the ones added at boot when the boot state is known.
	cpuCount := 0
	bs, err := d.getBootState()
	if err != nil {
		return err
	}

	if bs.CPUTopology != nil {
		cpuCount = bs.CPUTopology.Sockets * bs.CPUTopology.Cores * bs.CPUTopology.Threads
	}

	monHook, err := d.addNetDevConfig(qemuBus, qemuDev, nil, nicConfig, cpuCount)
	if err != nil {
		return err
	}

	err = monHook(monitor)
	if err != nil {
		return err
	}

	return nil
}

func (d *qemu) getPCIHotplug() (string, error) {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return "", err
	}

	// Get the current PCI devices.
	devices, err := monitor.QueryPCI()
	if err != nil {
		return "", err
	}

	for _, dev := range devices {
		// Skip built-in devices.
		if dev.DevID == "" || dev.DevID == "qemu_iommu" {
			continue
		}

		// Skip used bridges.
		if len(dev.Bridge.Devices) > 0 {
			continue
		}

		// Found an empty slot.
		return dev.DevID, nil
	}

	return "", errors.New("No available PCI hotplug slots could be found")
}

// deviceAttachPCI live attaches a generic PCI device to the instance.
func (d *qemu) deviceAttachPCI(deviceName string, configCopy map[string]string, pciConfig []deviceConfig.RunConfigItem) error {
	reverter := revert.New()
	defer reverter.Fail()

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	// Get the device config.
	var devName, pciSlotName, pciIOMMUGroup string
	for _, pciItem := range pciConfig {
		switch pciItem.Key {
		case "devName":
			devName = pciItem.Value
		case "pciSlotName":
			pciSlotName = pciItem.Value
		case "pciIOMMUGroup":
			pciIOMMUGroup = pciItem.Value
		}
	}

	// PCIe and PCI require a port device name to hotplug the NIC into.
	_, qemuBus, err := d.QemuArchConfig()
	if err != nil {
		return err
	}

	if !slices.Contains([]string{"pcie", "pci"}, qemuBus) {
		return errors.New("Attempting PCI passthrough on a non-PCI system")
	}

	// Try to get a PCI address for hotplugging.
	pciDeviceName, err := d.getPCIHotplug()
	if err != nil {
		return err
	}

	qemuDev := make(map[string]any)
	escapedDeviceName := linux.PathNameEncode(devName)

	d.logger.Debug("Using PCI bus device to hotplug NIC into", logger.Ctx{"device": deviceName, "port": pciDeviceName})

	qemuDev["bus"] = pciDeviceName
	qemuDev["addr"] = "00.0"
	qemuDev["driver"] = "vfio-pci"
	qemuDev["id"] = fmt.Sprintf("%s%s", qemuDeviceIDPrefix, escapedDeviceName)
	qemuDev["host"] = pciSlotName

	if d.state.OS.UnprivUser != "" {
		if pciIOMMUGroup == "" {
			return errors.New("No PCI IOMMU group supplied")
		}

		vfioGroupFile := fmt.Sprintf("/dev/vfio/%s", pciIOMMUGroup)
		err := os.Chown(vfioGroupFile, int(d.state.OS.UnprivUID), -1)
		if err != nil {
			return fmt.Errorf("Failed to chown vfio group device %q: %w", vfioGroupFile, err)
		}
	}

	err = monitor.AddDevice(qemuDev)
	if err != nil {
		return fmt.Errorf("Failed setting up device %q: %w", devName, err)
	}

	return nil
}

// deviceStop loads a new device and calls its Stop() function.
func (d *qemu) deviceStop(dev device.Device, instanceRunning bool, _ string) error {
	configCopy := dev.Config()
	l := d.logger.AddContext(logger.Ctx{"device": dev.Name(), "type": configCopy["type"]})
	l.Debug("Stopping device")

	if instanceRunning && !dev.CanHotPlug() {
		return errors.New("Device cannot be stopped when instance is running")
	}

	// The root disk device can't be hot-unplugged.
	if instanceRunning && internalInstance.IsRootDiskDevice(configCopy) {
		return errors.New("Root disk device cannot be detached from a running instance")
	}

	runConf, err := dev.Stop()
	if err != nil {
		return err
	}

	if instanceRunning {
		// Detach NIC from running instance.
		if configCopy["type"] == "nic" {
			for _, usbDev := range runConf.USBDevice {
				err = d.deviceDetachUSB(usbDev)
				if err != nil {
					return err
				}
			}

			err = d.deviceDetachNIC(dev.Name())
			if err != nil {
				return err
			}

			// QEMU only supports the failover mechanism on PCIe.
			if len(runConf.FailoverNetworkInterface) > 0 {
				err = d.deviceDetachNIC(dev.Name() + "/failover")
				if err != nil {
					return err
				}
			}
		}

		// Detach USB from running instance.
		if configCopy["type"] == "usb" && runConf != nil {
			for _, usbDev := range runConf.USBDevice {
				err = d.deviceDetachUSB(usbDev)
				if err != nil {
					return err
				}
			}
		}

		// Detach disk from running instance.
		if configCopy["type"] == "disk" {
			if configCopy["path"] != "" {
				err = d.deviceDetachPath(dev.Name(), configCopy)
				if err != nil {
					return err
				}
			} else {
				err = d.deviceDetachBlockDevice(dev.Name(), configCopy)
				if err != nil {
					return err
				}
			}
		}

		// Detach generic PCI device from running instance.
		if configCopy["type"] == "pci" {
			err = d.deviceDetachPCI(dev.Name())
			if err != nil {
				return err
			}
		}

		// Record where the device was unplugged from, the device itself is gone by now.
		monitor, err := d.qmpConnect()
		if err == nil {
			err = d.saveDeviceAddresses(monitor)
		}

		if err != nil {
			l.Warn("Failed recording device addresses", logger.Ctx{"err": err})
		}
	}

	if runConf != nil {
		// Run post stop hooks irrespective of run state of instance.
		err = d.runHooks(runConf.PostHooks)
		if err != nil {
			return err
		}
	}

	return nil
}

// deviceDetachNIC detaches a NIC device from a running instance.
func (d *qemu) deviceDetachNIC(deviceName string) error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	escapedDeviceName := linux.PathNameEncode(deviceName)
	deviceID := fmt.Sprintf("%s%s", qemuDeviceIDPrefix, escapedDeviceName)
	netDevID := fmt.Sprintf("%s%s", qemuNetDevIDPrefix, escapedDeviceName)

	// Request removal of device.
	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return fmt.Errorf("Failed removing NIC device: %w", err)
	}

	err = monitor.RemoveNIC(netDevID)
	if err != nil {
		return err
	}

	_, qemuBus, err := d.QemuArchConfig()
	if err != nil {
		return err
	}

	if slices.Contains([]string{"pcie", "pci"}, qemuBus) {
		// Wait until the device is actually removed (or we timeout waiting).
		waitDuration := time.Duration(time.Second * time.Duration(10))
		waitUntil := time.Now().Add(waitDuration)
		for {
			devExists, err := monitor.CheckPCIDevice(deviceID)
			if err != nil {
				return fmt.Errorf("Failed getting PCI devices to check for NIC detach: %w", err)
			}

			if !devExists {
				break
			}

			if time.Now().After(waitUntil) {
				return fmt.Errorf("Failed to detach NIC after %v", waitDuration)
			}

			d.logger.Debug("Waiting for NIC device to be detached", logger.Ctx{"device": deviceName})
			time.Sleep(time.Second * time.Duration(2))
		}
	}

	return nil
}

// deviceDetachPCI detaches a generic PCI device from a running instance.
func (d *qemu) deviceDetachPCI(deviceName string) error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	escapedDeviceName := linux.PathNameEncode(deviceName)
	deviceID := fmt.Sprintf("%s%s", qemuDeviceIDPrefix, escapedDeviceName)

	// Request removal of device.
	err = monitor.RemoveDevice(deviceID)
	if err != nil {
		return fmt.Errorf("Failed removing PCI device: %w", err)
	}

	_, qemuBus, err := d.QemuArchConfig()
	if err != nil {
		return err
	}

	if slices.Contains([]string{"pcie", "pci"}, qemuBus) {
		// Wait until the device is actually removed (or we timeout waiting).
		waitDuration := time.Duration(time.Second * time.Duration(10))
		waitUntil := time.Now().Add(waitDuration)
		for {
			devExists, err := monitor.CheckPCIDevice(deviceID)
			if err != nil {
				return fmt.Errorf("Failed getting PCI devices to check for detach: %w", err)
			}

			if !devExists {
				break
			}

			if time.Now().After(waitUntil) {
				return fmt.Errorf("Failed to detach PCI device after %v", waitDuration)
			}

			d.logger.Debug("Waiting for PCI device to be detached", logger.Ctx{"device": deviceName})
			time.Sleep(time.Second * time.Duration(2))
		}
	}

	return nil
}

func (d *qemu) monitorPath() string {
	return filepath.Join(d.RunPath(), "qemu.monitor")
}

func (d *qemu) nvramPath() string {
	return filepath.Join(d.Path(), "qemu.nvram")
}

// nvramFileName returns the name of the UEFI variables file the qemu.nvram symlink points to.
func (d *qemu) nvramFileName() (string, error) {
	target, err := os.Readlink(d.nvramPath())
	if err != nil {
		return "", err
	}

	// The volume content isn't trusted, only a firmware variables name may be used.
	name := filepath.Base(target)
	names, err := d.nvramRunNames()
	if err != nil {
		return "", err
	}

	if !slices.Contains(names, name) {
		return "", fmt.Errorf("Unexpected UEFI variables file name %q", name)
	}

	return name, nil
}

// nvramRunPath returns the local copy of the UEFI variables used while the VM runs.
func (d *qemu) nvramRunPath() (string, error) {
	name, err := d.nvramFileName()
	if err != nil {
		return "", err
	}

	return filepath.Join(d.RunPath(), name), nil
}

// nvramEditPath returns the copy of the UEFI variables that reads and writes must go through.
func (d *qemu) nvramEditPath() string {
	runPath, err := d.nvramRunPath()
	if err == nil && mirror.Active(d.RunPath()) && util.PathExists(runPath) {
		return runPath
	}

	return d.nvramPath()
}

// nvramRunNames returns the possible file names of the local copy of the UEFI variables.
func (d *qemu) nvramRunNames() ([]string, error) {
	firmwares, err := edk2.GetArchitectureFirmwarePairs(d.architecture)
	if err != nil {
		return nil, err
	}

	names := []string{}
	for _, firmware := range firmwares {
		if firmware.Vars == "" {
			continue
		}

		name := filepath.Base(firmware.Vars)
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	return names, nil
}

// removeNvramRunCopies deletes every local copy of the UEFI variables.
func (d *qemu) removeNvramRunCopies() error {
	names, err := d.nvramRunNames()
	if err != nil {
		return err
	}

	for _, name := range names {
		err = os.Remove(filepath.Join(d.RunPath(), name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	return nil
}

// nvramMaxSize returns the size of the largest UEFI variables template, which no copy of them exceeds.
func (d *qemu) nvramMaxSize() (int64, error) {
	firmwares, err := edk2.GetArchitectureFirmwarePairs(d.architecture)
	if err != nil {
		return 0, err
	}

	var maxSize int64
	for _, firmware := range firmwares {
		if firmware.Vars == "" {
			continue
		}

		fi, err := os.Stat(firmware.Vars)
		if err != nil {
			continue
		}

		maxSize = max(maxSize, fi.Size())
	}

	return maxSize, nil
}

// startNvramMirror mirrors the local copy of the UEFI variables back to the instance volume.
func (d *qemu) startNvramMirror(seed bool) error {
	_, err := os.Lstat(d.nvramPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	name, err := d.nvramFileName()
	if err != nil {
		return err
	}

	runPath := filepath.Join(d.RunPath(), name)

	if seed {
		// The instance volume may hold anything and the run path is usually a tmpfs.
		maxSize, err := d.nvramMaxSize()
		if err != nil {
			return err
		}

		// Copy the file itself rather than going through the qemu.nvram symlink.
		err = mirror.SeedFile(filepath.Join(d.Path(), name), runPath, maxSize)
		if err != nil {
			return fmt.Errorf("Failed copying NVRAM file: %w", err)
		}
	} else if !util.PathExists(runPath) {
		// Started by a version that ran QEMU directly on the instance volume.
		return nil
	}

	// Match every firmware variable file as the selected firmware may change while running.
	names, err := d.nvramRunNames()
	if err != nil {
		return err
	}

	return mirror.Start(d.RunPath(), d.Path(), func(fileName string) bool { return slices.Contains(names, fileName) })
}

// stopNvramMirror writes the UEFI variables back to the instance volume and drops the local copy.
func (d *qemu) stopNvramMirror() error {
	// Skip the final write when the volume is already read-only (live migration hand-over).
	err := mirror.Stop(d.RunPath())
	if err != nil && !errors.Is(err, unix.EROFS) {
		return err
	}

	return d.removeNvramRunCopies()
}

func (d *qemu) consolePath() string {
	return filepath.Join(d.RunPath(), "qemu.console")
}

func (d *qemu) spicePath() string {
	return filepath.Join(d.RunPath(), "qemu.spice")
}

func (d *qemu) nbdPath() string {
	return filepath.Join(d.RunPath(), "qemu.nbd")
}

// migrationIncomingPath returns the marker of a guest that a live migration is still receiving.
func (d *qemu) migrationIncomingPath() string {
	return filepath.Join(d.RunPath(), "migration.incoming")
}

func (d *qemu) migrateSockPath() string {
	return filepath.Join(d.RunPath(), "migrate.sock")
}

func (d *qemu) spiceConfig(fdFiles *[]*os.File) ([]cfg.Section, error) {
	// Reference the socket through a short /proc/self/fd path to handle
	// run paths that exceed the unix socket path limit.
	spiceDir, err := os.OpenFile(d.RunPath(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	spiceDirFD := d.addFileDescriptor(fdFiles, spiceDir)

	return []cfg.Section{{
		Name:    "spice",
		Comment: "SPICE",
		Entries: map[string]string{
			"unix":              "on",
			"disable-ticketing": "on",
			"addr":              fmt.Sprintf("/proc/self/fd/%d/qemu.spice", spiceDirFD),
		},
	}}, nil
}

// generateConfigShare generates the config share directory that will be exported to the VM via
// a 9P share. Due to the unknown size of templates inside the images this directory is created
// inside the VM's config volume so that it can be restricted by quota.
// Requires the instance be mounted before calling this function.
func (d *qemu) generateConfigShare() error {
	configDrivePath := filepath.Join(d.Path(), "config")

	// Create config drive dir if doesn't exist, if it does exist, leave it around so we don't regenerate all
	// files causing unnecessary config drive snapshot usage.
	err := os.MkdirAll(configDrivePath, 0o500)
	if err != nil {
		return err
	}

	guestOS := d.GuestOS()
	if guestOS == osinfo.UnknownOS {
		guestOS = osinfo.Linux
	}

	// Windows doesn't handle shares.
	if guestOS != osinfo.Windows {
		// Add the VM agent loader.
		agentSrcPath, _ := exec.LookPath("incus-agent")
		if util.PathExists(os.Getenv("INCUS_AGENT_PATH")) {
			// Install incus-agent script (loads from agent share).
			agentFile, err := incusAgentLoader.ReadFile("agent-loader/incus-agent-" + string(guestOS))
			if err != nil {
				return err
			}

			err = os.WriteFile(filepath.Join(configDrivePath, "incus-agent"), agentFile, 0o700)
			if err != nil {
				return err
			}

			// Legacy support.
			_ = os.Remove(filepath.Join(configDrivePath, "lxd-agent"))
			if guestOS != osinfo.NetBSD {
				// NetBSD has a bug in its 9p driver when dealing with symbolic links.
				err = os.Symlink("incus-agent", filepath.Join(configDrivePath, "lxd-agent"))
				if err != nil {
					return err
				}
			}
		} else if agentSrcPath != "" {
			// Install agent into config drive dir if found.
			agentSrcPath, err = filepath.EvalSymlinks(agentSrcPath)
			if err != nil {
				return err
			}

			agentSrcInfo, err := os.Stat(agentSrcPath)
			if err != nil {
				return fmt.Errorf("Failed getting info for incus-agent source %q: %w", agentSrcPath, err)
			}

			agentInstallPath := filepath.Join(configDrivePath, "incus-agent")
			agentNeedsInstall := true

			if util.PathExists(agentInstallPath) {
				agentInstallInfo, err := os.Stat(agentInstallPath)
				if err != nil {
					return fmt.Errorf("Failed getting info for existing incus-agent install %q: %w", agentInstallPath, err)
				}

				if agentInstallInfo.ModTime().Equal(agentSrcInfo.ModTime()) && agentInstallInfo.Size() == agentSrcInfo.Size() {
					agentNeedsInstall = false
				}
			}

			// Only install the agent into config drive if the existing one is different to the source one.
			// Otherwise we would end up copying it again and this can cause unnecessary snapshot usage.
			if agentNeedsInstall {
				d.logger.Debug("Installing incus-agent", logger.Ctx{"srcPath": agentSrcPath, "installPath": agentInstallPath})
				err = internalUtil.FileCopy(agentSrcPath, agentInstallPath)
				if err != nil {
					return err
				}

				err = os.Chmod(agentInstallPath, 0o500)
				if err != nil {
					return err
				}

				err = os.Chown(agentInstallPath, 0, 0)
				if err != nil {
					return err
				}

				// Ensure we copy the source file's timestamps so they can be used for comparison later.
				err = os.Chtimes(agentInstallPath, agentSrcInfo.ModTime(), agentSrcInfo.ModTime())
				if err != nil {
					return fmt.Errorf("Failed setting incus-agent timestamps: %w", err)
				}
			} else {
				d.logger.Debug("Skipping incus-agent install as unchanged", logger.Ctx{"srcPath": agentSrcPath, "installPath": agentInstallPath})
			}

			// Legacy support.
			_ = os.Remove(filepath.Join(configDrivePath, "lxd-agent"))
			if guestOS != osinfo.NetBSD {
				// NetBSD has a bug in its 9p driver when dealing with symbolic links.
				err = os.Symlink("incus-agent", filepath.Join(configDrivePath, "lxd-agent"))
				if err != nil {
					return err
				}
			}
		} else {
			d.logger.Warn("incus-agent not found, skipping its inclusion in the VM config drive", logger.Ctx{"err": err})
		}
	}

	agentCert, agentKey, clientCert, _, err := d.generateAgentCert()
	if err != nil {
		return err
	}

	err = os.WriteFile(filepath.Join(configDrivePath, "server.crt"), []byte(clientCert), 0o400)
	if err != nil {
		return err
	}

	err = os.WriteFile(filepath.Join(configDrivePath, "agent.crt"), []byte(agentCert), 0o400)
	if err != nil {
		return err
	}

	err = os.WriteFile(filepath.Join(configDrivePath, "agent.key"), []byte(agentKey), 0o400)
	if err != nil {
		return err
	}

	// OS-specific configuration.
	switch guestOS {
	case osinfo.FreeBSD:
		// rc.d service.
		err = os.MkdirAll(filepath.Join(configDrivePath, "rc.d"), 0o500)
		if err != nil {
			return err
		}

		// rc.d service for incus-agent.
		agentFile, err := incusAgentLoader.ReadFile("agent-loader/rc.d-freebsd/incus-agent")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "rc.d", "incus-agent"), agentFile, 0o500)
		if err != nil {
			return err
		}

		// Setup script for incus-agent that is executed by the incus-agent service before starting.
		// The script sets up a temporary mount point, copies data from the mount (including incus-agent binary),
		// and then unmounts it. It also ensures appropriate permissions for the Incus agent's runtime directory.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/incus-agent-setup-freebsd")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "incus-agent-setup"), agentFile, 0o500)
		if err != nil {
			return err
		}

		// Install script for manual installs.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/install-freebsd.sh")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "install.sh"), agentFile, 0o500)
		if err != nil {
			return err
		}

	case osinfo.Linux:
		// Systemd units.
		err = os.MkdirAll(filepath.Join(configDrivePath, "systemd"), 0o500)
		if err != nil {
			return err
		}

		// Systemd unit for incus-agent. It ensures the incus-agent is copied from the shared filesystem before it is
		// started. The service is triggered dynamically via udev rules when certain virtio-ports are detected,
		// rather than being enabled at boot.
		agentFile, err := incusAgentLoader.ReadFile("agent-loader/systemd/incus-agent.service")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "systemd", "incus-agent.service"), agentFile, 0o400)
		if err != nil {
			return err
		}

		// Setup script for incus-agent that is executed by the incus-agent systemd unit before incus-agent is started.
		// The script sets up a temporary mount point, copies data from the mount (including incus-agent binary),
		// and then unmounts it. It also ensures appropriate permissions for the Incus agent's runtime directory.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/incus-agent-setup-linux")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "systemd", "incus-agent-setup"), agentFile, 0o500)
		if err != nil {
			return err
		}

		err = os.MkdirAll(filepath.Join(configDrivePath, "udev"), 0o500)
		if err != nil {
			return err
		}

		// Udev rules to start the incus-agent.service when QEMU serial devices (symlinks in virtio-ports) appear.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/systemd/incus-agent.rules")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "udev", "99-incus-agent.rules"), agentFile, 0o400)
		if err != nil {
			return err
		}

		// Install script for manual installs.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/install-linux.sh")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "install.sh"), agentFile, 0o700)
		if err != nil {
			return err
		}

	case osinfo.MacOS:
		// Launchd daemons.
		err = os.MkdirAll(filepath.Join(configDrivePath, "launchd"), 0o500)
		if err != nil {
			return err
		}

		// Launchd daemon for incus-agent.
		agentFile, err := incusAgentLoader.ReadFile("agent-loader/launchd/org.linuxcontainers.incus.macos-agent.plist")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "launchd", "org.linuxcontainers.incus.macos-agent.plist"), agentFile, 0o644)
		if err != nil {
			return err
		}

		// Setup script for incus-agent that is executed by launchd. For convenience, this script also
		// launches the agent. Because of Apple TCC, sh must be given full disk access in the relevant
		// system settings page. Other than that, this agent behaves roughly the same as the Linux one.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/incus-agent-setup-macos")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "incus-agent-setup"), agentFile, 0o500)
		if err != nil {
			return err
		}

		// Install script for manual installs.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/install-macos.sh")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "install.sh"), agentFile, 0o700)
		if err != nil {
			return err
		}

	case osinfo.NetBSD:
		// rc.d service.
		err = os.MkdirAll(filepath.Join(configDrivePath, "rc.d"), 0o500)
		if err != nil {
			return err
		}

		// rc.d service for incus-agent.
		agentFile, err := incusAgentLoader.ReadFile("agent-loader/rc.d-netbsd/incus-agent")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "rc.d", "incus-agent"), agentFile, 0o500)
		if err != nil {
			return err
		}

		// Setup script for incus-agent that is executed by the incus-agent service before starting.
		// The script sets up a temporary mount point, copies data from the mount (including incus-agent binary),
		// and then unmounts it. It also ensures appropriate permissions for the Incus agent's runtime directory.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/incus-agent-setup-netbsd")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "incus-agent-setup"), agentFile, 0o500)
		if err != nil {
			return err
		}

		// Install script for manual installs.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/install-netbsd.sh")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "install.sh"), agentFile, 0o500)
		if err != nil {
			return err
		}

	case osinfo.Windows:
		// Setup script for incus-agent that is executed by Service Control Manager (SCM). Since by
		// default Windows cannot run a PowerShell script as a service without the help of a third
		// party, a bat file is used to then execute the PowerShell script doing the job.
		agentFile, err := incusAgentLoader.ReadFile("agent-loader/incus-agent-setup.ps1")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "incus-agent-setup.ps1"), agentFile, 0o500)
		if err != nil {
			return err
		}

		// Install script for manual installs.
		agentFile, err = incusAgentLoader.ReadFile("agent-loader/install.ps1")
		if err != nil {
			return err
		}

		err = os.WriteFile(filepath.Join(configDrivePath, "install.ps1"), agentFile, 0o700)
		if err != nil {
			return err
		}
	}

	// Templated files.
	templateFilesPath := filepath.Join(configDrivePath, "files")

	// Clear path and recreate.
	_ = os.RemoveAll(templateFilesPath)
	err = os.MkdirAll(templateFilesPath, 0o500)
	if err != nil {
		return err
	}

	// Template anything that needs templating.
	if d.localConfig["volatile.apply_template"] != "" {
		// Run any template that needs running.
		err = d.templateApplyNow(instance.TemplateTrigger(d.localConfig["volatile.apply_template"]), templateFilesPath)
		if err != nil {
			return err
		}
	}

	err = d.templateApplyNow("start", templateFilesPath)
	if err != nil {
		return err
	}

	// Copy the template metadata itself too.
	metaPath := filepath.Join(d.Path(), "metadata.yaml")
	if util.PathExists(metaPath) {
		err = internalUtil.FileCopy(metaPath, filepath.Join(templateFilesPath, "metadata.yaml"))
		if err != nil {
			return err
		}
	}

	// Only Linux guests support dynamic NIC configuration.
	if guestOS == osinfo.Linux {
		// Clear NICConfigDir to ensure that no leftover configuration is erroneously applied by the agent.
		nicConfigPath := filepath.Join(configDrivePath, deviceConfig.NICConfigDir)
		_ = os.RemoveAll(nicConfigPath)
		err = os.MkdirAll(nicConfigPath, 0o500)
		if err != nil {
			return err
		}

		// Add the NIC config.
		if util.IsTrue(d.expandedConfig["agent.nic_config"]) {
			sortedDevices := d.expandedDevices.Sorted()
			for _, entry := range sortedDevices {
				if entry.Config["type"] != "nic" {
					continue // Only keep NIC devices.
				}

				dev, err := d.FillNetworkDevice(entry.Name, entry.Config)
				if err != nil {
					return err
				}

				err = d.writeNICDevConfig(dev["mtu"], entry.Name, dev["name"], dev["hwaddr"])
				if err != nil {
					return fmt.Errorf("Failed writing NIC config for device %q: %w", entry.Name, err)
				}
			}
		}

		// Writing the connection info the config drive allows the agent to start /dev/incus very
		// early. This is important for systemd services which want or require /dev/incus/sock.
		connInfo, err := d.getAgentConnectionInfo()
		if err != nil {
			return err
		}

		if connInfo != nil {
			err = d.saveConnectionInfo(connInfo)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (d *qemu) templateApplyNow(trigger instance.TemplateTrigger, path string) error {
	// If there's no metadata, just return.
	fname := filepath.Join(d.Path(), "metadata.yaml")
	if !util.PathExists(fname) {
		return nil
	}

	// Parse the metadata.
	content, err := readRegularFileInRoot(d.Path(), "metadata.yaml")
	if err != nil {
		return fmt.Errorf("Failed to read metadata: %w", err)
	}

	metadata := &api.ImageMetadata{}
	err = yaml.Load(content, metadata)
	if err != nil {
		return fmt.Errorf("Could not parse %s: %w", fname, err)
	}

	// Figure out the instance architecture.
	arch, err := osarch.ArchitectureName(d.architecture)
	if err != nil {
		arch, err = osarch.ArchitectureName(d.state.OS.Architectures[0])
		if err != nil {
			return fmt.Errorf("Failed to detect system architecture: %w", err)
		}
	}

	// Generate the instance metadata.
	instanceMeta := make(map[string]string)
	instanceMeta["name"] = d.name
	instanceMeta["type"] = "virtual-machine"
	instanceMeta["architecture"] = arch

	if d.ephemeral {
		instanceMeta["ephemeral"] = "true"
	} else {
		instanceMeta["ephemeral"] = "false"
	}

	// Open the output directory as an os.Root so all template writes stay confined to it.
	outputRoot, err := os.OpenRoot(path)
	if err != nil {
		return fmt.Errorf("Failed to open template output path: %w", err)
	}

	defer logger.WarnOnError(outputRoot.Close, "Failed to close template output path")

	// Go through the templates.
	for tplPath, tpl := range metadata.Templates {
		err = func(tplPath string, tpl *api.ImageMetadataTemplate) error {
			if tpl == nil {
				return fmt.Errorf("Template %q has no definition", tplPath)
			}

			var w *os.File

			// Check if the template should be applied now.
			found := slices.Contains(tpl.When, string(trigger))

			if !found {
				return nil
			}

			// Perform some early security checks on the template itself.
			if filepath.Base(tpl.Template) != tpl.Template {
				return errors.New("Template path is attempting to read outside of template directory")
			}

			tplDirStat, err := os.Lstat(d.TemplatesPath())
			if err != nil {
				return fmt.Errorf("Couldn't access template directory: %w", err)
			}

			if !tplDirStat.IsDir() {
				return errors.New("Template directory isn't a regular directory")
			}

			tplFileStat, err := os.Lstat(filepath.Join(d.TemplatesPath(), tpl.Template))
			if err != nil {
				return fmt.Errorf("Couldn't access template file: %w", err)
			}

			if !tplFileStat.Mode().IsRegular() {
				return errors.New("Template file isn't a regular file")
			}

			// Create the file itself.
			w, err = outputRoot.Create(fmt.Sprintf("%s.out", tpl.Template))
			if err != nil {
				return err
			}

			// Fix ownership and mode.
			err = w.Chmod(0o644)
			if err != nil {
				return err
			}

			defer logger.WarnOnErrorExcept(w.Close, []error{os.ErrClosed}, "Failed to close file")

			// Read the template.
			tplString, err := os.ReadFile(filepath.Join(d.TemplatesPath(), tpl.Template))
			if err != nil {
				return fmt.Errorf("Failed to read template file: %w", err)
			}

			configGet := func(confKey, confDefault *pongo2.Value) *pongo2.Value {
				val, ok := d.expandedConfig[confKey.String()]
				if !ok {
					return confDefault
				}

				return pongo2.AsValue(strings.TrimRight(val, "\r\n"))
			}

			// Render the template.
			err = internalUtil.RenderTemplateFile(w, string(tplString), pongo2.Context{
				"trigger":    trigger,
				"path":       tplPath,
				"container":  instanceMeta, // FIXME: remove once most images have moved away.
				"instance":   instanceMeta,
				"config":     d.expandedConfig,
				"devices":    d.expandedDevices,
				"properties": tpl.Properties,
				"config_get": configGet,
			})
			if err != nil {
				return fmt.Errorf("Failed to render template: %w", err)
			}

			return w.Close()
		}(tplPath, tpl)
		if err != nil {
			return err
		}
	}

	return nil
}

// deviceBootPriorities returns a map keyed on device name containing the boot index to use.
// Qemu tries to boot devices in order of boot index (lowest first).
func (d *qemu) deviceBootPriorities(base int) (map[string]int, error) {
	type devicePrios struct {
		Name     string
		BootPrio uint32
	}

	devices := []devicePrios{}

	for _, dev := range d.expandedDevices.Sorted() {
		devType := dev.Config["type"]
		if devType != "disk" && devType != "nic" {
			continue
		}

		bootPrio := uint32(0) // Default to lowest priority.
		confPrio := dev.Config["boot.priority"]
		if confPrio == "skip" || confPrio == "" && devType == "nic" {
			continue
		}

		if confPrio != "" {
			prio, err := strconv.ParseInt(confPrio, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("Invalid boot.priority for device %q: %w", dev.Name, err)
			}

			bootPrio = uint32(prio)
		} else if dev.Config["path"] == "/" {
			bootPrio = 1 // Set boot priority of root disk higher than any device without a boot prio.
		}

		devices = append(devices, devicePrios{Name: dev.Name, BootPrio: bootPrio})
	}

	// Sort devices by priority (use SliceStable so that devices with the same boot priority stay in the same
	// order each boot based on the device order provided by the d.expandedDevices.Sorted() function).
	// This is important because as well as providing a predictable boot index order, the boot index number can
	// also be used for other properties (such as disk SCSI ID) which can result in it being given different
	// device names inside the guest based on the device order.
	sort.SliceStable(devices, func(i, j int) bool { return devices[i].BootPrio > devices[j].BootPrio })

	sortedDevs := make(map[string]int, len(devices))
	for bootIndex, dev := range devices {
		sortedDevs[dev.Name] = bootIndex + base
	}

	return sortedDevs, nil
}

func (d *qemu) getStartupRTCAdjustment() time.Duration {
	// Get the current values.
	adjustment := d.parseRTC("volatile.vm.rtc_adjustment")
	offset := d.parseRTC("volatile.vm.rtc_offset")

	// Reset to handle new VM-generated updates.
	adjustment += offset
	offset = 0

	changes := map[string]string{
		"volatile.vm.rtc_adjustment": strconv.Itoa(adjustment),
		"volatile.vm.rtc_offset":     strconv.Itoa(offset),
	}

	err := d.VolatileSet(changes)
	if err != nil {
		d.logger.Error("Failed to set RTC change offset", logger.Ctx{"changes": changes, "err": err})
	}

	return time.Duration(adjustment) * time.Second
}

func (d *qemu) parseRTC(key string) int {
	offset := 0

	val, ok := d.localConfig[key]
	if ok {
		var err error

		offset, err = strconv.Atoi(val)
		if err != nil {
			offset = 0
			d.logger.Error("Failed to parse RTC volatile key")
		}
	}

	return offset
}

// onRTCChange saves rtc change.
func (d *qemu) onRTCChange(change int) error {
	offset := d.parseRTC("volatile.vm.rtc_offset")
	if offset != change {
		changes := map[string]string{"volatile.vm.rtc_offset": strconv.Itoa(change)}
		err := d.VolatileSet(changes)
		if err != nil {
			d.logger.Error("Failed to set rtc change offset ", logger.Ctx{"changes": changes, "err": err})
		}

		return err
	}

	return nil
}

// gpuNativeContextConfig scans the device run configs for a virtio-gpu DRM native
// context GPU. It returns whether one is present, its resolved host DRM render node
// (which may be empty, meaning QEMU should use its default render node), and the
// host-visible blob window size in bytes for the device's hostmem property.
func (d *qemu) gpuNativeContextConfig(devConfs []*deviceConfig.RunConfig) (bool, string, string) {
	enabled := false
	rendernode := ""
	hostmem := ""

	for _, runConf := range devConfs {
		isNativeContext := false
		devRenderNode := ""
		devHostmem := ""

		for _, item := range runConf.GPUDevice {
			switch item.Key {
			case "gpuType":
				if item.Value == "native-context" {
					isNativeContext = true
				}

			case "rendernode":
				devRenderNode = item.Value

			case "hostmem":
				devHostmem = item.Value
			}
		}

		if isNativeContext {
			enabled = true
			if devRenderNode != "" {
				rendernode = devRenderNode
			}

			if devHostmem != "" {
				hostmem = devHostmem
			}
		}
	}

	return enabled, rendernode, hostmem
}

// generateQemuConfig generates the QEMU configuration.
func (d *qemu) generateQemuConfig(bs *qemuBootState, mountInfo *storagePools.MountInfo, busName string, vsockFD int, devConfs []*deviceConfig.RunConfig, fdFiles *[]*os.File, biosSet bool, kernelSet bool, isUKI bool) ([]monitorHook, error) {
	var monHooks []monitorHook

	guestOS := d.GuestOS()
	isNetBSD := guestOS == osinfo.NetBSD
	isWindows := guestOS == osinfo.Windows
	conf := qemuBase(&qemuBaseOpts{d.Architecture(), util.IsTrue(d.expandedConfig["security.iommu"]), bs.MachineType})

	// Set OS Specific qemu args.
	conf = append(conf, d.osVersionSpecificOptions()...)

	// Restrict the available syscalls.
	conf = append(conf, qemuSandbox()...)

	err := d.addCPUMemoryConfig(&conf, bs)
	if err != nil {
		return nil, err
	}

	// Allow disabling the UEFI firmware.
	if biosSet {
		d.logger.Warn("Starting VM without default firmware (BIOS overridden)")
	} else if kernelSet && !isUKI {
		d.logger.Info("Starting VM without default firmware (booting a non-UEFI kernel)")
	} else if d.architectureSupportsUEFI(d.architecture) {
		// Determine expected firmware.
		firmware, err := d.selectedFirmware()
		if err != nil {
			return nil, err
		}

		driveFirmwareOpts := qemuDriveFirmwareOpts{
			roPath: firmware.Code,
		}

		if firmware.Vars == "" {
			// Unified firmware images (e.g. AMD SEV) are loaded as a ROM.
			for i := range conf {
				if conf[i].Name == "machine" {
					conf[i].Entries["firmware"] = firmware.Code
					break
				}
			}
		} else {
			// Open the UEFI NVRAM file and pass it via file descriptor to QEMU.
			// This is so the QEMU process can still read/write the file after it has dropped its user privs.
			nvRAMPath, err := d.nvramRunPath()
			if err != nil {
				return nil, fmt.Errorf("Failed resolving NVRAM file: %w", err)
			}

			// QEMU opens the drive read-only first and then read-write, so pass one descriptor for each mode.
			for _, flags := range []int{os.O_RDONLY, os.O_RDWR} {
				nvRAMFile, err := os.OpenFile(nvRAMPath, flags, 0)
				if err != nil {
					return nil, fmt.Errorf("Failed opening NVRAM file: %w", err)
				}

				driveFirmwareOpts.nvramFDs = append(driveFirmwareOpts.nvramFDs, d.addFileDescriptor(fdFiles, nvRAMFile))
			}

			conf = append(conf, qemuDriveFirmware(&driveFirmwareOpts)...)
		}
	}

	// QMP socket. Reference it through a short /proc/self/fd path to handle
	// run paths that exceed the unix socket path limit.
	monitorDir, err := os.OpenFile(d.RunPath(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	monitorDirFD := d.addFileDescriptor(fdFiles, monitorDir)
	monitorPath := fmt.Sprintf("/proc/self/fd/%d/qemu.monitor", monitorDirFD)

	conf = append(conf, qemuControlSocket(&qemuControlSocketOpts{monitorPath})...)

	// Console output.
	conf = append(conf, qemuConsole()...)

	// VM core info (memory dump).
	if !util.IsTrue(d.expandedConfig["security.sev"]) && !slices.Contains([]int{osarch.ARCH_64BIT_POWERPC_LITTLE_ENDIAN, osarch.ARCH_64BIT_S390_BIG_ENDIAN}, d.architecture) {
		conf = append(conf, qemuCoreInfo()...)
	}

	// Setup the bus allocator.
	bus := qemuNewBus(busName, &conf)

	// Add IOMMU.
	if util.IsTrue(d.expandedConfig["security.iommu"]) && d.architectureSupportsUEFI(d.architecture) {
		devBus, devAddr, multi := bus.allocateDirect()
		iommuOpts := qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		}

		conf = append(conf, qemuIOMMU(&iommuOpts, isWindows)...)
	}

	// Now add the fixed set of devices. The multi-function groups used for these fixed internal devices are
	// specifically chosen to ensure that we consume exactly 4 PCI bus ports (on PCIe bus). This ensures that
	// the first user device NIC added will use the 5th PCI bus port and will be consistently named enp5s0
	// on PCIe (which we need to maintain compatibility with network configuration in our existing VM images).
	// It's also meant to group all low-bandwidth internal devices onto a single address. PCIe bus allows a
	// total of 256 devices, but this assumes 32 chassis * 8 function. By using VFs for the internal fixed
	// devices we avoid consuming a chassis for each one.
	devBus, devAddr, multi := bus.allocate(busFunctionGroupGeneric)
	balloonOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	conf = append(conf, qemuBalloon(&balloonOpts)...)

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	rngOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	conf = append(conf, qemuRNG(&rngOpts)...)

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	keyboardOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	conf = append(conf, qemuKeyboard(&keyboardOpts)...)

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	tabletOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	conf = append(conf, qemuTablet(&tabletOpts)...)

	// Existing vsock ID from volatile.
	vsockID, err := d.getVsockID()
	if err != nil {
		return nil, err
	}

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	vsockOpts := qemuVsockOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		vsockFD: vsockFD,
		vsockID: vsockID,
	}

	conf = append(conf, qemuVsock(&vsockOpts)...)

	info := DriverStatuses()[instancetype.VM].Info
	_, spice := info.Features["spice"]
	_, plan9 := info.Features["plan9"]
	_, virtioSound := info.Features["virtio-sound"]
	_, virtioVGA := info.Features["virtio-vga"]

	// NetBSD doesn’t support multiport VirtIO serial, and thus doesn’t support SPICE over a
	// serial port.
	spice = spice && !isNetBSD

	if spice {
		spiceConf, err := d.spiceConfig(fdFiles)
		if err != nil {
			return nil, err
		}

		conf = append(conf, spiceConf...)
	}

	devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
	serialOpts := qemuSerialOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		charDevName:      qemuSerialChardevName,
		ringbufSizeBytes: qmp.RingbufSize,
		spice:            spice,
		multiPort:        !isNetBSD,
	}

	conf = append(conf, qemuSerial(&serialOpts)...)

	// s390x doesn't really have USB.
	if d.architecture != osarch.ARCH_64BIT_S390_BIG_ENDIAN {
		devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
		usbOpts := qemuUSBOpts{
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
			ports:         qemuSparseUSBPorts,
			spice:         spice,
		}

		conf = append(conf, qemuUSB(&usbOpts)...)
	}

	// virtio-sound-pci devices can't be migrated and don't have a CCW equivalent.
	// NOTE: We can't use CanLiveMigrate during instance startup as the boot state hasn't yet been recorded.
	if virtioSound && !isWindows && util.IsFalseOrEmpty(d.expandedConfig["migration.stateful"]) && d.architecture != osarch.ARCH_64BIT_S390_BIG_ENDIAN {
		devBus, devAddr, multi = bus.allocate(busFunctionGroupGeneric)
		audioOpts := qemuAudioOpts{
			dev: qemuDevOpts{
				busName:       bus.name,
				devBus:        devBus,
				devAddr:       devAddr,
				multifunction: multi,
			},
			spice: spice,
		}

		conf = append(conf, qemuAudio(&audioOpts)...)
	}

	if util.IsTrue(d.expandedConfig["security.csm"]) {
		// Allocate a regular entry to keep things aligned normally (avoid NICs getting a different name).
		_, _, _ = bus.allocate(busFunctionGroupNone)

		// Allocate a direct entry so the SCSI controller can be seen by seabios.
		devBus, devAddr, multi = bus.allocateDirect()
	} else {
		devBus, devAddr, multi = bus.allocate(busFunctionGroupNone)
	}

	scsiOpts := qemuDevOpts{
		busName:       bus.name,
		devBus:        devBus,
		devAddr:       devAddr,
		multifunction: multi,
	}

	conf = append(conf, qemuIOThreads(bs.IOThreads)...)

	ioThread := ""
	if bs.IOThreads > 0 {
		ioThread = qemuIOThreadName(0)
	}

	conf = append(conf, qemuSCSI(&scsiOpts, bs.getSCSIQueues(), ioThread)...)

	// Export the config directory and agent as 9p drives when supported.
	if !isWindows && plan9 {
		devBus, devAddr, multi = bus.allocate(busFunctionGroup9p)
		driveConfig9pOpts := qemuDriveConfigOpts{
			dev: qemuDevOpts{
				busName:       bus.name,
				devBus:        devBus,
				devAddr:       devAddr,
				multifunction: multi,
			},
			name:     "config",
			protocol: "9p",
			path:     d.configDriveMountPath(),
		}

		conf = append(conf, qemuDriveConfig(&driveConfig9pOpts)...)

		// Pass in the agents if INCUS_AGENT_PATH is set.
		if util.PathExists(os.Getenv("INCUS_AGENT_PATH")) {
			devBus, devAddr, multi = bus.allocate(busFunctionGroup9p)
			driveConfig9pOpts := qemuDriveConfigOpts{
				dev: qemuDevOpts{
					busName:       bus.name,
					devBus:        devBus,
					devAddr:       devAddr,
					multifunction: multi,
				},
				name:     "agent",
				protocol: "9p",
				path:     os.Getenv("INCUS_AGENT_PATH"),
			}

			conf = append(conf, qemuDriveConfig(&driveConfig9pOpts)...)
		}
	}

	// If user has requested AMD SEV, check if supported and add to QEMU config.
	if util.IsTrue(d.expandedConfig["security.sev"]) {
		sevOpts, err := d.setupSEV(fdFiles)
		if err != nil {
			return nil, err
		}

		if sevOpts != nil {
			for i := range conf {
				if conf[i].Name == "machine" {
					conf[i].Entries["confidential-guest-support"] = "sev0"
					break
				}
			}

			conf = append(conf, qemuSEV(sevOpts)...)
		}
	}

	if util.IsTrue(d.expandedConfig["security.csm"]) {
		// Allocate a regular entry to keep things aligned normally (avoid NICs getting a different name).
		_, _, _ = bus.allocate(busFunctionGroupNone)

		// Allocate a direct entry so the GPU can be seen by seabios.
		devBus, devAddr, multi = bus.allocateDirect()
	} else {
		devBus, devAddr, multi = bus.allocate(busFunctionGroupNone)
	}

	// When any attached GPU device requests virtio-gpu DRM native context, the default
	// emulated GPU is switched to a GL-capable device with blob and native context
	// enabled rather than a plain virtio-gpu. This requires a recent QEMU.
	nativeContext, _, hostmem := d.gpuNativeContextConfig(devConfs)
	if nativeContext {
		qemuVer, err := d.version()
		if err != nil {
			return nil, fmt.Errorf("GPU native context requires a known QEMU version: %w", err)
		}

		qemuVer11, _ := version.NewDottedVersion("11.0.0")
		if qemuVer.Compare(qemuVer11) < 0 {
			return nil, fmt.Errorf("GPU native context requires QEMU 11.0.0 or newer (have %s)", qemuVer.String())
		}
	}

	gpuOpts := qemuGpuOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		architecture:  d.Architecture(),
		virtioVGA:     virtioVGA,
		nativeContext: nativeContext,
		hostmem:       hostmem,
	}

	conf = append(conf, qemuGPU(&gpuOpts)...)

	// Dynamic devices.
	base := 0
	if kernelSet {
		base = 1
	}

	bootIndexes, err := d.deviceBootPriorities(base)
	if err != nil {
		return nil, fmt.Errorf("Error calculating boot indexes: %w", err)
	}

	// Record the mounts we are going to do inside the VM using the agent.
	agentMounts := []instancetype.VMAgentMount{}

	// Put the devices back on the ports the guest knows them on.
	err = bus.restore(bs.PCIHotplug, bs.PCIVacated)
	if err != nil {
		return nil, err
	}

	// Size the NIC queues from the boot topology so a stateful restore matches the source.
	cpuCount := bs.CPUTopology.Sockets * bs.CPUTopology.Cores * bs.CPUTopology.Threads

	// These devices are sorted so that NICs are added first to ensure that the first NIC can use the 5th
	// PCIe bus port and will be consistently named enp5s0 for compatibility with network configuration in our
	// existing VM images. Even on non-PCIe buses having NICs first means that their names won't change when
	// other devices are added.
	for _, runConf := range devConfs {
		// Add drive devices.
		if len(runConf.Mounts) > 0 {
			for _, drive := range runConf.Mounts {
				var monHook monitorHook

				// Check if the user has overridden the bus.
				busName := "virtio-scsi"
				for _, opt := range drive.Opts {
					if !strings.HasPrefix(opt, "bus=") {
						continue
					}

					busName = strings.TrimPrefix(opt, "bus=")
					break
				}

				qemuDev := make(map[string]any)
				if slices.Contains([]string{"9p", "nvme", "virtio-blk", "virtiofs"}, busName) {
					// Allocate a PCI(e) port and write it to the config file so QMP can "hotplug" the
					// drive into it later.
					functionGroup := busFunctionGroupNone
					if busName == "9p" {
						functionGroup = busFunctionGroup9p
					}

					devBus, devAddr, multi := bus.allocateDevice(drive.DevName, functionGroup)

					// Populate the qemu device with port info.
					qemuDev["bus"] = devBus
					qemuDev["addr"] = devAddr
					qemuDev["multifunction"] = multi
				}

				scsiID, ok := bs.SCSIIDs[drive.DevName]
				if ok && busName == "virtio-scsi" {
					if scsiID < 0 || scsiID > 255 {
						return nil, fmt.Errorf("Invalid SCSI id %d for device %q in the boot state", scsiID, drive.DevName)
					}

					qemuDev["scsi-id"] = scsiID
				}

				if drive.TargetPath == "/" {
					monHook, err = d.addRootDriveConfig(qemuDev, mountInfo, bootIndexes, drive)
				} else if drive.FSType == "9p" {
					if busName == "9p" {
						conf = append(conf, d.driveDirConfig9p(qemuDev, bus.name, &agentMounts, drive)...)
					} else {
						monHook, err = d.addDriveDirConfigVirtiofs(qemuDev, &agentMounts, drive)
					}
				} else {
					monHook, err = d.addDriveConfig(qemuDev, bootIndexes, drive)
				}

				if err != nil {
					return nil, fmt.Errorf("Failed setting up disk device %q: %w", drive.DevName, err)
				}

				if monHook != nil {
					monHooks = append(monHooks, monHook)
				}
			}
		}

		// Add network device.
		if len(runConf.NetworkInterface) > 0 {
			qemuDev := make(map[string]any)
			busName := bus.name
			if runConf.UseUSBBus {
				busName = "usb"
				qemuDev["bus"] = "qemu_usb.0"
			} else if slices.Contains([]string{"pcie", "pci"}, busName) {
				// Allocate a PCI(e) port and write it to the config file so QMP can "hotplug" the
				// NIC into it later. If we have a failover NIC, it needs to be handled first.
				var devName string
				for _, nicItem := range runConf.NetworkInterface {
					if nicItem.Key == "devName" {
						devName = nicItem.Value
						break
					}
				}

				if len(runConf.FailoverNetworkInterface) > 0 {
					failoverDev := make(map[string]any)
					failoverBus, failoverAddr, failoverMulti := bus.allocateDevice(devName, busFunctionGroupNone)
					failoverDev["bus"] = failoverBus
					failoverDev["addr"] = failoverAddr
					if failoverMulti {
						failoverDev["multifunction"] = true
					}

					monHook, err := d.addNetDevConfig(busName, failoverDev, bootIndexes, runConf.FailoverNetworkInterface, cpuCount)
					if err != nil {
						return nil, err
					}

					monHooks = append(monHooks, monHook)
				}

				devBus, devAddr, multi := bus.allocateDevice(devName, busFunctionGroupNone)
				// Populate the qemu device with port info.
				qemuDev["bus"] = devBus
				qemuDev["addr"] = devAddr
				if multi {
					qemuDev["multifunction"] = true
				}
			}

			monHook, err := d.addNetDevConfig(busName, qemuDev, bootIndexes, runConf.NetworkInterface, cpuCount)
			if err != nil {
				return nil, err
			}

			monHooks = append(monHooks, monHook)
		}

		// Add GPU device.
		if len(runConf.GPUDevice) > 0 {
			err = d.addGPUDevConfig(&conf, bus, runConf.GPUDevice)
			if err != nil {
				return nil, err
			}
		}

		// Add PCI device.
		if len(runConf.PCIDevice) > 0 {
			err = d.addPCIDevConfig(&conf, bus, runConf.PCIDevice)
			if err != nil {
				return nil, err
			}
		}

		// Add USB devices.
		for _, usbDev := range runConf.USBDevice {
			monHook, err := d.addUSBDeviceConfig(usbDev)
			if err != nil {
				return nil, err
			}

			monHooks = append(monHooks, monHook)
		}

		// Add TPM device.
		if len(runConf.TPMDevice) > 0 {
			err = d.addTPMDeviceConfig(&conf, runConf.TPMDevice, fdFiles)
			if err != nil {
				return nil, err
			}
		}
	}

	// VM generation ID is only available on x86.
	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
		err = d.addVmgenDeviceConfig(&conf, d.localConfig["volatile.uuid.generation"])
		if err != nil {
			return nil, err
		}
	}

	// Add `fw_cfg` configuration.
	if d.architectureSupportsUEFI(d.architecture) {
		conf = append(conf, qemuFWCfg(&qemuFWCfgOpts{
			pxe: util.IsTrue(d.expandedConfig["boot.pxe"]),
		})...)
	}

	// Allocate the PCI slots for hotplug devices.
	bus.reserve()

	// A live migration target keeps the config drive as is, the running guest relies on it.
	if !isWindows && !d.IsLiveMigration() {
		// Write the agent mount config.
		agentMountJSON, err := json.Marshal(agentMounts)
		if err != nil {
			return nil, fmt.Errorf("Failed marshalling agent mounts to JSON: %w", err)
		}

		agentMountFile := filepath.Join(d.Path(), "config", "agent-mounts.json")
		err = os.WriteFile(agentMountFile, agentMountJSON, 0o400)
		if err != nil {
			return nil, fmt.Errorf("Failed writing agent mounts file: %w", err)
		}
	}

	// process any user-specified overrides
	confOverride, ok := d.expandedConfig["raw.qemu.conf"]
	if ok {
		d.conf, err = qemuRawCfgOverride(conf, confOverride, biosSet, kernelSet)
		if err != nil {
			return nil, err
		}
	} else {
		d.conf = conf
	}

	return monHooks, nil
}

// writeQemuConfigFile writes the QEMU config file.
// It writes the config file inside the VM's log path.
func (d *qemu) writeQemuConfigFile(configPath string) error {
	// Write the config file to disk.
	sb, err := qemuStringifyCfg(d.conf...)
	if err != nil {
		return err
	}

	return os.WriteFile(configPath, []byte(sb.String()), 0o640)
}

// getCPUOpts retrieves configuration options for virtualized CPUs and memory.
func (d *qemu) getCPUOpts(cpuInfo *qemuCPUTopology, memSizeBytes int64) (*qemuCPUOpts, error) {
	cpuOpts := qemuCPUOpts{
		architecture: d.architecture,
	}

	hostNodes := []uint64{}
	if cpuInfo.VCPUs == nil {
		if cpuInfo.Explicit {
			// An explicit CPU topology was requested, expose it verbatim to the guest.
			// This is incompatible with CPU hotplugging.
			cpuOpts.cpuSockets = cpuInfo.Sockets
			cpuOpts.cpuCores = cpuInfo.Cores
			cpuOpts.cpuThreads = cpuInfo.Threads
			cpuOpts.cpuCount = cpuInfo.Sockets * cpuInfo.Cores * cpuInfo.Threads
		} else if d.architectureSupportsCPUHotplug() {
			// If not pinning, default to exposing cores.
			// Only one CPU will be added here, as the others will be hotplugged during start.
			cpuOpts.cpuCount = 1
			cpuOpts.cpuCores = 1
			cpuOpts.cpuSockets = 1
			cpuOpts.cpuThreads = 1
		} else {
			cpuOpts.cpuCount = cpuInfo.Cores
			cpuOpts.cpuCores = cpuInfo.Cores
			cpuOpts.cpuSockets = 1
			cpuOpts.cpuThreads = 1
		}

		hostNodes = []uint64{0}

		// Handle NUMA restrictions.
		numaNodes := d.expandedConfig["limits.cpu.nodes"]
		if numaNodes != "" {
			if numaNodes == "balanced" {
				numaNodes = d.expandedConfig["volatile.cpu.nodes"]
			}

			// Parse the NUMA restriction.
			numaNodeSet, err := resources.ParseNumaNodeSet(numaNodes)
			if err != nil {
				return nil, err
			}

			cpuOpts.memoryHostNodes = numaNodeSet
		}
	} else {
		// Figure out socket-id/core-id/thread-id for all vcpus.
		vcpuSocket := map[uint64]uint64{}
		vcpuCore := map[uint64]uint64{}
		vcpuThread := map[uint64]uint64{}
		vcpu := uint64(0)
		for i := range cpuInfo.Sockets {
			for j := range cpuInfo.Cores {
				for k := range cpuInfo.Threads {
					vcpuSocket[vcpu] = uint64(i)
					vcpuCore[vcpu] = uint64(j)
					vcpuThread[vcpu] = uint64(k)
					vcpu++
				}
			}
		}

		// Prepare the NUMA map.
		numa := []qemuNumaEntry{}
		numaIDs := []uint64{}
		numaNode := uint64(0)
		for hostNode, entry := range cpuInfo.Nodes {
			hostNodes = append(hostNodes, hostNode)

			numaIDs = append(numaIDs, numaNode)
			for _, vcpu := range entry {
				numa = append(numa, qemuNumaEntry{
					node:   numaNode,
					socket: vcpuSocket[vcpu],
					core:   vcpuCore[vcpu],
					thread: vcpuThread[vcpu],
				})
			}

			numaNode++
		}

		// Prepare context.
		cpuOpts.cpuCount = len(cpuInfo.VCPUs)
		cpuOpts.cpuSockets = cpuInfo.Sockets
		cpuOpts.cpuCores = cpuInfo.Cores
		cpuOpts.cpuThreads = cpuInfo.Threads
		cpuOpts.cpuNumaNodes = numaIDs
		cpuOpts.cpuNumaMapping = numa
		cpuOpts.cpuNumaHostNodes = hostNodes
	}

	cpuOpts.hugepages = ""
	if util.IsTrue(d.expandedConfig["limits.memory.hugepages"]) {
		hugetlb, err := localUtil.HugepagesPath()
		if err != nil {
			return nil, err
		}

		cpuOpts.hugepages = hugetlb
	}

	// Determine per-node memory limit.
	memSizeMB := memSizeBytes / 1024 / 1024
	nodeMemory := memSizeMB
	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
		nodeMemory = memSizeMB / int64(len(hostNodes))
	}

	cpuOpts.memory = nodeMemory

	return &cpuOpts, nil
}

// sharedMemoryPreferred returns whether the guest memory should be shared ahead of any device needing it.
func (d *qemu) sharedMemoryPreferred() bool {
	// Nested virtualization suffers the most from shared memory not getting transparent huge pages.
	if util.IsTrue(d.expandedConfig["security.nesting"]) {
		return false
	}

	// Nothing can need shared memory when virtiofs can't be used.
	_, err := device.DiskVMVirtiofsSupported(d)

	return err == nil
}

// needsSharedMemory returns whether a device needs the guest memory to be shared with the host (vhost-user).
func (d *qemu) needsSharedMemory(devConfs []*deviceConfig.RunConfig) bool {
	for _, runConf := range devConfs {
		for _, mount := range runConf.Mounts {
			for _, opt := range mount.Opts {
				if strings.HasPrefix(opt, device.DiskVirtiofsdSockMountOpt+"=") {
					return true
				}
			}
		}
	}

	return false
}

// addCPUMemoryConfig adds the qemu config required for setting the number of virtualised CPUs and memory.
// If sb is nil then no config is written.
func (d *qemu) addCPUMemoryConfig(conf *[]cfg.Section, bs *qemuBootState) error {
	cpuOpts, err := d.getCPUOpts(bs.CPUTopology, bs.MemoryTopology.Base)
	if err != nil {
		return err
	}

	cpuOpts.cpuMaxCpus = bs.MaxCPUs
	cpuOpts.sharedMemory = !bs.MemoryTopology.Anonymous

	// A fixed topology is written verbatim, either due to CPU pinning or an explicit topology request.
	cpuFixedTopology := bs.CPUTopology.VCPUs != nil || bs.CPUTopology.Explicit

	*conf = append(*conf, qemuMemory(&qemuMemoryOpts{bs.MemoryTopology.Base / 1024 / 1024, bs.MemoryTopology.Max / 1024 / 1024})...)
	*conf = append(*conf, qemuCPU(cpuOpts, cpuFixedTopology)...)

	return nil
}

// addFileDescriptor adds a file path to the list of files to open and pass file descriptor to qemu.
// Returns the file descriptor number that qemu will receive.
func (d *qemu) addFileDescriptor(fdFiles *[]*os.File, file *os.File) int {
	// Append the tap device file path to the list of files to be opened and passed to qemu.
	*fdFiles = append(*fdFiles, file)
	return 2 + len(*fdFiles) // Use 2+fdFiles count, as first user file descriptor is 3.
}

// ImageMetadataDir returns the directory holding the metadata images of a stopped instance.
func ImageMetadataDir(instancePath string) string {
	return filepath.Join(instancePath, "image_metadata")
}

// imageMetadataDir returns the instance volume directory holding the metadata images while stopped.
func (d *qemu) imageMetadataDir() string {
	return ImageMetadataDir(d.Path())
}

// localImageMetadataDir returns the host-local directory the metadata images are used from while running.
func (d *qemu) localImageMetadataDir() string {
	return internalUtil.VarPath("virtual-machines-bitmaps", project.Instance(d.project.Name, d.name))
}

// imageMetadataPath returns the local metadata image path of a device.
func (d *qemu) imageMetadataPath(devName string) string {
	return filepath.Join(d.localImageMetadataDir(), fmt.Sprintf("%s.qcow2", devName))
}

// savedImageMetadataPath returns the metadata image path of a device within the instance volume.
func (d *qemu) savedImageMetadataPath(devName string) string {
	return filepath.Join(d.imageMetadataDir(), fmt.Sprintf("%s.qcow2", devName))
}

// saveImageMetadata moves the metadata images into the instance volume so the next start keeps their bitmaps.
func (d *qemu) saveImageMetadata() error {
	localDir := d.localImageMetadataDir()
	entries, err := os.ReadDir(localDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	// The local copies only describe the run that just ended.
	defer func() { _ = os.RemoveAll(localDir) }()

	savedDir := d.imageMetadataDir()
	err = os.MkdirAll(savedDir, 0o700)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".qcow2") {
			continue
		}

		err = mirror.CopyFile(filepath.Join(localDir, entry.Name()), filepath.Join(savedDir, entry.Name()))
		if err != nil {
			return err
		}
	}

	return nil
}

// isRBDPath checks whether a disk path refers to an RBD image rather than a local device.
func isRBDPath(path string) bool {
	return strings.HasPrefix(path, device.RBDFormatPrefix+device.RBDFormatSeparator)
}

// rbdBlockDev returns the QEMU block device options and keyring secret for an RBD image.
func rbdBlockDev(rbdPath string) (map[string]any, string, error) {
	poolName, imageName, opts, err := device.DiskParseRBDFormat(rbdPath)
	if err != nil {
		return nil, "", fmt.Errorf("Failed parsing rbd string: %w", err)
	}

	clusterName := storageDrivers.CephDefaultCluster
	userName := storageDrivers.CephDefaultUser
	blockDev := map[string]any{
		"driver": "rbd",
		"pool":   poolName,
		"image":  imageName,
	}

	// Scan & pass through options.
	for key, val := range opts {
		// We use 'id' where qemu uses 'user'.
		switch key {
		case "id":
			blockDev["user"] = val
			userName = val
		case "cluster":
			clusterName = val
		default:
			blockDev[key] = val
		}
	}

	// Parse the secret (QEMU runs unprivileged and can't read the keyring directly).
	secret, err := storageDrivers.CephKeyring(clusterName, userName)
	if err != nil {
		return nil, "", err
	}

	return blockDev, secret, nil
}

// rawImageOpts returns the qemu-img image options of a raw volume, local or RBD.
func rawImageOpts(rawPath string, prefix string) (string, error) {
	escape := func(s string) string {
		return strings.ReplaceAll(s, ",", ",,")
	}

	if isRBDPath(rawPath) {
		rbdDev, _, err := rbdBlockDev(rawPath)
		if err != nil {
			return "", err
		}

		imageOpts := []string{}
		for _, key := range []string{"driver", "pool", "image", "user", "conf"} {
			val, ok := rbdDev[key].(string)
			if ok {
				imageOpts = append(imageOpts, fmt.Sprintf("%s%s=%s", prefix, key, escape(val)))
			}
		}

		return strings.Join(imageOpts, ","), nil
	}

	fInfo, err := os.Stat(rawPath)
	if err != nil {
		return "", err
	}

	rawDriver := "file"
	if linux.IsBlockdev(fInfo.Mode()) {
		rawDriver = "host_device"
	}

	return fmt.Sprintf("%sdriver=%s,%sfilename=%s", prefix, rawDriver, prefix, escape(rawPath)), nil
}

// rawImageInfo returns the image information of a raw volume, local or RBD.
// The raw format is forced, as the content of the volume is tenant controlled.
func rawImageInfo(rawPath string) (*storageDrivers.ImageInfo, error) {
	if !isRBDPath(rawPath) {
		return storageDrivers.RawInfo(rawPath)
	}

	imageOpts, err := rawImageOpts(rawPath, "file.")
	if err != nil {
		return nil, err
	}

	imgJSON, err := subprocess.RunCommand("qemu-img", "info", "-U", "--output=json", "--image-opts", fmt.Sprintf("driver=raw,%s", imageOpts))
	if err != nil {
		return nil, err
	}

	imgInfo := storageDrivers.ImageInfo{}
	err = json.Unmarshal([]byte(imgJSON), &imgInfo)
	if err != nil {
		return nil, fmt.Errorf("Failed unmarshalling image info %q: %w", rawPath, err)
	}

	return &imgInfo, nil
}

// rawImageSize returns the size of a raw volume, local or RBD.
func rawImageSize(rawPath string) (int64, error) {
	if !isRBDPath(rawPath) {
		return storageDrivers.BlockDiskSizeBytes(rawPath)
	}

	imgInfo, err := rawImageInfo(rawPath)
	if err != nil {
		return -1, err
	}

	return int64(imgInfo.VirtualSize), nil
}

// isDependentDisk checks whether the named device is a dependent disk.
func (d *qemu) isDependentDisk(devName string) bool {
	found := false
	_ = d.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
		if dev.Name == devName {
			found = true
		}

		return nil
	})

	return found
}

// removeImageMetadata deletes a device's metadata image and its persistent bitmaps.
func (d *qemu) removeImageMetadata(devName string) error {
	_, err := d.mount()
	if err != nil {
		return err
	}

	defer func() { _ = d.unmount() }()

	err = os.Remove(d.savedImageMetadataPath(devName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	err = os.Remove(d.imageMetadataPath(devName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}

// ensureMetadataImage creates the metadata file if needed. The qcow2 argument must come from the
// volume config, never from the disk's own content, which the tenant controls.
func (d *qemu) ensureMetadataImage(rawPath string, devName string, qcow2 bool) (string, string, error) {
	if rawPath == "" {
		return "", "", errors.New("Raw disk path is empty")
	}

	if qcow2 {
		// Image is qcow2 already, don't touch anything
		return rawPath, "", nil
	}

	qcow2Dir := d.localImageMetadataDir()
	err := os.MkdirAll(qcow2Dir, 0o700)
	if err != nil {
		return "", "", fmt.Errorf("Failed creating metadata image directory: %w", err)
	}

	qcow2Path := d.imageMetadataPath(devName)
	savedPath := d.savedImageMetadataPath(devName)

	// Get size of disk block device.
	blockDiskSize, err := rawImageSize(rawPath)
	if err != nil {
		return "", "", fmt.Errorf("Error getting block device size %q: %w", rawPath, err)
	}

	// A copy saved by a clean stop is the only one that still matches the disk.
	if util.PathExists(savedPath) {
		// Bitmaps created by older releases can take more than the host is willing to copy and load.
		savedSize, err := fileDataSize(savedPath)
		if err != nil {
			return "", "", fmt.Errorf("Failed getting the size of metadata image %q: %w", savedPath, err)
		}

		maxSize := qemuMetadataImageMaxSize(blockDiskSize)
		if savedSize > maxSize {
			return "", "", fmt.Errorf("Saved metadata image %q is larger than expected (%s, maximum %s), the dirty bitmaps can be discarded with the %q repair action", savedPath, units.GetByteSizeStringIEC(savedSize, 2), units.GetByteSizeStringIEC(maxSize, 2), "discard-bitmaps")
		}

		err = mirror.CopyFile(savedPath, qcow2Path)
		if err != nil {
			return "", "", fmt.Errorf("Failed loading metadata image %q: %w", savedPath, err)
		}

		err = os.Remove(savedPath)
		if err != nil {
			return "", "", fmt.Errorf("Failed removing saved metadata image %q: %w", savedPath, err)
		}
	} else {
		err = os.Remove(qcow2Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", fmt.Errorf("Failed removing stale metadata image %q: %w", qcow2Path, err)
		}
	}

	// If we already have metadata image, then just use it
	if util.PathExists(qcow2Path) {
		imgInfo, err := storageDrivers.Qcow2Info(qcow2Path)
		if err != nil {
			return "", "", err
		}

		if imgInfo.Format != storageDrivers.BlockVolumeTypeQcow2 {
			return "", "", fmt.Errorf("Existing metadata image %q is not qcow2 (the %q repair action discards it)", qcow2Path, "discard-bitmaps")
		}

		// A metadata image never has a backing file, refuse one that names any.
		if imgInfo.BackingFilename != "" {
			return "", "", fmt.Errorf("Existing metadata image %q has a backing file (the %q repair action discards it)", qcow2Path, "discard-bitmaps")
		}

		// QEMU loads every bitmap in memory, refuse more or finer ones than it would have been asked for.
		err = qemuBitmapCheckExisting(imgInfo.FormatSpecific.Data.Bitmaps)
		if err != nil {
			return "", "", fmt.Errorf("Existing metadata image %q can't be used (the %q repair action discards it): %w", qcow2Path, "discard-bitmaps", err)
		}

		// Keep the metadata image in sync with the disk size as the volume
		// may have been resized while the instance was stopped.
		if int64(imgInfo.VirtualSize) != blockDiskSize {
			err = d.resizeMetadataImage(qcow2Path, rawPath, blockDiskSize, int64(imgInfo.VirtualSize))
			if err != nil {
				return "", "", err
			}
		}

		return qcow2Path, rawPath, nil
	}

	// Metadata image is not there yet, let's create it!
	// To do this, we need a tiny trick.
	// We can't use existing raw image (block device) with qemu-img, because
	// qemu-img will overwrite it and we lose data. So, instead we should
	// calculate it's size and create an empty temporary raw image with the same size
	// and use it.

	rawSize := fmt.Sprintf("%d", blockDiskSize)
	tmpPath := filepath.Join(qcow2Dir, fmt.Sprintf("%s.raw.tmp", devName))
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	_, err = subprocess.RunCommand("qemu-img", "create", "-f", "raw", tmpPath, rawSize)
	if err != nil {
		return "", "", fmt.Errorf("Failed creating temporary raw data-file: %w", err)
	}

	_, err = subprocess.RunCommand("qemu-img", "create", "-f", "qcow2", "-o", fmt.Sprintf("cluster_size=%d,data_file=%s,data_file_raw=on,preallocation=metadata", qemuMetadataImageClusterSize, tmpPath), qcow2Path, rawSize)
	if err != nil {
		return "", "", fmt.Errorf("Failed creating qcow2 metadata image %q: %w", qcow2Path, err)
	}

	// Now everything is ready, we have a qcow2 image to keep metadata (bitmaps),
	// and have set rawPath as a data-file for this image. But notice, it won't work
	// just as it is, because QEMU will fail to open device from rawPath, instead we will
	// have to use some trickery later to replace data-file in the existing image with
	// /dev/fdset/<x> path and send rawPath as an FD.

	return qcow2Path, rawPath, nil
}

// resizeMetadataImage resizes the qcow2 metadata image to match the raw disk size.
// The data-file has to be overridden as the one recorded in the image no longer exists.
func (d *qemu) resizeMetadataImage(qcow2Path string, rawPath string, newSize int64, oldSize int64) error {
	escape := func(s string) string {
		return strings.ReplaceAll(s, ",", ",,")
	}

	args := []string{"resize"}

	if newSize < oldSize {
		rawOpts, err := rawImageOpts(rawPath, "data-file.")
		if err != nil {
			return err
		}

		args = append(args, "--shrink", "--image-opts", fmt.Sprintf("driver=qcow2,file.filename=%s,%s", escape(qcow2Path), rawOpts))
	} else {
		// Growing preallocates metadata up to the end of the last cluster which
		// may lie past the end of a disk that's not 64KiB aligned. As qcow2
		// can't grow a block device, use a sparse temporary file instead, the
		// 1:1 mapping guaranteed by data_file_raw means no data is involved.
		tmpPath := strings.TrimSuffix(qcow2Path, ".qcow2") + ".raw.tmp"
		defer func() {
			_ = os.Remove(tmpPath)
		}()

		_, err := subprocess.RunCommand("qemu-img", "create", "-f", "raw", tmpPath, fmt.Sprintf("%d", newSize))
		if err != nil {
			return fmt.Errorf("Failed creating temporary raw data-file: %w", err)
		}

		args = append(args, "--preallocation=metadata", "--image-opts", fmt.Sprintf("driver=qcow2,file.filename=%s,data-file.driver=file,data-file.filename=%s", escape(qcow2Path), escape(tmpPath)))
	}

	args = append(args, fmt.Sprintf("%d", newSize))

	_, err := subprocess.RunCommand("qemu-img", args...)
	if err != nil {
		return fmt.Errorf("Failed resizing qcow2 metadata image %q: %w", qcow2Path, err)
	}

	return nil
}

// addRootDriveConfig adds the qemu config required for adding the root drive.
func (d *qemu) addRootDriveConfig(qemuDev map[string]any, mountInfo *storagePools.MountInfo, bootIndexes map[string]int, rootDriveConf deviceConfig.MountEntryItem) (monitorHook, error) {
	if rootDriveConf.TargetPath != "/" {
		return nil, errors.New("Non-root drive config supplied")
	}

	if !d.storagePool.Driver().Info().Remote && mountInfo.DiskPath == "" {
		return nil, errors.New("No root disk path available from mount")
	}

	devPath, dataFilePath, err := d.ensureMetadataImage(mountInfo.DiskPath, rootDriveConf.DevName, mountInfo.Qcow2)
	if err != nil {
		return nil, err
	}

	// Label the metadata image for the confined QEMU process.
	err = d.selinuxLabelPath(d.localImageMetadataDir())
	if err != nil {
		return nil, err
	}

	// Generate a new device config with the root device path expanded.
	driveConf := deviceConfig.MountEntryItem{
		DevName:      rootDriveConf.DevName,
		DevPath:      devPath,
		DataFilePath: dataFilePath,
		BackingPath:  mountInfo.BackingPath,
		Opts:         rootDriveConf.Opts,
		TargetPath:   rootDriveConf.TargetPath,
		Limits:       rootDriveConf.Limits,
		Qcow2:        mountInfo.Qcow2 || dataFilePath != "",
	}

	if d.storagePool.Driver().Info().Remote {
		vol := d.storagePool.GetVolume(storageDrivers.VolumeTypeVM, storageDrivers.ContentTypeBlock, project.Instance(d.project.Name, d.name), nil)

		if slices.Contains([]string{"ceph", "cephfs"}, d.storagePool.Driver().Info().Name) {
			config := d.storagePool.ToAPI().Config

			userName := config["ceph.user.name"]
			if userName == "" {
				userName = storageDrivers.CephDefaultUser
			}

			clusterName := config["ceph.cluster_name"]
			if clusterName == "" {
				clusterName = storageDrivers.CephDefaultUser
			}

			rbdImageName := storageDrivers.CephGetRBDImageName(vol, "", false)
			rbdPath := device.DiskGetRBDFormat(clusterName, userName, config["ceph.osd.pool_name"], rbdImageName)

			// Keep the metadata image and point its data file at the RBD image.
			if driveConf.DataFilePath != "" {
				driveConf.DataFilePath = rbdPath
			} else {
				driveConf.DevPath = rbdPath
			}
		}
	}

	return d.addDriveConfig(qemuDev, bootIndexes, driveConf)
}

// driveDirConfig9p generates the qemu config required for adding a supplementary drive directory share using 9p.
func (d *qemu) driveDirConfig9p(qemuDev map[string]any, busName string, agentMounts *[]instancetype.VMAgentMount, driveConf deviceConfig.MountEntryItem) []cfg.Section {
	mountTag := d.mountTagName(driveConf.DevName, qemuMountTag9pMaxLength)

	agentMount := instancetype.VMAgentMount{
		Source: mountTag,
		Target: driveConf.TargetPath,
		FSType: "9p",

		// We need to specify to use the virtio transport to support more VM guest OSes.
		// Also set the msize to 32MB to allow for reasonably fast 9p access.
		Options: []string{"trans=virtio,msize=33554432"},
	}

	readonly := slices.Contains(driveConf.Opts, "ro")

	// Indicate to agent to mount this readonly. Note: This is purely to indicate to VM guest that this is
	// readonly, it should *not* be used as a security measure, as the VM guest could remount it R/W.
	if readonly {
		agentMount.Options = append(agentMount.Options, "ro")
	}

	// Record the mount for the agent.
	*agentMounts = append(*agentMounts, agentMount)

	// Add 9p share config.
	driveDir9pOpts := qemuDriveDirOpts{
		dev: qemuDevOpts{
			busName:       busName,
			devBus:        qemuDev["bus"].(string),
			devAddr:       qemuDev["addr"].(string),
			multifunction: qemuDev["multifunction"].(bool),
		},
		devName:  linux.PathNameEncode(driveConf.DevName),
		mountTag: mountTag,
		readonly: readonly,
		path:     driveConf.DevPath,
		protocol: "9p",
	}

	return qemuDriveDir(&driveDir9pOpts)
}

// addDriveDirConfigVirtiofs adds the qemu config required for adding a supplementary drive directory share using virtiofs.
func (d *qemu) addDriveDirConfigVirtiofs(qemuDev map[string]any, agentMounts *[]instancetype.VMAgentMount, driveConf deviceConfig.MountEntryItem) (monitorHook, error) {
	escapedDeviceName := linux.PathNameEncode(driveConf.DevName)
	deviceID := qemuDeviceIDPrefix + escapedDeviceName
	mountTag := d.mountTagName(driveConf.DevName, qemuMountTagMaxLength)

	if agentMounts != nil {
		agentMount := instancetype.VMAgentMount{
			Source: mountTag,
			Target: driveConf.TargetPath,
			FSType: "virtiofs",
		}

		// Indicate to agent to mount this readonly. Note: This is purely to indicate to VM guest that this is
		// readonly, it should *not* be used as a security measure, as the VM guest could remount it R/W.
		if slices.Contains(driveConf.Opts, "ro") {
			agentMount.Options = append(agentMount.Options, "ro")
		}

		// Record the mount for the agent.
		*agentMounts = append(*agentMounts, agentMount)
	}

	if qemuDev == nil {
		qemuDev = map[string]any{}
	}

	qemuDev["driver"] = "vhost-user-fs-pci"
	qemuDev["tag"] = mountTag
	qemuDev["chardev"] = mountTag
	qemuDev["id"] = deviceID

	monHook := func(m *qmp.Monitor) error {
		reverter := revert.New()
		defer reverter.Fail()

		// Detect virtiofsd path.
		virtiofsdSockPath := filepath.Join(d.DevicesPath(), fmt.Sprintf("virtio-fs.%s.sock", linux.PathNameEncode(driveConf.DevName)))
		if !util.PathExists(virtiofsdSockPath) {
			return errors.New("Virtiofsd isn't running")
		}

		virtiofsSock, err := linux.DialUnix(virtiofsdSockPath)
		if err != nil {
			return fmt.Errorf("Error connecting to virtiofs socket %q: %w", virtiofsdSockPath, err)
		}

		defer logger.WarnOnError(virtiofsSock.Close, "Failed to close virtiofs socket") // Close file after device has been added.

		virtiofsFile, err := virtiofsSock.File()
		if err != nil {
			return fmt.Errorf("Error opening virtiofs socket %q: %w", virtiofsdSockPath, err)
		}

		err = m.SendFile(virtiofsdSockPath, virtiofsFile)
		if err != nil {
			return fmt.Errorf("Failed to send virtiofs file descriptor: %w", err)
		}

		reverter.Add(func() { _ = m.CloseFile(virtiofsdSockPath) })

		err = m.AddCharDevice(map[string]any{
			"id": mountTag,
			"backend": map[string]any{
				"type": "socket",
				"data": map[string]any{
					"addr": map[string]any{
						"type": "fd",
						"data": map[string]any{
							"str": virtiofsdSockPath,
						},
					},
					"server": false,
				},
			},
		})
		if err != nil {
			return fmt.Errorf("Failed to add the character device: %w", err)
		}

		reverter.Add(func() { _ = m.RemoveCharDevice(mountTag) })

		_, ok := qemuDev["bus"]
		if !ok {
			// Try to get a PCI address for hotplugging.
			pciDeviceName, err := d.getPCIHotplug()
			if err != nil {
				return err
			}

			d.logger.Debug("Using PCI bus device to hotplug virtiofs into", logger.Ctx{"device": driveConf.DevName, "port": pciDeviceName, "was": qemuDev["bus"]})
			qemuDev["bus"] = pciDeviceName
			qemuDev["addr"] = "00.0"
		}

		err = m.AddDevice(qemuDev)
		if err != nil {
			return fmt.Errorf("Failed to add the virtiofs device: %w", err)
		}

		reverter.Success()
		return nil
	}

	return monHook, nil
}

// qemuBlockThrottle converts device I/O limits into their QMP equivalent.
func qemuBlockThrottle(limits *deviceConfig.DiskLimits) qmp.BlockThrottle {
	return qmp.BlockThrottle{
		BytesRead:  int(limits.ReadBytes),
		BytesWrite: int(limits.WriteBytes),
		IOPsRead:   int(limits.ReadIOps),
		IOPsWrite:  int(limits.WriteIOps),

		BytesReadBurst:  int(limits.ReadBytesBurst),
		IOPsReadBurst:   int(limits.ReadIOpsBurst),
		ReadBurstLength: int(limits.ReadBurstLength),

		BytesWriteBurst:  int(limits.WriteBytesBurst),
		IOPsWriteBurst:   int(limits.WriteIOpsBurst),
		WriteBurstLength: int(limits.WriteBurstLength),
	}
}

// addDriveConfig adds the qemu config required for adding a supplementary drive.
// qemuIOThread returns the iothread new disks go to, empty when the VM was booted without any.
func qemuIOThread(m *qmp.Monitor) (string, error) {
	ioThreads, err := m.GetIOThreads()
	if err != nil {
		return "", err
	}

	for _, id := range ioThreads {
		if strings.HasPrefix(id, qemuIOThreadPrefix) {
			return id, nil
		}
	}

	return "", nil
}

func (d *qemu) addDriveConfig(qemuDev map[string]any, bootIndexes map[string]int, driveConf deviceConfig.MountEntryItem) (monitorHook, error) {
	aioMode := "native" // Use native kernel async IO and O_DIRECT by default.
	cacheMode := "none" // Bypass host cache, use O_DIRECT semantics by default.
	media := "disk"
	isRBDImage := strings.HasPrefix(driveConf.DevPath, device.RBDFormatPrefix)

	// Dependent disks on RBD get a metadata image like the root disk so they can hold persistent bitmaps.
	if isRBDImage && d.isDependentDisk(driveConf.DevName) && driveConf.FSType != "iso9660" && !slices.Contains(driveConf.Opts, "ro") {
		qcow2Path, dataFilePath, err := d.ensureMetadataImage(driveConf.DevPath, driveConf.DevName, driveConf.Qcow2)
		if err != nil {
			return nil, err
		}

		// Label the metadata image for the confined QEMU process.
		err = d.selinuxLabelPath(d.localImageMetadataDir())
		if err != nil {
			return nil, err
		}

		if dataFilePath != "" {
			driveConf.DevPath = qcow2Path
			driveConf.DataFilePath = dataFilePath
			driveConf.Qcow2 = true
			isRBDImage = false
		}
	}

	// Use io_uring over native for added performance when supported by QEMU.
	info := DriverStatuses()[instancetype.VM].Info
	_, ioUring := info.Features["io_uring"]
	if slices.Contains(driveConf.Opts, device.DiskIOUring) && ioUring {
		aioMode = "io_uring"
	}

	defaultAioMode := aioMode

	var isBlockDev bool
	var srcDevPath string

	// Detect device caches and I/O modes.
	if isRBDImage {
		// For RBD, we want writeback to allow for the system-configured "rbd cache" to take effect if present.
		cacheMode = "writeback"
	} else {
		srcDevPath = driveConf.DevPath // This should not be used for passing to QEMU, only for probing.

		// Detect if existing file descriptor format is being supplied.
		if strings.HasPrefix(driveConf.DevPath, fmt.Sprintf("%s:", device.DiskFileDescriptorMountPrefix)) {
			// Expect devPath in format "fd:<fdNum>:<devPath>".
			devPathParts := strings.SplitN(driveConf.DevPath, ":", 3)
			if len(devPathParts) != 3 || !strings.HasPrefix(driveConf.DevPath, fmt.Sprintf("%s:", device.DiskFileDescriptorMountPrefix)) {
				return nil, fmt.Errorf("Unexpected devPath file descriptor format %q", driveConf.DevPath)
			}

			// Map the file descriptor to the file descriptor path it will be in the QEMU process.
			fd, err := strconv.Atoi(devPathParts[1])
			if err != nil {
				return nil, fmt.Errorf("Invalid file descriptor %q: %w", devPathParts[1], err)
			}

			// Extract original dev path for additional probing below.
			srcDevPath = devPathParts[2]
			if srcDevPath == "" {
				return nil, errors.New("Device source path is empty")
			}

			driveConf.DevPath = fmt.Sprintf("/proc/self/fd/%d", fd)

			// Dependent disks get a metadata image like the root disk so they can hold persistent bitmaps.
			if d.isDependentDisk(driveConf.DevName) && driveConf.FSType != "iso9660" && !slices.Contains(driveConf.Opts, "ro") {
				// Use the opened file as its path may lead elsewhere by now (by PID as qemu-img opens it too).
				rawPath := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), fd)

				qcow2Path, dataFilePath, err := d.ensureMetadataImage(rawPath, driveConf.DevName, driveConf.Qcow2)
				if err != nil {
					return nil, err
				}

				// Label the metadata image for the confined QEMU process.
				err = d.selinuxLabelPath(d.localImageMetadataDir())
				if err != nil {
					return nil, err
				}

				if dataFilePath != "" {
					driveConf.DevPath = qcow2Path
					driveConf.DataFilePath = dataFilePath
					driveConf.Qcow2 = true
					srcDevPath = qcow2Path
				}
			}
		} else if driveConf.TargetPath != "/" && driveConf.DataFilePath == "" {
			// Only the root disk and metadata images are allowed to be passed as local paths without an FD.
			return nil, fmt.Errorf("Invalid device path format %q", driveConf.DevPath)
		}

		var err error

		isBlockDev, aioMode, cacheMode, err = d.driveIOMode(driveConf, srcDevPath, aioMode, cacheMode)
		if err != nil {
			return nil, err
		}
	}

	// The data file of a metadata image lives on different storage than the image, so probe it on its own.
	dataAioMode := defaultAioMode
	dataCacheMode := "none"
	if driveConf.DataFilePath != "" && !isRBDPath(driveConf.DataFilePath) {
		var err error

		_, dataAioMode, dataCacheMode, err = d.driveIOMode(driveConf, driveConf.DataFilePath, dataAioMode, dataCacheMode)
		if err != nil {
			return nil, err
		}
	}

	// Special case ISO images as cdroms.
	if driveConf.FSType == "iso9660" {
		media = "cdrom"
	}

	// Check if the user has overridden the bus.
	bus := "virtio-scsi"
	for _, opt := range driveConf.Opts {
		if !strings.HasPrefix(opt, "bus=") {
			continue
		}

		bus = strings.TrimPrefix(opt, "bus=")
		break
	}

	// Check if the user has overridden the cache mode.
	for _, opt := range driveConf.Opts {
		if !strings.HasPrefix(opt, "cache=") {
			continue
		}

		cacheMode = strings.TrimPrefix(opt, "cache=")
		dataCacheMode = cacheMode
		break
	}

	// Check if the user has overridden the WWN.
	var wwn string
	for _, opt := range driveConf.Opts {
		if !strings.HasPrefix(opt, "wwn=") {
			continue
		}

		wwn = strings.TrimPrefix(opt, "wwn=")
		break
	}

	// QMP uses two separate values for the cache.
	var directCache, noFlushCache, dataDirectCache, dataNoFlushCache bool
	aioMode, directCache, noFlushCache = qemuCacheFlags(cacheMode, aioMode)
	dataAioMode, dataDirectCache, dataNoFlushCache = qemuCacheFlags(dataCacheMode, dataAioMode)

	escapedDeviceName := linux.PathNameEncode(driveConf.DevName)

	blockDev := map[string]any{
		"aio": aioMode,
		"cache": map[string]any{
			"direct":   directCache,
			"no-flush": noFlushCache,
		},
		"discard":   "unmap", // Forward as an unmap request. This is the same as `discard=on` in the qemu config file.
		"driver":    "file",
		"node-name": d.blockNodeName(escapedDeviceName),
		"read-only": false,
	}

	var rbdSecret string

	// If driver is "file", QEMU requires the file to be a regular file.
	// However, if the file is a character or block device, driver needs to be set to "host_device".
	if isBlockDev {
		blockDev["driver"] = "host_device"
	} else if isRBDImage {
		rbdDev, secret, err := rbdBlockDev(driveConf.DevPath)
		if err != nil {
			return nil, err
		}

		maps.Copy(blockDev, rbdDev)
		rbdSecret = secret

		// The aio option isn't available when using the rbd driver.
		delete(blockDev, "aio")
	}

	readonly := slices.Contains(driveConf.Opts, "ro") || media == "cdrom"

	if readonly {
		blockDev["read-only"] = true
	}

	if !isRBDImage {
		blockDev["locking"] = "off"
	}

	if qemuDev == nil {
		qemuDev = map[string]any{}
	}

	qemuDev["id"] = fmt.Sprintf("%s%s", qemuDeviceIDPrefix, escapedDeviceName)

	nodeName, ok := blockDev["node-name"].(string)
	if !ok {
		return nil, fmt.Errorf("Invalid block device node-name for %q", driveConf.DevName)
	}

	qemuDev["drive"] = nodeName

	// Max serial length is 36 characters: prefix + 30 chars.
	// For nvme and virtio-blk, the maximum serial length is 20 characters: prefix + 14 chars.
	serialMaxLength := 30
	if slices.Contains([]string{"nvme", "virtio-blk"}, bus) {
		serialMaxLength = 14
	}

	qemuDev["serial"] = fmt.Sprintf("%s%s", qemuBlockDevIDPrefix, internalInstance.HashName(escapedDeviceName, serialMaxLength))

	if wwn != "" {
		wwnID, err := strconv.ParseUint(strings.TrimPrefix(wwn, "0x"), 16, 64)
		if err != nil {
			return nil, err
		}

		qemuDev["wwn"] = wwnID
	}

	if bus == "virtio-scsi" {
		qemuDev["device_id"] = d.blockNodeName(escapedDeviceName)
		qemuDev["channel"] = 0
		qemuDev["lun"] = 1
		qemuDev["bus"] = "qemu_scsi.0"

		switch media {
		case "disk":
			qemuDev["driver"] = "scsi-hd"
		case "cdrom":
			qemuDev["driver"] = "scsi-cd"
		}
	} else if slices.Contains([]string{"nvme", "virtio-blk"}, bus) {
		if qemuDev["bus"] == nil {
			// Try to get a PCI address for hotplugging.
			pciDeviceName, err := d.getPCIHotplug()
			if err != nil {
				return nil, err
			}

			d.logger.Debug("Using PCI bus device to hotplug drive into", logger.Ctx{"device": driveConf.DevName, "port": pciDeviceName})
			qemuDev["bus"] = pciDeviceName
			qemuDev["addr"] = "00.0"
		}

		qemuDev["driver"] = bus
	} else if bus == "usb" {
		qemuDev["lun"] = 0

		switch media {
		case "disk":
			qemuDev["driver"] = "scsi-hd"
		case "cdrom":
			qemuDev["driver"] = "scsi-cd"
		}
	}

	if bootIndexes != nil {
		qemuDev["bootindex"] = bootIndexes[driveConf.DevName]
	}

	monHook := func(m *qmp.Monitor) error {
		reverter := revert.New()
		defer reverter.Fail()

		nodeName := d.blockNodeName(escapedDeviceName)

		if isRBDImage {
			secretID := fmt.Sprintf("pool_%s_%s", blockDev["pool"], blockDev["user"])

			err := m.AddSecret(secretID, rbdSecret)
			if err != nil {
				return err
			}

			blockDev["key-secret"] = secretID
		} else {
			permissions := driveOpenFlags(readonly, directCache)

			f, err := os.OpenFile(driveConf.DevPath, permissions, 0)
			if err != nil {
				return fmt.Errorf("Failed opening file descriptor for disk device %q: %w", driveConf.DevName, err)
			}

			defer logger.WarnOnError(f.Close, "Failed to close file")

			info, err := m.SendFileWithFDSet(nodeName, f, readonly)
			if err != nil {
				return fmt.Errorf("Failed sending file descriptor of %q for disk device %q: %w", f.Name(), driveConf.DevName, err)
			}

			reverter.Add(func() {
				_ = m.RemoveFDFromFDSet(nodeName)
			})

			if driveConf.Qcow2 {
				srcDevPathInfo, err := os.Stat(srcDevPath)
				if err != nil {
					return fmt.Errorf("Invalid source path %q: %w", srcDevPath, err)
				}

				isBlockDev := linux.IsBlockdev(srcDevPathInfo.Mode())

				blockDevFile := map[string]any{
					"filename": fmt.Sprintf("/dev/fdset/%d", info.ID),
					"aio":      aioMode,
					"cache": map[string]any{
						"direct":   directCache,
						"no-flush": noFlushCache,
					},
				}

				if isBlockDev {
					blockDevFile["driver"] = "host_device"
				} else {
					blockDevFile["driver"] = "file"
				}

				// Advertise the cluster size as discard granularity as qcow2 drops partial cluster discards.
				imgInfo, err := storageDrivers.Qcow2Info(srcDevPath)
				if err != nil {
					return fmt.Errorf("Failed getting qcow2 info for disk device %q: %w", driveConf.DevName, err)
				}

				if imgInfo.ClusterSize > 0 {
					qemuDev["discard_granularity"] = imgInfo.ClusterSize
				}

				l2CacheSize, err := d.qcow2L2CacheSize(int64(imgInfo.VirtualSize), int64(imgInfo.ClusterSize), imgInfo.FormatSpecific.Data.ExtendedL2)
				if err != nil {
					return err
				}

				blockDev = map[string]any{
					"driver":    "qcow2",
					"discard":   "unmap", // Forward as an unmap request. This is the same as `discard=on` in the qemu config file.
					"node-name": d.blockNodeName(escapedDeviceName),
					"read-only": false,
					"file":      blockDevFile,
				}

				if l2CacheSize > 0 {
					blockDev["l2-cache-size"] = l2CacheSize
				}

				// Images stored directly on a block device must stay within their fully allocated size.
				if isBlockDev && driveConf.DataFilePath == "" {
					// Keep discarded clusters allocated so that fragmentation can't grow the image.
					blockDev["discard-no-unref"] = true

					// Let QEMU rebuild the refcounts after a crash rather than leak clusters.
					if !imgInfo.FormatSpecific.Data.LazyRefcounts && !readonly && !d.IsLiveMigration() {
						err = storageDrivers.Qcow2EnableLazyRefcounts(srcDevPath)
						if err != nil {
							d.logger.Warn("Failed enabling lazy refcounts on disk device", logger.Ctx{"device": driveConf.DevName, "err": err})
						}
					}
				}

				// If there are any children, load block information about them.
				if len(driveConf.BackingPath) > 0 {
					backingBlockDev, err := d.qcow2BlockDev(m, nodeName, aioMode, directCache, noFlushCache, permissions, readonly, driveConf.BackingPath, 0)
					if err != nil {
						return err
					}

					blockDev["backing"] = backingBlockDev
				} else if driveConf.DataFilePath != "" {
					// Tell QEMU to ignore any backing file named in the metadata image.
					blockDev["backing"] = nil
				}

				// If the qcow2 has data-file set, add that file to the FD set and
				// configure the qcow2 blockdev to use /dev/fdset/<x> path.
				if isRBDPath(driveConf.DataFilePath) {
					dataDev, secret, err := rbdBlockDev(driveConf.DataFilePath)
					if err != nil {
						return err
					}

					secretID := fmt.Sprintf("pool_%s_%s", dataDev["pool"], dataDev["user"])
					err = m.AddSecret(secretID, secret)
					if err != nil {
						return err
					}

					dataDev["key-secret"] = secretID

					// Let the system-configured rbd cache take effect.
					dataDev["cache"] = map[string]any{
						"direct":   false,
						"no-flush": dataNoFlushCache,
					}

					blockDev["data-file"] = dataDev
				} else if driveConf.DataFilePath != "" {
					dataDev, err := buildDataFileInfo(nodeName, m, driveConf, driveOpenFlags(readonly, dataDirectCache), readonly, dataAioMode, dataDirectCache, dataNoFlushCache)
					if err != nil {
						return err
					}

					// Tell QEMU to ignore qcow2's data-file path and use the one we provide
					blockDev["data-file"] = dataDev
				}
			} else {
				blockDev["filename"] = fmt.Sprintf("/dev/fdset/%d", info.ID)
			}
		}

		// Follow the disk layout the VM was booted with so a migration target matches its source.
		if slices.Contains([]string{"virtio-blk", "virtio-scsi"}, bus) {
			ioThread, err := qemuIOThread(m)
			if err != nil {
				return err
			}

			if ioThread != "" {
				if bus == "virtio-blk" {
					qemuDev["iothread"] = ioThread
					qemuDev["max-write-zeroes-sectors"] = qemuDiskMaxWriteZeroes / 512
				} else if media == "disk" {
					qemuDev["max_io_size"] = qemuDiskMaxWriteZeroes
				}
			}
		}

		err := m.AddBlockDevice(blockDev, qemuDev, bus == "usb")
		if err != nil {
			return fmt.Errorf("Failed adding block device for disk device %q: %w", driveConf.DevName, err)
		}

		if driveConf.Limits != nil {
			err = m.SetBlockThrottle(qemuDev["id"].(string), qemuBlockThrottle(driveConf.Limits))
			if err != nil {
				return fmt.Errorf("Failed applying limits for disk device %q: %w", driveConf.DevName, err)
			}
		}

		reverter.Success()
		return nil
	}

	return monHook, nil
}

// addNetDevConfig adds the qemu config required for adding a network device.
// The qemuDev map is expected to be preconfigured with the settings for an existing port to use for the device.
// The queues are sized from cpuCount, or from the current vCPUs when zero.
func (d *qemu) addNetDevConfig(busName string, qemuDev map[string]any, bootIndexes map[string]int, nicConfig []deviceConfig.RunConfigItem, cpuCount int) (monitorHook, error) {
	reverter := revert.New()
	defer reverter.Fail()

	var devName, nicName, devHwaddr, pciSlotName, pciIOMMUGroup, vDPADevName, vhostVDPAPath, maxVQP string
	connected := true
	for _, nicItem := range nicConfig {
		switch nicItem.Key {
		case "devName":
			devName = nicItem.Value
		case "link":
			nicName = nicItem.Value
		case "hwaddr":
			devHwaddr = nicItem.Value
		case "pciSlotName":
			pciSlotName = nicItem.Value
		case "pciIOMMUGroup":
			pciIOMMUGroup = nicItem.Value
		case "vDPADevName":
			vDPADevName = nicItem.Value
		case "vhostVDPAPath":
			vhostVDPAPath = nicItem.Value
		case "maxVQP":
			maxVQP = nicItem.Value
		case "connected":
			connected = util.IsTrueOrEmpty(nicItem.Value)
		case "failover":
			qemuDev["failover"] = util.IsTrue(nicItem.Value)
		case "failoverPair":
			qemuDev["failover_pair_id"] = qemuDeviceIDPrefix + linux.PathNameEncode(nicItem.Value)
		case "variant":
			if nicItem.Value != "" {
				qemuDev["enable-migration"] = "on"
				// This is required to maximize compatibility.
				qemuDev["x-pre-copy-dirty-page-tracking"] = "off"
			}
		}
	}

	escapedDeviceName := linux.PathNameEncode(devName)
	qemuDev["id"] = fmt.Sprintf("%s%s", qemuDeviceIDPrefix, escapedDeviceName)

	if len(bootIndexes) > 0 {
		bootIndex, found := bootIndexes[devName]
		if found {
			qemuDev["bootindex"] = bootIndex
		}
	}

	var monHook func(m *qmp.Monitor) error

	// configureQueues modifies qemuDev with the queue configuration based on vCPUs.
	// Returns the number of queues to use with NIC.
	configureQueues := func(cpuCount int) int {
		// Number of queues is the same as number of vCPUs. Run with a minimum of two queues.
		// The kernel doesn't allow more than 256 queues on a TAP device.
		queueCount := min(max(cpuCount, 2), 256)

		// Number of vectors is number of vCPUs * 2 (RX/TX) + 2 (config/control MSI-X).
		vectors := 2*queueCount + 2
		if busName != "usb" {
			qemuDev["mq"] = true
			if slices.Contains([]string{"pcie", "pci"}, busName) {
				qemuDev["vectors"] = vectors
			}
		}

		return queueCount
	}

	// tapMonHook is a helper function used as the monitor hook for macvtap and tap interfaces to open
	// multi-queue file handles to both the interface device and the vhost-net device and pass them to QEMU.
	tapMonHook := func(deviceFile func() (*os.File, error)) func(m *qmp.Monitor) error {
		return func(m *qmp.Monitor) error {
			reverter := revert.New()
			defer reverter.Fail()

			if cpuCount == 0 {
				cpus, err := m.QueryCPUs()
				if err != nil {
					return errors.New("Failed getting CPU list for NIC queues")
				}

				cpuCount = len(cpus)
			}

			queueCount := configureQueues(cpuCount)

			// Enable vhost_net offloading if available.
			info := DriverStatuses()[instancetype.VM].Info
			_, vhostNetEnabled := info.Features["vhost_net"]

			// Open the device once for each queue and pass to QEMU.
			fds := make([]string, 0, queueCount)
			vhostfds := make([]string, 0, queueCount)

			// Collect the opened file handles so they can all be closed once the devices have been added.
			openFiles := make([]*os.File, 0, queueCount)
			defer func() {
				for _, f := range openFiles {
					_ = f.Close()
				}
			}()

			for i := range queueCount {
				devFile, err := deviceFile()
				if err != nil {
					return fmt.Errorf("Error opening netdev file for queue %d: %w", i, err)
				}

				openFiles = append(openFiles, devFile)

				devFDName := fmt.Sprintf("%s.%d", devFile.Name(), i)
				err = m.SendFile(devFDName, devFile)
				if err != nil {
					return fmt.Errorf("Failed to send %q file descriptor for queue %d: %w", devFDName, i, err)
				}

				reverter.Add(func() { _ = m.CloseFile(devFDName) })

				fds = append(fds, devFDName)

				if vhostNetEnabled {
					// Open a vhost-net file handle for each device file handle.
					vhostFile, err := os.OpenFile("/dev/vhost-net", os.O_RDWR, 0)
					if err != nil {
						return fmt.Errorf("Error opening /dev/vhost-net for queue %d: %w", i, err)
					}

					openFiles = append(openFiles, vhostFile)

					vhostFDName := fmt.Sprintf("%s.%d", vhostFile.Name(), i)
					err = m.SendFile(vhostFDName, vhostFile)
					if err != nil {
						return fmt.Errorf("Failed to send %q file descriptor for queue %d: %w", vhostFDName, i, err)
					}

					reverter.Add(func() { _ = m.CloseFile(vhostFDName) })

					vhostfds = append(vhostfds, vhostFDName)
				}
			}

			qemuNetDev := map[string]any{
				"id":    fmt.Sprintf("%s%s", qemuNetDevIDPrefix, escapedDeviceName),
				"type":  "tap",
				"vhost": vhostNetEnabled,
			}

			if slices.Contains([]string{"pcie", "pci"}, busName) {
				qemuDev["driver"] = "virtio-net-pci"
			} else if busName == "ccw" {
				qemuDev["driver"] = "virtio-net-ccw"
			} else if busName == "usb" {
				qemuDev["driver"] = "usb-net"
			}

			qemuNetDev["fds"] = strings.Join(fds, ":")

			if len(vhostfds) > 0 {
				qemuNetDev["vhostfds"] = strings.Join(vhostfds, ":")
			}

			netDevID, ok := qemuNetDev["id"].(string)
			if !ok {
				return errors.New("Invalid network device ID")
			}

			qemuDev["netdev"] = netDevID
			qemuDev["mac"] = devHwaddr

			err := m.AddNIC(qemuNetDev, qemuDev, connected)
			if err != nil {
				return fmt.Errorf("Failed setting up device %q: %w", devName, err)
			}

			reverter.Success()

			return nil
		}
	}

	// Detect MACVTAP interface types and figure out which tap device is being used.
	// This is so we can open a file handle to the tap device and pass it to the qemu process.
	if util.PathExists(fmt.Sprintf("/sys/class/net/%s/macvtap", nicName)) {
		content, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/ifindex", nicName))
		if err != nil {
			return nil, fmt.Errorf("Error getting tap device ifindex: %w", err)
		}

		ifindex, err := strconv.Atoi(strings.TrimSpace(string(content)))
		if err != nil {
			return nil, fmt.Errorf("Error parsing tap device ifindex: %w", err)
		}

		devFile := func() (*os.File, error) {
			return os.OpenFile(fmt.Sprintf("/dev/tap%d", ifindex), os.O_RDWR, 0)
		}

		monHook = tapMonHook(devFile)
	} else if util.PathExists(fmt.Sprintf("/sys/class/net/%s/tun_flags", nicName)) {
		// Detect TAP interface and use IOCTL TUNSETIFF on /dev/net/tun to get the file handle to it.
		// This is so we can open a file handle to the tap device and pass it to the qemu process.
		devFile := func() (*os.File, error) {
			reverter := revert.New()
			defer reverter.Fail()

			f, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
			if err != nil {
				return nil, err
			}

			reverter.Add(func() { _ = f.Close() })

			ifr, err := unix.NewIfreq(nicName)
			if err != nil {
				return nil, fmt.Errorf("Error creating new ifreq for %q: %w", nicName, err)
			}

			// These settings need to be compatible with what the device created the interface with
			// and what QEMU is expecting.
			ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_ONE_QUEUE | unix.IFF_MULTI_QUEUE | unix.IFF_VNET_HDR)

			// Sets the file handle to point to the requested NIC interface.
			err = unix.IoctlIfreq(int(f.Fd()), unix.TUNSETIFF, ifr)
			if err != nil {
				return nil, fmt.Errorf("Error getting TAP file handle for %q: %w", nicName, err)
			}

			reverter.Success()

			return f, nil
		}

		monHook = tapMonHook(devFile)
	} else if util.PathExists(vhostVDPAPath) {
		monHook = func(m *qmp.Monitor) error {
			reverter := revert.New()
			defer reverter.Fail()

			vdpaDevFile, err := os.OpenFile(vhostVDPAPath, os.O_RDWR, 0)
			if err != nil {
				return fmt.Errorf("Error opening vDPA device file %q: %w", vdpaDevFile.Name(), err)
			}

			defer logger.WarnOnError(vdpaDevFile.Close, "Failed to close vDPA device file") // Close file after device has been added.

			vDPADevFDName := fmt.Sprintf("%s.0", vdpaDevFile.Name())
			err = m.SendFile(vDPADevFDName, vdpaDevFile)
			if err != nil {
				return fmt.Errorf("Failed to send %q file descriptor: %w", vDPADevFDName, err)
			}

			reverter.Add(func() { _ = m.CloseFile(vDPADevFDName) })

			queues, err := strconv.Atoi(maxVQP)
			if err != nil {
				return fmt.Errorf("Failed to convert maxVQP (%q) to int: %w", maxVQP, err)
			}

			qemuNetDev := map[string]any{
				"id":      fmt.Sprintf("vhost-%s", vDPADevName),
				"type":    "vhost-vdpa",
				"vhostfd": vDPADevFDName,
				"queues":  queues,
			}

			if slices.Contains([]string{"pcie", "pci"}, busName) {
				qemuDev["driver"] = "virtio-net-pci"
			} else if busName == "ccw" {
				qemuDev["driver"] = "virtio-net-ccw"
			} else if busName == "usb" {
				qemuDev["driver"] = "usb-net"
			}

			netDevID, ok := qemuNetDev["id"].(string)
			if !ok {
				return errors.New("Invalid network device ID")
			}

			qemuDev["netdev"] = netDevID
			qemuDev["page-per-vq"] = true
			qemuDev["iommu_platform"] = true
			qemuDev["disable-legacy"] = true

			err = m.AddNIC(qemuNetDev, qemuDev, connected)
			if err != nil {
				return fmt.Errorf("Failed setting up device %q: %w", devName, err)
			}

			reverter.Success()
			return nil
		}
	} else if pciSlotName != "" {
		// Detect physical passthrough device.
		if slices.Contains([]string{"pcie", "pci"}, busName) {
			qemuDev["driver"] = "vfio-pci"
		} else if busName == "ccw" {
			qemuDev["driver"] = "vfio-ccw"
		}

		qemuDev["host"] = pciSlotName

		if d.state.OS.UnprivUser != "" {
			if pciIOMMUGroup == "" {
				return nil, errors.New("No PCI IOMMU group supplied")
			}

			vfioGroupFile := fmt.Sprintf("/dev/vfio/%s", pciIOMMUGroup)
			err := os.Chown(vfioGroupFile, int(d.state.OS.UnprivUID), -1)
			if err != nil {
				return nil, fmt.Errorf("Failed to chown vfio group device %q: %w", vfioGroupFile, err)
			}

			reverter.Add(func() { _ = os.Chown(vfioGroupFile, 0, -1) })
		}

		monHook = func(m *qmp.Monitor) error {
			err := m.AddNIC(nil, qemuDev, connected)
			if err != nil {
				return fmt.Errorf("Failed setting up device %q: %w", devName, err)
			}

			return nil
		}
	}

	if monHook == nil {
		return nil, errors.New("Unrecognised device type")
	}

	reverter.Success()

	return monHook, nil
}

// writeNICDevConfig writes the NIC config for the specified device into the NICConfigDir.
// This will be used by the agent to rename the NIC interfaces inside the VM guest.
func (d *qemu) writeNICDevConfig(mtuStr string, devName string, nicName string, devHwaddr string) error {
	// Parse MAC address to ensure it is in a canonical form (avoiding casing/presentation differences).
	hw, err := net.ParseMAC(devHwaddr)
	if err != nil {
		return fmt.Errorf("Failed parsing MAC %q: %w", devHwaddr, err)
	}

	nicConfig := deviceConfig.NICConfig{
		DeviceName: devName,
		NICName:    nicName,
		MACAddress: hw.String(),
	}

	if mtuStr != "" {
		mtuInt, err := strconv.ParseUint(mtuStr, 10, 32)
		if err != nil {
			return fmt.Errorf("Failed parsing MTU: %w", err)
		}

		nicConfig.MTU = uint32(mtuInt)
	}

	// A live migration target keeps the config drive as is, the running guest relies on it.
	if d.IsLiveMigration() {
		return nil
	}

	nicConfigBytes, err := json.Marshal(nicConfig)
	if err != nil {
		return fmt.Errorf("Failed encoding NIC config: %w", err)
	}

	nicFile := filepath.Join(d.Path(), "config", deviceConfig.NICConfigDir, fmt.Sprintf("%s.json", linux.PathNameEncode(nicConfig.DeviceName)))

	err = os.WriteFile(nicFile, nicConfigBytes, 0o700)
	if err != nil {
		return fmt.Errorf("Failed writing NIC config: %w", err)
	}

	return nil
}

// addPCIDevConfig adds the qemu config required for adding a raw PCI device.
func (d *qemu) addPCIDevConfig(conf *[]cfg.Section, bus *qemuBus, pciConfig []deviceConfig.RunConfigItem) error {
	var devName, pciSlotName string

	firmware := true
	for _, pciItem := range pciConfig {
		switch pciItem.Key {
		case "devName":
			devName = pciItem.Value
		case "pciSlotName":
			pciSlotName = pciItem.Value
		case "firmware":
			firmware = util.IsTrueOrEmpty(pciItem.Value)
		}
	}

	devBus, devAddr, multi := bus.allocate(fmt.Sprintf("incus_%s", devName))
	pciPhysicalOpts := qemuPCIPhysicalOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		devName:     linux.PathNameEncode(devName),
		pciSlotName: pciSlotName,
		firmware:    firmware,
	}
	*conf = append(*conf, qemuPCIPhysical(&pciPhysicalOpts)...)

	return nil
}

// addGPUDevConfig adds the qemu config required for adding a GPU device.
func (d *qemu) addGPUDevConfig(conf *[]cfg.Section, bus *qemuBus, gpuConfig []deviceConfig.RunConfigItem) error {
	var devName, pciSlotName, vgpu, gpuType, clique string
	for _, gpuItem := range gpuConfig {
		switch gpuItem.Key {
		case "devName":
			devName = gpuItem.Value
		case "pciSlotName":
			pciSlotName = gpuItem.Value
		case "vgpu":
			vgpu = gpuItem.Value
		case "gpuType":
			gpuType = gpuItem.Value
		case "clique":
			clique = gpuItem.Value
		}
	}

	// A native-context GPU is not passed through as a PCI device. It is realized by the
	// default virtio-gpu device (configured for GL/blob/native-context in generateQemuConfig)
	// together with QEMU's egl-headless display, so there is nothing to add here.
	if gpuType == "native-context" {
		return nil
	}

	vgaMode := func() bool {
		// No VGA mode on mdev.
		if vgpu != "" {
			return false
		}

		// No VGA mode on non-x86.
		if d.architecture != osarch.ARCH_64BIT_INTEL_X86 {
			return false
		}

		// Only enable if present on the card.
		if !util.PathExists(filepath.Join("/sys/bus/pci/devices", pciSlotName, "boot_vga")) {
			return false
		}

		// Skip SRIOV VFs as those are shared with the host card.
		if util.PathExists(filepath.Join("/sys/bus/pci/devices", pciSlotName, "physfn")) {
			return false
		}

		return true
	}()

	devBus, devAddr, multi := bus.allocate(fmt.Sprintf("incus_%s", devName))
	gpuDevPhysicalOpts := qemuGPUDevPhysicalOpts{
		dev: qemuDevOpts{
			busName:       bus.name,
			devBus:        devBus,
			devAddr:       devAddr,
			multifunction: multi,
		},
		devName:     linux.PathNameEncode(devName),
		pciSlotName: pciSlotName,
		vga:         vgaMode,
		vgpu:        vgpu,
		clique:      clique,
	}

	// Add main GPU device in VGA mode to qemu config.
	*conf = append(*conf, qemuGPUDevPhysical(&gpuDevPhysicalOpts)...)

	var iommuGroupPath string

	if vgpu != "" {
		iommuGroupPath = filepath.Join("/sys/bus/mdev/devices", vgpu, "iommu_group", "devices")
	} else {
		// Add any other related IOMMU VFs as generic PCI devices.
		iommuGroupPath = filepath.Join("/sys/bus/pci/devices", pciSlotName, "iommu_group", "devices")
	}

	if util.PathExists(iommuGroupPath) {
		// Extract parent slot name by removing any virtual function ID.
		parts := strings.SplitN(pciSlotName, ".", 2)
		prefix := parts[0]

		// Iterate the members of the IOMMU group and override any that match the parent slot name prefix.
		err := filepath.Walk(iommuGroupPath, func(path string, _ os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			iommuSlotName := filepath.Base(path) // Virtual function's address is dir name.

			// Match any VFs that are related to the GPU device (but not the GPU device itself).
			if strings.HasPrefix(iommuSlotName, prefix) && iommuSlotName != pciSlotName {
				// Add VF device without VGA mode to qemu config.
				devBus, devAddr, multi := bus.allocate(fmt.Sprintf("incus_%s", devName))
				gpuDevPhysicalOpts := qemuGPUDevPhysicalOpts{
					dev: qemuDevOpts{
						busName:       bus.name,
						devBus:        devBus,
						devAddr:       devAddr,
						multifunction: multi,
					},
					// Generate associated device name by combining main device name and VF ID.
					devName:     fmt.Sprintf("%s-%s", linux.PathNameEncode(devName), devAddr),
					pciSlotName: iommuSlotName,
					vga:         false,
					vgpu:        "",
				}

				*conf = append(*conf, qemuGPUDevPhysical(&gpuDevPhysicalOpts)...)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *qemu) addUSBDeviceConfig(usbDev deviceConfig.USBDeviceItem) (monitorHook, error) {
	qemuDev := map[string]any{
		"id":     fmt.Sprintf("%s%s", qemuDeviceIDPrefix, usbDev.DeviceName),
		"driver": "usb-host",
		"bus":    "qemu_usb.0",
	}

	monHook := func(m *qmp.Monitor) error {
		reverter := revert.New()
		defer reverter.Fail()

		f, err := os.OpenFile(usbDev.HostDevicePath, unix.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("Failed to open host device: %w", err)
		}

		defer logger.WarnOnError(f.Close, "Failed to close file")

		info, err := m.SendFileWithFDSet(qemuDev["id"].(string), f, false)
		if err != nil {
			return fmt.Errorf("Failed to send file descriptor: %w", err)
		}

		reverter.Add(func() {
			_ = m.RemoveFDFromFDSet(qemuDev["id"].(string))
		})

		qemuDev["hostdevice"] = fmt.Sprintf("/dev/fdset/%d", info.ID)

		err = m.AddDevice(qemuDev)
		if err != nil {
			return fmt.Errorf("Failed to add device: %w", err)
		}

		reverter.Success()

		return nil
	}

	return monHook, nil
}

func (d *qemu) addTPMDeviceConfig(conf *[]cfg.Section, tpmConfig []deviceConfig.RunConfigItem, fdFiles *[]*os.File) error {
	var devName, socketPath string

	for _, tpmItem := range tpmConfig {
		switch tpmItem.Key {
		case "path":
			socketPath = tpmItem.Value
		case "devName":
			devName = tpmItem.Value
		}
	}

	fd, err := unix.Open(socketPath, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}

	tpmFD := d.addFileDescriptor(fdFiles, os.NewFile(uintptr(fd), socketPath))

	tpmDriver := "tpm-tis-device"
	if d.architecture == osarch.ARCH_64BIT_INTEL_X86 {
		tpmDriver = "tpm-crb"
	}

	tpmOpts := qemuTPMOpts{
		devName: devName,
		path:    fmt.Sprintf("/proc/self/fd/%d", tpmFD),
		driver:  tpmDriver,
	}
	*conf = append(*conf, qemuTPM(&tpmOpts)...)

	return nil
}

func (d *qemu) addVmgenDeviceConfig(conf *[]cfg.Section, guid string) error {
	vmgenIDOpts := qemuVmgenIDOpts{
		guid: guid,
	}
	*conf = append(*conf, qemuVmgen(&vmgenIDOpts)...)

	return nil
}

// pidFilePath returns the path where the qemu process should write its PID.
func (d *qemu) pidFilePath() string {
	return filepath.Join(d.RunPath(), "qemu.pid")
}

// pid gets the PID of the running qemu process. Returns 0 if PID file or process not found, and -1 if err non-nil.
func (d *qemu) pid() (int, error) {
	pidStr, err := os.ReadFile(d.pidFilePath())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil // PID file has gone.
	}

	if err != nil {
		return -1, err
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(pidStr)))
	if err != nil {
		return -1, err
	}

	cmdLine, err := linux.GetProcessCmdline(pid)
	if err != nil {
		return 0, nil // Process has gone.
	}

	if !d.qemuProcessMatches(cmdLine) {
		return -1, errQemuPIDMismatch
	}

	return pid, nil
}

// qemuUID returns the uid the QEMU process runs as.
// QEMU only drops privileges on a fresh start, it stays root when restoring state.
func (d *qemu) qemuUID() (uint32, error) {
	pid, err := d.pid()
	if err != nil {
		return 0, err
	}

	if pid <= 0 {
		return 0, errors.New("QEMU process not found")
	}

	content, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, fmt.Errorf("Failed reading QEMU process status: %w", err)
	}

	for line := range strings.Lines(string(content)) {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "Uid:" {
			continue
		}

		uid, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("Failed parsing QEMU process uid: %w", err)
		}

		return uint32(uid), nil
	}

	return 0, errors.New("QEMU process uid not found")
}

// qemuProcessMatches reports whether a process command line is this instance's QEMU.
func (d *qemu) qemuProcessMatches(cmdLine []byte) bool {
	// The QEMU binary name varies by distribution (e.g. qemu-kvm on EL systems).
	isQemu := bytes.Contains(cmdLine, []byte("qemu-system")) || bytes.Contains(cmdLine, []byte("qemu-kvm"))

	// Without a UUID there is nothing to match the process against.
	if d.localConfig["volatile.uuid"] == "" {
		return false
	}

	// Match the whole argument as the UUID may also be part of another instance's name.
	uuidArg := []byte("\x00-uuid\x00" + d.localConfig["volatile.uuid"] + "\x00")

	return isQemu && bytes.Contains(cmdLine, uuidArg)
}

// findQemuPID scans the process list for this instance's QEMU, for when the pid file is missing or stale.
func (d *qemu) findQemuPID() int {
	if d.localConfig["volatile.uuid"] == "" {
		return 0
	}

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}

	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}

		cmdLine, err := linux.GetProcessCmdline(pid)
		if err != nil {
			continue
		}

		// The command line is set by the process itself, also check its owner and binary.
		if d.qemuProcessMatches(cmdLine) && d.qemuProcessTrusted(pid) {
			return pid
		}
	}

	return 0
}

// qemuProcessTrusted reports whether a process found through its command line can be a QEMU that we started.
func (d *qemu) qemuProcessTrusted(pid int) bool {
	var st unix.Stat_t
	err := unix.Stat(fmt.Sprintf("/proc/%d", pid), &st)
	if err != nil {
		return false
	}

	// QEMU runs as root or as the unprivileged user it was told to switch to.
	if st.Uid != 0 && st.Uid != d.state.OS.UnprivUID {
		return false
	}

	// A setuid binary runs as root under any command line, so check the name of the binary too.
	exePath, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return false
	}

	exeName := filepath.Base(exePath)

	return strings.Contains(exeName, "qemu-system") || strings.Contains(exeName, "qemu-kvm")
}

// forceStop kills the QEMU prorcess if running.
func (d *qemu) forceStop() error {
	pid, _ := d.pid()
	if pid > 0 {
		err := d.killQemuProcess(pid)
		if err != nil {
			return fmt.Errorf("Failed to stop VM process %d: %w", pid, err)
		}
	}

	return nil
}

// Stop the VM.
func (d *qemu) Stop(stateful bool) error {
	d.logger.Debug("Stop started", logger.Ctx{"stateful": stateful})
	defer d.logger.Debug("Stop finished", logger.Ctx{"stateful": stateful})

	// Must be run prior to creating the operation lock.
	// Allow to proceed if statusCode is Error or Frozen as we may need to forcefully kill the QEMU process.
	// Also Stop() is called from migrateSendLive in some cases, and instance status will be Frozen then.
	statusCode := d.statusCode()
	if !d.isRunningStatusCode(statusCode) && statusCode != api.Error && statusCode != api.Frozen {
		return ErrInstanceIsStopped
	}

	// Check for stateful.
	if stateful {
		// Confirm the instance has stateful migration enabled.
		if !d.CanLiveMigrate() {
			return errors.New("Stateful stop requires migration.stateful to be set to true")
		}

		// Confirm the instance has sufficient reserved state space.
		err := d.checkStateStorage()
		if err != nil {
			return err
		}
	}

	// Attempt to save the console log from ring buffer before the instance is stopped. Must be run prior to creating the operation lock.
	_, _ = d.ConsoleLog()

	// Setup a new operation.
	// Allow inheriting of ongoing restart, restore or own migrate operation (restartCommon, Restore, migration).
	// Don't allow reuse when creating a new stop operation. This prevents other operations from interfering.
	// Allow reuse of a reusable ongoing stop operation as Shutdown() may be called first, which allows reuse
	// of its operations. This allow for Stop() to inherit from Shutdown() where instance is stuck.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionStop, d.stopInheritableActions(), false, true)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
			// An existing matching operation has now succeeded, return.
			return nil
		}

		return err
	}

	// Connect to the monitor.
	monitor, err := d.qmpConnect()
	if err != nil {
		d.logger.Warn("Failed connecting to monitor, forcing stop", logger.Ctx{"err": err})

		// If we fail to connect, it's most likely because the VM is already off, but it could also be
		// because the qemu process is not responding, check if process still exists and kill it if needed.
		err = d.forceStop()
		if err != nil {
			op.Done(err)
			return err
		}

		// Wait for QEMU process to exit and perform device cleanup.
		// Treat as host-qmp-quit so autoRestart isn't triggered for a user-requested force stop.
		err = d.onStop("stop", qmp.EventVMShutdownReasonQuit)
		if err != nil {
			op.Done(err)
			return err
		}

		op.Done(nil)
		return nil
	}

	// Handle stateful stop.
	if stateful {
		// Dump the state.
		err = d.saveState(monitor)
		if err != nil {
			op.Done(err)
			return err
		}

		d.stateful = true
		err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateInstanceStatefulFlag(ctx, d.id, true)
		})
		if err != nil {
			op.Done(err)
			return err
		}
	}

	// Get the wait channel.
	chDisconnect, err := monitor.Wait()
	if err != nil {
		d.logger.Warn("Failed getting monitor disconnection channel, forcing stop", logger.Ctx{"err": err})
		err = d.forceStop()
		if err != nil {
			op.Done(err)
			return err
		}
	} else {
		// Let temporary disk overlays be merged back before QEMU goes away.
		d.diskOverlaysWait()

		// Request the VM stop immediately.
		err = monitor.Quit()
		if err != nil {
			d.logger.Warn("Failed sending monitor quit command, forcing stop", logger.Ctx{"err": err})
			err = d.forceStop()
			if err != nil {
				op.Done(err)
				return err
			}
		}

		// Wait for QEMU to exit (can take a while if pending I/O).
		// As this is a forceful stop of the VM we don't wait as long as during a clean shutdown because
		// the QEMU process may be not responding correctly.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
		defer cancel()

		select {
		case <-chDisconnect:
		case <-ctx.Done():
			d.logger.Warn("Timed out waiting for monitor to disconnect, forcing stop")

			err = d.forceStop()
			if err != nil {
				op.Done(err)
				return err
			}
		}
	}

	// Wait for operation lock to be Done. This is normally completed by onStop which picks up the same
	// operation lock and then marks it as Done after the instance stops and the devices have been cleaned up.
	// However if the operation has failed for another reason we will collect the error here.
	err = op.Wait(context.Background())
	status := d.statusCode()
	if status != api.Stopped {
		errPrefix := fmt.Errorf("Failed stopping instance, status is %q", status)

		if err != nil {
			return fmt.Errorf("%s: %w", errPrefix.Error(), err)
		}

		return errPrefix
	}

	// Now handle errors from stop sequence and return to caller if wasn't completed cleanly.
	if err != nil {
		return err
	}

	return nil
}

// Unfreeze restores the instance to running.
func (d *qemu) Unfreeze() error {
	// Connect to the monitor.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	// Send the cont command.
	err = monitor.Start()
	if err != nil {
		return err
	}

	// The VM may have been frozen during a stateful snapshot.
	d.mergeQcow2SnapshotBitmaps(monitor)

	d.resyncAgentClock()
	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceResumed.Event(d, nil))
	return nil
}

// IsPrivileged does not apply to virtual machines. Always returns false.
func (d *qemu) IsPrivileged() bool {
	return false
}

// snapshot creates a snapshot of the instance.
func (d *qemu) snapshot(name string, expiry time.Time, stateful bool) error {
	var monitor *qmp.Monitor

	// Hold off moves until the snapshot is complete, state included.
	unlock, err := d.snapshotLock()
	if err != nil {
		return err
	}

	defer unlock()

	// Deal with state.
	if stateful {
		// Confirm the instance has stateful migration enabled.
		if !d.CanLiveMigrate() {
			return errors.New("Stateful snapshot requires migration.stateful to be set to true")
		}

		// Confirm the instance has sufficient reserved state space.
		err = d.checkStateStorage()
		if err != nil {
			return err
		}

		// Quick checks.
		if !d.IsRunning() {
			return errors.New("Unable to create a stateful snapshot. The instance isn't running")
		}

		// Connect to the monitor.
		monitor, err = d.qmpConnect()
		if err != nil {
			return err
		}

		// Dump the state.
		err = d.saveState(monitor)
		if err != nil {
			return err
		}
	}

	// Create the snapshot.
	err = d.snapshotCommon(d, name, expiry, stateful)
	if err != nil {
		return err
	}

	// Resume the VM once the disk state has been saved.
	if stateful {
		// Remove the state from the main volume.
		err = os.Remove(d.StatePath())
		if err != nil {
			return err
		}

		err = monitor.Start()
		if err != nil {
			return err
		}

		d.mergeQcow2SnapshotBitmaps(monitor)

		d.resyncAgentClock()
	}

	return nil
}

// Snapshot takes a new snapshot.
func (d *qemu) Snapshot(name string, expiry time.Time, stateful bool) error {
	return d.snapshot(name, expiry, stateful)
}

// Restore restores an instance snapshot.
func (d *qemu) Restore(source instance.Instance, stateful bool, diskOnly bool) error {
	op, err := operationlock.Create(d.Project().Name, d.Name(), d.op, operationlock.ActionRestore, false, false)
	if err != nil {
		return fmt.Errorf("Failed to create instance restore operation: %w", err)
	}

	defer op.Done(nil)

	var ctxMap logger.Ctx

	// Load the storage driver.
	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		op.Done(err)
		return err
	}

	err = pool.CanRestoreInstanceSnapshot(d, source)
	if err != nil {
		op.Done(err)
		return err
	}

	// Check the snapshot's root disk before stopping the instance and restoring its volume.
	if !diskOnly {
		err = d.validateRestore(source)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	// Stop the instance.
	wasRunning := false
	if d.IsRunning() {
		wasRunning = true

		ephemeral := d.IsEphemeral()
		if ephemeral {
			// Unset ephemeral flag.
			args := db.InstanceArgs{
				Architecture: d.Architecture(),
				Config:       d.LocalConfig(),
				Description:  d.Description(),
				Devices:      d.LocalDevices(),
				Ephemeral:    false,
				Profiles:     d.Profiles(),
				Project:      d.Project().Name,
				Type:         d.Type(),
				Snapshot:     d.IsSnapshot(),
			}

			err := d.Update(args, false)
			if err != nil {
				op.Done(err)
				return err
			}

			// On function return, set the flag back on.
			defer func() {
				args.Ephemeral = ephemeral
				_ = d.Update(args, false)
			}()
		}

		// This will unmount the instance storage.
		err := d.Stop(false)
		if err != nil {
			op.Done(err)
			return err
		}

		// Refresh the operation as that one is now complete.
		op, err = operationlock.Create(d.Project().Name, d.Name(), d.op, operationlock.ActionRestore, false, false)
		if err != nil {
			return fmt.Errorf("Failed to create instance restore operation: %w", err)
		}

		defer op.Done(nil)
	}

	ctxMap = logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
		"source":    source.Name(),
	}

	d.logger.Info("Restoring instance", ctxMap)

	// Restore the rootfs.
	err = pool.RestoreInstanceSnapshot(d, source, nil)
	if err != nil {
		op.Done(err)
		return err
	}

	args := db.InstanceArgs{}
	if !diskOnly {
		// Restore the configuration.
		args = db.InstanceArgs{
			Architecture: source.Architecture(),
			Config:       source.LocalConfig(),
			Description:  source.Description(),
			Devices:      source.LocalDevices(),
			Ephemeral:    source.IsEphemeral(),
			Profiles:     source.Profiles(),
			Project:      source.Project().Name,
			Type:         source.Type(),
			Snapshot:     source.IsSnapshot(),
		}
	} else {
		args = db.InstanceArgs{
			Architecture: d.Architecture(),
			Config:       d.LocalConfig(),
			Description:  d.Description(),
			Devices:      d.LocalDevices(),
			Ephemeral:    d.IsEphemeral(),
			Profiles:     d.Profiles(),
			Project:      d.Project().Name,
			Type:         d.Type(),
			Snapshot:     d.IsSnapshot(),
		}

		args.Config["volatile.uuid.generation"] = source.LocalConfig()["volatile.uuid.generation"]
	}

	// Don't pass as user-requested as there's no way to fix a bad config.
	// This will call d.UpdateBackupFile() to ensure snapshot list is up to date.
	err = d.Update(args, false)
	if err != nil {
		op.Done(err)
		return err
	}

	d.stateful = stateful

	// Restart the instance.
	if wasRunning || stateful {
		d.logger.Debug("Starting instance after snapshot restore")
		err := d.Start(stateful)
		if err != nil {
			op.Done(err)
			return err
		}
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRestored.Event(d, map[string]any{"snapshot": source.Name()}))
	d.logger.Info("Restored instance", ctxMap)
	return nil
}

// Rename the instance. Accepts an argument to enable applying deferred TemplateTriggerRename.
func (d *qemu) Rename(newName string, applyTemplateTrigger bool) error {
	oldName := d.Name()
	ctxMap := logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
		"newname":   newName,
	}

	d.logger.Info("Renaming instance", ctxMap)

	// Quick checks.
	err := instance.ValidName(newName, d.IsSnapshot())
	if err != nil {
		return err
	}

	if d.IsRunning() {
		return errors.New("Renaming of running instance not allowed")
	}

	if d.IsSnapshot() {
		parentName, _, _ := api.GetParentAndSnapshotName(d.name)

		err := d.checkSnapshotChange(parentName)
		if err != nil {
			return err
		}
	}

	// Setup a new operation so a rename can't race another operation on the instance.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionRename, nil, false, false)
	if err != nil {
		return fmt.Errorf("Failed to create instance rename operation: %w", err)
	}

	defer op.Done(nil)

	// Clean things up (a snapshot's paths are nested in those of its instance).
	if !d.IsSnapshot() {
		d.cleanup()
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		return fmt.Errorf("Failed loading instance storage pool: %w", err)
	}

	if d.IsSnapshot() {
		_, newSnapName, _ := api.GetParentAndSnapshotName(newName)
		err = pool.RenameInstanceSnapshot(d, newSnapName, nil)
		if err != nil {
			return fmt.Errorf("Rename instance snapshot: %w", err)
		}
	} else {
		err = pool.RenameInstance(d, newName, nil)
		if err != nil {
			return fmt.Errorf("Rename instance: %w", err)
		}

		if applyTemplateTrigger {
			err = d.DeferTemplateApply(instance.TemplateTriggerRename)
			if err != nil {
				return err
			}
		}
	}

	if !d.IsSnapshot() {
		var results []string

		err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			// Rename all the instance snapshot database entries.
			results, err = tx.GetInstanceSnapshotsNames(ctx, d.project.Name, oldName)
			if err != nil {
				d.logger.Error("Failed to get instance snapshots", ctxMap)
				return fmt.Errorf("Failed to get instance snapshots: Failed getting instance snapshot names: %w", err)
			}

			for _, sname := range results {
				// Rename the snapshot.
				oldSnapName := strings.SplitN(sname, internalInstance.SnapshotDelimiter, 2)[1]
				baseSnapName := filepath.Base(sname)

				err := dbCluster.RenameInstanceSnapshot(ctx, tx.Tx(), d.project.Name, oldName, oldSnapName, baseSnapName)
				if err != nil {
					d.logger.Error("Failed renaming snapshot", ctxMap)
					return err
				}
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	// Rename the instance database entry.
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		if d.IsSnapshot() {
			oldParts := strings.SplitN(oldName, internalInstance.SnapshotDelimiter, 2)
			newParts := strings.SplitN(newName, internalInstance.SnapshotDelimiter, 2)
			return dbCluster.RenameInstanceSnapshot(ctx, tx.Tx(), d.project.Name, oldParts[0], oldParts[1], newParts[1])
		}

		return dbCluster.RenameInstance(ctx, tx.Tx(), d.project.Name, oldName, newName)
	})
	if err != nil {
		d.logger.Error("Failed renaming instance", ctxMap)
		return err
	}

	// Move the host-side paths (a snapshot has none of its own).
	if !d.IsSnapshot() {
		// Rename the logging path.
		newFullName := project.Instance(d.Project().Name, newName)
		_ = os.RemoveAll(internalUtil.LogPath(newFullName))
		if util.PathExists(d.LogPath()) {
			err := os.Rename(d.LogPath(), internalUtil.LogPath(newFullName))
			if err != nil {
				d.logger.Error("Failed renaming instance", ctxMap)
				return err
			}
		}

		// Rename the runtime path.
		_ = os.RemoveAll(internalUtil.RunPath(newFullName))
		if util.PathExists(d.RunPath()) {
			err := os.Rename(d.RunPath(), internalUtil.RunPath(newFullName))
			if err != nil {
				d.logger.Error("Failed renaming instance", ctxMap)
				return err
			}
		}

		// Rename the local metadata image path.
		_ = os.RemoveAll(internalUtil.VarPath("virtual-machines-bitmaps", newFullName))
		if util.PathExists(d.localImageMetadataDir()) {
			err := os.Rename(d.localImageMetadataDir(), internalUtil.VarPath("virtual-machines-bitmaps", newFullName))
			if err != nil {
				d.logger.Error("Failed renaming instance", ctxMap)
				return err
			}
		}
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Set the new name in the struct.
	d.name = newName
	reverter.Add(func() { d.name = oldName })

	// Rename the backups.
	backups, err := d.Backups()
	if err != nil {
		return err
	}

	for _, backup := range backups {
		b := backup
		oldName := b.Name()
		backupName := strings.Split(oldName, "/")[1]
		newName := fmt.Sprintf("%s/%s", newName, backupName)

		err = b.Rename(newName)
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = b.Rename(oldName) })
	}

	// Update lease files.
	err = network.UpdateDNSMasqStatic(d.state, "")
	if err != nil {
		return err
	}

	// Reset cloud-init instance-id (causes a re-run on name changes).
	if !d.IsSnapshot() {
		err = d.resetInstanceID()
		if err != nil {
			return err
		}
	}

	// Update the backup file.
	err = d.UpdateBackupFile()
	if err != nil {
		return err
	}

	d.logger.Info("Renamed instance", ctxMap)

	if d.isSnapshot {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotRenamed.Event(d, map[string]any{"old_name": oldName}))
	} else {
		err = d.state.Authorizer.RenameInstance(d.state.ShutdownCtx, d.project.Name, oldName, newName)
		if err != nil {
			logger.Error("Failed to rename instance in authorizer", logger.Ctx{"old_name": oldName, "new_name": newName, "project": d.project.Name, "error": err})
		}

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceRenamed.Event(d, map[string]any{"old_name": oldName}))
	}

	reverter.Success()

	return nil
}

// Indirection to detachDisk.
func qemuDetachDisk(s *state.State, id int) func(string) error {
	return func(name string) error {
		inst, err := instance.LoadByID(s, id)
		if err != nil {
			return err
		}

		qemuInst, ok := inst.(*qemu)
		if !ok {
			return fmt.Errorf("Couldn't assert QEMU object from interface")
		}

		return qemuInst.detachDisk(name)
	}
}

// Detach a disk from the instance.
func (d *qemu) detachDisk(name string) error {
	diskName := linux.PathNameDecode(strings.TrimPrefix(name, qemuDeviceIDPrefix))

	// Load and detach the disk.
	config, ok := d.expandedDevices[diskName]
	if !ok {
		return fmt.Errorf("Couldn't find device %s", diskName)
	}

	dev, err := d.deviceLoad(d, diskName, config, false)
	if err != nil {
		return err
	}

	err = d.deviceStop(dev, true, "")
	if err != nil {
		return err
	}

	// Check if it's a special device or an inherited device for which we can't save state.
	_, ok = d.localDevices[diskName]
	if !ok || slices.Contains([]string{"agent:config", "cloud-init:config"}, config["source"]) {
		// Record that the instance devices got modified and a full reset will be needed to get a consistent state.
		err = d.VolatileSet(map[string]string{
			"volatile.vm.needs_reset": "true",
		})
		if err != nil {
			return err
		}

		return nil
	}

	// Record the device as detached (using the current devices as they may have changed during the detach).
	return d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		devices, err := dbCluster.GetInstanceDevices(ctx, tx.Tx(), d.id)
		if err != nil {
			return err
		}

		// Nothing to record if the disk was removed or replaced in the meantime.
		disk, ok := devices[diskName]
		if !ok || disk.Type != dbCluster.TypeDisk || disk.Config["pool"] != config["pool"] || disk.Config["source"] != config["source"] {
			return nil
		}

		disk.Config["attached"] = "false"

		return dbCluster.UpdateInstanceDevices(ctx, tx.Tx(), int64(d.id), devices)
	})
}

// Update the instance config.
func (d *qemu) Update(args db.InstanceArgs, userRequested bool) error {
	// Setup a new operation.
	op, err := operationlock.CreateWaitGetOwn(d.Project().Name, d.Name(), d.op, operationlock.ActionUpdate, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore}, false, false)
	if err != nil {
		return fmt.Errorf("Failed to create instance update operation: %w", err)
	}

	defer op.Done(nil)

	// Setup the reverter.
	reverter := revert.New()
	defer reverter.Fail()

	// Set sane defaults for unset keys.
	if args.Project == "" {
		args.Project = api.ProjectDefaultName
	}

	if args.Architecture == 0 {
		args.Architecture = d.architecture
	}

	if args.Config == nil {
		args.Config = map[string]string{}
	}

	if args.Devices == nil {
		args.Devices = deviceConfig.Devices{}
	}

	if args.Profiles == nil {
		args.Profiles = []api.Profile{}
	}

	if userRequested {
		// Don't let the config or devices grow past the limits.
		err := dbCluster.CheckGrowth(d.localConfig, args.Config, d.localDevices.CloneNative(), args.Devices.CloneNative())
		if err != nil {
			return err
		}

		// Validate the new config.
		err = instance.ValidConfig(d.state.OS, args.Config, false, d.dbType)
		if err != nil {
			return fmt.Errorf("Invalid config: %w", err)
		}

		// Validate the new devices without using expanded devices validation (expensive checks disabled).
		err = instance.ValidDevices(d.state, d.project, d.Type(), args.Devices, nil)
		if err != nil {
			return fmt.Errorf("Invalid devices: %w", err)
		}
	}

	var profiles []string

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Validate the new profiles.
		profiles, err = tx.GetProfileNames(ctx, args.Project)

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to get profiles: %w", err)
	}

	checkedProfiles := []string{}
	for _, profile := range args.Profiles {
		if !slices.Contains(profiles, profile.Name) {
			return fmt.Errorf("Requested profile '%s' doesn't exist", profile.Name)
		}

		if slices.Contains(checkedProfiles, profile.Name) {
			return errors.New("Duplicate profile found in request")
		}

		checkedProfiles = append(checkedProfiles, profile.Name)
	}

	// Validate the new architecture.
	if args.Architecture != 0 {
		_, err = osarch.ArchitectureName(args.Architecture)
		if err != nil {
			return fmt.Errorf("Invalid architecture ID: %s", err)
		}
	}

	// Get a copy of the old configuration.
	oldDescription := d.Description()
	oldArchitecture := 0
	err = util.DeepCopy(&d.architecture, &oldArchitecture)
	if err != nil {
		return err
	}

	oldEphemeral := false
	err = util.DeepCopy(&d.ephemeral, &oldEphemeral)
	if err != nil {
		return err
	}

	oldExpandedDevices := deviceConfig.Devices{}
	err = util.DeepCopy(&d.expandedDevices, &oldExpandedDevices)
	if err != nil {
		return err
	}

	oldExpandedConfig := map[string]string{}
	err = util.DeepCopy(&d.expandedConfig, &oldExpandedConfig)
	if err != nil {
		return err
	}

	oldLocalDevices := deviceConfig.Devices{}
	err = util.DeepCopy(&d.localDevices, &oldLocalDevices)
	if err != nil {
		return err
	}

	oldLocalConfig := map[string]string{}
	err = util.DeepCopy(&d.localConfig, &oldLocalConfig)
	if err != nil {
		return err
	}

	oldProfiles := []api.Profile{}
	err = util.DeepCopy(&d.profiles, &oldProfiles)
	if err != nil {
		return err
	}

	oldExpiryDate := d.expiryDate

	// Revert local changes if update fails.
	reverter.Add(func() {
		d.description = oldDescription
		d.architecture = oldArchitecture
		d.ephemeral = oldEphemeral
		d.expandedConfig = oldExpandedConfig
		d.expandedDevices = oldExpandedDevices
		d.localConfig = oldLocalConfig
		d.localDevices = oldLocalDevices
		d.profiles = oldProfiles
		d.expiryDate = oldExpiryDate
	})

	// Apply the various changes to local vars.
	d.description = args.Description
	d.architecture = args.Architecture
	d.ephemeral = args.Ephemeral
	d.localConfig = args.Config
	d.localDevices = args.Devices
	d.profiles = args.Profiles
	d.expiryDate = args.ExpiryDate

	// Expand the config.
	err = d.expandConfig()
	if err != nil {
		return err
	}

	// Diff the configurations.
	changedConfig := []string{}
	for key := range oldExpandedConfig {
		if oldExpandedConfig[key] != d.expandedConfig[key] {
			changedConfig = append(changedConfig, key)
		}
	}

	for key := range d.expandedConfig {
		// Keys present in the old config were handled above.
		_, ok := oldExpandedConfig[key]
		if ok {
			continue
		}

		if d.expandedConfig[key] != "" {
			changedConfig = append(changedConfig, key)
		}
	}

	// Diff the devices.
	removeDevices, addDevices, updateDevices, allUpdatedKeys := oldExpandedDevices.Update(d.expandedDevices, func(oldDevice deviceConfig.Device, newDevice deviceConfig.Device) []string {
		// This function needs to return a list of fields that are excluded from differences
		// between oldDevice and newDevice. The result of this is that as long as the
		// devices are otherwise identical except for the fields returned here, then the
		// device is considered to be being "updated" rather than "added & removed".
		oldDevType, err := device.LoadByType(d.state, d.Project().Name, oldDevice)
		if err != nil {
			return []string{} // Couldn't create Device, so this cannot be an update.
		}

		newDevType, err := device.LoadByType(d.state, d.Project().Name, newDevice)
		if err != nil {
			return []string{} // Couldn't create Device, so this cannot be an update.
		}

		// Detached devices need to be fully recreated on update so that the update logic doesn't
		// try to access non-existing QEMU devices.
		if !util.IsTrueOrEmpty(oldDevice["attached"]) {
			return []string{}
		}

		return newDevType.UpdatableFields(oldDevType)
	})

	// Prevent adding or updating device initial configuration.
	if util.StringPrefixInSlice("initial.", allUpdatedKeys) {
		for devName, newDev := range addDevices {
			for k, newVal := range newDev {
				if !strings.HasPrefix(k, "initial.") {
					continue
				}

				if newDev["pool"] != "" && newDev["path"] != "/" && strings.Contains(newDev["source"], "/") {
					continue
				}

				oldDev, ok := removeDevices[devName]
				if !ok {
					return errors.New("New device with initial configuration cannot be added once the instance is created")
				}

				oldVal, ok := oldDev[k]
				if !ok {
					return errors.New("Device initial configuration cannot be added once the instance is created")
				}

				// If newVal is an empty string it means the initial configuration
				// has been removed.
				if newVal != "" && newVal != oldVal {
					return errors.New("Device initial configuration cannot be modified once the instance is created")
				}
			}
		}
	}

	if userRequested {
		// Do some validation of the config diff (allows mixed instance types for profiles).
		err = instance.ValidConfig(d.state.OS, d.expandedConfig, true, instancetype.Any)
		if err != nil {
			return fmt.Errorf("Invalid expanded config: %w", err)
		}

		// Do full expanded validation of the devices diff.
		err = instance.ValidDevices(d.state, d.project, d.Type(), d.localDevices, d.expandedDevices)
		if err != nil {
			return fmt.Errorf("Invalid expanded devices: %w", err)
		}

		// Validate root device
		_, oldRootDev, oldErr := internalInstance.GetRootDiskDevice(oldExpandedDevices.CloneNative())
		_, newRootDev, newErr := internalInstance.GetRootDiskDevice(d.expandedDevices.CloneNative())
		if oldErr == nil && newErr == nil && oldRootDev["pool"] != newRootDev["pool"] {
			return fmt.Errorf("Cannot update root disk device pool name to %q", newRootDev["pool"])
		}

		// Ensure the instance has a root disk.
		if newErr != nil {
			return fmt.Errorf("Invalid root disk device: %w", newErr)
		}
	}

	// If apparmor changed, re-validate the apparmor profile (even if not running).
	if slices.Contains(changedConfig, "raw.apparmor") {
		qemuPath, _, err := d.QemuArchConfig()
		if err != nil {
			return err
		}

		err = apparmor.InstanceValidate(d.state.OS, d, []string{qemuPath})
		if err != nil {
			return fmt.Errorf("Parse AppArmor profile: %w", err)
		}
	}

	isRunning := d.IsRunning()

	// Use the device interface to apply update changes.
	rootDiskUpdate, err := d.devicesUpdate(d, removeDevices, addDevices, updateDevices, oldExpandedDevices, isRunning, userRequested)
	if err != nil {
		return err
	}

	// Drop the metadata image of removed volumes so a reused device name starts without bitmaps.
	for name, oldConf := range removeDevices {
		if oldConf["type"] != "disk" || oldConf["path"] == "/" || oldConf["pool"] == "" {
			continue
		}

		newConf, replaced := addDevices[name]
		if replaced && newConf["pool"] == oldConf["pool"] && newConf["source"] == oldConf["source"] {
			continue
		}

		err = d.removeImageMetadata(name)
		if err != nil {
			return err
		}
	}

	// Hotplug that can't be taken back, applied once nothing else can fail.
	var cpuHotplug func() error
	var memoryHotplug func() error

	if isRunning {
		// Only certain keys can be changed on a running VM.
		liveUpdateKeys := []string{
			"cluster.evacuate",
			"limits.memory",
			"security.agent.metrics",
			"security.csm",
			"security.protection.delete",
			"security.protection.start",
			"security.guestapi",
			"security.secureboot",
			"security.tags",
		}

		liveUpdateKeyPrefixes := []string{
			"boot.",
			"cloud-init.",
			"environment.",
			"image.",
			"initial.nvram.",
			"initial.secureboot.",
			"snapshots.",
			"user.",
			"volatile.",
		}

		isLiveUpdatable := func(key string) bool {
			// Skip container config keys for VMs
			_, ok := internalInstance.InstanceConfigKeysContainer[key]
			if ok {
				return true
			}

			if key == "limits.cpu" {
				return d.architectureSupportsCPUHotplug()
			}

			if slices.Contains(liveUpdateKeys, key) {
				return true
			}

			if util.StringHasPrefix(key, liveUpdateKeyPrefixes...) {
				return true
			}

			if key == "limits.memory.oom_priority" {
				return true
			}

			return false
		}

		// Check only keys that support live update have changed.
		for _, key := range changedConfig {
			if key == "limits.cpu" && d.sevEncryptedState() {
				return errors.New("CPU hotplug isn't supported with AMD SEV-ES or SEV-SNP")
			}

			if !isLiveUpdatable(key) {
				return fmt.Errorf("Key %q cannot be updated when VM is running", key)
			}
		}

		// Mark the VM as needing a full reset on next reboot.
		err = d.VolatileSet(map[string]string{
			"volatile.vm.needs_reset": "true",
		})
		if err != nil {
			return err
		}

		// Apply live update for each key.
		for _, key := range changedConfig {
			value := d.expandedConfig[key]

			switch key {
			case "limits.cpu":
				oldValue := oldExpandedConfig["limits.cpu"]
				oldLimit := 1

				if oldValue != "" {
					oldLimit, err = strconv.Atoi(oldValue)
					if err != nil {
						return fmt.Errorf("Cannot update key %q when using CPU pinning or an explicit CPU topology and the VM is running", key)
					}
				}

				// If the key is being unset, set it to default value.
				if value == "" {
					value = "1"
				}

				limit, err := strconv.Atoi(value)
				if err != nil {
					return errors.New("Cannot change to CPU pinning or an explicit CPU topology when the VM is running")
				}

				monitor, err := d.qmpConnect()
				if err != nil {
					return err
				}

				apply := func() error {
					// Hotplug the CPUs.
					err := d.setCPUs(monitor, limit)
					if err != nil {
						return fmt.Errorf("Failed updating cpu limit: %w", err)
					}

					// A removal the guest hasn't completed yet gets recorded once it does.
					err = d.saveCPUCount(monitor)
					if err != nil && !errors.Is(err, errQemuCPURemovalPending) {
						return fmt.Errorf("Failed recording vCPUs: %w", err)
					}

					return nil
				}

				if limit <= oldLimit {
					err = apply()
					if err != nil {
						return err
					}

					break
				}

				// Added vCPUs can't be taken back without the guest, so check the request now and plug last.
				cpus, err := monitor.QueryHotpluggableCPUs()
				if err != nil {
					return fmt.Errorf("Failed to query hotpluggable CPUs: %w", err)
				}

				if limit > len(cpus) {
					return fmt.Errorf("Failed updating cpu limit: Requested CPU count of %d exceeds instance current maximum of %d, restart required", limit, len(cpus))
				}

				cpuHotplug = apply

			case "limits.memory":
				memoryHotplug, err = d.updateMemoryLimit(value)
				if err != nil {
					return fmt.Errorf("Failed updating memory limit: %w", err)
				}

			case "security.csm":
				// Defer rebuilding nvram until next start.
				d.localConfig["volatile.apply_nvram"] = "true"
			case "security.secureboot":
				// Defer rebuilding nvram until next start.
				d.localConfig["volatile.apply_nvram"] = "true"
			case "security.guestapi":
				err = d.advertiseVsockAddress()
				if err != nil {
					return err
				}

			case "limits.memory.oom_priority":
				// Configure the OOM priority.
				err = d.setOOMPriority(d.InitPID())
				if err != nil {
					d.logger.Warn("Failed to set OOM priority", logger.Ctx{
						"err":      err,
						"instance": d.Name(),
						"project":  d.Project().Name,
					})
				}
			}
		}
	}

	// Clear the "volatile.cpu.nodes" if needed.
	d.ClearLimitsCPUNodes(changedConfig)

	if d.architectureSupportsUEFI(d.architecture) && (slices.Contains(changedConfig, "security.secureboot") || slices.Contains(changedConfig, "security.csm")) {
		// The instance gets unmounted again right away as its root disk can't be resized while in use.
		err = func() error {
			// setupNvram() requires instance's config volume to be mounted.
			// The easiest way to detect that is to check if instance is running.
			// TODO: extend storage API to be able to check if volume is already mounted?
			if !isRunning {
				// Mount the instance's config volume.
				_, err := d.mount()
				if err != nil {
					return err
				}

				defer logger.WarnOnError(d.unmount, "Failed to unmount instance")
			}

			// Re-generate the NVRAM.
			return d.setupNvram()
		}()
		if err != nil {
			return err
		}
	}

	// Re-generate the instance-id if needed.
	if !d.IsSnapshot() && d.needsNewInstanceID(changedConfig, oldExpandedDevices) {
		err = d.resetInstanceID()
		if err != nil {
			return err
		}
	}

	// Update the root disk last as a resize can't be reverted if something else fails.
	err = rootDiskUpdate()
	if err != nil {
		return err
	}

	// Same for hotplugged vCPUs and memory, the limits were checked earlier so this only fails if QEMU does.
	if cpuHotplug != nil {
		err = cpuHotplug()
		if err != nil {
			return err
		}
	}

	if memoryHotplug != nil {
		err = memoryHotplug()
		if err != nil {
			return fmt.Errorf("Failed updating memory limit: %w", err)
		}
	}

	// Finally, apply the changes to the database.
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Snapshots should update only their descriptions and expiry date.
		if d.IsSnapshot() {
			return tx.UpdateInstanceSnapshot(d.id, d.description, d.expiryDate)
		}

		object, err := dbCluster.GetInstance(ctx, tx.Tx(), d.project.Name, d.name)
		if err != nil {
			return err
		}

		// Don't write to another instance which took over the name.
		if object.ID != d.id {
			return api.StatusErrorf(http.StatusConflict, "Instance %q was replaced by another instance", d.name)
		}

		object.Description = d.description
		object.Architecture = d.architecture
		object.Ephemeral = d.ephemeral
		object.ExpiryDate = sql.NullTime{Time: d.expiryDate, Valid: true}

		err = dbCluster.UpdateInstance(ctx, tx.Tx(), d.project.Name, d.name, *object)
		if err != nil {
			return err
		}

		err = dbCluster.UpdateInstanceConfig(ctx, tx.Tx(), int64(object.ID), d.localConfig)
		if err != nil {
			return err
		}

		devices, err := dbCluster.APIToDevices(d.localDevices.CloneNative())
		if err != nil {
			return err
		}

		err = dbCluster.UpdateInstanceDevices(ctx, tx.Tx(), int64(object.ID), devices)
		if err != nil {
			return err
		}

		profileNames := make([]string, 0, len(d.profiles))
		for _, profile := range d.profiles {
			profileNames = append(profileNames, profile.Name)
		}

		err = dbCluster.UpdateInstanceProfiles(ctx, tx.Tx(), object.ID, object.Project, profileNames)
		if err != nil {
			return err
		}

		// Re-check the project limits and restrictions with the new config recorded.
		return project.CheckLimits(tx, d.project.Name)
	})
	if err != nil {
		return fmt.Errorf("Failed to update database: %w", err)
	}

	err = d.UpdateBackupFile()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Failed to write backup file: %w", err)
	}

	// Changes have been applied and recorded, do not revert if an error occurs from here.
	reverter.Success()

	if isRunning {
		// Send devIncus notifications only for user.* key changes
		for _, key := range changedConfig {
			if !strings.HasPrefix(key, "user.") {
				continue
			}

			msg := map[string]any{
				"key":       key,
				"old_value": oldExpandedConfig[key],
				"value":     d.expandedConfig[key],
			}

			err = d.devIncusEventSend("config", msg)
			if err != nil {
				return err
			}
		}

		// Device changes
		for k, m := range removeDevices {
			msg := map[string]any{
				"action": "removed",
				"name":   k,
				"config": m,
			}

			err = d.devIncusEventSend("device", msg)
			if err != nil {
				return err
			}
		}

		for k, m := range updateDevices {
			msg := map[string]any{
				"action": "updated",
				"name":   k,
				"config": m,
			}

			err = d.devIncusEventSend("device", msg)
			if err != nil {
				return err
			}
		}

		for k, m := range addDevices {
			msg := map[string]any{
				"action": "added",
				"name":   k,
				"config": m,
			}

			err = d.devIncusEventSend("device", msg)
			if err != nil {
				return err
			}
		}
	}

	// Update the security tags in the authorizer.
	if !d.isSnapshot && slices.Contains(changedConfig, "security.tags") {
		err = d.state.Authorizer.SetInstanceSecurityTags(d.state.ShutdownCtx, d.project.Name, d.Name(), util.SplitNTrimSpace(d.expandedConfig["security.tags"], ",", -1, true))
		if err != nil {
			d.logger.Error("Failed to update instance security tags in authorizer", logger.Ctx{"err": err})
		}
	}

	if userRequested {
		if d.isSnapshot {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotUpdated.Event(d, nil))
		} else {
			d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceUpdated.Event(d, nil))
		}
	}

	return nil
}

// updateMemoryLimit live updates the VM's memory limit by resizing the balloon device.
// A memory hotplug can't be taken back, so it is returned as a function for the caller to run last.
func (d *qemu) updateMemoryLimit(newLimit string) (func() error, error) {
	if newLimit == "" {
		return nil, nil
	}

	if util.IsTrue(d.expandedConfig["limits.memory.hugepages"]) {
		return nil, errors.New("Cannot live update memory limit when using huge pages")
	}

	// Check new size string is valid and convert to bytes.
	newSizeBytes, err := ParseMemoryStr(newLimit)
	if err != nil {
		return nil, fmt.Errorf("Invalid memory size: %w", err)
	}

	newSizeMB := newSizeBytes / 1024 / 1024

	// Connect to the monitor.
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, err // The VM isn't running as no monitor socket available.
	}

	// Total memory of the VM (boot memory and anything hotplugged since), regardless of the balloon.
	totalSizeBytes, err := monitor.GetMemorySizeBytes()
	if err != nil {
		return nil, err
	}

	totalSizeMB := totalSizeBytes / 1024 / 1024

	curSizeBytes, err := monitor.GetMemoryBalloonSizeBytes()
	if err != nil {
		return nil, err
	}

	curSizeMB := curSizeBytes / 1024 / 1024

	if curSizeMB == newSizeMB {
		return nil, nil
	}

	if totalSizeMB >= newSizeMB {
		return nil, d.updateMemoryBalloon(monitor, newSizeBytes, curSizeBytes)
	}

	if util.IsTrue(d.expandedConfig["security.sev"]) && util.IsTrue(d.expandedConfig["security.sev.policy.snp"]) {
		return nil, errors.New("Memory hotplug isn't supported with AMD SEV-SNP")
	}

	if util.IsFalse(d.expandedConfig["limits.memory.hotplug"]) || slices.Contains([]osinfo.OSType{osinfo.FreeBSD, osinfo.NetBSD}, d.GuestOS()) {
		return nil, fmt.Errorf("Memory hotplug feature is disabled")
	}

	// Grab the current memory configuration.
	baseMem, maxMem, _, err := monitor.MemoryConfiguration()
	if err != nil {
		return nil, err
	}

	// Make sure that we're not exceeding the VM's configured maximum.
	if newSizeBytes > maxMem {
		return nil, fmt.Errorf("Requested memory total of %s exceeds instance current maximum of %s, restart required", units.GetByteSizeStringIEC(newSizeBytes, 2), units.GetByteSizeStringIEC(maxMem, 2))
	}

	return func() error {
		// Only add what the VM is missing, whatever is in the balloon is handed back by deflating it below.
		err := d.hotplugMemory(monitor, newSizeBytes-totalSizeBytes)
		if err != nil {
			return err
		}

		// If migratable, update state information following hotplug.
		if d.CanLiveMigrate() {
			// Prepare an updated memory topology struct.
			memTopology := qemuMemoryTopology{
				Base:  baseMem,
				Max:   maxMem,
				Extra: []int64{},
			}

			memDevs, err := monitor.GetMemdev()
			if err != nil {
				return err
			}

			memSlots := map[string]int64{}
			memSlotsKeys := []string{}
			for _, memDev := range memDevs {
				// Skip base memory objects.
				if memDev.ID == "mem0" || memDev.ID == qemuDefaultRAMObject(d.architecture) {
					continue
				}

				memSlots[memDev.ID] = int64(memDev.Size)
				memSlotsKeys = append(memSlotsKeys, memDev.ID)
			}

			// The list out of QEMU is in random order...
			sort.Strings(memSlotsKeys)
			for _, k := range memSlotsKeys {
				memTopology.Extra = append(memTopology.Extra, memSlots[k])
			}

			// Update the boot state record.
			bs, err := d.getBootState()
			if err != nil {
				return err
			}

			if bs.MemoryTopology != nil {
				memTopology.Anonymous = bs.MemoryTopology.Anonymous
			}

			bs.MemoryTopology = &memTopology

			err = d.saveBootState(*bs)
			if err != nil {
				return err
			}
		}

		// The added memory is the guest's to use whatever its balloon reports, so don't wait on it.
		return monitor.SetMemoryBalloonSizeBytes(newSizeBytes)
	}, nil
}

// updateMemoryBalloon changes the balloon target and waits for the guest to follow when shrinking.
func (d *qemu) updateMemoryBalloon(monitor *qmp.Monitor, newSizeBytes int64, curSizeBytes int64) error {
	newSizeMB := newSizeBytes / 1024 / 1024
	curSizeMB := curSizeBytes / 1024 / 1024

	// Set effective memory size.
	err := monitor.SetMemoryBalloonSizeBytes(newSizeBytes)
	if err != nil {
		return err
	}

	// Nothing to wait for when growing, the guest may not have a balloon driver.
	if newSizeMB > curSizeMB {
		return nil
	}

	// Changing the memory balloon can take time, so poll the effective size to check it has shrunk within 1%
	// of the target size, which we then take as success (it may still continue to shrink closer to target).
	for range 10 {
		curSizeBytes, err = monitor.GetMemoryBalloonSizeBytes()
		if err != nil {
			return err
		}

		curSizeMB = curSizeBytes / 1024 / 1024

		var diff int64
		if curSizeMB < newSizeMB {
			diff = newSizeMB - curSizeMB
		} else {
			diff = curSizeMB - newSizeMB
		}

		if diff <= (newSizeMB / 100) {
			return nil // We reached to within 1% of our target size.
		}

		time.Sleep(500 * time.Millisecond)
	}

	return fmt.Errorf("Failed setting memory to %dMiB (currently %dMiB) as it was taking too long", newSizeMB, curSizeMB)
}

// hotplugMemory attaches a memory device to a running VM,
// respecting NUMA node placement and hugepages.
func (d *qemu) hotplugMemory(monitor *qmp.Monitor, sizeBytes int64) error {
	// Get CPU information.
	cpuInfo, err := d.cpuTopology()
	if err != nil {
		return err
	}

	// Fetch memory configuration
	cpuOpts, err := d.getCPUOpts(cpuInfo, sizeBytes)
	if err != nil {
		return err
	}

	cpuFixedTopology := cpuInfo.VCPUs != nil || cpuInfo.Explicit

	// Get CPUs and memory configuration
	conf := qemuCPU(cpuOpts, cpuFixedTopology)

	memoryObjects := map[int]cfg.Section{}
	for _, section := range conf {
		// Name is in the form 'object "mem0"', so the last quote needs to be removed.
		// This allows proper parsing of the memory object index.
		sectionName := section.Name[:len(section.Name)-1]
		index, err := extractTrailingNumber(sectionName, "object \"mem")
		if err != nil {
			continue
		}

		memoryObjects[index] = section
	}

	// Find first available memory object index.
	nextMemIndex, err := findNextMemoryIndex(monitor)
	if err != nil {
		return err
	}

	// Find first available pc-dimm device index.
	nextDimmIndex, err := findNextDimmIndex(monitor)
	if err != nil {
		return err
	}

	for index, memory := range memoryObjects {
		memIndex := nextMemIndex + index
		dimmIndex := nextDimmIndex + index

		memObj := memoryConfigSectionToMap(&memory)
		memObj["id"] = fmt.Sprintf("mem%d", memIndex)

		err = monitor.AddObject(memObj)
		if err != nil {
			return err
		}

		memDev := map[string]any{
			"driver": "pc-dimm",
			"id":     fmt.Sprintf("dimm%d", dimmIndex),
			"memdev": fmt.Sprintf("mem%d", memIndex),
			"node":   index,
		}

		err = monitor.AddDevice(memDev)
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *qemu) removeUnixDevices() error {
	// Check that we indeed have devices to remove.
	if !util.PathExists(d.DevicesPath()) {
		return nil
	}

	// Load the directory listing.
	dents, err := os.ReadDir(d.DevicesPath())
	if err != nil {
		return err
	}

	for _, f := range dents {
		// Skip non-Unix devices.
		if !strings.HasPrefix(f.Name(), "forkmknod.unix.") && !strings.HasPrefix(f.Name(), "unix.") && !strings.HasPrefix(f.Name(), "infiniband.unix.") {
			continue
		}

		// Remove the entry
		devicePath := filepath.Join(d.DevicesPath(), f.Name())
		err := os.Remove(devicePath)
		if err != nil {
			d.logger.Error("Failed removing unix device", logger.Ctx{"err": err, "path": devicePath})
		}
	}

	return nil
}

func (d *qemu) removeDiskDevices() error {
	// Check that we indeed have devices to remove.
	if !util.PathExists(d.DevicesPath()) {
		return nil
	}

	// Load the directory listing.
	dents, err := os.ReadDir(d.DevicesPath())
	if err != nil {
		return err
	}

	for _, f := range dents {
		// Skip non-disk devices
		if !strings.HasPrefix(f.Name(), "disk.") {
			continue
		}

		// Always try to unmount the host side.
		_ = unix.Unmount(filepath.Join(d.DevicesPath(), f.Name()), unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)

		// Remove the entry.
		diskPath := filepath.Join(d.DevicesPath(), f.Name())
		err := os.Remove(diskPath)
		if err != nil {
			d.logger.Error("Failed to remove disk device path", logger.Ctx{"err": err, "path": diskPath})
		}
	}

	return nil
}

func (d *qemu) cleanup() {
	// Unmount any leftovers
	_ = d.removeUnixDevices()
	_ = d.removeDiskDevices()

	// Remove the security profiles
	_ = apparmor.InstanceDelete(d.state.OS, d)

	// Remove the devices path
	_ = os.Remove(d.DevicesPath())

	// Remove the local metadata images
	_ = os.RemoveAll(d.localImageMetadataDir())

	// Remove the shmounts path
	_ = os.RemoveAll(d.ShmountsPath())
}

// cleanupDevices performs any needed device cleanup steps when instance is stopped.
// Must be called before root volume is unmounted.
func (d *qemu) cleanupDevices() {
	// Clear up the config drive mount.
	err := d.configDriveMountPathClear()
	if err != nil {
		d.logger.Warn("Failed cleaning up config drive mount", logger.Ctx{"err": err})
	}

	for _, entry := range d.expandedDevices.Reversed() {
		dev, err := d.deviceLoad(d, entry.Name, entry.Config, false)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			// Just log an error, but still allow the device to be stopped if usable device returned.
			d.logger.Error("Failed stop validation for device", logger.Ctx{"device": entry.Name, "err": err})
		}

		// If a usable device was returned from deviceLoad try to stop anyway, even if validation fails.
		// This allows for the scenario where a new version has additional validation restrictions
		// than older versions and we still need to allow previously valid devices to be stopped even if
		// they are no longer considered valid.
		if dev != nil {
			err = d.deviceStop(dev, false, "")
			if err != nil {
				d.logger.Error("Failed to stop device", logger.Ctx{"device": dev.Name(), "err": err})
			}
		}
	}
}

func (d *qemu) init() error {
	// Compute the expanded config and device list.
	err := d.expandConfig()
	if err != nil {
		return err
	}

	return nil
}

// Delete the instance.
// cleanupDependencies controls whether dependent resources (e.g. volumes,
// and related state) are removed along with the instance.
// When false, dependencies are preserved (e.g. storage-only moves).
func (d *qemu) Delete(force bool, cleanupDependencies bool) error {
	if d.IsSnapshot() {
		parentName, _, _ := api.GetParentAndSnapshotName(d.name)

		err := d.checkSnapshotChange(parentName)
		if err != nil {
			return err
		}
	}

	// Setup a new operation.
	op, err := operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionDelete, nil, false, false)
	if err != nil {
		if errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
			// An existing matching operation has now succeeded, return.
			return nil
		}

		return fmt.Errorf("Failed to create instance delete operation: %w", err)
	}

	defer func() { op.Done(err) }()

	if d.IsRunning() {
		err = api.StatusErrorf(http.StatusBadRequest, "Instance is running")
		return err
	}

	err = d.delete(force, cleanupDependencies)
	if err != nil {
		return err
	}

	// If dealing with a snapshot, refresh the backup file on the parent.
	if d.IsSnapshot() {
		parentName, _, _ := api.GetParentAndSnapshotName(d.name)

		// Load the parent.
		var parent instance.Instance

		parent, err = instance.LoadByProjectAndName(d.state, d.project.Name, parentName)
		if err != nil {
			return fmt.Errorf("Invalid parent: %w", err)
		}

		// Update the backup file.
		err = parent.UpdateBackupFile()
		if err != nil {
			return err
		}
	}

	return nil
}

// Delete the instance without creating an operation lock.
func (d *qemu) delete(force bool, cleanupDependencies bool) error {
	ctxMap := logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
	}

	if d.isSnapshot {
		d.logger.Info("Deleting instance snapshot", ctxMap)
	} else {
		d.logger.Info("Deleting instance", ctxMap)
	}

	// Check if instance is delete protected.
	if !force && util.IsTrue(d.expandedConfig["security.protection.delete"]) && !d.IsSnapshot() {
		return errors.New("Instance has delete protection enabled")
	}

	// Delete any persistent warnings for instance.
	err := d.warningsDelete()
	if err != nil {
		return err
	}

	// Run device removal function for each device while the instance volume still exists.
	if !d.IsSnapshot() {
		d.devicesRemove(d, cleanupDependencies)
	}

	// Attempt to initialize storage interface for the instance.
	pool, err := d.getStoragePool()
	if err != nil && !response.IsNotFoundError(err) {
		return err
	} else if pool != nil {
		if d.IsSnapshot() {
			// Remove snapshot volume and database record.
			err = pool.DeleteInstanceSnapshot(d, cleanupDependencies, nil)
			if err != nil {
				return err
			}
		} else {
			// Remove all snapshots.
			err := d.deleteSnapshots(func(snapInst instance.Instance) error {
				return snapInst.(*qemu).delete(true, cleanupDependencies) // Internal delete function that doesn't lock.
			})
			if err != nil {
				return fmt.Errorf("Failed deleting instance snapshots: %w", err)
			}

			// Remove the storage volume and database records.
			err = pool.DeleteInstance(d, nil)
			if err != nil {
				return err
			}

			if cleanupDependencies {
				storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.Project().Name, db.StoragePoolVolumeTypeCustom)
				if err != nil {
					return err
				}

				// Delete all dependent volumes associated with this instance.
				err = d.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
					// Load the pool for the disk.
					diskPool, err := storagePools.LoadByName(d.state, dev.Config["pool"])
					if err != nil {
						return fmt.Errorf("Failed loading storage pool: %w", err)
					}

					volName, _ := internalInstance.SplitVolumeSource(dev.Config["source"])
					err = diskPool.DeleteCustomVolume(storageProjectName, volName, nil)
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
	}

	// Perform other cleanup steps if not snapshot.
	if !d.IsSnapshot() {
		// Remove all backups.
		backups, err := d.Backups()
		if err != nil {
			return err
		}

		for _, backup := range backups {
			err = backup.Delete()
			if err != nil {
				return err
			}
		}

		// Clean things up.
		d.cleanup()
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Remove the database record of the instance or snapshot instance.
		return tx.DeleteInstance(ctx, d.Project().Name, d.Name())
	})
	if err != nil {
		d.logger.Error("Failed deleting instance entry", logger.Ctx{"project": d.Project().Name})
		return err
	}

	if d.isSnapshot {
		d.logger.Info("Deleted instance snapshot", ctxMap)
	} else {
		d.logger.Info("Deleted instance", ctxMap)
	}

	if d.isSnapshot {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceSnapshotDeleted.Event(d, nil))
	} else {
		err = d.state.Authorizer.DeleteInstance(d.state.ShutdownCtx, d.project.Name, d.Name())
		if err != nil {
			logger.Error("Failed to remove instance from authorizer", logger.Ctx{"name": d.Name(), "project": d.project.Name, "error": err})
		}

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceDeleted.Event(d, nil))
	}

	return nil
}

// Export publishes the instance.
func (d *qemu) Export(metaWriter io.Writer, rootfsWriter io.Writer, properties map[string]string, expiration time.Time, tracker *ioprogress.ProgressTracker) (*api.ImageMetadata, error) {
	ctxMap := logger.Ctx{
		"created":   d.creationDate,
		"ephemeral": d.ephemeral,
		"used":      d.lastUsedDate,
	}

	if d.IsRunning() {
		return nil, errors.New("Cannot export a running instance as an image")
	}

	d.logger.Info("Exporting instance", ctxMap)

	// Start the storage.
	mountInfo, err := d.mount()
	if err != nil {
		d.logger.Error("Failed exporting instance", ctxMap)
		return nil, err
	}

	defer logger.WarnOnError(d.unmount, "Failed to unmount instance")

	// Create the tarball.
	metaTarWriter := instancewriter.NewInstanceTarWriter(metaWriter, nil)

	// Path inside the tar image is the pathname starting after cDir.
	cDir := d.Path()
	offset := len(cDir) + 1

	writeToMetaTar := func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		err = metaTarWriter.WriteFile(path[offset:], path, fi, false)
		if err != nil {
			d.logger.Debug("Error tarring up", logger.Ctx{"path": path, "err": err})
			return err
		}

		return nil
	}

	// Get the instance's architecture.
	var arch string
	if d.IsSnapshot() {
		parentName, _, _ := api.GetParentAndSnapshotName(d.name)
		parent, err := instance.LoadByProjectAndName(d.state, d.project.Name, parentName)
		if err != nil {
			_ = metaTarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return nil, err
		}

		arch, _ = osarch.ArchitectureName(parent.Architecture())
	} else {
		arch, _ = osarch.ArchitectureName(d.architecture)
	}

	if arch == "" {
		arch, err = osarch.ArchitectureName(d.state.OS.Architectures[0])
		if err != nil {
			d.logger.Error("Failed exporting instance", ctxMap)
			return nil, err
		}
	}

	// Generate metadata.yaml.
	meta := api.ImageMetadata{}
	fnam := filepath.Join(cDir, "metadata.yaml")

	if util.PathExists(fnam) {
		// Parse the metadata, confined to the instance directory so an imported snapshot's symlink isn't followed.
		content, err := readRegularFileInRoot(cDir, "metadata.yaml")
		if err != nil {
			_ = metaTarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return nil, err
		}

		err = yaml.Load(content, &meta, localUtil.YAMLNoAliases)
		if err != nil {
			_ = metaTarWriter.Close()
			d.logger.Error("Failed exporting instance", ctxMap)
			return nil, err
		}
	}

	// Fill in the metadata.
	meta.Architecture = arch
	meta.CreationDate = time.Now().UTC().Unix()

	if meta.Properties == nil {
		meta.Properties = map[string]string{}
	}

	maps.Copy(meta.Properties, properties)

	if !expiration.IsZero() {
		meta.ExpiryDate = expiration.UTC().Unix()
	}

	// Write the new metadata.yaml.
	tempDir, err := os.MkdirTemp("", "incus_metadata_")
	if err != nil {
		_ = metaTarWriter.Close()
		d.logger.Error("Failed exporting instance", ctxMap)
		return nil, err
	}

	defer logger.WarnOnError(func() error { return os.RemoveAll(tempDir) }, "Failed to remove temporary directory")

	data, err := yaml.Dump(&meta, yaml.WithV2Defaults())
	if err != nil {
		_ = metaTarWriter.Close()
		d.logger.Error("Failed exporting instance", ctxMap)
		return nil, err
	}

	fnam = filepath.Join(tempDir, "metadata.yaml")
	err = os.WriteFile(fnam, data, 0o644)
	if err != nil {
		_ = metaTarWriter.Close()
		d.logger.Error("Failed exporting instance", ctxMap)
		return nil, err
	}

	// Add metadata.yaml to the tarball.
	fi, err := os.Lstat(fnam)
	if err != nil {
		_ = metaTarWriter.Close()
		d.logger.Error("Failed exporting instance", ctxMap)
		return nil, err
	}

	tmpOffset := len(filepath.Dir(fnam)) + 1
	err = metaTarWriter.WriteFile(fnam[tmpOffset:], fnam, fi, false)
	if err != nil {
		_ = metaTarWriter.Close()
		d.logger.Debug("Error writing to tarfile", logger.Ctx{"err": err})
		d.logger.Error("Failed exporting instance", ctxMap)
		return nil, err
	}

	// Convert from raw to qcow2 and add to tarball.
	tmpPath, err := os.MkdirTemp(internalUtil.VarPath("images"), "incus_export_")
	if err != nil {
		return nil, err
	}

	defer logger.WarnOnError(func() error { return os.RemoveAll(tmpPath) }, "Failed to remove temporary directory")

	if mountInfo.DiskPath == "" {
		return nil, errors.New("No disk path available from mount")
	}

	fPath := fmt.Sprintf("%s/rootfs.img", tmpPath)

	// On some storage drivers (lvmcluster), the volume holds a qcow2 container rather than raw data.
	// Take the format from the volume config, never from the disk's own (tenant-controlled) content.
	srcFormat := "raw"
	if mountInfo.Qcow2 {
		srcFormat = storageDrivers.BlockVolumeTypeQcow2
	}

	// Convert to qcow2 image.
	cmd := []string{
		"nice", "-n19", // Run with low priority to reduce CPU impact on other processes.
		"qemu-img", "convert", "-p", "-f", srcFormat, "-O", "qcow2",
	}

	if rootfsWriter != nil {
		// Compress the qcow2 image if publishing a split image.
		cmd = append(cmd, "-c")
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Check for Direct I/O support.
	from, err := os.OpenFile(mountInfo.DiskPath, unix.O_DIRECT|unix.O_RDONLY, 0)
	if err == nil {
		cmd = append(cmd, "-T", "none")
		_ = from.Close()
	}

	to, err := os.OpenFile(fPath, unix.O_DIRECT|unix.O_CREAT, 0o600)
	if err == nil {
		cmd = append(cmd, "-t", "none")
		_ = to.Close()
	}

	reverter.Add(func() { _ = os.Remove(fPath) })

	cmd = append(cmd, mountInfo.DiskPath, fPath)

	_, err = apparmor.QemuImg(d.state.OS, cmd, mountInfo.DiskPath, fPath, tracker)
	if err != nil {
		return nil, fmt.Errorf("Failed converting instance to qcow2: %w", err)
	}

	// Read converted file info and write file to tarball in the case of unified image
	// For split images, just write as a qcow2 file
	if rootfsWriter == nil {
		imgOffset := len(tmpPath) + 1
		fi, err = os.Lstat(fPath)
		if err != nil {
			return nil, err
		}

		err = metaTarWriter.WriteFile(fPath[imgOffset:], fPath, fi, false)
		if err != nil {
			return nil, err
		}
	} else {
		f, err := os.Open(fPath)
		if err != nil {
			return nil, err
		}

		r := io.Reader(f)
		_, err = util.SafeCopy(rootfsWriter, r)
		if err != nil {
			return nil, err
		}
	}

	// Include all the templates.
	fnam = d.TemplatesPath()
	if util.PathExists(fnam) {
		err = filepath.Walk(fnam, writeToMetaTar)
		if err != nil {
			d.logger.Error("Failed exporting instance", ctxMap)
			return nil, err
		}
	}

	// Include the files used for direct kernel boot.
	for _, name := range []string{"kernel.img", "initrd.img", "kernel.cmdline", "kernel.uki"} {
		fnam = filepath.Join(cDir, name)
		fi, err := os.Lstat(fnam)
		if err != nil {
			continue
		}

		err = writeToMetaTar(fnam, fi, nil)
		if err != nil {
			d.logger.Error("Failed exporting instance", ctxMap)
			return nil, err
		}
	}

	err = metaTarWriter.Close()
	if err != nil {
		d.logger.Error("Failed exporting instance", ctxMap)
		return nil, err
	}

	reverter.Success()
	d.logger.Info("Exported instance", ctxMap)
	return &meta, nil
}

// MigrateSend is not currently supported.
func (d *qemu) MigrateSend(args instance.MigrateSendArgs) error {
	d.logger.Debug("Migration send starting")
	defer d.logger.Debug("Migration send stopped")

	// Check for stateful support.
	if args.Live && !d.CanLiveMigrate() {
		return errors.New("Live migration requires migration.stateful to be set to true")
	}

	// Setup a new operation, unless the caller already holds the lock.
	var op *operationlock.InstanceOperation
	if args.InstanceOperation == nil {
		op = operationlock.Get(d.Project().Name, d.Name())
		if op != nil && op.ActionMatch(operationlock.ActionMigrate) {
			return errors.New("The instance is already being migrated")
		}

		var err error

		op, err = operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionMigrate, nil, false, true)
		if err != nil {
			return err
		}
	}

	// Let an ongoing snapshot finish first.
	err := d.migrateSnapshotWait()
	if err != nil {
		op.Done(err)
		return err
	}

	// Let a guest stopping during the transfer abort the migration, its stop hook then waits for the cleanup.
	migrateCtx, cancelMigrate := context.WithCancelCause(context.Background())
	defer cancelMigrate(nil)

	if args.Live {
		defer d.waitStopHook()
		defer d.liveMigrationDone(d.liveMigrationTrack(cancelMigrate))

		// Both use the same overlays, let an ongoing snapshot finish first.
		d.diskOverlaysWait()
	}

	// Wait for essential migration connections before negotiation.
	connectionsCtx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	filesystemConn, err := args.FilesystemConn(connectionsCtx)
	if err != nil {
		op.Done(err)
		return err
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		err := fmt.Errorf("Failed loading instance: %w", err)
		op.Done(err)
		return err
	}

	clusterMove := args.ClusterMoveSourceName != ""
	remoteClusterMove := clusterMove && pool.Driver().Info().Remote
	storageMove := args.StoragePool != ""

	// The refresh argument passed to MigrationTypes() is always set
	// to false here. The migration source/sender doesn't need to care whether
	// or not it's doing a refresh as the migration sink/receiver will know
	// this, and adjust the migration types accordingly.
	// The same applies for clusterMove and storageMove, which are set to the most optimized defaults.
	poolMigrationTypes := pool.MigrationTypes(storagePools.InstanceContentType(d), false, args.Snapshots, true, false)
	if len(poolMigrationTypes) == 0 {
		err := errors.New("No source migration types available")
		op.Done(err)
		return err
	}

	// Convert the pool's migration type options to an offer header to target.
	// Populate the Fs, ZfsFeatures and RsyncFeatures fields.
	offerHeader := localMigration.TypesToHeader(poolMigrationTypes...)

	// Offer to send index header.
	indexHeaderVersion := localMigration.IndexHeaderVersion
	offerHeader.IndexHeaderVersion = &indexHeaderVersion

	// For VMs, send block device size hint in offer header so that target can create the volume the same size.
	// Skipped on remote cluster moves as the volume is used in place.
	var blockSize int64
	if !remoteClusterMove || storageMove {
		blockSize, err = storagePools.InstanceDiskBlockSize(pool, d, d.op)
		if err != nil {
			err := fmt.Errorf("Failed getting source disk size: %w", err)
			op.Done(err)
			return err
		}

		d.logger.Debug("Set migration offer volume size", logger.Ctx{"blockSize": blockSize})
		offerHeader.VolumeSize = &blockSize
	}

	srcConfig, err := pool.GenerateInstanceBackupConfig(d, args.Snapshots, true, d.op)
	if err != nil {
		err := fmt.Errorf("Failed generating instance migration config: %w", err)
		op.Done(err)
		return err
	}

	// On a cluster move the dependent volumes on shared storage are taken over by the target
	// rather than transferred, so they're kept out of the offer.
	dependentVolumesOffer, err := storagePools.GenerateMigrationVolumesOffer(d.state, d, srcConfig, args.Snapshots, args.Devices, args.SkipDependentVolumes, clusterMove, d.op)
	if err != nil {
		err := fmt.Errorf("Failed generating instance depending volumes offer: %w", err)
		op.Done(err)
		return err
	}

	// Filesystem volumes are shared over 9p, which QEMU can't live migrate.
	if args.Live {
		for _, vol := range dependentVolumesOffer {
			if vol.GetContentType() != string(storageDrivers.ContentTypeBlock) {
				err := fmt.Errorf("Live migration isn't supported for dependent disk %q with a filesystem volume", vol.GetDeviceName())
				op.Done(err)
				return err
			}
		}
	}

	offerHeader.DependentVolumes = dependentVolumesOffer

	contentType := storagePools.InstanceContentType(d)
	// If we are copying snapshots, retrieve a list of snapshots from source volume.
	if args.Snapshots {
		offerHeader.SnapshotNames = make([]string, 0, len(srcConfig.Snapshots))
		offerHeader.Snapshots = make([]*migration.Snapshot, 0, len(srcConfig.Snapshots))

		for i := range srcConfig.Snapshots {
			offerHeader.SnapshotNames = append(offerHeader.SnapshotNames, srcConfig.Snapshots[i].Name)

			// Calculating snapshot size can be very slow, skip unless absolutely needed.
			if !remoteClusterMove || storageMove {
				snapSize, err := storagePools.CalculateVolumeSnapshotSize(d.Project().Name, pool, contentType, storageDrivers.VolumeTypeVM, d.Name(), srcConfig.Snapshots[i].Name)
				if err != nil {
					op.Done(err)
					return err
				}

				srcConfig.Snapshots[i].Config["size"] = fmt.Sprintf("%d", snapSize)
			}

			offerHeader.Snapshots = append(offerHeader.Snapshots, instance.SnapshotToProtobuf(srcConfig.Snapshots[i]))
		}
	}

	// Offer QEMU to QEMU live state transfer state transfer feature.
	// If the request is for live migration, then offer that live QEMU to QEMU state transfer can proceed.
	// Otherwise we'll fallback to doing stateful stop, migrate, and then stateful start, which will still
	// fulfil the "live" part of the request, albeit with longer pause of the instance during the process.
	if args.Live {
		offerHeader.Criu = migration.CRIUType_VM_QEMU.Enum()

		// Offer parallel channels for the state transfer.
		channels := qemuMigrationChannels()
		offerHeader.MultifdChannels = &channels

		// QEMU only accepts parallel channels from a VM with its own UUID.
		instUUID := d.localConfig["volatile.uuid"]
		offerHeader.Uuid = &instUUID

		// Offer to carry the persistent bitmaps in the state transfer.
		offerHeader.DirtyBitmaps = new(true)

		// Offer to have the target ask before it runs the guest.
		offerHeader.HandOver = new(true)

		// Offer a connection per dependent volume so they can all be synced before the guest pauses.
		if args.FilesystemConnExtra != nil {
			offerHeader.DiskChannels = new(uint32(localMigration.MaxExtraConns))
		}
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Write the local TPM and UEFI state back so the volume is complete before it's shared or sent.
	if args.Live {
		err = mirror.Pause(d.RunPath())
		if err == nil {
			reverter.Add(func() { _ = mirror.Resume(d.RunPath()) })
		}
	} else {
		err = mirror.Flush(d.RunPath())
	}

	if err != nil {
		err := fmt.Errorf("Failed saving local instance state: %w", err)
		op.Done(err)
		return err
	}

	// When moving between cluster members on shared storage, the target mounts the config
	// volume while we still have it mounted. Make it read-only so it's clean and stays so.
	configReadOnly := false
	if args.Live && remoteClusterMove && !storageMove {
		err = linux.SetMountReadOnly(d.Path(), true)
		if err == nil {
			configReadOnly = true
			reverter.Add(func() { _ = linux.SetMountReadOnly(d.Path(), false) })
		} else if !util.PathExists(d.localImageMetadataDir()) {
			// Needed for upgrades, QEMU started by older versions keeps the metadata images open
			// on the config volume. This can go away with Incus 8.0.
			d.logger.Warn("Failed making config volume read-only, syncing it instead", logger.Ctx{"err": err})

			err = linux.SyncFS(d.Path())
			if err != nil {
				err := fmt.Errorf("Failed syncing config volume: %w", err)
				op.Done(err)
				return err
			}
		} else {
			// Two members writing the same volume corrupt it, so never go ahead without the protection.
			err := fmt.Errorf("Failed making config volume read-only: %w", err)
			writers := linux.MountWriters(d.Path())
			if len(writers) > 0 {
				err = fmt.Errorf("%w (open for writing by %s)", err, strings.Join(writers, ", "))
			}

			op.Done(err)
			return err
		}
	}

	// The target can only activate the volumes once they're shared, dependent disks stay in place even when the root moves.
	if args.Live && clusterMove {
		d.stopStorageLock()

		err = pool.SetInstanceAccessMode(d, storageDrivers.VolumeAccessModeShared, d.op)
		if err != nil {
			err := fmt.Errorf("Failed sharing storage volumes with the target: %w", err)
			op.Done(err)
			return err
		}

		reverter.Add(func() { d.lockStorageExclusive(d, pool) })
	}

	// Send offer to target.
	d.logger.Debug("Sending migration offer to target")
	err = args.ControlSend(offerHeader)
	if err != nil {
		err := fmt.Errorf("Failed sending migration offer header: %w", err)
		op.Done(err)
		return err
	}

	// Receive response from target.
	d.logger.Debug("Waiting for migration offer response from target")
	respHeader := &migration.MigrationHeader{}
	err = args.ControlReceive(respHeader, true)
	if err != nil {
		err := fmt.Errorf("Failed receiving migration offer response: %w", err)
		op.Done(err)
		return err
	}

	d.logger.Debug("Got migration offer response from target")

	// Negotiated migration types.
	migrationTypes, err := localMigration.MatchTypes(respHeader, storagePools.FallbackMigrationType(contentType), poolMigrationTypes)
	if err != nil {
		err := fmt.Errorf("Failed to negotiate migration type: %w", err)
		op.Done(err)
		return err
	}

	// The target can only negotiate types for the volumes we offered, not redefine them.
	err = storagePools.ValidateDependentVolumesAgainstOffer(offerHeader.DependentVolumes, respHeader.DependentVolumes)
	if err != nil {
		op.Done(err)
		return err
	}

	volumesWithTypes, err := storagePools.DependentVolumesMatchMigrationType(d.state, respHeader, args.Snapshots, nil, true, clusterMove)
	if err != nil {
		err := fmt.Errorf("Failed to negotiate migration types for dependent volumes: %w", err)
		op.Done(err)
		return err
	}

	_, srcSnapName, _ := api.GetParentAndSnapshotName(d.name)
	dependentVolumes := []localMigration.DependentVolumeArgs{}
	for _, volWithType := range volumesWithTypes {
		vol := localMigration.ProtobufToDependentVolume(volWithType.Volume, volWithType.VolumeTypes[0], nil)

		// Copying from an instance snapshot, send the matching volume snapshots.
		if d.IsSnapshot() {
			vol.Name = fmt.Sprintf("%s/%s", vol.Name, srcSnapName)
		}

		dependentVolumes = append(dependentVolumes, vol)
	}

	volSourceArgs := &localMigration.VolumeSourceArgs{
		IndexHeaderVersion: respHeader.GetIndexHeaderVersion(), // Enable index header frame if supported.
		Name:               d.Name(),
		MigrationType:      migrationTypes[0],
		Snapshots:          offerHeader.SnapshotNames,
		TrackProgress:      true,
		Refresh:            respHeader.GetRefresh(),
		AllowInconsistent:  args.AllowInconsistent,
		VolumeOnly:         !args.Snapshots,
		Info:               &localMigration.Info{Config: srcConfig},
		ClusterMove:        clusterMove,
		StorageMove:        storageMove,
		DependentVolumes:   dependentVolumes,
	}

	// Only send the snapshots that the target requests when refreshing.
	if respHeader.GetRefresh() {
		volSourceArgs.Snapshots = localMigration.RequestedSnapshots(offerHeader.SnapshotNames, respHeader.GetSnapshotNames())
		allSnapshots := volSourceArgs.Info.Config.VolumeSnapshots

		// Ensure that only the requested snapshots are included in the migration index header.
		volSourceArgs.Info.Config.VolumeSnapshots = make([]*api.StorageVolumeSnapshot, 0, len(volSourceArgs.Snapshots))
		for i := range allSnapshots {
			if slices.Contains(volSourceArgs.Snapshots, allSnapshots[i].Name) {
				volSourceArgs.Info.Config.VolumeSnapshots = append(volSourceArgs.Info.Config.VolumeSnapshots, allSnapshots[i])
			}
		}
	}

	// Detect whether the far side has chosen to use QEMU to QEMU live state transfer mode, and if so then
	// wait for the connection to be established.
	var stateConn io.ReadWriteCloser
	var stateConnExtra []io.ReadWriteCloser
	var diskConns []io.ReadWriteCloser
	if args.Live && respHeader.Criu != nil && *respHeader.Criu == migration.CRIUType_VM_QEMU {
		// Negotiation can take a while on a busy server, so the state connections get their own timeout.
		stateCtx, stateCancel := context.WithTimeout(context.Background(), time.Second*10)
		defer stateCancel()

		stateConn, err = args.StateConn(stateCtx)
		if err != nil {
			op.Done(err)
			return err
		}

		// The target picks the number of parallel channels within what was offered.
		// They come on top of the main state connection, matching QEMU's multifd-channels parameter.
		channels := respHeader.GetMultifdChannels()
		if channels > 0 {
			if channels > qemuMigrationChannels() || args.StateConnExtra == nil {
				err = fmt.Errorf("Unexpected request for %d migration channels", channels)
				op.Done(err)
				return err
			}

			stateConnExtra, err = args.StateConnExtra(stateCtx, int(channels))
			if err != nil {
				op.Done(err)
				return err
			}
		}

		// The target asks for a connection per dependent volume when it can take them all at once.
		diskChannels := respHeader.GetDiskChannels()
		if diskChannels > 0 {
			if diskChannels > localMigration.MaxExtraConns || int(diskChannels) != len(dependentVolumes) || args.FilesystemConnExtra == nil {
				err = fmt.Errorf("Unexpected request for %d disk transfer channels", diskChannels)
				op.Done(err)
				return err
			}

			diskConns, err = args.FilesystemConnExtra(stateCtx, int(diskChannels))
			if err != nil {
				op.Done(err)
				return err
			}
		}
	}

	g, ctx := errgroup.WithContext(migrateCtx)

	// Receives what the target made of the migration.
	chTarget := make(chan error, 1)

	// Tracks the hand-over of the guest to the target.
	handOver := &qemuLiveHandOver{keepPaused: args.KeepPaused, result: chTarget}

	var chAsked chan struct{}
	if stateConn != nil && respHeader.GetHandOver() {
		chAsked = make(chan struct{})
		handOver.asked = chAsked
		handOver.grant = func() error {
			return args.ControlSend(&migration.MigrationControl{Success: new(true), HandOver: new(true)})
		}
	}

	// Start control connection monitor.
	g.Go(func() error {
		d.logger.Debug("Migrate send control monitor started")
		defer d.logger.Debug("Migrate send control monitor finished")

		controlResult := make(chan error, 1) // Buffered to allow go routine to end if no readers.

		// This will read the result message from the target side and detect disconnections.
		go func() {
			asked := false

			for {
				resp := migration.MigrationControl{}
				err := args.ControlReceive(&resp, false)
				if err != nil {
					controlResult <- fmt.Errorf("Error reading migration control target: %w", err)
					return
				}

				if !resp.GetSuccess() {
					controlResult <- qemuMigrationTargetError{message: resp.GetMessage()}
					return
				}

				// The target asks before it runs the guest, its result follows.
				if chAsked != nil && resp.GetHandOver() && !asked {
					asked = true
					close(chAsked)

					continue
				}

				controlResult <- nil

				return
			}
		}()

		// End as soon as we get control message/disconnection from the target side or a local error.
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case err = <-controlResult:
		}

		chTarget <- err

		return err
	})

	// Start error monitoring routine, this will detect when an error is returned from the other routines,
	// and if that happens it will disconnect the migration connections which will trigger the other routines
	// to finish.
	go func() {
		<-ctx.Done()
		args.Disconnect()
	}()

	g.Go(func() error {
		d.logger.Debug("Migrate send transfer started")
		defer d.logger.Debug("Migrate send transfer finished")

		var err error

		// Start live state transfer using state connection if supported.
		if stateConn != nil {
			// When performing intra-cluster same-name move, take steps to prevent corruption
			// of volatile device config keys during start & stop of instance on source/target.
			if args.ClusterMoveSourceName == d.name {
				// Disable VolatileSet from persisting changes to the database.
				// This is so the volatile changes written by the running receiving member
				// are not lost when the source instance is stopped.
				d.volatileSetPersistDisable = true

				// Store a reference to this instance (which has the old volatile settings)
				// to allow the onStop hook to pick it up, which allows the devices being
				// stopped to access their volatile settings stored when the instance
				// originally started on this cluster member.
				instanceRefSet(d)
				defer instanceRefClear(d)
			}

			err = d.migrateSendLive(ctx, pool, args.ClusterMoveSourceName, args.StoragePool, blockSize, filesystemConn, diskConns, stateConn, stateConnExtra, volSourceArgs, respHeader.GetDirtyBitmaps(), handOver)
			if err != nil {
				return err
			}
		} else {
			// Perform stateful stop if live state transfer is not supported by target.
			if args.Live {
				// The state file is written to the config volume.
				if configReadOnly {
					err = linux.SetMountReadOnly(d.Path(), false)
					if err != nil {
						return fmt.Errorf("Failed making config volume writable: %w", err)
					}
				}

				err = d.Stop(true)
				if err != nil {
					return fmt.Errorf("Failed statefully stopping instance: %w", err)
				}
			}

			err = pool.MigrateInstance(d, filesystemConn, volSourceArgs, d.op)
			if err != nil {
				return err
			}
		}

		return nil
	})

	// Wait for routines to finish and collect first error.
	{
		err := g.Wait()
		if err != nil {
			if !handOver.committed {
				if migrateCtx.Err() != nil {
					err = context.Cause(migrateCtx)
				}

				// The instance stays here, so its volatile config must be persisted again.
				d.volatileSetPersistDisable = false

				op.Done(err)
				return err
			}

			// The guest may run on the other server, so it's left paused here.
			if !clusterMove {
				err = fmt.Errorf("Failed getting the result from the target, leaving the instance paused: %w", err)
				reverter.Success()
				op.Done(err)

				return err
			}

			// Post hand-over errors can't undo the migration, rely on the target's own result instead.
			d.logger.Warn("Ignoring migration error received after hand-over", logger.Ctx{"err": err})
		}

		reverter.Success()
		op.Done(nil)

		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceMigrated.Event(d, nil))

		return nil
	}
}

// ephemeralSnapshotDir returns the host-local directory temporary snapshots are created in.
// They hold guest writes, so can't live on the instance volume with its small quota and read-only periods.
func (d *qemu) ephemeralSnapshotDir() (string, error) {
	snapshotDir := d.localImageMetadataDir()

	err := os.MkdirAll(snapshotDir, 0o700)
	if err != nil {
		return "", fmt.Errorf("Failed creating temporary snapshot directory: %w", err)
	}

	// Label the directory for the confined QEMU process, the snapshots inherit it.
	err = d.selinuxLabelPath(snapshotDir)
	if err != nil {
		return "", err
	}

	return snapshotDir, nil
}

// prepareEphemeralSnapshot sets up an overlay block device suitable for short lived operations.
// When backed is true, the overlay is opened with the disk's current top node as its backing
// node, as needed by copy-before-write overlays.
// The overlay is limited to 20% of the disk size and 80% of the free space, onLimit runs once it grows past that.
// The guest is paused until the overlay is gone should it reach 80% of the free space, right away without onLimit.
func (d *qemu) prepareEphemeralSnapshot(monitor *qmp.Monitor, diskName string, diskSize int64, backed bool, snapshotDir string, onLimit func()) (string, string, func(), error) {
	snapshotDiskName := ephemeralSnapshotName(diskName)

	// Create snapshot of the disk.
	// The VM's config volume is normally used for this so that the maximum size of the snapshot can be
	// limited by setting the root disk's `size.state` property.
	snapshotFile := filepath.Join(snapshotDir, fmt.Sprintf("%s.qcow2", snapshotDiskName))

	// Find the disk's current top node, the base of the new overlay.
	blockDevs, err := d.fetchBlockDeviceChain(monitor, diskName)
	if err != nil {
		return "", "", nil, fmt.Errorf("Failed fetching block device chain: %w", err)
	}

	if len(blockDevs) == 0 {
		return "", "", nil, fmt.Errorf("No block device found for disk %q", diskName)
	}

	blockDevName := blockDevs[len(blockDevs)-1]

	// A backed overlay must match the size of the node it is backed by.
	if backed {
		diskSize, err = monitor.BlockNodeSize(blockDevName)
		if err != nil {
			return "", "", nil, fmt.Errorf("Failed fetching size for %q: %w", blockDevName, err)
		}
	}

	// Ensure there are no existing migration snapshot files.
	err = os.Remove(snapshotFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", "", nil, err
	}

	// Create qcow2 disk image with the maximum size set to the instance's root disk size for use as
	// a CoW target for the migration snapshot. This will be used during migration to store writes in
	// the guest whilst the storage driver is transferring the root disk and snapshots to the target.
	_, err = subprocess.RunCommand("qemu-img", "create", "-f", "qcow2", snapshotFile, fmt.Sprintf("%d", diskSize))
	if err != nil {
		return "", "", nil, fmt.Errorf("Failed opening file image for migration storage snapshot %q: %w", snapshotFile, err)
	}

	defer logger.WarnOnErrorExcept(func() error { return os.Remove(snapshotFile) }, []error{fs.ErrNotExist}, "Failed to remove snapshot file")

	l2CacheSize, err := d.qcow2L2CacheSizeFromFile(snapshotFile)
	if err != nil {
		return "", "", nil, err
	}

	// Pass the snapshot file to the running QEMU process.
	snapFile, err := os.OpenFile(snapshotFile, unix.O_RDWR, 0)
	if err != nil {
		return "", "", nil, fmt.Errorf("Failed opening file descriptor for migration storage snapshot %q: %w", snapshotFile, err)
	}

	defer logger.WarnOnErrorExcept(snapFile.Close, []error{os.ErrClosed}, "Failed to close snapshot file")

	// Remove the snapshot file as we don't want to sync this to the target.
	err = os.Remove(snapshotFile)
	if err != nil {
		return "", "", nil, err
	}

	info, err := monitor.SendFileWithFDSet(snapshotDiskName, snapFile, false)
	if err != nil {
		return "", "", nil, fmt.Errorf("Failed sending file descriptor of %q for migration storage snapshot: %w", snapFile.Name(), err)
	}

	defer logger.WarnOnError(func() error { return monitor.RemoveFDFromFDSet(snapshotDiskName) }, "Failed to remove FD from FD set")

	_ = snapFile.Close() // Don't prevent clean unmount when instance is stopped.

	// The overlay file is already unlinked, so there is no point in flushing it to disk.
	cache := map[string]any{
		"direct":   false,
		"no-flush": true,
	}

	blockDev := map[string]any{
		"driver":    "qcow2",
		"node-name": snapshotDiskName,
		"read-only": false,
		"cache":     cache,
		"file": map[string]any{
			"driver":    "file",
			"node-name": ephemeralSnapshotFileName(snapshotDiskName),
			"filename":  fmt.Sprintf("/dev/fdset/%d", info.ID),
			"cache":     cache,
		},
	}

	if l2CacheSize > 0 {
		blockDev["l2-cache-size"] = l2CacheSize
	}

	if backed {
		blockDev["backing"] = blockDevName
	}

	// Add the snapshot file as a block device (not visible to the guest OS).
	err = monitor.AddBlockDevice(blockDev, nil, false)
	if err != nil {
		return "", "", nil, fmt.Errorf("Failed adding migration storage snapshot block device: %w", err)
	}

	removeOverlay := func() {
		err := monitor.RemoveBlockDevice(snapshotDiskName)
		if err != nil {
			d.logger.Error("Failed removing temporary snapshot disk device", logger.Ctx{"err": err})
		}

		d.overlayLimitRelease(monitor, snapshotDiskName)
	}

	// Have QEMU report the overlay growing past its limit rather than let it fill the host.
	st, err := linux.StatVFS(snapshotDir)
	if err != nil {
		removeOverlay()
		return "", "", nil, fmt.Errorf("Failed checking free space for temporary snapshot: %w", err)
	}

	// The threshold is an offset in the file, zero would disable it.
	hardLimit := max(int64(st.Bavail)*int64(st.Bsize)/5*4, 1024*1024)

	limit := hardLimit
	if diskSize > 0 {
		limit = min(limit, max(diskSize/5, 1024*1024))
	}

	err = d.overlayLimitSet(monitor, snapshotDiskName, limit, hardLimit, onLimit)
	if err != nil {
		d.logger.Warn("Failed limiting the size of the temporary storage snapshot", logger.Ctx{"overlay": snapshotDiskName, "err": err})
	}

	return snapshotDiskName, blockDevName, removeOverlay, nil
}

// resumeGuest resumes a paused guest, leaving a guest that shut down to its stop hook.
// A guest finishing a migration is left alone too as QEMU refuses to resume it.
func (d *qemu) resumeGuest(monitor *qmp.Monitor) error {
	// Running the guest would fill up the host, it gets resumed once the overlay is gone.
	if d.overlayLimitPaused() {
		return nil
	}

	status, err := monitor.Status()
	if err != nil {
		return err
	}

	if status == "shutdown" || status == "finish-migrate" {
		return nil
	}

	err = monitor.Start()
	if err != nil {
		return err
	}

	d.resyncAgentClock()

	return nil
}

// migrationBitmapMapping maps the dirty bitmaps of the active layer of each disk to the node name of a freshly started target.
// Left to itself, QEMU also picks the read-only bitmaps of the snapshot layers and fails the migration.
func (d *qemu) migrationBitmapMapping(monitor *qmp.Monitor) ([]map[string]any, error) {
	blockdevNames, err := monitor.QueryNamedBlockNodes()
	if err != nil {
		return nil, fmt.Errorf("Failed fetching block nodes names: %w", err)
	}

	mapping := []map[string]any{}
	for _, dev := range d.expandedDevices.Sorted() {
		if dev.Config["type"] != "disk" {
			continue
		}

		nodeName := d.blockNodeName(linux.PathNameEncode(dev.Name))
		blockDevs := filterAndSortQcow2Blockdevs(blockdevNames, nodeName)
		if len(blockDevs) == 0 {
			continue
		}

		activeNode := blockDevs[len(blockDevs)-1]

		bitmaps, err := monitor.BlockNodeDirtyBitmaps(activeNode)
		if err != nil {
			return nil, err
		}

		entries := []map[string]string{}
		for _, bitmap := range bitmaps {
			if bitmap.Inconsistent {
				continue
			}

			entries = append(entries, map[string]string{"name": bitmap.Name, "alias": bitmap.Name})
		}

		if len(entries) == 0 {
			continue
		}

		mapping = append(mapping, map[string]any{"node-name": activeNode, "alias": nodeName, "bitmaps": entries})
	}

	return mapping, nil
}

// unlockPersistentBitmaps makes the persistent bitmaps of a qcow2 node writable again.
// QEMU turns them read-only once the node gets an overlay, which fails a later commit into it.
// The disk's qcow2 nodes, oldest first, stand in for what QEMU versions before 10.1 don't report.
func (d *qemu) unlockPersistentBitmaps(monitor *qmp.Monitor, nodeName string, chain []string) error {
	bitmaps, err := monitor.BlockNodeDirtyBitmaps(nodeName)
	if err != nil {
		return err
	}

	isPersistent := func(bitmap qmp.BlockDirtyInfo) bool { return bitmap.Persistent }
	if !slices.ContainsFunc(bitmaps, isPersistent) {
		return nil
	}

	_, children, err := monitor.BlockNodeChildren(nodeName)
	if err != nil {
		return err
	}

	// QEMU versions before 10.1 don't report the child nodes needed to reopen the node.
	if children["file"] == "" {
		idx := slices.Index(chain, nodeName)
		if idx < 0 {
			return nil
		}

		protocol, err := monitor.GetBlockNodeProtocol(nodeName)
		if err != nil {
			return err
		}

		children = map[string]string{"file": protocol.NodeName}
		if idx > 0 {
			children["backing"] = chain[idx-1]
		}
	}

	fileDriver, _, err := monitor.BlockNodeChildren(children["file"])
	if err != nil {
		return err
	}

	file, err := monitor.GetBlockNodeFile(nodeName)
	if err != nil {
		return err
	}

	l2CacheSize, err := d.qcow2L2CacheSize(file.VirtualSize, file.ClusterSize, file.ExtendedL2)
	if err != nil {
		return err
	}

	// Options left out are reset, so repeat the ones the node was added with.
	options := map[string]any{
		"driver":    "qcow2",
		"node-name": nodeName,
		"read-only": false,
		"discard":   "unmap",
		"file":      children["file"],
		"backing":   nil,
	}

	if children["backing"] != "" {
		options["backing"] = children["backing"]
	}

	if children["data-file"] != "" {
		options["data-file"] = children["data-file"]
	} else if fileDriver == "host_device" {
		options["discard-no-unref"] = true
	}

	if l2CacheSize > 0 {
		options["l2-cache-size"] = l2CacheSize
	}

	// Reopening the node read-write resets the state of its bitmaps.
	err = monitor.BlockDevReopen([]map[string]any{options})
	if err != nil {
		return fmt.Errorf("Failed reopening %q: %w", nodeName, err)
	}

	return nil
}

// mergeEphemeralSnapshot merges an ephemeral snapshot back into its base disk and removes it.
// On merge failure the overlay is kept attached as it still holds the guest's writes.
func (d *qemu) mergeEphemeralSnapshot(monitor *qmp.Monitor, overlayNode string) error {
	// Resume guest (this is needed as it will prevent merging the snapshot if paused).
	err := d.resumeGuest(monitor)
	if err != nil {
		d.logger.Warn("Failed resuming instance", logger.Ctx{"err": err})
	}

	// Without a base QEMU would merge into the deepest node, collapsing the disk's snapshot layers.
	_, children, err := monitor.BlockNodeChildren(overlayNode)
	baseNode := children["backing"]
	if baseNode == "" {
		d.logger.Warn("Base of temporary storage snapshot unknown, merging into the deepest node", logger.Ctx{"overlay": overlayNode, "err": err})
	} else {
		// Let the merge write to a base holding persistent bitmaps.
		err = d.unlockPersistentBitmaps(monitor, baseNode, nil)
		if err != nil {
			d.logger.Warn("Failed making persistent bitmaps writable", logger.Ctx{"overlay": overlayNode, "err": err})
		}
	}

	// Merge the snapshot back into the source disk so we don't lose writes,
	// retrying as failures can be transient.
	for i := range 3 {
		if i > 0 {
			time.Sleep(time.Second)
		}

		err = monitor.BlockCommit(overlayNode, "", baseNode, "", true)
		if err == nil {
			break
		}
	}

	if err != nil {
		// Keep the overlay attached, removing it would discard the guest's writes.
		d.logger.Error("Failed merging temporary storage snapshot, guest writes remain in the overlay", logger.Ctx{"overlay": overlayNode, "err": err})
		return fmt.Errorf("Failed merging temporary storage snapshot %q: %w", overlayNode, err)
	}

	err = monitor.RemoveBlockDevice(overlayNode)

	// The guest's writes are back on its disk.
	d.overlayLimitRelease(monitor, overlayNode)

	if err != nil {
		d.logger.Error("Failed removing temporary snapshot disk device", logger.Ctx{"err": err})
		return err
	}

	return nil
}

// diskOverlaysLockName returns the name of the lock held while disks sit behind temporary overlays.
func (d *qemu) diskOverlaysLockName() string {
	return fmt.Sprintf("instance_disk_overlays_%s", project.Instance(d.Project().Name, d.Name()))
}

// diskOverlaysWait waits for the temporary disk overlays of an ongoing snapshot to be merged back.
func (d *qemu) diskOverlaysWait() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	unlock, err := locking.Lock(ctx, d.diskOverlaysLockName())
	if err != nil {
		d.logger.Error("Timed out waiting for temporary disk overlays to be merged")
		return
	}

	unlock()
}

// RedirectDiskWrites puts a temporary overlay on top of the given disks in a single transaction,
// so their volumes all stop changing at the same point in time without pausing the guest.
// The returned function merges the guest's writes back into the disks.
// ErrNotImplemented is returned when one of the disks can't be handled that way.
func (d *qemu) RedirectDiskWrites(devNames []string) (func(), error) {
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, err
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Keep the instance from stopping or migrating until the overlays are merged back.
	unlock, err := locking.Lock(context.TODO(), d.diskOverlaysLockName())
	if err != nil {
		return nil, err
	}

	reverter.Add(func() { unlock() })

	// Live migration uses the same overlays.
	qemuLiveMigrationsMu.Lock()
	_, migrating := qemuLiveMigrations[project.Instance(d.Project().Name, d.Name())]
	qemuLiveMigrationsMu.Unlock()

	if migrating {
		return nil, instance.ErrNotImplemented
	}

	nodes, err := monitor.QueryNamedBlockNodes()
	if err != nil {
		return nil, err
	}

	diskNames := make([]string, 0, len(devNames))
	diskSizes := make([]int64, 0, len(devNames))

	for _, devName := range devNames {
		diskName := d.blockNodeName(linux.PathNameEncode(devName))

		// Disks without a block node (filesystem shares) can't get an overlay.
		blockDevs := filterAndSortQcow2Blockdevs(nodes, diskName)
		if len(blockDevs) == 0 {
			return nil, instance.ErrNotImplemented
		}

		// The overlay is already in use (NBD export or failed merge).
		if slices.Contains(nodes, ephemeralSnapshotName(diskName)) {
			return nil, instance.ErrNotImplemented
		}

		blockDevName := blockDevs[len(blockDevs)-1]

		// QEMU turns persistent bitmaps read-only when their disk gets an overlay, making the
		// later merge fail.
		bitmaps, err := monitor.BlockNodeDirtyBitmaps(blockDevName)
		if err != nil {
			return nil, err
		}

		for _, bitmap := range bitmaps {
			if bitmap.Persistent {
				return nil, instance.ErrNotImplemented
			}
		}

		diskSize, err := monitor.BlockNodeSize(blockDevName)
		if err != nil {
			return nil, err
		}

		diskNames = append(diskNames, diskName)
		diskSizes = append(diskSizes, diskSize)
	}

	// Keep QEMU around if the guest shuts down so the overlays can be merged back.
	err = monitor.SetAction(map[string]string{"shutdown": "pause"})
	if err != nil {
		return nil, err
	}

	restoreAction := func() {
		err := monitor.SetAction(map[string]string{"shutdown": "poweroff"})
		if err != nil {
			d.logger.Warn("Failed restoring the shutdown action", logger.Ctx{"err": err})
		}
	}

	reverter.Add(restoreAction)

	snapshotDir, err := d.ephemeralSnapshotDir()
	if err != nil {
		return nil, err
	}

	overlays := make([]string, 0, len(diskNames))
	actions := make([]qmp.TransactionAction, 0, len(diskNames))

	for i, diskName := range diskNames {
		// The volumes can't change before the merge, so the guest only gets paused when out of room.
		overlayNode, baseNode, removeOverlay, err := d.prepareEphemeralSnapshot(monitor, diskName, diskSizes[i], false, snapshotDir, nil)
		if err != nil {
			return nil, err
		}

		reverter.Add(removeOverlay)

		overlays = append(overlays, overlayNode)
		actions = append(actions, qmp.TransactionAction{
			Type: "blockdev-snapshot",
			Data: map[string]any{"node": baseNode, "overlay": overlayNode},
		})
	}

	err = monitor.RunTransaction(actions)
	if err != nil {
		return nil, fmt.Errorf("Failed redirecting disk writes: %w", err)
	}

	merge := func() {
		// Failures are logged by the merge, the overlay then stays as it holds the guest's writes.
		for _, overlayNode := range overlays {
			_ = d.mergeEphemeralSnapshot(monitor, overlayNode)
		}

		restoreAction()
		unlock()
	}

	reverter.Success()

	return merge, nil
}

// removeEphemeralOverlay tears down a copy-before-write overlay, cancelling its backup job first.
func (d *qemu) removeEphemeralOverlay(monitor *qmp.Monitor, overlayNode string) error {
	defer d.overlayLimitRelease(monitor, overlayNode)

	// Cancel the copy-before-write job if it is still running.
	err := monitor.BlockJobCancelWait(overlayNode)
	if err != nil {
		d.logger.Debug("Failed cancelling overlay block job", logger.Ctx{"overlay": overlayNode, "err": err})
	}

	err = monitor.RemoveBlockDevice(overlayNode)
	if err != nil {
		return fmt.Errorf("Failed removing temporary snapshot overlay %q: %w", overlayNode, err)
	}

	return nil
}

// createEphemeralSnapshot creates a temporary snapshot of the disk that is intended for short-lived operations.
func (d *qemu) createEphemeralSnapshot(diskName string, diskSize int64, snapshotDir string) error {
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	// The guest keeps running from the overlay, so give up on the migration when it runs out of room.
	failMigration := func() {
		d.liveMigrationFail(errors.New("Temporary storage snapshot reached its size limit"))
	}

	snapshotDiskName, blockDevName, removeOverlay, err := d.prepareEphemeralSnapshot(monitor, diskName, diskSize, false, snapshotDir, failMigration)
	if err != nil {
		return err
	}

	// Take a snapshot of the disk and redirect writes to the snapshot disk.
	err = monitor.BlockDevSnapshot(blockDevName, snapshotDiskName)
	if err != nil {
		removeOverlay()
		return fmt.Errorf("Failed taking temporary migration storage snapshot: %w", err)
	}

	// Keep the persistent bitmaps usable, they get migrated with the state.
	err = d.unlockPersistentBitmaps(monitor, blockDevName, nil)
	if err != nil {
		d.logger.Warn("Failed making persistent bitmaps writable", logger.Ctx{"disk": diskName, "err": err})
	}

	return nil
}

// sendMigrationSnapshot transfers the snapshot to the target.
// If finalize is true, it completes the transfer before returning.
// Otherwise, it returns a finalize function that can be called later.
// The snapshot itself is left attached, the caller merges it back with mergeEphemeralSnapshot.
func (d *qemu) sendMigrationSnapshot(ctx context.Context, diskName string, filesystemConn io.ReadWriteCloser, finalize bool) (func() error, error) {
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, err
	}

	reverter := revert.New()
	defer reverter.Fail()

	targetDiskName := migrationNBDTarget(diskName)
	snapshotDiskName := ephemeralSnapshotName(diskName)

	pid, err := d.pid()
	if err != nil {
		return nil, err
	}

	qemuDir, cleanupDir, err := d.openSocketsDir(monitor, "nbd-migration", false)
	if err != nil {
		return nil, err
	}

	defer cleanupDir()

	sockPath := filepath.Join(d.socketsPath(), "nbd-migration.sock")

	err = os.Remove(sockPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("Failed to remove stale socket %q: %w", sockPath, err)
	}

	listener, err := linux.ListenUnix(sockPath)
	if err != nil {
		return nil, fmt.Errorf("Failed creating NBD unix listener: %w", err)
	}

	defer func() { _ = os.Remove(sockPath) }()
	defer logger.WarnOnError(listener.Close, "Failed to close listener")

	// Let the unprivileged QEMU connect to the root owned socket.
	if d.state.OS.UnprivUser != "" {
		err = os.Chown(sockPath, int(d.state.OS.UnprivUID), -1)
		if err != nil {
			return nil, fmt.Errorf("Failed to chown NBD socket: %w", err)
		}
	}

	// NBD servers speak first, so wait for the target's greeting rather than
	// blocking inside blockdev-add as the target can take minutes to get ready.
	greeting := make([]byte, 4096)
	greetingLen := 0
	chGreeting := make(chan error, 1)

	go func() {
		barriers := 0

		for {
			n, err := filesystemConn.Read(greeting)
			if err != nil {
				// Tolerate the odd stray barrier from the preceding transfer phase.
				if errors.Is(err, io.EOF) && n == 0 && barriers < 3 {
					barriers++
					continue
				}

				chGreeting <- err
				return
			}

			if n > 0 {
				greetingLen = n
				chGreeting <- nil
				return
			}
		}
	}()

	d.logger.Debug("Waiting for migration NBD server greeting", logger.Ctx{"diskName": diskName})

	var errGreeting error

	select {
	case errGreeting = <-chGreeting:
	case <-ctx.Done():
		errGreeting = ctx.Err()
	case <-time.After(10 * time.Minute):
		errGreeting = errors.New("Timed out")
	}

	if errGreeting != nil {
		return nil, fmt.Errorf("Failed waiting for migration NBD server: %w", errGreeting)
	}

	g, _ := errgroup.WithContext(context.Background())

	// Closed once all QEMU sent over NBD is forwarded, which has to happen before the transfer ends.
	nbdForwarded := make(chan struct{})
	closeForwarded := sync.OnceFunc(func() { close(nbdForwarded) })

	g.Go(func() error {
		defer closeForwarded()

		d.logger.Debug("NBD listener waiting for accept")

		var nbdConn *net.UnixConn

		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return fmt.Errorf("Failed accepting connection to NBD client unix listener: %w", err)
			}

			// Only our QEMU process may connect to the migration NBD socket.
			cred, err := linux.GetUcred(conn)
			if err != nil || int(cred.Pid) != pid {
				d.logger.Warn("Rejected foreign connection on the migration NBD socket", logger.Ctx{"err": err})
				_ = conn.Close()
				continue
			}

			nbdConn = conn
			break
		}

		defer logger.WarnOnError(nbdConn.Close, "Failed to close connection")

		d.logger.Debug("NBD connection on source started")

		// Replay the NBD server greeting received during the readiness wait.
		_, err := nbdConn.Write(greeting[:greetingLen])
		if err != nil {
			return fmt.Errorf("Failed forwarding NBD server greeting: %w", err)
		}

		go func() {
			_, _ = util.SafeCopy(filesystemConn, nbdConn)
			closeForwarded()
		}()

		_, _ = util.SafeCopy(nbdConn, filesystemConn)
		d.logger.Debug("NBD connection on source finished")

		return nil
	})

	// Connect to NBD migration target and add it the source instance as a disk device.
	d.logger.Debug("Connecting to migration NBD storage target", logger.Ctx{"targetDiskName": targetDiskName, "diskName": diskName})
	err = monitor.AddBlockDevice(map[string]any{
		"node-name": targetDiskName,
		"driver":    "raw",
		"file": map[string]any{
			"driver": "nbd",
			"export": diskName,
			"server": map[string]any{
				"type": "unix",
				"path": filepath.Join(qemuDir, "nbd-migration.sock"),
			},
		},
	}, nil, false)
	if err != nil {
		return nil, fmt.Errorf("Failed adding NBD device: %w", err)
	}

	reverter.Add(func() {
		time.Sleep(time.Second) // Wait for it to be released.
		err := monitor.RemoveBlockDevice(targetDiskName)
		if err != nil {
			d.logger.Warn("Failed removing NBD storage target device", logger.Ctx{"err": err})
		}
	})

	d.logger.Debug("Connected to migration NBD storage target")

	// Begin transferring any writes that occurred during the storage migration by transferring the
	// contents of the (top) migration snapshot to the target disk to bring them into sync.
	// Once this has completed the guest OS will be paused.
	d.logger.Debug("Migration storage snapshot transfer started")
	err = monitor.BlockDevMirror(snapshotDiskName, targetDiskName)
	if err != nil {
		return nil, fmt.Errorf("Failed transferring migration storage snapshot: %w", err)
	}

	reverter.Add(func() {
		err = monitor.BlockJobCancel(snapshotDiskName)
		if err != nil {
			d.logger.Error("Failed cancelling block job", logger.Ctx{"err": err})
		}
	})

	d.logger.Debug("Migration storage snapshot transfer finished")

	finalizeFunc := func() error {
		// Complete the migration snapshot sync process (the guest OS will remain paused).
		// Keep the NBD connection up until the mirror job is gone, or its last I/O and flush fail.
		d.logger.Debug("Migration storage snapshot transfer commit started")
		err = monitor.BlockJobCancelWait(snapshotDiskName)
		if err != nil {
			return fmt.Errorf("Failed cancelling block job: %w", err)
		}

		d.logger.Debug("Migration storage snapshot transfer commit finished")

		// Remove the NBD client disk, which flushes it and closes QEMU's NBD connection.
		err = monitor.RemoveBlockDevice(targetDiskName)
		if err != nil {
			d.logger.Warn("Failed removing NBD storage target device", logger.Ctx{"err": err})
		}

		d.logger.Debug("Removed NBD storage target device")

		// QEMU closed its NBD connection, so wait for its last requests to be forwarded.
		select {
		case <-nbdForwarded:
		case <-time.After(30 * time.Second):
			d.logger.Warn("Timed out waiting for the migration NBD connection to finish")
		}

		// Only now end the transfer, which lets the target stop its NBD server.
		filesystemConn.Close()
		_ = g.Wait()

		// The caller merges the snapshot back once the guest runs again, to keep the pause short.
		return nil
	}

	if finalize {
		err = finalizeFunc()
		if err != nil {
			return nil, err
		}
	}

	reverter.Success()
	return finalizeFunc, nil
}

// cancelMigrationSnapshot stops a snapshot transfer, leaving the snapshot attached so it can be merged.
func (d *qemu) cancelMigrationSnapshot(monitor *qmp.Monitor, diskName string) {
	// Cancel the mirror job first as its filter node blocks the merge.
	err := monitor.BlockJobCancelWait(ephemeralSnapshotName(diskName))
	if err != nil {
		d.logger.Warn("Failed cancelling migration storage snapshot transfer", logger.Ctx{"diskName": diskName, "err": err})
	}

	time.Sleep(time.Second) // Wait for it to be released.

	err = monitor.RemoveBlockDevice(migrationNBDTarget(diskName))
	if err != nil {
		d.logger.Warn("Failed removing NBD storage target device", logger.Ctx{"diskName": diskName, "err": err})
	}
}

// migrationHandOverDevices lets the devices release host resources that attract the instance's
// traffic once a live migration has handed the instance over to its target.
func (d *qemu) migrationHandOverDevices() {
	for _, entry := range d.expandedDevices.Sorted() {
		dev, err := d.deviceLoad(d, entry.Name, entry.Config, false)
		if err != nil {
			continue
		}

		handOver, ok := dev.(device.MigrationHandOver)
		if !ok {
			continue
		}

		err = handOver.MigrationHandedOver()
		if err != nil {
			d.logger.Warn("Failed releasing device after migration hand-over", logger.Ctx{"device": entry.Name, "err": err})
		}
	}
}

// migrationHandOverRevertDevices lets the devices restore the host resources released by
// migrationHandOverDevices when the instance resumes here after all.
func (d *qemu) migrationHandOverRevertDevices() {
	for _, entry := range d.expandedDevices.Sorted() {
		dev, err := d.deviceLoad(d, entry.Name, entry.Config, false)
		if err != nil {
			continue
		}

		handOver, ok := dev.(device.MigrationHandOver)
		if !ok {
			continue
		}

		err = handOver.MigrationHandOverReverted()
		if err != nil {
			d.logger.Warn("Failed restoring device after failed migration hand-over", logger.Ctx{"device": entry.Name, "err": err})
		}
	}
}

// migrateSendLive performs live migration send process.
// With keepPaused, the guest is left paused once the target reports success rather than resumed.
func (d *qemu) migrateSendLive(ctx context.Context, pool storagePools.Pool, clusterMoveSourceName string, storagePool string, rootDiskSize int64, filesystemConn io.ReadWriteCloser, diskConns []io.ReadWriteCloser, stateConn io.ReadWriteCloser, stateConnExtra []io.ReadWriteCloser, volSourceArgs *localMigration.VolumeSourceArgs, dirtyBitmaps bool, handOver *qemuLiveHandOver) error {
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	// Get the root disk device config.
	rootDiskName, _, err := d.getRootDiskDevice()
	if err != nil {
		return err
	}

	rootDiskName = d.blockNodeName(linux.PathNameEncode(rootDiskName))

	// If we are performing an intra-cluster member move on a Ceph storage pool without storage change
	// then we can treat this as shared storage and avoid needing to sync the root disk.
	sameSharedStorage := clusterMoveSourceName != "" && pool.Driver().Info().Remote && storagePool == ""
	disksToMigrate := len(volSourceArgs.DependentVolumes) > 0

	dependentVolumeMove := clusterMoveSourceName != "" && disksToMigrate

	reverter := revert.New()
	defer reverter.Fail()

	rootTransferDone := false

	// Ephemeral snapshots taken for the storage transfer, merged back once the guest runs again.
	var snapshotOverlays []string

	parameters := map[string]any{
		"cpu-throttle-initial":       50,
		"throttle-trigger-threshold": 20,
	}

	// Spread the state transfer over several connections when the target opened them.
	multifd := len(stateConnExtra) > 0
	if multifd {
		parameters["multifd-channels"] = len(stateConnExtra)
	}

	vfioMigration := d.hasVFIOMigration()

	// Apply the global bandwidth limit to the memory and state transfer.
	bwlimit := d.state.GlobalConfig.InstancesMigrationBwlimit()
	if bwlimit != "" {
		bwlimitBytes, err := units.ParseByteSizeString(bwlimit)
		if err != nil {
			return fmt.Errorf("Invalid migration bandwidth limit %q: %w", bwlimit, err)
		}

		parameters["max-bandwidth"] = bwlimitBytes
	}

	// Keep the final pause short. QEMU's default of 300ms is a lot of lost
	// traffic, and routed NICs are used where every bit of it counts.
	downtimeLimit := 100
	for _, dev := range d.expandedDevices {
		if dev["type"] == "nic" && dev["nictype"] == "routed" {
			downtimeLimit = 50
			break
		}
	}

	parameters["downtime-limit"] = downtimeLimit

	// Non-shared storage snapshot setup.
	if !sameSharedStorage || dependentVolumeMove {
		// Setup migration capabilities.
		capabilities := map[string]bool{
			// Automatically throttle down the guest to speed up convergence of RAM migration.
			"auto-converge": true,

			// Allow the migration to be paused after the source qemu releases the block devices but
			// before the serialisation of the device state, to avoid a race condition between
			// migration and blockdev-mirror. This requires that the migration be continued after it
			// has reached the "pre-switchover" status.
			"pause-before-switchover": true,

			// Emit MIGRATION events on status changes so we notice pre-switchover
			// immediately rather than on the next poll.
			"events": true,

			// Parallel state transfer, reset explicitly as a previous attempt may have left it on.
			"multifd": multifd,

			// VFIO migration requires bidirectional communication.
			"return-path":    vfioMigration,
			"switchover-ack": vfioMigration,

			// Persistent bitmaps travel with the state when the target accepts them.
			"dirty-bitmaps": dirtyBitmaps,
		}

		err = monitor.MigrateSetCapabilities(capabilities)
		if err != nil {
			return fmt.Errorf("Failed setting migration capabilities: %w", err)
		}

		if dirtyBitmaps {
			parameters["block-bitmap-mapping"], err = d.migrationBitmapMapping(monitor)
			if err != nil {
				return err
			}
		}

		err = monitor.MigrateSetParameters(parameters)
		if err != nil {
			return fmt.Errorf("Failed setting migration parameters: %w", err)
		}

		// Keep QEMU around if the guest shuts down so the snapshots can be merged back.
		err = monitor.SetAction(map[string]string{"shutdown": "pause"})
		if err != nil {
			return err
		}

		reverter.Add(func() {
			err := monitor.SetAction(map[string]string{"shutdown": "poweroff"})
			if err != nil {
				d.logger.Debug("Failed restoring the shutdown action", logger.Ctx{"err": err})
			}
		})

		snapshotDir, err := d.ephemeralSnapshotDir()
		if err != nil {
			return err
		}

		// The snapshots are only merged back around the hand-over, so merge those left on any failure.
		reverter.Add(func() {
			for _, overlay := range snapshotOverlays {
				_ = d.mergeEphemeralSnapshot(monitor, overlay)
			}
		})

		if !sameSharedStorage {
			err = d.createEphemeralSnapshot(rootDiskName, rootDiskSize, snapshotDir)
			if err != nil {
				return fmt.Errorf("Failed creating migration snapshot: %w", err)
			}

			snapshotOverlays = append(snapshotOverlays, ephemeralSnapshotName(rootDiskName))
		}

		for _, vol := range volSourceArgs.DependentVolumes {
			diskName := d.blockNodeName(linux.PathNameEncode(vol.DeviceName))

			d.logger.Debug("Create snapshot for dependent volume", logger.Ctx{"name": vol.Name, "size": vol.VolumeSize, "diskName": diskName})

			err = d.createEphemeralSnapshot(diskName, vol.VolumeSize, snapshotDir)
			if err != nil {
				return fmt.Errorf("Failed creating migration snapshot: %w", err)
			}

			snapshotOverlays = append(snapshotOverlays, ephemeralSnapshotName(diskName))
		}

		d.logger.Debug("Setup temporary migration storage snapshot")
	} else {
		// Still set some options for shared storage.
		capabilities := map[string]bool{
			// Automatically throttle down the guest to speed up convergence of RAM migration.
			"auto-converge": true,

			// Pause the migration before the device state serialization so the source can
			// flush its pending config volume writes to disk before the target reads or
			// overwrites them through its own mount of the shared volume.
			"pause-before-switchover": true,

			// Emit MIGRATION events on status changes so we notice pre-switchover
			// immediately rather than on the next poll.
			"events": true,

			// Parallel state transfer, reset explicitly as a previous attempt may have left it on.
			"multifd": multifd,

			// VFIO migration requires bidirectional communication.
			"return-path":    vfioMigration,
			"switchover-ack": vfioMigration,

			// Persistent bitmaps travel with the state when the target accepts them.
			"dirty-bitmaps": dirtyBitmaps,
		}

		err = monitor.MigrateSetCapabilities(capabilities)
		if err != nil {
			return fmt.Errorf("Failed setting migration capabilities: %w", err)
		}

		if dirtyBitmaps {
			parameters["block-bitmap-mapping"], err = d.migrationBitmapMapping(monitor)
			if err != nil {
				return err
			}
		}

		err = monitor.MigrateSetParameters(parameters)
		if err != nil {
			return fmt.Errorf("Failed setting migration parameters: %w", err)
		}
	}

	// Perform storage transfer while instance is still running.
	// For shared storage the storage driver will likely not do much here, but we still call it anyway for the
	// sense checks it performs.
	// We enable AllowInconsistent mode as this allows for transferring the VM storage whilst it is running
	// and the snapshot we took earlier is designed to provide consistency anyway.
	volSourceArgs.AllowInconsistent = true
	err = pool.MigrateInstance(d, filesystemConn, volSourceArgs, d.op)
	if err != nil {
		return err
	}

	// Derive the effective storage project name from the instance config's project.
	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.project.Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	// Notify the dependent block disks that they're going to be accessed from another system,
	// but only when performing a move within the same storage pool.
	if storagePool == "" && clusterMoveSourceName != "" {
		for _, dev := range d.expandedDevices.Sorted() {
			if dev.Config["type"] != "disk" || dev.Config["path"] == "/" || dev.Config["pool"] == "" || util.IsFalseOrEmpty(dev.Config["dependent"]) {
				continue
			}

			// Load the pool for the disk.
			diskPool, err := storagePools.LoadByName(d.state, dev.Config["pool"])
			if err != nil {
				return fmt.Errorf("Failed loading storage pool: %w", err)
			}

			// Check that we're on shared storage.
			if !diskPool.Driver().Info().Remote {
				continue
			}

			// Setup the volume entry.
			extraSourceArgs := &localMigration.VolumeSourceArgs{
				ClusterMove: true,
			}

			volName, _ := internalInstance.SplitVolumeSource(dev.Config["source"])
			dbVol, err := storagePools.VolumeDBGet(diskPool, storageProjectName, volName, storageDrivers.VolumeTypeCustom)
			if err != nil {
				return fmt.Errorf("Failed loading custom volume for device %q: %w", dev.Name, err)
			}

			// Only block disks are held open by QEMU.
			if dbVol.ContentType != string(storageDrivers.ContentTypeBlock) {
				continue
			}

			vol := diskPool.GetVolume(storageDrivers.VolumeTypeCustom, storageDrivers.ContentType(dbVol.ContentType), project.StorageVolume(storageProjectName, volName), dbVol.Config)

			// Call MigrateVolume on the source.
			err = diskPool.Driver().MigrateVolume(vol, nil, extraSourceArgs, nil)
			if err != nil {
				return fmt.Errorf("Failed to prepare device %q for migration: %w", dev.Name, err)
			}
		}
	}

	var finalizeRootTransfer func() error
	if !sameSharedStorage {
		finalizeRootTransfer, err = d.sendMigrationSnapshot(ctx, rootDiskName, filesystemConn, false)
		if err != nil {
			return fmt.Errorf("Failed transferring snapshot disk: %w", err)
		}

		// Abort the transfer on failure so the snapshot can be merged back.
		reverter.Add(func() {
			if !rootTransferDone {
				d.cancelMigrationSnapshot(monitor, rootDiskName)
			}
		})
	}

	// With a connection each, the dependent volumes are synced while the guest runs too, leaving little for the pause.
	var finalizeDiskTransfers []func() error
	if len(diskConns) > 0 {
		for i, vol := range volSourceArgs.DependentVolumes {
			diskName := d.blockNodeName(linux.PathNameEncode(vol.DeviceName))

			finalize, err := d.sendMigrationSnapshot(ctx, diskName, diskConns[i], false)
			if err != nil {
				return fmt.Errorf("Failed transferring snapshot disk: %w", err)
			}

			transferDone := false
			reverter.Add(func() {
				if !transferDone {
					d.cancelMigrationSnapshot(monitor, diskName)
				}
			})

			finalizeDiskTransfers = append(finalizeDiskTransfers, func() error {
				err := finalize()
				if err != nil {
					return err
				}

				transferDone = true

				return nil
			})
		}
	}

	d.logger.Debug("Stateful migration checkpoint send starting")

	// Send checkpoint to QEMU process on target. This will pause the guest OS (if not already paused).
	if len(stateConnExtra) > 0 {
		cleanup, err := d.saveStateMultifd(monitor, append([]io.ReadWriteCloser{stateConn}, stateConnExtra...))
		if err != nil {
			return fmt.Errorf("Failed starting state transfer to target: %w", err)
		}

		defer cleanup()
	} else {
		pipeRead, pipeWrite, err := d.statePipe()
		if err != nil {
			return err
		}

		defer func() {
			_ = pipeRead.Close()
			_ = pipeWrite.Close()
		}()

		go func() { _, _ = util.SafeCopy(stateConn, pipeRead) }()

		err = d.saveStateHandle(monitor, pipeWrite)
		if err != nil {
			return fmt.Errorf("Failed starting state transfer to target: %w", err)
		}
	}

	// On failure, cancel the migration and resume the guest.
	reverter.Add(func() {
		_ = monitor.MigrateCancel()

		err := d.resumeGuest(monitor)
		if err != nil {
			d.logger.Error("Failed resuming instance after failed migration", logger.Ctx{"err": err})
		}
	})

	// Start monitoring the migration progress.
	chMonitor := make(chan bool, 1)

	if d.op != nil {
		go func() {
			for {
				// Wait for next update.
				select {
				case <-chMonitor:
					return

				case <-time.After(time.Second):
				}

				// Get current migration progress.
				progress, err := monitor.QueryMigrate()
				if err != nil {
					// Stop monitoring on error.
					return
				}

				// Post update.
				percent := int64(float64(progress.RAM.Transferred) / float64(progress.RAM.Total) * float64(100))
				speed := int64(progress.RAM.MBps * 1024 * 1024 / 8)

				metadata := map[string]any{}
				metadata["progress"] = map[string]string{
					"stage":     "live_migrate_instance",
					"processed": strconv.FormatInt(progress.RAM.Transferred, 10),
					"percent":   strconv.FormatInt(percent, 10),
					"speed":     strconv.FormatInt(speed, 10),
				}

				metadata["live_migrate_instance_progress"] = fmt.Sprintf("Live migration: %s remaining (%s/s) (%d%% CPU throttle)", units.GetByteSizeString(progress.RAM.Remaining, 2), units.GetByteSizeString(speed, 2), progress.CPUThrottlePercentage)
				_ = d.op.UpdateMetadata(metadata)
			}
		}()
	}

	// Wait until state transfer has reached pre-switchover state (the guest OS will remain paused).
	err = monitor.MigrateWait(ctx, "pre-switchover")
	if err != nil {
		return fmt.Errorf("Failed waiting for state transfer to reach pre-switchover stage: %w", err)
	}

	d.logger.Debug("Stateful migration checkpoint reached pre-switchover phase")

	// Non-shared storage snapshot transfer finalization.
	if !sameSharedStorage || dependentVolumeMove {
		// The guest is paused, so finish all mirrors at once.
		var g errgroup.Group

		if finalizeRootTransfer != nil {
			g.Go(func() error {
				err := finalizeRootTransfer()
				if err != nil {
					return fmt.Errorf("Failed transferring root snapshot disk: %w", err)
				}

				rootTransferDone = true

				return nil
			})
		}

		for _, finalize := range finalizeDiskTransfers {
			g.Go(func() error {
				err := finalize()
				if err != nil {
					return fmt.Errorf("Failed transferring snapshot disk: %w", err)
				}

				return nil
			})
		}

		err = g.Wait()
		if err != nil {
			return err
		}

		// Without their own connections, the dependent volumes are synced one after another over the shared one.
		if len(finalizeDiskTransfers) == 0 {
			for _, vol := range volSourceArgs.DependentVolumes {
				diskName := d.blockNodeName(linux.PathNameEncode(vol.DeviceName))

				_, err = d.sendMigrationSnapshot(ctx, diskName, filesystemConn, true)
				if err != nil {
					return fmt.Errorf("Failed transferring snapshot disk: %w", err)
				}
			}
		}

		// The source stops or stays paused at the hand-over, so merge the snapshots back now to keep its disk whole.
		if clusterMoveSourceName != "" || handOver.keepPaused {
			for len(snapshotOverlays) > 0 {
				err = d.mergeEphemeralSnapshot(monitor, snapshotOverlays[0])
				if err != nil {
					return fmt.Errorf("Failed merging migration storage snapshot: %w", err)
				}

				snapshotOverlays = snapshotOverlays[1:]
			}
		}
	}

	// With the guest paused, flush any pending config volume writes (TPM state, UEFI
	// variables) so they reach the shared volume before the target takes it over.
	if sameSharedStorage {
		err = linux.SyncFS(d.Path())
		if err != nil {
			return fmt.Errorf("Failed syncing config volume: %w", err)
		}
	}

	// A guest that stopped meanwhile must not be handed over.
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Finalize the migration state transfer (the guest OS will remain paused).
	err = monitor.MigrateContinue("pre-switchover")
	if err != nil {
		return fmt.Errorf("Failed continuing state transfer: %w", err)
	}

	d.logger.Debug("Stateful migration checkpoint send continuing")

	// Wait until the migration state transfer has completed (the guest OS will remain paused).
	err = monitor.MigrateWait(ctx, "completed")
	if err != nil {
		return fmt.Errorf("Failed waiting for state transfer to reach completed stage: %w", err)
	}

	close(chMonitor)

	d.logger.Debug("Stateful migration checkpoint send finished")

	// A target that asks can't have the guest running yet, so a failure up to here still resumes it.
	if handOver.asked != nil {
		select {
		case <-handOver.asked:
		case err = <-handOver.result:
			if err == nil {
				err = errors.New("Target finished without asking for the instance")
			}

			return fmt.Errorf("Failed handing over to target: %w", err)
		}

		// A target that is already gone can't be answered.
		if ctx.Err() != nil {
			return fmt.Errorf("Failed handing over to target: %w", context.Cause(ctx))
		}
	}

	// The state hand-over is complete, past this point the migration can no longer be reverted.
	d.liveMigrationHandedOver()
	if clusterMoveSourceName != "" {
		handOver.committed = true

		// The target owns the instance state now, none of the local copies may be written back.
		mirror.Discard(d.RunPath())
		_ = os.RemoveAll(d.localImageMetadataDir())
	}

	// When the guest won't resume here, it runs from the target from now on, so stop attracting its
	// traffic here right away rather than once the target confirms or the source stops. Should the
	// target fail to take it over, the reverter restores that before resuming the guest here.
	if clusterMoveSourceName != "" || handOver.keepPaused {
		d.migrationHandOverDevices()
		reverter.Add(d.migrationHandOverRevertDevices)
	}

	// Let the target run the guest, from here on only its own failure report resumes a paused guest.
	if handOver.asked != nil {
		handOver.committed = clusterMoveSourceName != "" || handOver.keepPaused

		err = handOver.grant()
		if err != nil {
			d.logger.Warn("Failed handing over to target", logger.Ctx{"err": err})
		}
	}

	// Hold the guest paused until the target has it running so it never runs on both servers.
	// Should the target fail, the reverter resumes the guest here.
	if handOver.keepPaused {
		d.logger.Debug("Waiting for the target to run the instance")

		err = <-handOver.result
		if err != nil {
			var targetErr qemuMigrationTargetError

			// Without a report from the target, the guest may be running there.
			if handOver.committed && !errors.As(err, &targetErr) {
				reverter.Success()

				return err
			}

			handOver.committed = false

			return fmt.Errorf("Failed starting instance on target: %w", err)
		}
	}

	reverter.Success()

	if clusterMoveSourceName != "" {
		// If doing an intra-cluster member move then we will be deleting the instance on the source,
		// so lets just stop it after migration is completed.
		err = d.Stop(false)
		if err != nil {
			d.logger.Warn("Failed stopping instance after hand-over, forcing stop", logger.Ctx{"err": err})

			err = d.forceStop()
			if err != nil {
				return fmt.Errorf("Failed stopping instance: %w", err)
			}
		}

		return nil
	}

	if handOver.keepPaused {
		// Leave the guest paused as requested, a start request resumes it and a delete stops it.
		d.logger.Debug("Left instance paused after hand-over")
	} else {
		// Resume guest.
		err = monitor.Start()
		if err != nil {
			return fmt.Errorf("Failed resuming instance: %w", err)
		}

		d.resyncAgentClock()
		d.logger.Debug("Resumed instance")

		// Merge the snapshots back only now, as QEMU gives the disks back to the source on resume.
		for _, overlay := range snapshotOverlays {
			err = d.mergeEphemeralSnapshot(monitor, overlay)
			if err != nil {
				d.logger.Warn("Failed merging migration snapshot after hand-over", logger.Ctx{"overlay": overlay, "err": err})
			}
		}
	}

	err = monitor.SetAction(map[string]string{"shutdown": "poweroff"})
	if err != nil {
		return err
	}

	return nil
}

// MigrateReceive receives an instance being migrated from a source.
func (d *qemu) MigrateReceive(args instance.MigrateReceiveArgs) error {
	d.logger.Debug("Migration receive starting")
	defer d.logger.Debug("Migration receive stopped")

	// Wait for essential migration connections before negotiation.
	connectionsCtx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	filesystemConn, err := args.FilesystemConn(connectionsCtx)
	if err != nil {
		return err
	}

	// Receive offer from source.
	d.logger.Debug("Waiting for migration offer from source")
	offerHeader := &migration.MigrationHeader{}
	err = args.ControlReceive(offerHeader, true)
	if err != nil {
		return fmt.Errorf("Failed receiving migration offer from source: %w", err)
	}

	// When doing a cluster same-name move we cannot load the storage pool using the instance's volume DB
	// record because it may be associated to the wrong cluster member. Instead we ascertain the pool to load
	// using the instance's root disk device.
	if args.ClusterMoveSourceName == d.name {
		if args.StoragePool != "" {
			d.storagePool, err = storagePools.LoadByName(d.state, args.StoragePool)
			if err != nil {
				return fmt.Errorf("Failed loading storage pool: %w", err)
			}
		} else {
			_, rootDiskDevice, err := d.getRootDiskDevice()
			if err != nil {
				return fmt.Errorf("Failed getting root disk: %w", err)
			}

			if rootDiskDevice["pool"] == "" {
				return errors.New("The instance's root device is missing the pool property")
			}

			// Initialize the storage pool cache.
			d.storagePool, err = storagePools.LoadByName(d.state, rootDiskDevice["pool"])
			if err != nil {
				return fmt.Errorf("Failed loading storage pool: %w", err)
			}
		}
	}

	pool, err := storagePools.LoadByInstance(d.state, d)
	if err != nil {
		return err
	}

	// The source will never set Refresh in the offer header.
	// However, to determine the correct migration type Refresh needs to be set.
	offerHeader.Refresh = &args.Refresh

	clusterMove := args.ClusterMoveSourceName != ""
	storageMove := args.StoragePool != ""

	// Extract the source's migration type and then match it against our pool's supported types and features.
	// If a match is found the combined features list will be sent back to requester.
	contentType := storagePools.InstanceContentType(d)
	respTypes, err := localMigration.MatchTypes(offerHeader, storagePools.FallbackMigrationType(contentType), pool.MigrationTypes(contentType, args.Refresh, args.Snapshots, clusterMove, storageMove))
	if err != nil {
		return err
	}

	// The migration header to be sent back to source with our target options.
	// Convert response type to response header and copy snapshot info into it.
	respHeader := localMigration.TypesToHeader(respTypes...)

	// Respond with our maximum supported header version if the requested version is higher than ours.
	// Otherwise just return the requested header version to the source.
	indexHeaderVersion := min(offerHeader.GetIndexHeaderVersion(), localMigration.IndexHeaderVersion)

	respHeader.IndexHeaderVersion = &indexHeaderVersion
	respHeader.SnapshotNames = offerHeader.SnapshotNames
	respHeader.Snapshots = offerHeader.Snapshots
	respHeader.Refresh = &args.Refresh

	localDevices := d.localDevices.CloneNative()
	volumesWithTypes, err := storagePools.DependentVolumesMatchMigrationType(d.state, offerHeader, args.Snapshots, localDevices, false, clusterMove)
	if err != nil {
		return fmt.Errorf("Failed to negotiate migration types for dependent volumes: %w", err)
	}

	dependentVolumes := []localMigration.DependentVolumeArgs{}
	for _, volWithType := range volumesWithTypes {
		respHeader.DependentVolumes = append(respHeader.DependentVolumes, volWithType.Volume)
		vol := localMigration.ProtobufToDependentVolume(volWithType.Volume, volWithType.VolumeTypes[0], localDevices[volWithType.Volume.GetDeviceName()])
		dependentVolumes = append(dependentVolumes, vol)
	}

	if args.Refresh {
		// Get the remote snapshots on the source.
		sourceSnapshots := offerHeader.GetSnapshots()
		sourceSnapshotComparable := make([]storagePools.ComparableSnapshot, 0, len(sourceSnapshots))
		for _, sourceSnap := range sourceSnapshots {
			sourceSnapshotComparable = append(sourceSnapshotComparable, storagePools.ComparableSnapshot{
				Name:         sourceSnap.GetName(),
				CreationDate: time.Unix(sourceSnap.GetCreationDate(), 0),
			})
		}

		// Get existing snapshots on the local target.
		targetSnapshots, err := d.Snapshots()
		if err != nil {
			return err
		}

		targetSnapshotsComparable := make([]storagePools.ComparableSnapshot, 0, len(targetSnapshots))
		for _, targetSnap := range targetSnapshots {
			_, targetSnapName, _ := api.GetParentAndSnapshotName(targetSnap.Name())

			targetSnapshotsComparable = append(targetSnapshotsComparable, storagePools.ComparableSnapshot{
				Name:         targetSnapName,
				CreationDate: targetSnap.CreationDate(),
			})
		}

		// Compare the two sets.
		syncSourceSnapshotIndexes, deleteTargetSnapshotIndexes := storagePools.CompareSnapshots(sourceSnapshotComparable, targetSnapshotsComparable, args.RefreshExcludeOlder)

		// Delete the extra local snapshots first.
		for _, deleteTargetSnapshotIndex := range deleteTargetSnapshotIndexes {
			err := targetSnapshots[deleteTargetSnapshotIndex].Delete(true, true)
			if err != nil {
				return err
			}
		}

		// Only request to send the snapshots that need updating.
		syncSnapshotNames := make([]string, 0, len(syncSourceSnapshotIndexes))
		syncSnapshots := make([]*migration.Snapshot, 0, len(syncSourceSnapshotIndexes))
		for _, syncSourceSnapshotIndex := range syncSourceSnapshotIndexes {
			syncSnapshotNames = append(syncSnapshotNames, sourceSnapshots[syncSourceSnapshotIndex].GetName())
			syncSnapshots = append(syncSnapshots, sourceSnapshots[syncSourceSnapshotIndex])
		}

		respHeader.Snapshots = syncSnapshots
		respHeader.SnapshotNames = syncSnapshotNames
		offerHeader.Snapshots = syncSnapshots
		offerHeader.SnapshotNames = syncSnapshotNames
	}

	// Negotiate support for QEMU to QEMU live state transfer.
	// If the request is for live migration, then respond that live QEMU to QEMU state transfer can proceed.
	// Otherwise we'll fallback to doing stateful stop, migrate, and then stateful start, which will still
	// fulfil the "live" part of the request, albeit with longer pause of the instance during the process.
	poolInfo := pool.Driver().Info()
	var useStateConn bool
	var channels uint32
	var diskChannels uint32
	var chGranted chan struct{}
	if args.Live && offerHeader.Criu != nil && *offerHeader.Criu == migration.CRIUType_VM_QEMU {
		respHeader.Criu = migration.CRIUType_VM_QEMU.Enum()
		useStateConn = true

		// Ask the source before running the guest when it knows how to answer.
		if offerHeader.GetHandOver() {
			respHeader.HandOver = new(true)
			chGranted = make(chan struct{})
		}

		// Use parallel channels when offered and we're the one opening the connections.
		// A copy gets a new UUID, which QEMU refuses on those channels.
		sameUUID := offerHeader.GetUuid() == "" || offerHeader.GetUuid() == d.localConfig["volatile.uuid"]
		if args.StateConnExtra != nil && offerHeader.GetMultifdChannels() > 0 && sameUUID {
			channels = min(offerHeader.GetMultifdChannels(), qemuMigrationChannels())
			respHeader.MultifdChannels = &channels
		}

		// Accept the persistent bitmaps, our metadata images start out empty.
		if offerHeader.GetDirtyBitmaps() {
			respHeader.DirtyBitmaps = new(true)
			d.migrationDirtyBitmaps = true
		}

		// Take a connection per dependent volume so the source can sync them all before the guest pauses.
		if args.FilesystemConnExtra != nil && len(dependentVolumes) > 0 && len(dependentVolumes) <= int(min(offerHeader.GetDiskChannels(), localMigration.MaxExtraConns)) {
			diskChannels = uint32(len(dependentVolumes))
			respHeader.DiskChannels = &diskChannels
		}
	}

	// Send response to source.
	d.logger.Debug("Sending migration response to source")
	err = args.ControlSend(respHeader)
	if err != nil {
		return fmt.Errorf("Failed sending migration response to source: %w", err)
	}

	d.logger.Debug("Sent migration response to source")

	// Establish state transfer connection if needed.
	var stateConn io.ReadWriteCloser
	var stateConnExtra []io.ReadWriteCloser
	var diskConns []io.ReadWriteCloser
	if args.Live && useStateConn {
		// Negotiation can take a while on a busy server, so the state connections get their own timeout.
		stateCtx, stateCancel := context.WithTimeout(context.Background(), time.Second*10)
		defer stateCancel()

		stateConn, err = args.StateConn(stateCtx)
		if err != nil {
			return err
		}

		if channels > 0 {
			stateConnExtra, err = args.StateConnExtra(stateCtx, int(channels))
			if err != nil {
				return err
			}
		}

		if diskChannels > 0 {
			diskConns, err = args.FilesystemConnExtra(stateCtx, int(diskChannels))
			if err != nil {
				return err
			}
		}
	}

	reverter := revert.New()
	defer reverter.Fail()

	// The source keeps running with its volatile config if the move fails, so put back what the start changed.
	if args.ClusterMoveSourceName == d.name {
		volatile := map[string]string{}
		for k, v := range d.localConfig {
			if strings.HasPrefix(k, internalInstance.ConfigVolatilePrefix) {
				volatile[k] = v
			}
		}

		d.migrationReceiveVolatile = volatile

		reverter.Add(func() {
			changes := d.volatileRestoreChanges(volatile)
			if len(changes) == 0 {
				return
			}

			err := d.VolatileSet(changes)
			if err != nil {
				d.logger.Warn("Failed restoring volatile config after failed migration", logger.Ctx{"err": err})
			}
		})
	}

	g, ctx := errgroup.WithContext(context.Background())

	// Start control connection monitor.
	g.Go(func() error {
		d.logger.Debug("Migrate receive control monitor started")
		defer d.logger.Debug("Migrate receive control monitor finished")

		controlResult := make(chan error, 1) // Buffered to allow go routine to end if no readers.

		// This will read the result message from the source side and detect disconnections.
		go func() {
			granted := false

			for {
				resp := migration.MigrationControl{}
				err := args.ControlReceive(&resp, false)
				if err != nil {
					controlResult <- fmt.Errorf("Error reading migration control source: %w", err)
					return
				}

				if !resp.GetSuccess() {
					controlResult <- fmt.Errorf("Error from migration control source: %s", resp.GetMessage())
					return
				}

				// The source lets us run the guest.
				if chGranted != nil && resp.GetHandOver() && !granted {
					granted = true
					close(chGranted)

					continue
				}

				controlResult <- nil

				return
			}
		}()

		// End as soon as we get control message/disconnection from the source side or a local error.
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case err = <-controlResult:
		}

		return err
	})

	// Start error monitoring routine, this will detect when an error is returned from the other routines,
	// and if that happens it will disconnect the migration connections which will trigger the other routines
	// to finish.
	go func() {
		<-ctx.Done()
		args.Disconnect()
	}()

	// Set once a refresh has received all its volumes, which then stay together with the new snapshot records.
	var refreshReceived bool

	// Start filesystem transfer routine and initialize a channel that is closed when the routine finishes.
	// The error is recorded before closing as errgroup only cancels the context after the routine returns.
	var fsTransferErr error
	fsTransferDone := make(chan struct{})
	g.Go(func() (retErr error) {
		defer func() {
			fsTransferErr = retErr
			close(fsTransferDone)
		}()

		d.logger.Debug("Migrate receive transfer started")
		defer d.logger.Debug("Migrate receive transfer finished")

		var err error

		snapshots := make([]*migration.Snapshot, 0)

		// Legacy: we only sent the snapshot names, so we just copy the instances's config over,
		// same as we used to do.
		if len(offerHeader.SnapshotNames) != len(offerHeader.Snapshots) {
			// Convert the instance to an api.InstanceSnapshot.

			profileNames := make([]string, 0, len(d.Profiles()))
			for _, p := range d.Profiles() {
				profileNames = append(profileNames, p.Name)
			}

			architectureName, _ := osarch.ArchitectureName(d.Architecture())
			apiInstSnap := &api.InstanceSnapshot{
				InstanceSnapshotPut: api.InstanceSnapshotPut{
					ExpiresAt: time.Time{},
				},
				Architecture: architectureName,
				CreatedAt:    d.CreationDate(),
				LastUsedAt:   d.LastUsedDate(),
				Config:       d.LocalConfig(),
				Description:  d.Description(),
				Devices:      d.LocalDevices().CloneNative(),
				Ephemeral:    d.IsEphemeral(),
				Stateful:     d.IsStateful(),
				Profiles:     profileNames,
			}

			for _, name := range offerHeader.SnapshotNames {
				base := instance.SnapshotToProtobuf(apiInstSnap)
				base.Name = &name
				snapshots = append(snapshots, base)
			}
		} else {
			snapshots = offerHeader.Snapshots
		}

		volTargetArgs := localMigration.VolumeTargetArgs{
			IndexHeaderVersion:    respHeader.GetIndexHeaderVersion(),
			Name:                  d.Name(),
			MigrationType:         respTypes[0],
			Refresh:               args.Refresh, // Indicate to receiver volume should exist.
			TrackProgress:         true,         // Use a progress tracker on receiver to get in-cluster progress information.
			Live:                  args.Live,
			VolumeSize:            offerHeader.GetVolumeSize(), // Block size setting override.
			VolumeOnly:            !args.Snapshots,
			ClusterMoveSourceName: args.ClusterMoveSourceName,
			StoragePool:           args.StoragePool,
			DependentVolumes:      dependentVolumes,
			AllowDependentVolumes: args.AllowDependentVolumes,
			AllowBaseImage:        args.AllowBaseImage,

			DependentVolumeCreated: args.DependentVolumeCreated,
		}

		// At this point we have already figured out the parent instances's root
		// disk device so we can simply retrieve it from the expanded devices.
		parentStoragePool := ""
		parentExpandedDevices := d.ExpandedDevices()
		parentLocalRootDiskDeviceKey, parentLocalRootDiskDevice, _ := internalInstance.GetRootDiskDevice(parentExpandedDevices.CloneNative())
		if parentLocalRootDiskDeviceKey != "" {
			parentStoragePool = parentLocalRootDiskDevice["pool"]
		}

		if parentStoragePool == "" {
			return errors.New("Instance's root device is missing the pool property")
		}

		// A zero length Snapshots slice indicates volume only migration in
		// VolumeTargetArgs. So if VolumeOnly was requested, do not populate them.
		if args.Snapshots {
			// Snapshots may not be allowed in the project.
			if len(snapshots) > 0 && args.ClusterMoveSourceName != d.name {
				err := project.AllowSnapshotCreation(&d.project)
				if err != nil {
					return err
				}
			}

			volTargetArgs.Snapshots = make([]*migration.Snapshot, 0, len(snapshots))
			for _, snap := range snapshots {
				migrationSnapshot := &migration.Snapshot{Name: snap.Name}
				migration.SetSnapshotConfigValue(migrationSnapshot, "size", migration.GetSnapshotConfigValue(snap, "size"))

				volTargetArgs.Snapshots = append(volTargetArgs.Snapshots, migrationSnapshot)

				// Only create snapshot instance DB records if not doing a cluster same-name move.
				// As otherwise the DB records will already exist.
				if args.ClusterMoveSourceName != d.name {
					snapArgs, err := instance.SnapshotProtobufToInstanceArgs(d.state, d, snap)
					if err != nil {
						return err
					}

					// The offerHeader, depending on the case, stores information about either an InstanceSnapshot
					// or a StorageVolumeSnapshot. In the Config, we pass information about the volume size,
					// but an InstanceSnapshot config cannot have a 'size' key. This key should be removed
					// before passing the data to the CreateInternal method.
					delete(snapArgs.Config, "size")

					// Ensure that snapshot and parent instance have the same storage pool in
					// their local root disk device. If the root disk device for the snapshot
					// comes from a profile on the new instance as well we don't need to do
					// anything.
					if snapArgs.Devices != nil {
						snapLocalRootDiskDeviceKey, _, _ := internalInstance.GetRootDiskDevice(snapArgs.Devices.CloneNative())
						if snapLocalRootDiskDeviceKey != "" {
							snapArgs.Devices[snapLocalRootDiskDeviceKey]["pool"] = parentStoragePool
						}
					}

					// The snapshot config comes from the source, check it against the project.
					err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
						return project.AllowSnapshotImport(tx, d.project.Name, *snapArgs)
					})
					if err != nil {
						return err
					}

					// Create the snapshot instance.
					_, snapInstOp, cleanup, err := instance.CreateInternal(d.state, *snapArgs, d.op, true, false, false)
					if err != nil {
						return fmt.Errorf("Failed creating instance snapshot record %q: %w", snapArgs.Name, err)
					}

					reverter.Add(func() {
						if !refreshReceived {
							cleanup()
						}
					})

					defer snapInstOp.Done(err)
				}
			}
		}

		// Get the function undoing the creation of the dependent volumes.
		var dependentVolumesCleanup func()
		volTargetArgs.DependentVolumesHook = func(cleanup func()) { dependentVolumesCleanup = cleanup }

		err = pool.CreateInstanceFromMigration(d, filesystemConn, volTargetArgs, d.op)
		if err != nil {
			return fmt.Errorf("Failed creating instance on target: %w", err)
		}

		refreshReceived = volTargetArgs.Refresh

		isRemoteClusterMove := clusterMove && poolInfo.Remote
		reverter.Add(func() {
			// Delete the instance unless it is refreshed in place or moved within the same cluster on a shared pool.
			if !volTargetArgs.Refresh && ((!isRemoteClusterMove && !storageMove) || storageMove) {
				_ = pool.DeleteInstance(d, d.op)
			}
		})

		if isRemoteClusterMove && !storageMove && args.Live {
			// Release the shared activation from CreateVolumeFromMigration so the source can lock exclusively again.
			reverter.Add(func() { _ = pool.UnmountInstance(d, nil) })
		}

		// Derive the effective storage project name from the instance config's project.
		storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.project.Name, db.StoragePoolVolumeTypeCustom)
		if err != nil {
			return err
		}

		// Delete the dependent volumes created above on error, a refresh reuses existing ones.
		if !volTargetArgs.Refresh && dependentVolumesCleanup != nil {
			reverter.Add(dependentVolumesCleanup)
		}

		// Notify the dependent block disks that they're going to be accessed from another system.
		if args.ClusterMoveSourceName != "" {
			for _, dev := range d.expandedDevices.Sorted() {
				if dev.Config["type"] != "disk" || dev.Config["path"] == "/" || dev.Config["pool"] == "" || util.IsFalseOrEmpty(dev.Config["dependent"]) {
					continue
				}

				// When the root moves pool, only the live disks staying in place need preparing.
				if storageMove {
					migrated := slices.ContainsFunc(dependentVolumes, func(v localMigration.DependentVolumeArgs) bool { return v.DeviceName == dev.Name })
					if !args.Live || migrated {
						continue
					}
				}

				// Load the pool for the disk.
				diskPool, err := storagePools.LoadByName(d.state, dev.Config["pool"])
				if err != nil {
					return fmt.Errorf("Failed loading storage pool: %w", err)
				}

				// Check that we're on shared storage.
				if !diskPool.Driver().Info().Remote {
					continue
				}

				volName, _ := internalInstance.SplitVolumeSource(dev.Config["source"])
				dbVol, err := storagePools.VolumeDBGet(diskPool, storageProjectName, volName, storageDrivers.VolumeTypeCustom)
				if err != nil {
					return fmt.Errorf("Failed loading custom volume for device %q: %w", dev.Name, err)
				}

				// Only block disks are held open by QEMU.
				if dbVol.ContentType != string(storageDrivers.ContentTypeBlock) {
					continue
				}

				// Setup the volume entry.
				extraTargetArgs := localMigration.VolumeTargetArgs{
					Live:                  args.Live,
					ClusterMoveSourceName: args.ClusterMoveSourceName,
				}

				vol := diskPool.GetVolume(storageDrivers.VolumeTypeCustom, storageDrivers.ContentType(dbVol.ContentType), project.StorageVolume(storageProjectName, volName), dbVol.Config)

				// Call CreateVolumeFromMigration on the target.
				err = diskPool.Driver().CreateVolumeFromMigration(vol, nil, extraTargetArgs, nil, nil)
				if err != nil {
					return fmt.Errorf("Failed to prepare device %q for migration: %w", dev.Name, err)
				}

				if args.Live && util.IsTrue(dbVol.Config["dependent"]) {
					// Release the shared activation from CreateVolumeFromMigration so the source can lock exclusively again.
					reverter.Add(func() { _, _ = diskPool.Driver().UnmountVolume(vol, false, nil) })
				}
			}
		}

		// Only delete all instance volumes on error if the pool volume creation has succeeded to
		// avoid deleting an existing conflicting volume.
		if !volTargetArgs.Refresh && !isRemoteClusterMove {
			reverter.Add(func() {
				snapshots, _ := d.Snapshots()
				snapshotCount := len(snapshots)
				for k := range snapshots {
					// Delete the snapshots in reverse order.
					k = snapshotCount - 1 - k
					_ = pool.DeleteInstanceSnapshot(snapshots[k], true, nil)
				}

				_ = pool.DeleteInstance(d, nil)
			})
		}

		if args.ClusterMoveSourceName != d.name {
			err = d.DeferTemplateApply(instance.TemplateTriggerCopy)
			if err != nil {
				return err
			}
		}

		if args.Live {
			// Start live state transfer using state connection if supported.
			if stateConn != nil {
				d.migrationReceiveStateful = map[string]io.ReadWriteCloser{
					api.SecretNameState: stateConn,
				}

				d.migrationReceiveStateExtra = stateConnExtra
				d.migrationReceiveDiskConns = diskConns
				d.migrationReceiveCtx = ctx
				d.migrationReceiveCreated = !args.Refresh && args.ClusterMoveSourceName == ""

				if chGranted != nil {
					d.migrationReceiveHandOver = func() error {
						d.logger.Debug("Asking the source for the instance")

						err := args.ControlSend(&migration.MigrationControl{Success: new(true), HandOver: new(true)})
						if err != nil {
							return fmt.Errorf("Failed asking the source for the instance: %w", err)
						}

						select {
						case <-chGranted:
						case <-ctx.Done():
							return fmt.Errorf("Failed getting the instance from the source: %w", context.Cause(ctx))
						}

						return nil
					}
				}

				d.disksToMigrate = append(d.disksToMigrate, dependentVolumes...)

				dependentVolumeMove := args.ClusterMoveSourceName != "" && len(d.disksToMigrate) > 0

				// Populate the filesystem connection handle if doing non-shared storage migration.
				sameSharedStorage := args.ClusterMoveSourceName != "" && poolInfo.Remote && args.StoragePool == ""
				if !sameSharedStorage || dependentVolumeMove {
					d.migrationReceiveStateful[api.SecretNameFilesystem] = filesystemConn
				}

				d.migrationRootDisk = !sameSharedStorage
				d.migrationSharedConfig = sameSharedStorage
				d.migrationClusterMove = args.ClusterMoveSourceName != ""
			}

			// Although the instance technically isn't considered stateful, we set this to allow
			// starting from the migrated state file or migration state connection.
			d.stateful = true

			err = d.start(true, args.InstanceOperation)
			if err != nil {
				return err
			}
		}

		return nil
	})

	{
		// Wait until the filesystem transfer routine has finished.
		<-fsTransferDone

		// If the transfer failed or the context is cancelled by this stage, then an error has occurred.
		// Wait for all routines to finish and collect the first error that occurred.
		// A guest handed over by the source runs here by now, so it stays whatever happened to the source since.
		handedOver := args.Live && chGranted != nil
		if fsTransferErr != nil || (ctx.Err() != nil && !handedOver) {
			err := g.Wait()

			// Send failure response to source.
			msg := migration.MigrationControl{
				Success: new(err == nil),
			}

			if err != nil {
				msg.Message = new(err.Error())
			}

			d.logger.Debug("Sending migration failure response to source", logger.Ctx{"err": err})
			sendErr := args.ControlSend(&msg)
			if sendErr != nil {
				d.logger.Warn("Failed sending migration failure to source", logger.Ctx{"err": sendErr})
			}

			return err
		}

		// Send success response to source to control as nothing has gone wrong so far.
		msg := migration.MigrationControl{
			Success: new(true),
		}

		d.logger.Debug("Sending migration success response to source", logger.Ctx{"success": msg.GetSuccess()})
		err := args.ControlSend(&msg)
		if err != nil {
			d.logger.Warn("Failed sending migration success to source", logger.Ctx{"err": err})

			// A guest that was handed over can't be cleaned up.
			if !handedOver {
				return fmt.Errorf("Failed sending migration success to source: %w", err)
			}
		}

		// Wait for all routines to finish (in this case it will be the control monitor) but do
		// not collect the error, as it will just be a disconnect error from the source.
		_ = g.Wait()

		reverter.Success()

		if args.Live && clusterMove {
			d.lockStorageExclusive(d, pool)
		}

		return nil
	}
}

// CGroup is not implemented for VMs.
func (d *qemu) CGroup() (*cgroup.CGroup, error) {
	return nil, instance.ErrNotImplemented
}

// FileSFTPConn returns a connection to the agent SFTP endpoint.
func (d *qemu) FileSFTPConn() (net.Conn, error) {
	// VMs, unlike containers, cannot perform file operations if not running and using the agent.
	if !d.IsRunning() {
		return nil, errors.New("Instance is not running")
	}

	// Connect to the agent.
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	// Get the HTTP transport.
	httpTransport, ok := client.Transport.(*http.Transport)
	if !ok {
		return nil, errors.New("Agent client transport is not an *http.Transport")
	}

	// Send the upgrade request.
	u, err := url.Parse("https://custom.socket/1.0/sftp")
	if err != nil {
		return nil, err
	}

	req := &http.Request{
		Method:     http.MethodGet,
		URL:        u,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Host:       u.Host,
	}

	req.Header["Upgrade"] = []string{"sftp"}
	req.Header["Connection"] = []string{"Upgrade"}

	return agentUpgradeConn(httpTransport, req, "sftp")
}

// agentUpgradeConn sends an upgrade request to the agent and returns the upgraded connection.
func agentUpgradeConn(httpTransport *http.Transport, req *http.Request, protocol string) (net.Conn, error) {
	conn, err := httpTransport.DialContext(context.Background(), "tcp", "8443")
	if err != nil {
		return nil, err
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() { _ = conn.Close() })

	// The agent is controlled by the guest, bound the time it gets to answer.
	err = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if err != nil {
		return nil, err
	}

	tlsConn := tls.Client(conn, httpTransport.TLSClientConfig)
	err = tlsConn.Handshake()
	if err != nil {
		return nil, err
	}

	err = req.Write(tlsConn)
	if err != nil {
		return nil, err
	}

	// Bound the size of the answer too.
	resp, err := http.ReadResponse(bufio.NewReader(localUtil.MaxBytesReader(tlsConn, 1024*1024)), req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		// Try to surface the agent error.
		apiResp := api.Response{}

		err = json.NewDecoder(resp.Body).Decode(&apiResp)
		if err == nil && apiResp.Error != "" {
			return nil, errors.New(apiResp.Error)
		}

		return nil, fmt.Errorf("Dialing failed: expected status code 101 got %d", resp.StatusCode)
	}

	if resp.Header.Get("Upgrade") != protocol {
		return nil, errors.New("Missing or unexpected Upgrade header in response")
	}

	err = conn.SetDeadline(time.Time{})
	if err != nil {
		return nil, err
	}

	reverter.Success()

	return tlsConn, nil
}

// FileSFTP returns an SFTP connection to the agent endpoint.
func (d *qemu) FileSFTP() (*sftp.Client, error) {
	// Connect to the forkfile daemon.
	conn, err := d.FileSFTPConn()
	if err != nil {
		return nil, err
	}

	// Get a SFTP client.
	client, err := sftp.NewClientPipe(conn, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	go func() {
		// Wait for the client to be done before closing the connection.
		_ = client.Wait()
		_ = conn.Close()
	}()

	return client, nil
}

// PortForwardConn connects to the given address and TCP port inside of the instance through the agent.
func (d *qemu) PortForwardConn(address string, port int) (net.Conn, error) {
	// VMs, unlike containers, cannot forward connections if not running and using the agent.
	if !d.IsRunning() {
		return nil, errors.New("Instance is not running")
	}

	// Connect to the agent.
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	// Get the HTTP transport.
	httpTransport, ok := client.Transport.(*http.Transport)
	if !ok {
		return nil, errors.New("Agent client transport is not an *http.Transport")
	}

	// Send the upgrade request.
	u, err := url.Parse("https://custom.socket/1.0/port-forward")
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(api.InstancePortForwardPost{Address: address, Port: port})
	if err != nil {
		return nil, err
	}

	req := &http.Request{
		Method:        http.MethodPost,
		URL:           u,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        make(http.Header),
		Host:          u.Host,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}

	req.Header["Upgrade"] = []string{"tcp"}
	req.Header["Connection"] = []string{"Upgrade"}
	req.Header.Set("Content-Type", "application/json")

	return agentUpgradeConn(httpTransport, req, "tcp")
}

// Console gets access to the instance's console.
func (d *qemu) Console(protocol string) (*os.File, chan struct{}, error) {
	var path string
	switch protocol {
	case instance.ConsoleTypeConsole:
		path = d.consolePath()
	case instance.ConsoleTypeVGA:
		info := DriverStatuses()[instancetype.VM].Info
		_, spiceSupported := info.Features["spice"]
		if !spiceSupported {
			return nil, nil, fmt.Errorf("SPICE is not supported by the host")
		}

		path = d.spicePath()
	default:
		return nil, nil, fmt.Errorf("Unknown protocol %q", protocol)
	}

	// When activating the text-based console, swap the backend to be a socket for an interactive connection.
	if protocol == instance.ConsoleTypeConsole {
		// Look for existing connections and reset.
		conn, err := linux.DialUnix(path)
		if err == nil {
			_ = d.consoleSwapSocketWithRB()
			_ = conn.Close()

			// Allow for cleanup to complete on the existing connection.
			time.Sleep(time.Second)
		}

		err = d.consoleSwapRBWithSocket()
		if err != nil {
			_ = d.consoleSwapSocketWithRB()
			return nil, nil, fmt.Errorf("Failed to swap console ring buffer with socket: %w", err)
		}
	}

	// Disconnection notification.
	chDisconnect := make(chan struct{})

	// Open the console socket.
	conn, err := linux.DialUnix(path)
	if err != nil {
		if protocol == instance.ConsoleTypeConsole {
			_ = d.consoleSwapSocketWithRB()
		}

		return nil, nil, fmt.Errorf("Connect to console socket %q: %w", path, err)
	}

	file, err := conn.File()
	if err != nil {
		if protocol == instance.ConsoleTypeConsole {
			_ = d.consoleSwapSocketWithRB()
		}

		return nil, nil, fmt.Errorf("Get socket file: %w", err)
	}

	_ = conn.Close()

	// Swap the text console back to the ring buffer on disconnection.
	if protocol == instance.ConsoleTypeConsole {
		go func() {
			<-chDisconnect
			_ = d.consoleSwapSocketWithRB()
		}()
	}

	// Only emit a lifecycle event for the text console here. SPICE clients open one socket per channel
	// (display, cursor, inputs, ...) and would otherwise produce a flurry of instance-console events
	// for a single user session; the VGA emit is handled once per session by the console request handler.
	if protocol == instance.ConsoleTypeConsole {
		d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceConsole.Event(d, logger.Ctx{"type": protocol}))
	}

	return file, chDisconnect, nil
}

// Exec a command inside the instance.
func (d *qemu) Exec(req api.InstanceExecPost, stdin *os.File, stdout *os.File, stderr *os.File) (instance.Cmd, error) {
	reverter := revert.New()
	defer reverter.Fail()

	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	agent, err := incus.ConnectIncusHTTP(&incus.ConnectionArgs{MaxResponseSize: qemuAgentMaxResponseSize}, client)
	if err != nil {
		d.logger.Error("Failed to connect to the agent", logger.Ctx{"err": err})
		return nil, errors.New("Failed to connect to the agent")
	}

	reverter.Add(agent.Disconnect)

	dataDone := make(chan bool)
	controlSendCh := make(chan api.InstanceExecControl)
	controlResCh := make(chan error)

	// This is the signal control handler, it receives signals from lxc CLI and forwards them to the VM agent.
	controlHandler := func(control *websocket.Conn) {
		closeMsg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		defer logger.WarnOnError(func() error { return control.WriteMessage(websocket.CloseMessage, closeMsg) }, "Failed to write close message")

		for {
			select {
			case cmd := <-controlSendCh:
				controlResCh <- control.WriteJSON(cmd)
			case <-dataDone:
				return
			}
		}
	}

	args := incus.InstanceExecArgs{
		DataDone: dataDone,
		Control:  controlHandler,
	}

	// Only set the streams when provided, a nil *os.File would otherwise be a non-nil interface.
	if stdin != nil {
		args.Stdin = stdin
	}

	if stdout != nil {
		args.Stdout = stdout
	}

	if stderr != nil {
		args.Stderr = stderr
	}

	// Always needed for VM exec, as even for non-websocket requests from the client we need to connect the
	// websockets for control and for capturing output to a file on the server.
	req.WaitForWS = true

	// Similarly, output recording is performed on the host rather than in the guest, so clear that bit from the request.
	req.RecordOutput = false

	op, err := agent.ExecInstance("", req, &args)
	if err != nil {
		return nil, err
	}

	instCmd := &qemuCmd{
		cmd:              op,
		attachedChildPid: 0, // Process is not running on the host.
		dataDone:         args.DataDone,
		cleanupFunc:      reverter.Clone().Fail, // Pass revert function clone as clean up function.
		controlSendCh:    controlSendCh,
		controlResCh:     controlResCh,
	}

	d.state.Events.SendLifecycle(d.project.Name, lifecycle.InstanceExec.Event(d, logger.Ctx{"command": req.Command}))

	reverter.Success()

	return instCmd, nil
}

// RenderWithUsage renders the API response including disk usage.
func (d *qemu) RenderWithUsage() (any, any, error) {
	resp, etag, err := d.Render()
	if err != nil {
		return nil, nil, err
	}

	// Currently only snapshot data needs usage added.
	snapResp, ok := resp.(*api.InstanceSnapshot)
	if !ok {
		return resp, etag, nil
	}

	pool, err := d.getStoragePool()
	if err != nil {
		return nil, nil, err
	}

	// It is important that the snapshot not be mounted here as mounting a snapshot can trigger a very
	// expensive filesystem UUID regeneration, so we rely on the driver implementation to get the info
	// we are requesting as cheaply as possible.
	volumeState, err := pool.GetInstanceUsage(d)
	if err != nil {
		return resp, etag, nil
	}

	// A negative usage means the driver couldn't determine it, so leave the size unset.
	if volumeState.Used >= 0 {
		snapResp.Size = volumeState.Used
	}

	return snapResp, etag, nil
}

// Render returns info about the instance.
func (d *qemu) Render() (any, any, error) {
	profileNames := make([]string, 0, len(d.profiles))
	for _, profile := range d.profiles {
		profileNames = append(profileNames, profile.Name)
	}

	if d.IsSnapshot() {
		// Prepare the response.
		snapState := api.InstanceSnapshot{
			CreatedAt:       d.creationDate,
			Description:     d.description,
			ExpandedConfig:  d.expandedConfig,
			ExpandedDevices: d.expandedDevices.CloneNative(),
			LastUsedAt:      d.lastUsedDate,
			Name:            strings.SplitN(d.name, "/", 2)[1],
			Stateful:        d.stateful,
			Size:            -1, // Default to uninitialized/error state (0 means no CoW usage).
		}

		snapState.Architecture = d.architectureName
		snapState.Config = d.localConfig
		snapState.Devices = d.localDevices.CloneNative()
		snapState.Ephemeral = d.ephemeral
		snapState.Profiles = profileNames
		snapState.ExpiresAt = d.expiryDate

		return &snapState, d.ETag(), nil
	}

	// Prepare the response.
	statusCode := d.statusCode()
	instState := api.Instance{
		ExpandedConfig:  d.expandedConfig,
		ExpandedDevices: d.expandedDevices.CloneNative(),
		Name:            d.name,
		Status:          statusCode.String(),
		StatusCode:      statusCode,
		Location:        d.node,
		Type:            d.Type().String(),
	}

	instState.Description = d.description
	instState.Architecture = d.architectureName
	instState.Config = maps.Clone(d.localConfig)
	instState.CreatedAt = d.creationDate
	instState.Devices = d.localDevices.CloneNative()
	instState.Ephemeral = d.ephemeral
	instState.LastUsedAt = d.lastUsedDate
	instState.Profiles = profileNames
	instState.Stateful = d.stateful
	instState.Project = d.project.Name

	return &instState, d.ETag(), nil
}

// RenderFull returns all info about the instance.
func (d *qemu) RenderFull() (*api.InstanceFull, any, error) {
	if d.IsSnapshot() {
		return nil, nil, errors.New("RenderFull doesn't work with snapshots")
	}

	// Get the Instance struct.
	base, etag, err := d.Render()
	if err != nil {
		return nil, nil, err
	}

	// Convert to InstanceFull.
	vmState := api.InstanceFull{Instance: *base.(*api.Instance)}

	// Add the InstanceState.
	vmState.State, err = d.renderState(vmState.StatusCode)
	if err != nil {
		return nil, nil, err
	}

	// Add the InstanceSnapshots.
	snaps, err := d.Snapshots()
	if err != nil {
		return nil, nil, err
	}

	for _, snap := range snaps {
		render, _, err := snap.Render()
		if err != nil {
			return nil, nil, err
		}

		if vmState.Snapshots == nil {
			vmState.Snapshots = []api.InstanceSnapshot{}
		}

		vmState.Snapshots = append(vmState.Snapshots, *render.(*api.InstanceSnapshot))
	}

	// Add the InstanceBackups.
	backups, err := d.Backups()
	if err != nil {
		return nil, nil, err
	}

	for _, backup := range backups {
		render := backup.Render()

		if vmState.Backups == nil {
			vmState.Backups = []api.InstanceBackup{}
		}

		vmState.Backups = append(vmState.Backups, *render)
	}

	return &vmState, etag, nil
}

// renderState returns just state info about the instance.
func (d *qemu) renderState(statusCode api.StatusCode) (*api.InstanceState, error) {
	// Initialize the return struct.
	status := &api.InstanceState{
		Processes:  -1,
		Status:     statusCode.String(),
		StatusCode: statusCode,
	}

	// If VM is stopped or errored, we're done here.
	if d.isErrorStatusCode(statusCode) || !d.isRunningStatusCode(statusCode) {
		status.Disk = d.diskState()
		status.TPM = d.tpmState()

		return status, nil
	}

	// If possible, get the metrics from the agent.
	if d.agentMetricsEnabled() {
		agentStatus, err := d.agentGetState()
		if err != nil {
			if !errors.Is(err, errQemuAgentOffline) {
				d.logger.Warn("Could not get VM state from agent", logger.Ctx{"err": err})
			} else {
				monitor, err := d.qmpConnect()
				if err == nil && monitor.AgenStarted() {
					agentStatus = monitor.GetInstanceState()
				}
			}
		}

		if agentStatus != nil {
			status = agentStatus
		}
	}

	// Override VM state back to QEMU state.
	status.Status = statusCode.String()
	status.StatusCode = statusCode

	// Add the network details if missing.
	if len(status.Network) == 0 {
		networkState, err := d.getNetworkState()
		if err != nil {
			return nil, err
		}

		status.Network = networkState
	}

	// Add the memory details if missing.
	if status.Memory.Usage <= 0 {
		monitor, err := d.qmpConnect()
		if err != nil {
			d.logger.WarnOnErrorExcept(err, monitorGoneErrors, "Error getting QEMU monitor for memory metrics")
		} else {
			memoryMetrics, err := d.getQemuMemoryMetrics(monitor)
			if err != nil {
				d.logger.WarnOnErrorExcept(err, monitorGoneErrors, "Error getting memory metrics")
			} else {
				status.Memory.Total = int64(memoryMetrics.MemTotalBytes)
				status.Memory.Usage = int64(memoryMetrics.MemTotalBytes - memoryMetrics.MemAvailableBytes)
			}
		}
	}

	// Populate the disk information.
	status.Disk = d.diskState()

	// Populate the TPM information, always from the host as the agent can't see it.
	status.TPM = d.tpmState()

	// Populate the CPU time allocation.
	limitsCPU, ok := d.expandedConfig["limits.cpu"]
	if ok {
		cpuCount, err := strconv.ParseInt(limitsCPU, 10, 64)
		if err != nil {
			status.CPU.AllocatedTime = cpuCount * 1_000_000_000
		}
	} else {
		status.CPU.AllocatedTime = qemudefault.CPUCores * 1_000_000_000
	}

	// Populate host_name for network devices.
	for k, m := range d.ExpandedDevices() {
		// We only care about nics.
		if m["type"] != "nic" {
			continue
		}

		// Get hwaddr from static or volatile config.
		hwaddr := m["hwaddr"]
		if hwaddr == "" {
			hwaddr = d.localConfig[fmt.Sprintf("volatile.%s.hwaddr", k)]
		}

		// We have to match on hwaddr as device name can be different from the configured device
		// name when reported from the agent inside the VM (due to the guest OS choosing name).
		for netName, netStatus := range status.Network {
			if netStatus.Hwaddr == hwaddr {
				if netStatus.HostName == "" {
					netStatus.HostName = d.localConfig[fmt.Sprintf("volatile.%s.host_name", k)]
					status.Network[netName] = netStatus
				}
			}
		}
	}

	// Populate the process information.
	pid, _ := d.pid()
	if pid <= 0 {
		pid = d.findQemuPID()
	}

	status.Pid = int64(pid)

	startedAt, err := d.processStartedAt(pid)
	if err != nil {
		return status, err
	}

	status.StartedAt = startedAt

	return status, nil
}

// RenderState returns just state info about the instance.
func (d *qemu) RenderState() (*api.InstanceState, error) {
	return d.renderState(d.statusCode())
}

// diskState gets disk usage info.
func (d *qemu) diskState() map[string]api.InstanceStateDisk {
	disk := map[string]api.InstanceStateDisk{}

	// Custom volumes may live in another project, resolve it only if needed.
	volumeProject := ""

	// Get the disk I/O counters from QEMU, best effort as QMP is unavailable when stopped.
	var blockStats map[string]qmp.BlockStats

	monitor, err := d.qmpConnect()
	if err != nil {
		d.logger.Debug("Failed to connect to QMP monitor to get disk I/O counters", logger.Ctx{"err": err})
	} else {
		blockStats, err = monitor.GetBlockStats()
		if err != nil {
			d.logger.Debug("Failed to get disk I/O counters", logger.Ctx{"err": err})
		}
	}

	for _, dev := range d.expandedDevices.Sorted() {
		if dev.Config["type"] != "disk" {
			continue
		}

		var usage *storagePools.VolumeUsage

		if internalInstance.IsRootDiskDevice(dev.Config) {
			pool, err := d.getStoragePool()
			if err != nil {
				if !d.isBeingDeleted() {
					d.logger.Warn("Error loading storage pool", logger.Ctx{"err": err})
				}

				continue
			}

			usage, err = pool.GetInstanceUsage(d)
			if err != nil {
				if !errors.Is(err, storageDrivers.ErrNotSupported) && !d.isBeingDeleted() {
					d.logger.Warn("Error getting disk usage", logger.Ctx{"err": err})
				}

				continue
			}
		} else if dev.Config["pool"] != "" {
			pool, err := storagePools.LoadByName(d.state, dev.Config["pool"])
			if err != nil {
				if !d.isBeingDeleted() {
					d.logger.Warn("Error loading storage pool", logger.Ctx{"poolName": dev.Config["pool"], "err": err})
				}

				continue
			}

			if volumeProject == "" {
				volumeProject, err = project.StorageVolumeProject(d.state.DB.Cluster, d.Project().Name, db.StoragePoolVolumeTypeCustom)
				if err != nil {
					d.logger.Error("Error loading storage volume project", logger.Ctx{"err": err})
					continue
				}
			}

			volName, _ := internalInstance.SplitVolumeSource(dev.Config["source"])
			usage, err = pool.GetCustomVolumeUsage(volumeProject, volName)
			if err != nil {
				if !errors.Is(err, storageDrivers.ErrNotSupported) {
					d.logger.Error("Error getting volume usage", logger.Ctx{"volume": dev.Config["source"], "err": err})
				}

				continue
			}
		} else {
			continue
		}

		diskState := api.InstanceStateDisk{}
		if usage != nil {
			diskState.Usage = usage.Used
			diskState.Total = usage.Total
		}

		if blockStats != nil {
			qdevID := qemuDeviceIDPrefix + linux.PathNameEncode(dev.Name)

			stats, ok := blockStats[qdevID]
			if ok {
				diskState.Counters = &api.InstanceStateDiskCounters{
					BytesRead:       int64(stats.BytesRead),
					BytesWritten:    int64(stats.BytesWritten),
					ReadsCompleted:  int64(stats.ReadsCompleted),
					WritesCompleted: int64(stats.WritesCompleted),
				}
			}
		}

		disk[dev.Name] = diskState
	}

	return disk
}

// agentGetState connects to the agent inside of the VM and does
// an API call to get the current state.
func (d *qemu) agentGetState() (*api.InstanceState, error) {
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	agent, err := incus.ConnectIncusHTTPWithContext(ctx, &incus.ConnectionArgs{MaxResponseSize: qemuAgentMaxResponseSize}, client)
	if err != nil {
		return nil, fmt.Errorf("Failed connecting to agent: %w", err)
	}

	defer agent.Disconnect()

	status, _, err := agent.GetInstanceState("")
	if err != nil {
		return nil, err
	}

	return status, nil
}

// IsRunning returns whether or not the instance is running.
func (d *qemu) IsRunning() bool {
	statusCode := d.statusCode()

	// The QEMU process still exists in Error status, only a forced stop gets rid of it.
	return d.isRunningStatusCode(statusCode) || d.isErrorStatusCode(statusCode)
}

// IsFrozen returns whether the instance frozen or not.
func (d *qemu) IsFrozen() bool {
	return d.statusCode() == api.Frozen
}

// CanMigrate returns whether the instance can be migrated.
func (d *qemu) CanMigrate() string {
	return d.canMigrate(d)
}

// LockExclusive attempts to get exclusive access to the instance's root volume.
func (d *qemu) LockExclusive() (*operationlock.InstanceOperation, error) {
	if d.IsRunning() {
		return nil, errors.New("Instance is running")
	}

	// Prevent concurrent operations the instance.
	op, err := operationlock.Create(d.Project().Name, d.Name(), d.op, operationlock.ActionCreate, false, false)
	if err != nil {
		return nil, err
	}

	return op, err
}

// DeviceEventHandler handles events occurring on the instance's devices.
func (d *qemu) DeviceEventHandler(runConf *deviceConfig.RunConfig) error {
	if !d.IsRunning() || runConf == nil {
		return nil
	}

	// Handle uevents.
	for _, uevent := range runConf.Uevents {
		for _, event := range uevent {
			fields := strings.SplitN(event, "=", 2)

			if fields[0] != "ACTION" {
				continue
			}

			switch fields[1] {
			case "add":
				for _, usbDev := range runConf.USBDevice {
					// This ensures that the device is actually removed from QEMU before adding it again.
					// In most cases the device will already be removed, but it is possible that the
					// device still exists in QEMU before trying to add it again.
					// If a USB device is physically detached from a running VM while the server
					// itself is stopped, QEMU in theory will not delete the device.
					err := d.deviceDetachUSB(usbDev)
					if err != nil {
						return err
					}

					err = d.deviceAttachUSB(usbDev)
					if err != nil {
						return err
					}
				}
			case "remove":
				for _, usbDev := range runConf.USBDevice {
					err := d.deviceDetachUSB(usbDev)
					if err != nil {
						return err
					}
				}
			}
		}
	}

	// Handle disk reconfiguration.
	for _, mount := range runConf.Mounts {
		if mount.Limits == nil && mount.Size == 0 {
			continue
		}

		// Get the QMP monitor.
		m, err := d.qmpConnect()
		if err != nil {
			return err
		}

		// Figure out the QEMU device ID.
		devID := fmt.Sprintf("%s%s", qemuDeviceIDPrefix, linux.PathNameEncode(mount.DevName))

		if mount.Limits != nil {
			// Apply the limits.
			err = m.SetBlockThrottle(devID, qemuBlockThrottle(mount.Limits))
			if err != nil {
				return fmt.Errorf("Failed applying limits for disk device %q: %w", mount.DevName, err)
			}
		}

		if mount.Size > 0 {
			// Resize the active node, which is the top overlay when the disk has snapshots.
			nodeName := d.blockNodeName(linux.PathNameEncode(mount.DevName))
			blockDevs, err := d.fetchBlockDeviceChain(m, nodeName)
			if err != nil {
				return err
			}

			if len(blockDevs) > 0 {
				nodeName = blockDevs[len(blockDevs)-1]
			}

			// Update the size.
			err = m.UpdateBlockSize(nodeName, mount.Size)
			if err != nil {
				return fmt.Errorf("Failed updating disk size %q: %w", mount.DevName, err)
			}
		}
	}

	// Handle NIC reconfiguration.
	var devName string
	var connected bool
	for _, dev := range runConf.NetworkInterface {
		switch dev.Key {
		case "devName":
			devName = dev.Value
		case "connected":
			connected = util.IsTrueOrEmpty(dev.Value)
		}
	}

	if devName != "" {
		// Get the QMP monitor.
		m, err := d.qmpConnect()
		if err != nil {
			return err
		}

		// Figure out the QEMU device ID.
		devID := fmt.Sprintf("%s%s", qemuDeviceIDPrefix, linux.PathNameEncode(devName))

		err = m.SetNICLink(devID, connected)
		if err != nil {
			return fmt.Errorf("Failed setting NIC device link status: %w", err)
		}
	}

	return nil
}

// reservedVsockID returns true if the given vsockID equals 0, 1 or 2.
// Those are reserved and we cannot use them.
func (d *qemu) reservedVsockID(vsockID uint32) bool {
	return vsockID <= 2
}

// getVsockID returns the vsock Context ID for the VM.
func (d *qemu) getVsockID() (uint32, error) {
	existingVsockID, ok := d.localConfig["volatile.vsock_id"]
	if !ok {
		return 0, errors.New("Context ID not set in volatile.vsock_id")
	}

	vsockID, err := strconv.ParseUint(existingVsockID, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("Failed to parse volatile.vsock_id: %q: %w", existingVsockID, err)
	}

	if d.reservedVsockID(uint32(vsockID)) {
		return 0, fmt.Errorf("Failed to use reserved vsock Context ID: %d", vsockID)
	}

	return uint32(vsockID), nil
}

// acquireVsockID tries to occupy the given vsock Context ID.
// If the ID is free it returns the corresponding file handle.
func (d *qemu) acquireVsockID(vsockID uint32) (*os.File, error) {
	reverter := revert.New()
	defer reverter.Fail()

	vsockF, err := os.OpenFile("/dev/vhost-vsock", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed to open vhost socket: %w", err)
	}

	reverter.Add(func() { _ = vsockF.Close() })

	// The vsock Context ID cannot be supplied as type uint32.
	vsockIDInt := uint64(vsockID)

	// Call the ioctl to set the context ID.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, vsockF.Fd(), linux.IoctlVhostVsockSetGuestCid, uintptr(unsafe.Pointer(&vsockIDInt)))
	if errno != 0 {
		if !errors.Is(errno, unix.EADDRINUSE) {
			return nil, fmt.Errorf("Failed ioctl syscall to vhost socket: %q", errno.Error())
		}

		// vsock Context ID is already in use.
		return nil, nil
	}

	reverter.Success()

	return vsockF, nil
}

// acquireExistingVsockID tries to acquire an already existing vsock Context ID from volatile.
// It returns both the acquired ID and opened vsock file handle for QEMU.
func (d *qemu) acquireExistingVsockID() (uint32, *os.File, error) {
	vsockID, err := d.getVsockID()
	if err != nil {
		return 0, nil, err
	}

	// Check if the vsockID from last VM start is still not acquired in case the VM was stopped.
	f, err := d.acquireVsockID(vsockID)
	if err != nil {
		return 0, nil, err
	}

	return vsockID, f, nil
}

// nextVsockID tries to acquire the next free vsock Context ID for the VM.
// It returns both the acquired ID and opened vsock file handle for QEMU.
func (d *qemu) nextVsockID() (uint32, *os.File, error) {
	// Check if vsock ID from last VM start is present in volatile, then use that.
	// This allows a running VM to be recovered after DB record deletion and that an agent connection still works
	// after the VM's instance ID has changed.
	// Continue in case of error since the caller requires a valid vsockID in any case.
	vsockID, vsockF, _ := d.acquireExistingVsockID()
	if vsockID != 0 && vsockF != nil {
		return vsockID, vsockF, nil
	}

	// Ignore the error from before and start to acquire a new Context ID.
	instanceUUID, err := uuid.Parse(d.localConfig["volatile.uuid"])
	if err != nil {
		return 0, nil, fmt.Errorf("Failed to parse instance UUID from volatile.uuid: %w", err)
	}

	r, err := localUtil.GetStableRandomGenerator(instanceUUID.String())
	if err != nil {
		return 0, nil, fmt.Errorf("Failed generating stable random seed from instance UUID %q: %w", instanceUUID, err)
	}

	timeout := time.Now().Add(5 * time.Second)

	// Try to find a new Context ID.
	for {
		if time.Now().After(timeout) {
			return 0, nil, errors.New("Timeout exceeded whilst trying to acquire the next vsock Context ID")
		}

		candidateVsockID := r.Uint32()

		if d.reservedVsockID(candidateVsockID) {
			continue
		}

		vsockF, err := d.acquireVsockID(candidateVsockID)
		if err != nil {
			return 0, nil, err
		}

		if vsockF != nil {
			return candidateVsockID, vsockF, nil
		}
	}
}

// InitPID returns the instance's current process ID.
func (d *qemu) InitPID() int {
	pid, _ := d.pid()
	return pid
}

func (d *qemu) statusCode() api.StatusCode {
	// Shortcut to avoid spamming QMP during ongoing operations.
	op := operationlock.Get(d.Project().Name, d.Name())
	if op != nil {
		if op.Action() == operationlock.ActionStart {
			return api.Stopped
		}

		if op.Action() == operationlock.ActionStop {
			if util.IsTrue(d.LocalConfig()["volatile.last_state.ready"]) {
				return api.Ready
			}

			return api.Running
		}
	}

	// Connect to the monitor.
	monitor, err := d.qmpConnect()
	if err != nil {
		// If cannot connect to monitor, but qemu process in pid file still exists, then likely qemu
		// is unresponsive and this instance is in an error state.
		pid, _ := d.pid()
		if pid > 0 {
			return api.Error
		}

		// If we fail to connect, chances are the VM isn't running.
		return api.Stopped
	}

	status, err := monitor.Status()
	if err != nil {
		// A busy monitor means QEMU is alive but processing a slow command.
		if errors.Is(err, qmp.ErrMonitorBusy) {
			return api.Running
		}

		if errors.Is(err, qmp.ErrMonitorDisconnect) {
			// If cannot connect to monitor, but qemu process in pid file still exists, then likely
			// qemu is unresponsive and this instance is in an error state.
			pid, _ := d.pid()
			if pid > 0 {
				return api.Error
			}

			return api.Stopped
		}

		return api.Error
	}

	switch status {
	case "prelaunch", "running":
		if status == "running" && util.IsTrue(d.LocalConfig()["volatile.last_state.ready"]) {
			return api.Ready
		}

		return api.Running
	case "inmigrate", "postmigrate", "finish-migrate", "save-vm", "suspended", "paused":
		return api.Frozen
	default:
		return api.Error
	}
}

// State returns the instance's state code.
func (d *qemu) State() string {
	return strings.ToUpper(d.statusCode().String())
}

// EarlyLogFilePath returns the instance's early log path.
func (d *qemu) EarlyLogFilePath() string {
	return filepath.Join(d.LogPath(), "qemu.early.log")
}

// LogFilePath returns the instance's log path.
func (d *qemu) LogFilePath() string {
	return filepath.Join(d.LogPath(), "qemu.log")
}

// QMPLogFilePath returns the instance's QMP log path.
func (d *qemu) QMPLogFilePath() string {
	return filepath.Join(d.LogPath(), "qemu.qmp.log")
}

// FillNetworkDevice takes a nic or infiniband device type and enriches it with automatically
// generated name and hwaddr properties if these are missing from the device.
func (d *qemu) FillNetworkDevice(name string, m deviceConfig.Device) (deviceConfig.Device, error) {
	var err error

	newDevice := m.Clone()

	nicType, err := nictype.NICType(d.state, d.Project().Name, m)
	if err != nil {
		return nil, err
	}

	isPhysicalWithBridge := device.IsPhysicalNICWithBridge(d.state, d.Project().Name, m)

	// Fill in the MAC address.
	if (!slices.Contains([]string{"physical", "ipvlan"}, nicType) || isPhysicalWithBridge) && m["hwaddr"] == "" {
		configKey := fmt.Sprintf("volatile.%s.hwaddr", name)
		volatileHwaddr := d.localConfig[configKey]
		if volatileHwaddr == "" {
			// Generate a new MAC address.
			volatileHwaddr, err = instance.DeviceNextInterfaceHWAddr(d.MACPattern())
			if err != nil || volatileHwaddr == "" {
				return nil, fmt.Errorf("Failed generating %q: %w", configKey, err)
			}

			// Update the database and update volatileHwaddr with stored value.
			volatileHwaddr, err = d.insertConfigkey(configKey, volatileHwaddr)
			if err != nil {
				return nil, fmt.Errorf("Failed storing generated config key %q: %w", configKey, err)
			}

			// Set stored value into current instance config.
			d.localConfig[configKey] = volatileHwaddr
			d.expandedConfig[configKey] = volatileHwaddr
		}

		if volatileHwaddr == "" {
			return nil, fmt.Errorf("Failed getting %q", configKey)
		}

		newDevice["hwaddr"] = volatileHwaddr
	}

	return newDevice, nil
}

// UpdateBackupFile writes the instance's backup.yaml file to storage.
func (d *qemu) UpdateBackupFile() error {
	// Prevent concurrent updates to the backup file.
	unlock, err := d.updateBackupFileLock(context.Background())
	if err != nil {
		return err
	}

	defer unlock()

	// Write the current instance state to backup file.
	pool, err := d.getStoragePool()
	if err != nil {
		return err
	}

	return pool.UpdateInstanceBackupFile(d, true, nil)
}

// devIncusEventMessage returns the part of the event the guest may receive or nil if it may not receive any.
func (d *qemu) devIncusEventMessage(eventType string, eventMessage map[string]any) map[string]any {
	if !util.IsFalse(d.expandedConfig["security.guestapi"]) {
		return eventMessage
	}

	// The agent needs to know about path based disks regardless of the guest API, to handle their mounts.
	dev, ok := eventMessage["config"].(deviceConfig.Device)
	if eventType != "device" || !ok || dev["type"] != "disk" || dev["path"] == "" {
		return nil
	}

	return map[string]any{
		"action": eventMessage["action"],
		"name":   eventMessage["name"],
		"config": deviceConfig.Device{"type": dev["type"], "path": dev["path"]},
	}
}

func (d *qemu) devIncusEventSend(eventType string, eventMessage map[string]any) error {
	eventMessage = d.devIncusEventMessage(eventType, eventMessage)
	if eventMessage == nil {
		return nil
	}

	event := jmap.Map{}
	event["type"] = eventType
	event["timestamp"] = time.Now()
	event["metadata"] = eventMessage

	client, err := d.getAgentClient()
	if err != nil {
		// Don't fail if the VM simply doesn't have an agent.
		if errors.Is(err, errQemuAgentOffline) {
			return nil
		}

		return err
	}

	agentArgs := &incus.ConnectionArgs{
		SkipGetEvents:   true,
		SkipGetServer:   true,
		MaxResponseSize: qemuAgentMaxResponseSize,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	agent, err := incus.ConnectIncusHTTPWithContext(ctx, agentArgs, client)
	if err != nil {
		d.logger.Error("Failed to connect to the agent", logger.Ctx{"err": err})
		return errors.New("Failed to connect to the agent")
	}

	defer agent.Disconnect()

	_, _, err = agent.RawQuery("POST", "/1.0/events", &event, "")
	if err != nil {
		return err
	}

	return nil
}

// Info returns "qemu" and the currently loaded qemu version.
func (d *qemu) Info() instance.Info {
	data := instance.Info{
		Name:     "qemu",
		Features: make(map[string]any),
		Type:     instancetype.VM,
		Error:    errors.New("Unknown error"),
	}

	if !util.PathExists("/dev/kvm") {
		data.Error = errors.New("KVM support is missing (no /dev/kvm)")
		return data
	}

	err := linux.LoadModule("vhost_vsock")
	if err != nil {
		data.Error = errors.New("vhost_vsock kernel module not loaded")
		return data
	}

	if !util.PathExists("/dev/vsock") {
		data.Error = errors.New("Vsock support is missing (no /dev/vsock)")
		return data
	}

	hostArch, err := osarch.ArchitectureGetLocalID()
	if err != nil {
		logger.Errorf("Failed getting CPU architecture during QEMU initialization: %v", err)
		data.Error = errors.New("Failed getting CPU architecture")
		return data
	}

	qemuPath, _, err := d.qemuArchConfig(hostArch)
	if err != nil {
		data.Error = fmt.Errorf("QEMU command not available: %v", err)
		return data
	}

	out, err := exec.Command(qemuPath, "--version").Output()
	if err != nil {
		logger.Errorf("Failed getting version during QEMU initialization: %v", err)
		data.Error = errors.New("Failed getting QEMU version")
		return data
	}

	qemuOutput := strings.Fields(string(out))
	if len(qemuOutput) >= 4 {
		qemuVersion := strings.Fields(string(out))[3]
		data.Version = qemuVersion
	} else {
		data.Version = "unknown" // Not necessarily an error that should prevent us using driver.
	}

	data.Features, err = d.checkFeatures(hostArch, qemuPath)
	if err != nil {
		logger.Errorf("Unable to run feature checks during QEMU initialization: %v", err)
		data.Error = errors.New("QEMU failed to run feature checks")
		return data
	}

	data.Error = nil

	return data
}

func (d *qemu) checkFeatures(hostArch int, qemuPath string) (map[string]any, error) {
	monitorPath, err := os.CreateTemp("", "")
	if err != nil {
		return nil, err
	}

	defer logger.WarnOnError(func() error { return os.Remove(monitorPath.Name()) }, "Failed to remove monitor file")

	qemuArgs := []string{
		qemuPath,
		"-S", // Do not start virtualisation.
		"-nographic",
		"-nodefaults",
		"-no-user-config",
		"-chardev", fmt.Sprintf("socket,id=monitor,path=%s,server=on,wait=off", qemuEscapeCmdline(monitorPath.Name())),
		"-qmp", "chardev:monitor",
	}

	switch hostArch {
	case osarch.ARCH_64BIT_INTEL_X86:
		// On Intel, use KVM acceleration as it's needed for SEV detection.
		qemuArgs = append(qemuArgs, "-machine", qemuMachineType(hostArch), "-accel", "kvm")
	case osarch.ARCH_64BIT_ARMV8_LITTLE_ENDIAN:
		// Match the VM setup, KVM on Arm only takes the host CPU and qemu-kvm builds default to KVM.
		qemuArgs = append(qemuArgs, "-machine", qemuMachineType(hostArch)+",gic-version=max", "-accel", "kvm", "-cpu", "host")
	default:
		qemuArgs = append(qemuArgs, "-machine", qemuMachineType(hostArch))
	}

	if d.architectureSupportsUEFI(hostArch) {
		// Try to locate a UEFI firmware.
		var efiPath string

		firmwares, err := edk2.GetArchitectureFirmwarePairsForUsage(hostArch, edk2.GENERIC)
		if err != nil {
			return nil, err
		}

		for _, firmwarePair := range firmwares {
			if util.PathExists(firmwarePair.Code) {
				efiPath = firmwarePair.Code
				break
			}
		}

		if efiPath == "" {
			return nil, errors.New("Unable to locate a UEFI firmware")
		}

		qemuArgs = append(qemuArgs, "-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", qemuEscapeCmdline(efiPath)))
	}

	var stderr bytes.Buffer

	checkFeature := exec.Cmd{
		Path:   qemuPath,
		Args:   qemuArgs,
		Stderr: &stderr,
	}

	err = checkFeature.Start()
	if err != nil {
		// QEMU not operational. VM support missing.
		return nil, fmt.Errorf("Failed starting QEMU: %w", err)
	}

	defer logger.WarnOnError(checkFeature.Process.Kill, "Failed to kill QEMU process")

	// Start go routine that waits for QEMU to exit and captures the exit error (if any).
	errWaitCh := make(chan error, 1)
	go func() {
		errWaitCh <- checkFeature.Wait()
	}()

	// Start go routine that tries to connect to QEMU's QMP socket in a loop (giving QEMU a chance to open it).
	ctx, cancelMonitorConnect := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelMonitorConnect()

	errMonitorCh := make(chan error, 1)
	var monitor *qmp.Monitor
	go func() {
		var err error

		// Try and connect to QMP socket until cancelled.
		for {
			monitor, err = qmp.Connect(monitorPath.Name(), qemuSerialChardevName, nil, "", d.detachDisk)
			// QMP successfully connected or we have been cancelled.
			if err == nil || ctx.Err() != nil {
				break
			}

			time.Sleep(50 * time.Millisecond)
		}

		// Return last QMP connection error.
		errMonitorCh <- err
	}()

	// Wait for premature QEMU exit or QMP to connect or timeout.
	select {
	case errMonitor := <-errMonitorCh:
		// A non-nil error here means that QMP failed to connect before timing out.
		// The last connection error is returned.
		// A nil error means QMP successfully connected and we can continue.
		if errMonitor != nil {
			return nil, fmt.Errorf("QEMU monitor connect error: %w", errMonitor)
		}

	case errWait := <-errWaitCh:
		// Any sort of premature exit, even a non-error one is problematic here, and should not occur.
		return nil, fmt.Errorf("QEMU premature exit: %w (%v)", errWait, strings.TrimSpace(stderr.String()))
	}

	defer monitor.Disconnect()

	features := make(map[string]any)

	blockDevPath, err := os.CreateTemp("", "")
	if err != nil {
		return nil, err
	}

	defer logger.WarnOnError(func() error { return os.Remove(blockDevPath.Name()) }, "Failed to remove block device file")

	// Check io_uring feature.
	blockDev := map[string]any{
		"node-name": d.blockNodeName("feature-check"),
		"driver":    "file",
		"filename":  blockDevPath.Name(),
		"aio":       "io_uring",
	}

	err = monitor.AddBlockDevice(blockDev, nil, false)
	if err != nil {
		logger.Debug("Failed adding block device during VM feature check", logger.Ctx{"err": err})
	} else {
		features["io_uring"] = struct{}{}
	}

	// Check CPU hotplug feature.
	_, err = monitor.QueryHotpluggableCPUs()
	if err != nil {
		logger.Debug("Failed querying hotpluggable CPUs during VM feature check", logger.Ctx{"err": err})
	} else {
		features["cpu_hotplug"] = struct{}{}
	}

	// Check AMD SEV features (only for x86 architecture)
	if hostArch == osarch.ARCH_64BIT_INTEL_X86 {
		cmdline, err := os.ReadFile("/proc/cmdline")
		if err != nil {
			return nil, err
		}

		parts := strings.Split(string(cmdline), " ")

		// Check if SME is enabled in the kernel command line.  // codespell:ignore sme
		if slices.Contains(parts, "mem_encrypt=on") || util.PathExists("/dev/sev") {
			features["sme"] = struct{}{} // codespell:ignore sme
		}

		// Check which SEV guest types can be created (KVM_CAP_VM_TYPES).
		vmTypes, err := linux.KVMCheckExtension(235)
		if err != nil {
			logger.Debug("Failed querying SEV support during VM feature check", logger.Ctx{"err": err})
		} else if vmTypes&(1<<2) != 0 {
			// Host supports SEV (KVM_X86_SEV_VM), check if QEMU supports it as well.
			capabilities, err := monitor.SEVCapabilities()
			if err != nil {
				logger.Debug("Failed querying SEV capability during VM feature check", logger.Ctx{"err": err})
			} else {
				features["sev"] = capabilities

				// Check for SEV-ES (KVM_X86_SEV_ES_VM).
				if vmTypes&(1<<3) != 0 {
					features["sev-es"] = struct{}{}
				}

				// Check for SEV-SNP (KVM_X86_SNP_VM).
				if vmTypes&(1<<4) != 0 {
					features["sev-snp"] = struct{}{}
				}
			}
		}
	}

	// Check if vhost-net accelerator (for NIC CPU offloading) is available.
	if util.PathExists("/dev/vhost-net") {
		features["vhost_net"] = struct{}{}
	}

	// Check if SPICE is compiled into QEMU.
	err = monitor.QuerySpice()
	if err != nil {
		logger.Debug("Failed querying SPICE during VM feature check", logger.Ctx{"err": err})
	} else {
		features["spice"] = struct{}{}
	}

	// Check if virtio-9p-pci is compiled into QEMU.
	err = monitor.Query9pDevice()
	if err != nil {
		logger.Debug("Failed querying virtio-9p-pci during VM feature check", logger.Ctx{"err": err})
	} else {
		features["plan9"] = struct{}{}
	}

	// Check if virtio-sound-pci is compiled into QEMU.
	err = monitor.QueryVirtioSoundDevice()
	if err != nil {
		logger.Debug("Failed querying virtio-sound-pci during VM feature check", logger.Ctx{"err": err})
	} else {
		features["virtio-sound"] = struct{}{}
	}

	// Check if virtio-vga is compiled into QEMU.
	err = monitor.QueryVirtioVGADevice()
	if err != nil {
		logger.Debug("Failed querying virtio-vga during VM feature check", logger.Ctx{"err": err})
	} else {
		features["virtio-vga"] = struct{}{}
	}

	// Check if running nested.
	cpus, err := resources.GetCPU()
	if err != nil {
		return nil, err
	}

	nested := false
	for _, socket := range cpus.Sockets {
		for _, core := range socket.Cores {
			if slices.Contains(core.Flags, "hypervisor") {
				nested = true
			}
		}
	}

	if nested {
		features["nested"] = struct{}{}
	}

	// Get the host CPU model (x86_64 only for now).
	if hostArch == osarch.ARCH_64BIT_INTEL_X86 {
		model, err := monitor.QueryCPUModel("kvm64")
		if err != nil {
			// Fallback to qemu64 if kvm64 is missing (RHEL).
			model, err = monitor.QueryCPUModel("qemu64")
			if err != nil {
				return nil, err
			}
		}

		cpuFlags := map[string]bool{}
		for k, v := range model.Flags {
			value, ok := v.(bool)
			if !ok {
				continue
			}

			cpuFlags[k] = value
		}

		features["flags"] = cpuFlags
	}

	return features, nil
}

// version returns the QEMU version.
func (d *qemu) version() (*version.DottedVersion, error) {
	info := DriverStatuses()[instancetype.VM].Info
	qemuVer, err := version.NewDottedVersion(info.Version)
	if err != nil {
		return nil, fmt.Errorf("Failed parsing QEMU version: %w", err)
	}

	return qemuVer, nil
}

// Metrics returns the metrics set for the instance.
func (d *qemu) Metrics() (*metrics.MetricSet, error) {
	if !d.IsRunning() {
		qemuAgentWaitClear(d.id)
		return nil, ErrInstanceIsStopped
	}

	if d.agentMetricsEnabled() {
		agentMetrics, err := d.getAgentMetrics()
		if err != nil {
			// Only fall back to host side data when the agent isn't running, mixing sources for the same
			// VM would make the guest counters jump around and read as resets.
			if errors.Is(err, errQemuAgentOffline) || isMonitorGoneError(err) {
				// After a live migration or daemon restart the agent reports again shortly, so skip the VM
				// meanwhile rather than switch to host side counters, which restart from zero in a new QEMU.
				if errors.Is(err, errQemuAgentOffline) && d.agentMetricsPending() {
					return nil, ErrInstanceMetricsPending
				}

				return d.getQemuMetricsOrStopped()
			}

			return nil, fmt.Errorf("Could not get VM metrics from agent: %w", err)
		}

		qemuAgentWaitClear(d.id)

		return agentMetrics, nil
	}

	return d.getQemuMetricsOrStopped()
}

// getQemuMetricsOrStopped reports a QEMU that went away during collection as a stopped instance.
func (d *qemu) getQemuMetricsOrStopped() (*metrics.MetricSet, error) {
	metricSet, err := d.getQemuMetrics()
	if err != nil && isMonitorGoneError(err) {
		return nil, ErrInstanceIsStopped
	}

	return metricSet, err
}

func (d *qemu) getAgentMetrics() (*metrics.MetricSet, error) {
	client, err := d.getAgentClient()
	if err != nil {
		return nil, err
	}

	agentArgs := &incus.ConnectionArgs{
		SkipGetEvents:   true,
		SkipGetServer:   true,
		MaxResponseSize: qemuAgentMaxResponseSize,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	agent, err := incus.ConnectIncusHTTPWithContext(ctx, agentArgs, client)
	if err != nil {
		d.logger.Error("Failed to connect to the agent", logger.Ctx{"project": d.Project().Name, "instance": d.Name(), "err": err})
		return nil, errors.New("Failed to connect to the agent")
	}

	defer agent.Disconnect()

	resp, _, err := agent.RawQuery("GET", "/1.0/metrics", nil, "")
	if err != nil {
		return nil, err
	}

	var m metrics.Metrics

	err = json.Unmarshal(resp.Metadata, &m)
	if err != nil {
		return nil, err
	}

	return d.metricSetFromAPI(&m)
}

func (d *qemu) getNetworkState() (map[string]api.InstanceStateNetwork, error) {
	networks := map[string]api.InstanceStateNetwork{}
	for k, m := range d.ExpandedDevices() {
		if m["type"] != "nic" {
			continue
		}

		dev, err := d.deviceLoad(d, k, m, false)
		if err != nil {
			if errors.Is(err, device.ErrUnsupportedDevType) {
				continue // Skip unsupported device (allows for mixed instance type profiles).
			}

			d.logger.Warn("Failed state validation for device", logger.Ctx{"device": k, "err": err})
			continue
		}

		// Only some NIC types support fallback state mechanisms when there is no agent.
		nic, ok := dev.(device.NICState)
		if !ok {
			continue
		}

		nicState, err := nic.State()
		if err != nil {
			return nil, fmt.Errorf("Failed getting NIC state for %q: %w", k, err)
		}

		if nicState != nil {
			networks[k] = *nicState
		}
	}

	return networks, nil
}

func (d *qemu) agentMetricsEnabled() bool {
	return util.IsTrueOrEmpty(d.expandedConfig["security.agent.metrics"])
}

func (d *qemu) deviceAttachUSB(usbConf deviceConfig.USBDeviceItem) error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	monHook, err := d.addUSBDeviceConfig(usbConf)
	if err != nil {
		return err
	}

	err = monHook(monitor)
	if err != nil {
		return err
	}

	return nil
}

func (d *qemu) deviceDetachUSB(usbDev deviceConfig.USBDeviceItem) error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	deviceID := fmt.Sprintf("%s%s", qemuDeviceIDPrefix, usbDev.DeviceName)

	err = monitor.RemoveDevice(deviceID)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return fmt.Errorf("Failed removing device: %w", err)
	}

	err = monitor.RemoveFDFromFDSet(deviceID)
	if err != nil {
		return fmt.Errorf("Failed removing FD set: %w", err)
	}

	return nil
}

// Block node names may only be up to 31 characters long, so use a hash if longer.
func (d *qemu) blockNodeName(name string) string {
	// Apply the prefix.
	return fmt.Sprintf("%s%s", qemuBlockDevIDPrefix, internalInstance.HashName(name, 25))
}

// Mount tag names may only be up to 31 or 36 characters long, so use a hash if longer.
func (d *qemu) mountTagName(name string, maxLength int) string {
	// Apply the prefix.
	return fmt.Sprintf("%s%s", qemuMountTagPrefix, internalInstance.HashName(name, maxLength))
}

// saveCPUCount records the number of plugged vCPUs in the boot state.
// Slots are always filled from the top and freed from the bottom, so the count alone describes the layout.
func (d *qemu) saveCPUCount(monitor *qmp.Monitor) error {
	bs, err := d.getBootState()
	if err != nil {
		return err
	}

	if bs.CPUTopology == nil || bs.CPUTopology.Explicit || bs.CPUTopology.VCPUs != nil || !d.architectureSupportsCPUHotplug() {
		return nil
	}

	cpus, err := monitor.QueryHotpluggableCPUs()
	if err != nil {
		return err
	}

	count := 0
	freed := false
	for _, cpu := range cpus {
		if cpu.QOMPath == "" {
			freed = true
			continue
		}

		// A plugged slot below a free one is a removal the guest hasn't completed.
		if freed && strings.HasPrefix(cpu.QOMPath, "/machine/peripheral") {
			return errQemuCPURemovalPending
		}

		count++
	}

	// Only a count differing from the topology needs recording.
	if count == bs.CPUTopology.Sockets*bs.CPUTopology.Cores*bs.CPUTopology.Threads {
		count = 0
	}

	if bs.CPUCount == count {
		return nil
	}

	bs.CPUCount = count

	return d.saveBootState(*bs)
}

func (d *qemu) setCPUs(monitor *qmp.Monitor, count int) error {
	if count == 0 {
		return nil
	}

	// Check if the agent is running.
	if monitor == nil {
		var err error

		monitor, err = d.qmpConnect()
		if err != nil {
			return err
		}
	}

	cpus, err := monitor.QueryHotpluggableCPUs()
	if err != nil {
		return fmt.Errorf("Failed to query hotpluggable CPUs: %w", err)
	}

	var availableCPUs []qmp.HotpluggableCPU
	var hotpluggedCPUs []qmp.HotpluggableCPU

	// Count the available and hotplugged CPUs.
	for _, cpu := range cpus {
		// If qom-path is unset, the CPU is available.
		if cpu.QOMPath == "" {
			availableCPUs = append(availableCPUs, cpu)
		} else if strings.HasPrefix(cpu.QOMPath, "/machine/peripheral") {
			hotpluggedCPUs = append(hotpluggedCPUs, cpu)
		}
	}

	// The reserved CPUs includes both the hotplugged CPUs as well as the fixed one.
	totalReservedCPUs := len(hotpluggedCPUs) + 1

	// Nothing to hotplug as the count matches the already reserved CPUs.
	if count == totalReservedCPUs {
		return d.postCPUHotplug(monitor)
	}

	reverter := revert.New()
	defer reverter.Fail()

	// More CPUs requested.
	if count > totalReservedCPUs {
		// Cannot allocate more CPUs than the system provides.
		if count > len(cpus) {
			return fmt.Errorf("Requested CPU count of %d exceeds instance current maximum of %d, restart required", count, len(cpus))
		}

		// This shouldn't trigger, but if it does, don't panic.
		if count-totalReservedCPUs > len(availableCPUs) {
			return errors.New("Unable to allocate more CPUs, not enough hotpluggable CPUs available")
		}

		// Only allocate the difference in CPUs.
		for i := range count - totalReservedCPUs {
			cpu := availableCPUs[i]

			devID := fmt.Sprintf("cpu%d%d%d", cpu.Props.SocketID, cpu.Props.CoreID, cpu.Props.ThreadID)

			qemuDev := map[string]any{
				"id":      devID,
				"driver":  cpu.Type,
				"core-id": cpu.Props.CoreID,
			}

			// No such thing as sockets and threads on s390x.
			if d.architecture != osarch.ARCH_64BIT_S390_BIG_ENDIAN {
				qemuDev["socket-id"] = cpu.Props.SocketID
				qemuDev["thread-id"] = cpu.Props.ThreadID
			}

			err := monitor.AddDevice(qemuDev)
			if err != nil {
				return fmt.Errorf("Failed to add device: %w", err)
			}

			reverter.Add(func() {
				err := monitor.RemoveDevice(devID)
				d.logger.Warn("Failed to remove CPU device", logger.Ctx{"err": err})
			})
		}
	} else {
		if totalReservedCPUs-count > len(hotpluggedCPUs) {
			// This shouldn't trigger, but if it does, don't panic.
			return errors.New("Unable to remove CPUs, not enough hotpluggable CPUs available")
		}

		// Less CPUs requested, remove the most recently added ones (QEMU lists slots in reverse order).
		for i := range totalReservedCPUs - count {
			cpu := hotpluggedCPUs[len(hotpluggedCPUs)-1-i]

			fields := strings.Split(cpu.QOMPath, "/")
			devID := fields[len(fields)-1]

			err := monitor.RemoveDevice(devID)
			if err != nil {
				return fmt.Errorf("Failed to remove CPU: %w", err)
			}

			reverter.Add(func() {
				err := monitor.AddDevice(map[string]any{
					"id":        devID,
					"driver":    cpu.Type,
					"socket-id": cpu.Props.SocketID,
					"core-id":   cpu.Props.CoreID,
					"thread-id": cpu.Props.ThreadID,
				})
				d.logger.Warn("Failed to add CPU device", logger.Ctx{"err": err})
			})
		}

		// The removal is only a request to the guest, so poll until the vCPUs are gone.
		attempts := 0
		for {
			cpus, err = monitor.QueryHotpluggableCPUs()
			if err != nil {
				return err
			}

			remainingCPUs := 1
			for _, cpu := range cpus {
				if strings.HasPrefix(cpu.QOMPath, "/machine/peripheral") {
					remainingCPUs++
				}
			}

			if remainingCPUs <= count {
				break
			}

			// Allow 5 seconds since the guest last released a vCPU.
			if remainingCPUs < totalReservedCPUs {
				totalReservedCPUs = remainingCPUs
				attempts = 0
			}

			if attempts >= 10 {
				// A removal request can't be taken back, so leave the released vCPUs alone.
				reverter.Success()

				return fmt.Errorf("Failed setting CPUs to %d (currently %d) as the guest didn't release them", count, remainingCPUs)
			}

			attempts++
			time.Sleep(500 * time.Millisecond)
		}

		// QEMU doesn't immediately remove the thread from the vCPU list.
		// Wait a second to allow the thread to fully exit and disappear from the vCPU list.
		time.Sleep(time.Second)
	}

	reverter.Success()

	// Run post-hotplug tasks.
	err = d.postCPUHotplug(monitor)
	if err != nil {
		return err
	}

	return nil
}

// resetSupportThreadsAffinity resets the CPU affinity of all non-vCPU QEMU threads,
// releasing them from the confinement applied during startup.
func (d *qemu) resetSupportThreadsAffinity(monitor *qmp.Monitor, pid int) error {
	// Get the vCPU PID list.
	vcpuPIDs, err := monitor.GetCPUs()
	if err != nil {
		return err
	}

	// Use our own affinity as the reset target.
	set := unix.CPUSet{}
	err = unix.SchedGetaffinity(0, &set)
	if err != nil {
		return err
	}

	// Reset every non-vCPU thread.
	entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return err
	}

	for _, entry := range entries {
		tid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}

		if slices.Contains(vcpuPIDs, tid) {
			continue
		}

		err = unix.SchedSetaffinity(tid, &set)
		if err != nil && !errors.Is(err, unix.ESRCH) {
			return err
		}
	}

	return nil
}

// sevEncryptedState returns whether the CPU state of the VM is encrypted (AMD SEV-ES or SEV-SNP).
func (d *qemu) sevEncryptedState() bool {
	if !util.IsTrue(d.expandedConfig["security.sev"]) {
		return false
	}

	return util.IsTrue(d.expandedConfig["security.sev.policy.es"]) || util.IsTrue(d.expandedConfig["security.sev.policy.snp"])
}

func (d *qemu) architectureSupportsCPUHotplug() bool {
	// CPUs can't be added once the CPU state is encrypted.
	if d.sevEncryptedState() {
		return false
	}

	// Check supported features.
	info := DriverStatuses()[instancetype.VM].Info
	_, found := info.Features["cpu_hotplug"]
	return found
}

func (d *qemu) postCPUHotplug(monitor *qmp.Monitor) error {
	// Get the vCPU PID list.
	pids, err := monitor.GetCPUs()
	if err != nil {
		return err
	}

	// Handle NUMA node restrictions.
	numaNodes := d.expandedConfig["limits.cpu.nodes"]
	if numaNodes != "" {
		if numaNodes == "balanced" {
			numaNodes = d.expandedConfig["volatile.cpu.nodes"]
		}

		// Parse the NUMA restriction.
		numaNodeSet, err := resources.ParseNumaNodeSet(numaNodes)
		if err != nil {
			return err
		}

		// Get the CPU topology.
		cpusTopology, err := resources.GetCPU()
		if err != nil {
			return err
		}

		// Get the isolated CPU ids.
		isolatedCpusInt := resources.GetCPUIsolated()

		// Build a map of NUMA node to CPU threads.
		numaNodeToCPU := make(map[int64][]int64)
		for _, cpu := range cpusTopology.Sockets {
			for _, core := range cpu.Cores {
				for _, thread := range core.Threads {
					// Skip any isolated CPU thread.
					if slices.Contains(isolatedCpusInt, thread.ID) {
						continue
					}

					numaNodeToCPU[int64(thread.NUMANode)] = append(numaNodeToCPU[int64(thread.NUMANode)], thread.ID)
				}
			}
		}

		// Figure out the list of CPU threads for the NUMA node(s).
		set := unix.CPUSet{}
		for _, numaNode := range numaNodeSet {
			for _, id := range numaNodeToCPU[numaNode] {
				set.Set(int(id))
			}
		}

		// Apply the restriction.
		for _, pid := range pids {
			// Apply the pin.
			err := unix.SchedSetaffinity(pid, &set)
			if err != nil {
				return err
			}
		}
	}

	// Create a core scheduling group.
	err = d.setCoreSched(pids)
	if err != nil {
		return fmt.Errorf("Failed to allocate new core scheduling domain for vCPU threads: %w", err)
	}

	return nil
}

// qemuConsoleLogMaxSize bounds the console log kept while the VM runs.
const qemuConsoleLogMaxSize = 8 * 1024 * 1024

// ConsoleLog returns the most recent output sent to the instance's console's ring buffer.
func (d *qemu) ConsoleLog() (string, error) {
	// Setup a new operation, retrying if a concurrent retrieval just completed.
	var op *operationlock.InstanceOperation
	for {
		var err error
		op, err = operationlock.CreateWaitGet(d.Project().Name, d.Name(), d.op, operationlock.ActionConsoleRetrieve, []operationlock.Action{operationlock.ActionRestart, operationlock.ActionRestore, operationlock.ActionMigrate}, false, true)
		if err == nil {
			break
		}

		if !errors.Is(err, operationlock.ErrNonReusuableSucceeded) {
			return "", err
		}
	}

	// Only mark the operation as done if only processing the console retrieval.
	if op.Action() == operationlock.ActionConsoleRetrieve {
		defer op.Done(nil)
	}

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return "", err
	}

	// The console isn't a ring buffer while a console session is attached (or being attached), or
	// if the VM was started by an older Incus. Keep whatever was read and fall back to the log file.
	logString, err := monitor.RingbufRead("console")
	if err != nil && !errors.Is(err, qmp.ErrNotARingbuf) {
		return "", err
	}

	// If we got data back, append it to the log file for this instance.
	if logString != "" {
		logFile, err := os.OpenFile(d.ConsoleBufferLogPath(), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			return "", err
		}

		defer logger.WarnOnError(logFile.Close, "Failed to close log file")

		_, err = logFile.WriteString(logString)
		if err != nil {
			return "", err
		}
	}

	// Read and return the end of the log for this instance.
	fullLog, err := d.consoleLogTail()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// If there's no log file yet, such as right at VM creation, return an empty string.
			return "", nil
		}

		return "", err
	}

	return fullLog, nil
}

// consoleLogTail returns the last qemuConsoleLogMaxSize bytes of the console log, trimming the file to them.
func (d *qemu) consoleLogTail() (string, error) {
	logFile, err := os.OpenFile(d.ConsoleBufferLogPath(), os.O_RDWR, 0)
	if err != nil {
		return "", err
	}

	defer logger.WarnOnError(logFile.Close, "Failed to close log file")

	fi, err := logFile.Stat()
	if err != nil {
		return "", err
	}

	offset := max(fi.Size()-qemuConsoleLogMaxSize, 0)
	tail, err := io.ReadAll(io.NewSectionReader(logFile, offset, qemuConsoleLogMaxSize))
	if err != nil {
		return "", err
	}

	// Keep the file itself bounded too, it isn't rotated while the VM runs.
	if offset > 0 {
		err = logFile.Truncate(0)
		if err != nil {
			return "", err
		}

		_, err = logFile.WriteAt(tail, 0)
		if err != nil {
			return "", err
		}
	}

	return string(tail), nil
}

// consoleSwapRBWithSocket swaps the qemu backend for the instance's console to a unix socket.
func (d *qemu) consoleSwapRBWithSocket() error {
	// This will wipe out anything in the existing ring buffer; save any buffered data to log file first.
	_, err := d.ConsoleLog()
	if err != nil {
		return err
	}

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	// Create the unix socket here, which will be passed via file descriptor to qemu.
	d.consoleSocket, err = linux.ListenUnix(d.consolePath())
	if err != nil {
		return err
	}

	d.consoleSocketFile, err = d.consoleSocket.File()
	if err != nil {
		_ = d.consoleSocket.Close()
		_ = os.Remove(d.consolePath())
		return err
	}

	return monitor.ChardevChange("console", qmp.ChardevChangeInfo{Type: "socket", FDName: "consoleSocket", File: d.consoleSocketFile})
}

// consoleSwapSocketWithRB swaps the qemu backend for the instance's console to a ring buffer.
func (d *qemu) consoleSwapSocketWithRB() error {
	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	defer func() {
		// Clean up the old socket.
		_ = d.consoleSocketFile.Close()
		_ = d.consoleSocket.Close()
		_ = os.Remove(d.consolePath())
	}()

	return monitor.ChardevChange("console", qmp.ChardevChangeInfo{Type: "ringbuf"})
}

// ConsoleScreenshot returns a screenshot of the current VGA console in PNG format.
func (d *qemu) ConsoleScreenshot(screenshotFile *os.File) error {
	if !d.IsRunning() {
		return errors.New("Instance is not running")
	}

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	err = screenshotFile.Chown(int(d.state.OS.UnprivUID), -1)
	if err != nil {
		return fmt.Errorf("Failed to chown screenshot path: %w", err)
	}

	// Take the screenshot.
	err = monitor.Screendump(screenshotFile.Name())
	if err != nil {
		return fmt.Errorf("Failed taking screenshot: %w", err)
	}

	return nil
}

// ReloadDevice triggers an empty Update call to the underlying device.
func (d *qemu) ReloadDevice(devName string) error {
	dev, err := d.deviceLoad(d, devName, d.expandedDevices[devName], false)
	if err != nil {
		return err
	}

	return dev.Update(d.expandedDevices, true)
}

// DumpGuestMemory dumps the guest memory to a file in the specified format.
func (d *qemu) DumpGuestMemory(w *os.File, format string) error {
	if !d.IsRunning() {
		return errors.New("Instance is not running")
	}

	// Check if the agent is running.
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	defer monitor.Disconnect()

	// Dump the guest memory.
	err = monitor.SendFile("memory-dump", w)
	if err != nil {
		return err
	}

	err = monitor.DumpGuestMemory("memory-dump", format)
	if err != nil {
		return err
	}

	// Close the writer.
	err = w.Close()
	if err != nil {
		return err
	}

	return nil
}

// CanLiveMigrate returns whether the VM is live-migratable.
func (d *qemu) CanLiveMigrate() bool {
	// Refuse migration if not enabled.
	if !util.IsTrue(d.expandedConfig["migration.stateful"]) {
		return false
	}

	// Additional checks when the VM is running.
	if d.IsRunning() {
		// Check if it may have been enabled through a later profile (and so still not supported).
		bs, err := d.getBootState()
		if err != nil {
			return false
		}

		// Ideally we'd just check for Version > 0 but that would prevent
		// all migrations from older Incus versions that predate the introduction
		// of the boot state recording. So instead rely on the machine type
		// recording which is going to be present on those older versions too.
		if bs.MachineType == "" {
			return false
		}
	}

	return true
}

// IsLiveMigration returns whether the instance is starting as the target of a live migration.
func (d *qemu) IsLiveMigration() bool {
	return d.migrationReceiveStateful != nil
}

// GuestOS returns the guest OS. In this driver, we consider anything unknown to be Linux.
func (d *qemu) GuestOS() osinfo.OSType {
	osType, _ := osinfo.DetermineOS(strings.ToLower(d.expandedConfig["image.os"]))

	return osType
}

// attachQcow2Overlay adds the qcow2 image at devPath as the next overlay node of a disk, without a backing node.
// Returns the current top node of the disk, the overlay node and a hook removing the overlay again.
func (d *qemu) attachQcow2Overlay(monitor *qmp.Monitor, devPath string, devNode string) (string, string, revert.Hook, error) {
	reverter := revert.New()
	defer reverter.Fail()

	// Select all block devices related to a qcow2 backing chain.
	blockDevs, err := d.fetchBlockDeviceChain(monitor, devNode)
	if err != nil {
		return "", "", nil, err
	}

	// Fetch the current maximum overlay index.
	overlayNodeIndex := currentQcow2OverlayIndex(blockDevs, devNode)
	nextOverlayName := qcow2OverlayName(devNode, overlayNodeIndex+1)

	currentRootNode := blockDevs[len(blockDevs)-1]

	// Open the overlay with the same caching as the layer it goes on top of.
	protocol, err := monitor.GetBlockNodeProtocol(currentRootNode)
	if err != nil {
		return "", "", nil, err
	}

	aioMode := "threads"
	if protocol.Direct {
		aioMode = "native"
	}

	f, err := os.OpenFile(devPath, driveOpenFlags(false, protocol.Direct), 0)
	if err != nil {
		return "", "", nil, fmt.Errorf("Failed opening file descriptor for disk device %s: %w", devPath, err)
	}

	defer logger.WarnOnError(f.Close, "Failed to close file")

	info, err := monitor.SendFileWithFDSet(nextOverlayName, f, false)
	if err != nil {
		return "", "", nil, fmt.Errorf("Failed sending file descriptor of %q for disk device: %w", f.Name(), err)
	}

	reverter.Add(func() { _ = monitor.RemoveFDFromFDSet(nextOverlayName) })

	l2CacheSize, err := d.qcow2L2CacheSizeFromFile(devPath)
	if err != nil {
		return "", "", nil, err
	}

	blockDev := map[string]any{
		"driver":           "qcow2",
		"discard":          "unmap", // Forward as an unmap request. This is the same as `discard=on` in the qemu config file.
		"discard-no-unref": true,    // Keep discarded clusters allocated so that fragmentation can't grow the image.
		"node-name":        nextOverlayName,
		"read-only":        false,
		"backing":          nil, // The current top node becomes the backing node when the overlay goes on top.
		"file": map[string]any{
			"driver":   "host_device",
			"filename": fmt.Sprintf("/dev/fdset/%d", info.ID),
			"aio":      aioMode,
			"cache": map[string]any{
				"direct":   protocol.Direct,
				"no-flush": protocol.NoFlush,
			},
		},
	}

	if l2CacheSize > 0 {
		blockDev["l2-cache-size"] = l2CacheSize
	}

	// Add overlay block dev.
	err = monitor.AddBlockDevice(blockDev, nil, false)
	if err != nil {
		return "", "", nil, fmt.Errorf("Fail to add block device: %w", err)
	}

	reverter.Add(func() { _ = monitor.RemoveBlockDevice(nextOverlayName) })

	cleanup := reverter.Clone().Fail
	reverter.Success()

	return currentRootNode, nextOverlayName, cleanup, nil
}

// CreateQcow2Snapshot creates a qcow2 snapshot for a running instance.
func (d *qemu) CreateQcow2Snapshot(devPath string, devName string, snapshotName string, backingFilename string, stateful bool) error {
	reverter := revert.New()
	defer reverter.Fail()

	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	devName = d.blockNodeName(linux.PathNameEncode(devName))

	currentRootNode, nextOverlayName, cleanup, err := d.attachQcow2Overlay(monitor, devPath, devName)
	if err != nil {
		return err
	}

	reverter.Add(cleanup)

	// A saved state leaves the disk inactive with its dirty bitmaps out of reach.
	var activateErr error
	if stateful {
		activateErr = monitor.BlockdevSetActive(currentRootNode, true)
		if activateErr != nil && !errors.Is(activateErr, qmp.ErrCommandNotFound) {
			d.logger.Warn("Failed activating the disk, its dirty bitmaps stay on the snapshot", logger.Ctx{"device": devName, "err": activateErr})
		}
	}

	// Take a snapshot of the root disk and redirect writes to the snapshot disk.
	actions, err := d.qcow2SnapshotActions(monitor, currentRootNode, nextOverlayName)
	if err != nil {
		return err
	}

	// QEMU versions that can't activate a disk only get at its bitmaps once the VM resumes.
	// Start tracking on the overlay now, the earlier content gets merged in on resume.
	if errors.Is(activateErr, qmp.ErrCommandNotFound) {
		info, err := storageDrivers.Qcow2Info(backingFilename)
		if err != nil {
			return err
		}

		for _, bitmap := range info.FormatSpecific.Data.Bitmaps {
			isBitmap := func(action qmp.TransactionAction) bool { return action.Data["name"] == bitmap.Name }
			if slices.Contains(bitmap.Flags, "in-use") || slices.ContainsFunc(actions, isBitmap) {
				continue
			}

			actions = append(actions, qmp.TransactionAction{
				Type: "block-dirty-bitmap-add",
				Data: map[string]any{
					"node":        nextOverlayName,
					"name":        bitmap.Name,
					"granularity": bitmap.Granularity,
					"persistent":  true,
					"disabled":    !slices.Contains(bitmap.Flags, "auto"),
				},
			})
		}
	}

	err = monitor.RunTransaction(actions)
	if err != nil {
		return fmt.Errorf("Failed taking storage snapshot: %w", err)
	}

	reverter.Add(func() {
		_ = d.unlockPersistentBitmaps(monitor, currentRootNode, nil)
		_ = monitor.BlockCommit(nextOverlayName, "", currentRootNode, "", false)
	})

	// Update metadata of the backing file.
	// The overlay of a stateful snapshot already has it, as changing it on a paused VM can crash QEMU.
	if !stateful {
		err = monitor.ChangeBackingFile(nextOverlayName, nextOverlayName, backingFilename)
		if err != nil {
			return fmt.Errorf("Failed changing backing file: %w", err)
		}
	}

	reverter.Success()
	return nil
}

// mergeQcow2SnapshotBitmaps completes the dirty bitmaps of the disks with those of the layer below.
// This is needed once a VM resumes from a stateful snapshot, merging again is harmless.
func (d *qemu) mergeQcow2SnapshotBitmaps(monitor *qmp.Monitor) {
	blockdevNames, err := monitor.QueryNamedBlockNodes()
	if err != nil {
		d.logger.Warn("Failed fetching block nodes names", logger.Ctx{"err": err})
		return
	}

	for _, dev := range d.expandedDevices.Sorted() {
		if dev.Config["type"] != "disk" {
			continue
		}

		blockDevs := filterAndSortQcow2Blockdevs(blockdevNames, d.blockNodeName(linux.PathNameEncode(dev.Name)))
		if len(blockDevs) < 2 {
			continue
		}

		top := blockDevs[len(blockDevs)-1]
		below := blockDevs[len(blockDevs)-2]

		topBitmaps, err := monitor.BlockNodeDirtyBitmaps(top)
		if err != nil {
			d.logger.Warn("Failed fetching dirty bitmaps", logger.Ctx{"device": dev.Name, "err": err})
			continue
		}

		belowBitmaps, err := monitor.BlockNodeDirtyBitmaps(below)
		if err != nil {
			d.logger.Warn("Failed fetching dirty bitmaps", logger.Ctx{"device": dev.Name, "err": err})
			continue
		}

		for _, bitmap := range topBitmaps {
			isBitmap := func(entry qmp.BlockDirtyInfo) bool { return entry.Name == bitmap.Name && !entry.Inconsistent }
			if !slices.ContainsFunc(belowBitmaps, isBitmap) {
				continue
			}

			err = monitor.RunTransaction([]qmp.TransactionAction{{
				Type: "block-dirty-bitmap-merge",
				Data: map[string]any{
					"node":    top,
					"target":  bitmap.Name,
					"bitmaps": []map[string]string{{"node": below, "name": bitmap.Name}},
				},
			}})
			if err == nil {
				continue
			}

			// An incomplete bitmap is worse than none.
			d.logger.Warn("Failed merging dirty bitmap, removing it", logger.Ctx{"device": dev.Name, "bitmap": bitmap.Name, "err": err})

			err = monitor.RemoveDirtyBitmap(top, bitmap.Name)
			if err != nil {
				d.logger.Error("Failed removing incomplete dirty bitmap", logger.Ctx{"device": dev.Name, "bitmap": bitmap.Name, "err": err})
			}
		}
	}
}

// qcow2SnapshotActions returns the actions putting an overlay on top of a disk.
// The dirty bitmaps are carried over to the overlay as that's where writes are tracked from then on.
func (d *qemu) qcow2SnapshotActions(monitor *qmp.Monitor, node string, overlay string) ([]qmp.TransactionAction, error) {
	actions := []qmp.TransactionAction{{
		Type: "blockdev-snapshot",
		Data: map[string]any{"node": node, "overlay": overlay},
	}}

	bitmaps, err := monitor.BlockNodeDirtyBitmaps(node)
	if err != nil {
		return nil, err
	}

	for _, bitmap := range bitmaps {
		if bitmap.Busy || bitmap.Inconsistent {
			continue
		}

		actions = append(actions, qmp.TransactionAction{
			Type: "block-dirty-bitmap-add",
			Data: map[string]any{
				"node":        overlay,
				"name":        bitmap.Name,
				"granularity": bitmap.Granularity,
				"persistent":  bitmap.Persistent,
				"disabled":    !bitmap.Recording,
			},
		}, qmp.TransactionAction{
			Type: "block-dirty-bitmap-merge",
			Data: map[string]any{
				"node":    overlay,
				"target":  bitmap.Name,
				"bitmaps": []map[string]string{{"node": node, "name": bitmap.Name}},
			},
		})
	}

	return actions, nil
}

// PrepareQcow2Snapshot attaches the qcow2 image at devPath, which must already record its backing file,
// for SwitchQcow2Snapshots to put on top of the disk.
func (d *qemu) PrepareQcow2Snapshot(devPath string, devName string) (instance.Qcow2SnapshotSwitch, revert.Hook, error) {
	monitor, err := d.qmpConnect()
	if err != nil {
		return instance.Qcow2SnapshotSwitch{}, nil, err
	}

	currentRootNode, nextOverlayName, cleanup, err := d.attachQcow2Overlay(monitor, devPath, d.blockNodeName(linux.PathNameEncode(devName)))
	if err != nil {
		return instance.Qcow2SnapshotSwitch{}, nil, err
	}

	return instance.Qcow2SnapshotSwitch{Node: currentRootNode, Overlay: nextOverlayName}, cleanup, nil
}

// SwitchQcow2Snapshots puts prepared overlays on top of their disks in a single transaction,
// so all disks get snapshotted at the same point in time without pausing the instance.
func (d *qemu) SwitchQcow2Snapshots(switches []instance.Qcow2SnapshotSwitch) error {
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	actions := make([]qmp.TransactionAction, 0, len(switches))
	for _, sw := range switches {
		swActions, err := d.qcow2SnapshotActions(monitor, sw.Node, sw.Overlay)
		if err != nil {
			return err
		}

		actions = append(actions, swActions...)
	}

	err = monitor.RunTransaction(actions)
	if err != nil {
		return fmt.Errorf("Failed taking storage snapshots: %w", err)
	}

	return nil
}

// fetchBlockDeviceChain returns the ordered list of block device names
// required to load a volume, including any dependent layers.
func (d *qemu) fetchBlockDeviceChain(m *qmp.Monitor, blockDevName string) ([]string, error) {
	// Fetch information about block devices.
	blockdevNames, err := m.QueryNamedBlockNodes()
	if err != nil {
		return nil, fmt.Errorf("Failed fetching block nodes names: %w", err)
	}

	return filterAndSortQcow2Blockdevs(blockdevNames, blockDevName), nil
}

// DeleteQcow2Snapshot deletes a qcow2 snapshot for a running instance.
func (d *qemu) DeleteQcow2Snapshot(devName string, snapshotIndex int, backingFilename string) error {
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	devName = d.blockNodeName(linux.PathNameEncode(devName))

	// Select all block devices related to a qcow2 backing chain.
	blockDevs, err := d.fetchBlockDeviceChain(monitor, devName)
	if err != nil {
		return err
	}

	d.logger.Debug("QCOW2 blockdev chain:", logger.Ctx{"blockdev": blockDevs, "snapshotIndex": snapshotIndex, "devName": devName})

	if snapshotIndex < 0 || (snapshotIndex+1) >= len(blockDevs) {
		return fmt.Errorf("Incorrect snapshot index: %d", snapshotIndex)
	}

	rootDevName := blockDevs[len(blockDevs)-1]
	snapChildDevName := blockDevs[snapshotIndex+1]
	snapDevName := blockDevs[snapshotIndex]

	// A snapshot created since the caller listed them adds a layer it gave no path for.
	if snapChildDevName != rootDevName && backingFilename == "" {
		return errors.New("Snapshot not deleted as the running disk has more layers than the instance has snapshots")
	}

	// Let the commit write to a base holding persistent bitmaps.
	err = d.unlockPersistentBitmaps(monitor, snapDevName, blockDevs)
	if err != nil {
		return err
	}

	err = monitor.BlockCommit(rootDevName, snapChildDevName, snapDevName, backingFilename, false)
	if err != nil {
		return err
	}

	// An intermediate commit base stays a snapshot layer, but QEMU keeps its metadata in memory until it's reopened.
	if snapChildDevName != rootDevName {
		protocol, err := monitor.GetBlockNodeProtocol(snapDevName)
		if err != nil {
			return err
		}

		var backing any
		if snapshotIndex > 0 {
			backing = blockDevs[snapshotIndex-1]
		}

		file, err := monitor.GetBlockNodeFile(snapDevName)
		if err != nil {
			return err
		}

		l2CacheSize, err := d.qcow2L2CacheSize(file.VirtualSize, file.ClusterSize, file.ExtendedL2)
		if err != nil {
			return err
		}

		// Options left out are reset, so repeat the ones the node was added with.
		options := map[string]any{
			"driver":           "qcow2",
			"node-name":        snapDevName,
			"read-only":        false,
			"discard":          "unmap",
			"discard-no-unref": true,
			"file":             protocol.NodeName,
			"backing":          backing,
		}

		if l2CacheSize > 0 {
			options["l2-cache-size"] = l2CacheSize
		}

		err = monitor.BlockDevReopen([]map[string]any{options})
		if err != nil {
			return fmt.Errorf("Failed flushing commit base: %w", err)
		}
	}

	err = monitor.RemoveBlockDevice(snapChildDevName)
	if err != nil {
		d.logger.Error("Remove block device error", logger.Ctx{"err": err})
		return err
	}

	err = monitor.RemoveFDFromFDSet(snapChildDevName)
	if err != nil {
		d.logger.Error("Remove fd from fd set", logger.Ctx{"err": err})
		return err
	}

	return nil
}

// RenameQcow2Snapshot points the child of a renamed qcow2 snapshot of a running instance at its new path.
func (d *qemu) RenameQcow2Snapshot(devName string, snapshotIndex int, backingFilename string) error {
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	devName = d.blockNodeName(linux.PathNameEncode(devName))

	blockDevs, err := d.fetchBlockDeviceChain(monitor, devName)
	if err != nil {
		return err
	}

	if snapshotIndex < 0 || (snapshotIndex+1) >= len(blockDevs) {
		return fmt.Errorf("Incorrect snapshot index: %d", snapshotIndex)
	}

	err = monitor.ChangeBackingFile(blockDevs[len(blockDevs)-1], blockDevs[snapshotIndex+1], backingFilename)
	if err != nil {
		return fmt.Errorf("Failed changing backing file: %w", err)
	}

	return nil
}

// ExportQcow2Block exports a qcow2 block device by exposing it through a QEMU NBD server.
func (d *qemu) ExportQcow2Block(diskName string, blockIndex int) (func(), string, error) {
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, "", err
	}

	socketPath := d.migrateSockPath()

	// Cleanup any leftover sockets.
	err = os.Remove(socketPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, "", fmt.Errorf("Failed to remove stale migration socket %q: %w", socketPath, err)
	}

	// Reference the socket through a short /proc path to handle run paths that
	// exceed the unix socket path limit. The directory is kept open until cleanup
	// so qemu-nbd can connect through the same reference.
	runDir, err := os.OpenFile(d.RunPath(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", err
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() { _ = runDir.Close() })

	shortSocketPath := fmt.Sprintf("/proc/%d/fd/%d/%s", os.Getpid(), runDir.Fd(), filepath.Base(socketPath))

	addr, err := net.ResolveUnixAddr("unix", shortSocketPath)
	if err != nil {
		return nil, "", err
	}

	migrationSock, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, "", fmt.Errorf("Error connecting to migration socket %q: %w", socketPath, err)
	}

	migrationFile, err := migrationSock.File()
	if err != nil {
		return nil, "", fmt.Errorf("Error opening migration socket %q: %w", socketPath, err)
	}

	err = monitor.SendFile(socketPath, migrationFile)
	if err != nil {
		return nil, "", fmt.Errorf("Failed to send migration file descriptor: %w", err)
	}

	err = monitor.NBDUnixServerStart(socketPath)
	if err != nil {
		return nil, "", fmt.Errorf("Failed starting NBD server: %w", err)
	}

	escapedDeviceName := linux.PathNameEncode(diskName)
	nodeName := d.blockNodeName(escapedDeviceName)

	// Selects all block devices related to this instance (backing, root disk, overlays).
	blockDevs, err := d.fetchBlockDeviceChain(monitor, nodeName)
	if err != nil {
		return nil, "", err
	}

	d.logger.Debug("Instance block devices:", logger.Ctx{"blockdev": blockDevs, "blockIndex": blockIndex})

	if blockIndex < 0 || blockIndex >= len(blockDevs) {
		return nil, "", fmt.Errorf("Incorrect block device index: %d", blockIndex)
	}

	exportBlockName := blockDevs[blockIndex]

	exportDiskPath := fmt.Sprintf("nbd+unix:///%s?socket=%s", exportBlockName, shortSocketPath)

	err = monitor.NBDBlockExportAdd(exportBlockName, exportBlockName, false, "", nil)
	if err != nil {
		return nil, "", fmt.Errorf("Failed adding disk to NBD server: %w", err)
	}

	reverter.Success()

	return func() {
		_ = monitor.NBDServerStop()
		_ = migrationSock.Close()
		_ = runDir.Close()
	}, exportDiskPath, nil
}

// qcow2L2CacheSize returns the qcow2 L2 cache size keeping a qcow2 file fully mapped, capped to a share of the memory limit.
func qcow2L2CacheSize(virtualSize int64, clusterSize int64, extendedL2 bool, memoryLimit int64) int64 {
	if virtualSize <= 0 || clusterSize <= 0 {
		return 0
	}

	// Each cluster takes an 8 byte L2 entry, 16 bytes with extended L2 entries.
	entrySize := int64(8)
	if extendedL2 {
		entrySize = 16
	}

	// The cache is made of whole L2 tables, each one cluster in size.
	needed := roundUpToBlockSize(((virtualSize+clusterSize-1)/clusterSize)*entrySize, clusterSize)

	// Never go below QEMU's own 32MiB default, otherwise allow up to 1/32 of the memory limit per file.
	limit := max(int64(32*1024*1024), memoryLimit/32)

	return min(needed, limit)
}

// qcow2L2CacheSize returns the L2 cache size to open a qcow2 file of this instance with.
func (d *qemu) qcow2L2CacheSize(virtualSize int64, clusterSize int64, extendedL2 bool) (int64, error) {
	memoryLimitStr := qemudefault.MemSize
	if d.expandedConfig["limits.memory"] != "" {
		memoryLimitStr = d.expandedConfig["limits.memory"]
	}

	memoryLimit, err := ParseMemoryStr(memoryLimitStr)
	if err != nil {
		return 0, fmt.Errorf("Failed parsing memory limit: %w", err)
	}

	return qcow2L2CacheSize(virtualSize, clusterSize, extendedL2, memoryLimit), nil
}

// qcow2L2CacheSizeFromFile returns the L2 cache size to open the qcow2 file at the given path with.
func (d *qemu) qcow2L2CacheSizeFromFile(path string) (int64, error) {
	imgInfo, err := storageDrivers.Qcow2Info(path)
	if err != nil {
		return 0, fmt.Errorf("Failed getting qcow2 info for %q: %w", path, err)
	}

	return d.qcow2L2CacheSize(int64(imgInfo.VirtualSize), int64(imgInfo.ClusterSize), imgInfo.FormatSpecific.Data.ExtendedL2)
}

func (d *qemu) qcow2BlockDev(m *qmp.Monitor, nodeName string, aioMode string, directCache bool, noFlushCache bool, permissions int, readonly bool, backingPaths []string, iter int) (string, error) {
	devName := backingPaths[0]
	backingNodeName := qcow2BackingName(nodeName, iter)

	f, err := os.OpenFile(devName, permissions, 0)
	if err != nil {
		return "", fmt.Errorf("Failed opening file descriptor for disk device %q: %w", devName, err)
	}

	defer logger.WarnOnError(f.Close, "Failed to close file")

	info, err := m.SendFileWithFDSet(backingNodeName, f, readonly)
	if err != nil {
		return "", fmt.Errorf("Failed sending file descriptor of %q for disk device %q: %w", f.Name(), devName, err)
	}

	l2CacheSize, err := d.qcow2L2CacheSizeFromFile(devName)
	if err != nil {
		return "", err
	}

	blockDev := map[string]any{
		"driver":           "qcow2",
		"discard":          "unmap", // Forward as an unmap request. This is the same as `discard=on` in the qemu config file.
		"discard-no-unref": true,    // Keep discarded clusters allocated so that fragmentation can't grow the image.
		"node-name":        backingNodeName,
		"read-only":        false,
		"file": map[string]any{
			"driver":   "host_device",
			"filename": fmt.Sprintf("/dev/fdset/%d", info.ID),
			"aio":      aioMode,
			"cache": map[string]any{
				"direct":   directCache,
				"no-flush": noFlushCache,
			},
		},
	}

	if l2CacheSize > 0 {
		blockDev["l2-cache-size"] = l2CacheSize
	}

	// If there are any children, load block information about them.
	if len(backingPaths) > 1 {
		parentNodeName, err := d.qcow2BlockDev(m, nodeName, aioMode, directCache, noFlushCache, permissions, readonly, backingPaths[1:], iter+1)
		if err != nil {
			return "", err
		}

		blockDev["backing"] = parentNodeName
	}

	err = m.AddBlockDevice(blockDev, nil, false)
	if err != nil {
		return "", err
	}

	return backingNodeName, nil
}

// currentQcow2OverlayIndex returns the current maximum overlay index.
func currentQcow2OverlayIndex(names []string, rootDevName string) int {
	maxIndex := -1

	for _, name := range names {
		info, ok := classifyQcow2Blockdev(name, rootDevName)
		if ok && info.kind == overlayBlockdevKind && info.index > maxIndex {
			maxIndex = info.index
		}
	}

	return maxIndex
}

func (d *qemu) needsFullRestart() bool {
	// Check if we have a pending change.
	if d.localConfig["volatile.vm.needs_reset"] != "" {
		return true
	}

	// Check if the QEMU binary has changed.
	pid, _ := d.pid()
	if pid <= 0 {
		return true
	}

	exePath, _, err := d.QemuArchConfig()
	if err != nil {
		return true
	}

	var curExe unix.Stat_t
	err = unix.Stat(fmt.Sprintf("/proc/%d/exe", pid), &curExe)
	if err != nil {
		return true
	}

	var nextExe unix.Stat_t
	err = unix.Stat(exePath, &nextExe)
	if err != nil {
		return true
	}

	if curExe.Size != nextExe.Size || curExe.Ino != nextExe.Ino || curExe.Dev != nextExe.Dev {
		return true
	}

	// Full restart isn't required.
	return false
}

// ConnectNBD exports a disk over NBD. Not supported by containers.
func (d *qemu) ConnectNBD(diskName string, volSize int64, writable bool) (net.Conn, func(), error) {
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, nil, err
	}

	// Check for existing NBD block exports to detect if another operation is in progress.
	blocks, err := monitor.QueryNBDBlockExports()
	if err == nil && len(blocks) > 0 {
		return nil, nil, fmt.Errorf("Another NBD operation is already in progress for: %s", blocks[0].NodeName)
	}

	nbdConn, err := monitor.NBDServerStart(d.nbdPath(), 1)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed starting NBD server: %w", err)
	}

	d.logger.Debug("User requested NBD server started")

	reverter := revert.New()
	defer reverter.Fail()

	overlayNode := ""

	// Also runs when the overlay runs out of room.
	disconnect := sync.OnceFunc(func() {
		d.logger.Debug("User requested NBD server stopped")
		_ = nbdConn.Close()
		_ = monitor.NBDServerStop()

		if overlayNode != "" {
			err := d.removeEphemeralOverlay(monitor, overlayNode)
			if err != nil {
				d.logger.Error("Failed removing temporary snapshot overlay", logger.Ctx{"overlay": overlayNode, "err": err})
			}
		}
	})

	reverter.Add(disconnect)

	bitmaps, err := d.GetBitmaps(diskName)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed fetching bitmaps for %q: %w", diskName, err)
	}

	bitmapNames := []string{}
	for _, b := range bitmaps {
		if b.Inconsistent {
			continue
		}

		bitmapNames = append(bitmapNames, b.Name)
	}

	escapedDeviceName := linux.PathNameEncode(diskName)
	nodeName := d.blockNodeName(escapedDeviceName)

	blockDevs, err := d.fetchBlockDeviceChain(monitor, nodeName)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed fetching disk chain: %w", err)
	}

	blockExport := blockDevs[len(blockDevs)-1]
	exportNode := blockExport

	if !writable {
		// Expose a frozen view of the disk through a copy-before-write overlay
		// (see ConnectNBDAllDisks).
		snapshotDir, err := d.ephemeralSnapshotDir()
		if err != nil {
			return nil, nil, err
		}

		snapNode, baseNode, removeOverlay, err := d.prepareEphemeralSnapshot(monitor, blockExport, volSize, true, snapshotDir, disconnect)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed creating temporary snapshot: %w", err)
		}

		err = monitor.BlockDevBackupTransaction([]qmp.BlockDevBackupTarget{{Device: baseNode, Target: snapNode, Sync: "none", JobID: snapNode}})
		if err != nil {
			removeOverlay()
			return nil, nil, fmt.Errorf("Failed creating temporary snapshot: %w", err)
		}

		overlayNode = snapNode
		exportNode = snapNode
	}

	err = monitor.NBDBlockExportAdd(exportNode, "", writable, blockExport, bitmapNames)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed adding disk to NBD server: %w", err)
	}

	cleanup := reverter.Clone().Fail
	reverter.Success()
	return nbdConn, cleanup, nil
}

// nbdSessionMaxConnections bounds an NBD session (QEMU buffers up to 512MiB of reads per connection).
const nbdSessionMaxConnections = 16

// nbdSession tracks a running NBD session and its active connections.
type nbdSession struct {
	connections int
	stop        func()
}

// nbdSessions tracks the active NBD sessions by instance ID.
var (
	nbdSessionsMu sync.Mutex
	nbdSessions   = map[int]*nbdSession{}
)

// releaseNBDSession drops one connection from the instance's NBD session, stopping the session
// when no connections are left.
func (d *qemu) releaseNBDSession() {
	nbdSessionsMu.Lock()

	session := nbdSessions[d.id]
	if session == nil {
		nbdSessionsMu.Unlock()
		return
	}

	session.connections--
	if session.connections > 0 {
		nbdSessionsMu.Unlock()
		return
	}

	delete(nbdSessions, d.id)
	nbdSessionsMu.Unlock()

	// Stop without the shared lock as QEMU can be slow to respond.
	session.stop()
}

// stopNBDSession stops the instance's NBD session whatever connections it has left.
func (d *qemu) stopNBDSession() {
	nbdSessionsMu.Lock()
	defer nbdSessionsMu.Unlock()

	session := nbdSessions[d.id]
	if session == nil {
		return
	}

	delete(nbdSessions, d.id)
	session.stop()
}

// ConnectNBDAllDisks exports all of the instance's block disks read-only over a single NBD server.
// When reuse is true, an additional connection to an already running NBD server is returned instead.
// The NBD server is stopped once all of its connections are closed.
func (d *qemu) ConnectNBDAllDisks(reuse bool) (net.Conn, func(), error) {
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, nil, err
	}

	// Connect to an already running NBD server when requested.
	if reuse {
		nbdSessionsMu.Lock()

		session := nbdSessions[d.id]
		if session == nil {
			nbdSessionsMu.Unlock()
			return nil, nil, api.StatusErrorf(http.StatusBadRequest, "No NBD session is currently active")
		}

		if session.connections >= nbdSessionMaxConnections {
			nbdSessionsMu.Unlock()
			return nil, nil, api.StatusErrorf(http.StatusConflict, "Too many connections to the NBD session")
		}

		conn, err := linux.DialUnix(d.nbdPath())
		if err != nil {
			nbdSessionsMu.Unlock()
			return nil, nil, fmt.Errorf("Failed connecting to NBD server: %w", err)
		}

		session.connections++
		nbdSessionsMu.Unlock()

		cleanup := func() {
			_ = conn.Close()
			d.releaseNBDSession()
		}

		return conn, cleanup, nil
	}

	// Check for existing NBD block exports to detect if another operation is in progress.
	blocks, err := monitor.QueryNBDBlockExports()
	if err == nil && len(blocks) > 0 {
		return nil, nil, fmt.Errorf("Another NBD operation is already in progress for: %s", blocks[0].NodeName)
	}

	// Determine the set of block-backed disks that can be exported.
	namedNodes, err := monitor.QueryNamedBlockNodes()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed fetching block nodes names: %w", err)
	}

	nodeSet := make(map[string]struct{}, len(namedNodes))
	for _, n := range namedNodes {
		nodeSet[n] = struct{}{}
	}

	// Only export the root and dependent disks, independent volumes have their own endpoint.
	rootDiskName, _, err := internalInstance.GetRootDiskDevice(d.ExpandedDevices().CloneNative())
	if err != nil {
		return nil, nil, fmt.Errorf("Failed getting instance root disk: %w", err)
	}

	candidates := []string{rootDiskName}
	err = d.ForEachDependentDiskType(func(dev deviceConfig.DeviceNamed) error {
		candidates = append(candidates, dev.Name)

		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	deviceNames := []string{}
	for _, devName := range candidates {
		// Only block-backed disks have a matching QEMU block node, this filters out filesystem
		// shares (e.g. virtiofs) which can't be exported over NBD.
		nodeName := d.blockNodeName(linux.PathNameEncode(devName))
		_, ok := nodeSet[nodeName]
		if !ok {
			continue
		}

		deviceNames = append(deviceNames, devName)
	}

	if len(deviceNames) == 0 {
		return nil, nil, errors.New("Instance has no exportable disks")
	}

	// Export the disks in a stable order.
	sort.Strings(deviceNames)

	// A live migration uses the same overlay and job names, those aren't leftovers.
	op := operationlock.Get(d.Project().Name, d.Name())
	if op != nil && op.ActionMatch(operationlock.ActionMigrate) {
		return nil, nil, api.StatusErrorf(http.StatusConflict, "The instance is being migrated")
	}

	// Recover any overlay left behind by a previously failed teardown so the
	// disks can be snapshotted and exported again.
	for _, devName := range deviceNames {
		nodeName := d.blockNodeName(linux.PathNameEncode(devName))

		// Also look for the name used before the dash separated scheme.
		for _, overlayNode := range []string{ephemeralSnapshotName(nodeName), nodeName + "_snap"} {
			_, ok := nodeSet[overlayNode]
			if !ok {
				continue
			}

			err = d.removeEphemeralOverlay(monitor, overlayNode)
			if err != nil {
				return nil, nil, fmt.Errorf("Failed recovering disk %q from an earlier failed teardown: %w", devName, err)
			}

			break
		}
	}

	// Have QEMU enforce the connection limit too.
	nbdConn, err := monitor.NBDServerStart(d.nbdPath(), nbdSessionMaxConnections)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed starting NBD server: %w", err)
	}

	d.logger.Debug("User requested NBD server started")

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() {
		d.logger.Debug("User requested NBD server stopped")
		_ = nbdConn.Close()

		err := monitor.NBDServerStop()
		if err != nil {
			d.logger.Error("Failed stopping NBD server", logger.Ctx{"err": err})
		}

		_ = os.Remove(d.nbdPath())
	})

	type exportTarget struct {
		deviceName string
		exportNode string
		bitmapNode string
		bitmaps    []string
	}

	targets := make([]exportTarget, 0, len(deviceNames))
	backups := make([]qmp.BlockDevBackupTarget, 0, len(deviceNames))
	overlays := make([]string, 0, len(deviceNames))

	// Prepare a copy-before-write overlay for each disk, exposing a frozen view of it while the
	// guest keeps writing to the disk itself. Snapshotting the disk instead would reopen it and
	// its persistent dirty bitmaps read-only, making the eventual merge of the snapshot fail.
	for _, devName := range deviceNames {
		nodeName := d.blockNodeName(linux.PathNameEncode(devName))

		bitmaps, err := d.GetBitmaps(devName)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed fetching bitmaps for %q: %w", devName, err)
		}

		bitmapNames := []string{}
		for _, b := range bitmaps {
			if b.Inconsistent {
				continue
			}

			bitmapNames = append(bitmapNames, b.Name)
		}

		snapshotDir, err := d.ephemeralSnapshotDir()
		if err != nil {
			return nil, nil, err
		}

		overlayNode, baseNode, removeOverlay, err := d.prepareEphemeralSnapshot(monitor, nodeName, 0, true, snapshotDir, d.stopNBDSession)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed creating temporary snapshot for %q: %w", devName, err)
		}

		reverter.Add(removeOverlay)

		backups = append(backups, qmp.BlockDevBackupTarget{Device: baseNode, Target: overlayNode, Sync: "none", JobID: overlayNode})
		targets = append(targets, exportTarget{deviceName: devName, exportNode: overlayNode, bitmapNode: baseNode, bitmaps: bitmapNames})
		overlays = append(overlays, overlayNode)
	}

	// Start all copy-before-write jobs atomically so the exported disks share a consistent
	// point in time.
	err = monitor.BlockDevBackupTransaction(backups)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed creating consistent storage snapshot: %w", err)
	}

	// The overlays never hold guest writes, teardown cancels the jobs and drops them.
	reverter.Success()

	stop := func() {
		d.logger.Debug("User requested NBD server stopped")
		_ = nbdConn.Close()

		err := monitor.NBDServerStop()
		if err != nil {
			d.logger.Error("Failed stopping NBD server", logger.Ctx{"err": err})
		}

		_ = os.Remove(d.nbdPath())

		for _, overlayNode := range overlays {
			err := d.removeEphemeralOverlay(monitor, overlayNode)
			if err != nil {
				d.logger.Error("Failed removing temporary snapshot overlay", logger.Ctx{"overlay": overlayNode, "err": err})
			}
		}
	}

	// Add an NBD export per disk, using the Incus device name as the export name.
	for _, target := range targets {
		err = monitor.NBDBlockExportAdd(target.exportNode, target.deviceName, false, target.bitmapNode, target.bitmaps)
		if err != nil {
			stop()
			return nil, nil, fmt.Errorf("Failed adding disk %q to NBD server: %w", target.deviceName, err)
		}
	}

	// Register the session, it's stopped once its last connection is released.
	nbdSessionsMu.Lock()
	nbdSessions[d.id] = &nbdSession{connections: 1, stop: stop}
	nbdSessionsMu.Unlock()

	return nbdConn, d.releaseNBDSession, nil
}

// qemuMetadataImageMaxSize returns the largest metadata image expected for a disk of the given size.
// It covers the qcow2 structures of a disk carrying the maximum number of bitmaps at the smallest
// granularity, each counted twice as QEMU writes the new copy of a bitmap before freeing the old one.
func qemuMetadataImageMaxSize(diskSize int64) int64 {
	const clusterSize = int64(qemuMetadataImageClusterSize)

	clusters := func(length int64) int64 {
		return max(1, (length+clusterSize-1)/clusterSize)
	}

	// L2 tables hold 8 byte entries each mapping one cluster, the L1 table 8 bytes per L2 table.
	l2 := clusters(clusters(diskSize) * 8)
	l1 := clusters(l2 * 8)

	// A bitmap takes one bit per granule, plus a table of 8 bytes per data cluster.
	bitmapData := clusters(((diskSize+qemuBitmapMinGranularity-1)/qemuBitmapMinGranularity + 7) / 8)
	bitmaps := 2 * qemuBitmapMaxPerDisk * (bitmapData + clusters(bitmapData*8))

	// A bitmap directory entry is 24 bytes followed by a name of up to 1023 bytes, padded to 8 bytes.
	directory := 2 * clusters(qemuBitmapMaxPerDisk*1048)

	// Header, tables, bitmaps and bitmap directories.
	total := 1 + l1 + l2 + bitmaps + directory

	// Refcount blocks hold a 2 byte entry per cluster (themselves included), the refcount table 8 bytes per block.
	refcountBlocks := clusters(total*2) + 1
	total += refcountBlocks + clusters(refcountBlocks*8)

	// Leave a 25% margin for clusters QEMU allocates in a different order than assumed here.
	size := total * clusterSize
	size += size / 4

	return max(size, qemuMetadataImageMinMaxSize)
}

// qemuBitmapCheckLimits checks that a new dirty bitmap keeps a disk within the memory QEMU may spend on bitmaps.
func qemuBitmapCheckLimits(devName string, granularity int, existing int) error {
	if granularity > 0 && granularity < qemuBitmapMinGranularity {
		return api.StatusErrorf(http.StatusBadRequest, "Bitmap granularity must be at least %d bytes", qemuBitmapMinGranularity)
	}

	if existing >= qemuBitmapMaxPerDisk {
		return api.StatusErrorf(http.StatusBadRequest, "Too many bitmaps on disk %q (limit is %d)", devName, qemuBitmapMaxPerDisk)
	}

	return nil
}

// qemuBitmapCheckExisting checks the dirty bitmaps of an existing image against the limits.
func qemuBitmapCheckExisting(bitmaps []storageDrivers.Bitmap) error {
	if len(bitmaps) > qemuBitmapMaxPerDisk {
		return fmt.Errorf("Too many bitmaps (%d, limit is %d)", len(bitmaps), qemuBitmapMaxPerDisk)
	}

	for _, bitmap := range bitmaps {
		if bitmap.Granularity < qemuBitmapMinGranularity {
			return fmt.Errorf("Bitmap %q has a granularity below %d bytes", bitmap.Name, qemuBitmapMinGranularity)
		}
	}

	return nil
}

// CreateBitmap creates a dirty bitmap.
func (d *qemu) CreateBitmap(deviceNames []string, data api.StorageVolumeBitmapsPost) error {
	// Lock to keep concurrent requests from going past the per-disk limit.
	unlock, err := locking.Lock(context.TODO(), fmt.Sprintf("instance_bitmaps_%d", d.id))
	if err != nil {
		return err
	}

	defer unlock()

	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	blockNames := []string{}
	for _, devName := range deviceNames {
		escapedDeviceName := linux.PathNameEncode(devName)
		nodeName := d.blockNodeName(escapedDeviceName)

		blockDevs, err := d.fetchBlockDeviceChain(monitor, nodeName)
		if err != nil {
			return fmt.Errorf("Failed fetching disk chain: %w", err)
		}

		// Skip disks without a block node (filesystem volumes).
		if len(blockDevs) == 0 {
			continue
		}

		blockName := blockDevs[len(blockDevs)-1]

		bitmaps, err := monitor.BlockNodeDirtyBitmaps(blockName)
		if err != nil {
			return fmt.Errorf("Failed fetching bitmaps for %q: %w", devName, err)
		}

		err = qemuBitmapCheckLimits(devName, data.Granularity, len(bitmaps))
		if err != nil {
			return err
		}

		blockNames = append(blockNames, blockName)
	}

	err = monitor.AddDirtyBitmap(blockNames, data.Name, data.Granularity, data.Persistent, data.Disabled)
	if err != nil {
		return err
	}

	return nil
}

// DeleteBitmap deletes a dirty bitmap.
func (d *qemu) DeleteBitmap(deviceName string, bitmapName string) error {
	monitor, err := d.qmpConnect()
	if err != nil {
		return err
	}

	escapedDeviceName := linux.PathNameEncode(deviceName)
	nodeName := d.blockNodeName(escapedDeviceName)

	blockDevs, err := d.fetchBlockDeviceChain(monitor, nodeName)
	if err != nil {
		return fmt.Errorf("Failed fetching disk chain: %w", err)
	}

	if len(blockDevs) == 0 {
		return api.StatusErrorf(http.StatusNotFound, "Bitmap not found")
	}

	blockName := blockDevs[len(blockDevs)-1]

	err = monitor.RemoveDirtyBitmap(blockName, bitmapName)
	if err != nil {
		return err
	}

	return nil
}

// GetBitmaps fetches dirty bitmaps.
func (d *qemu) GetBitmaps(deviceName string) ([]api.StorageVolumeBitmap, error) {
	monitor, err := d.qmpConnect()
	if err != nil {
		return nil, err
	}

	escapedDeviceName := linux.PathNameEncode(deviceName)
	nodeName := d.blockNodeName(escapedDeviceName)

	blockDevs, err := d.fetchBlockDeviceChain(monitor, nodeName)
	if err != nil {
		return nil, fmt.Errorf("Failed fetching disk chain: %w", err)
	}

	// Disks without a block node (filesystem volumes) have no bitmaps.
	if len(blockDevs) == 0 {
		return []api.StorageVolumeBitmap{}, nil
	}

	// Look the node up directly, the device may sit behind a filter during an NBD export.
	bitmaps, err := monitor.BlockNodeDirtyBitmaps(blockDevs[len(blockDevs)-1])
	if err != nil {
		return nil, err
	}

	result := make([]api.StorageVolumeBitmap, 0, len(bitmaps))
	for _, bitmap := range bitmaps {
		result = append(result, api.StorageVolumeBitmap{
			Name:         bitmap.Name,
			Count:        bitmap.Count,
			Granularity:  bitmap.Granularity,
			Recording:    bitmap.Recording,
			Busy:         bitmap.Busy,
			Persistent:   bitmap.Persistent,
			Inconsistent: bitmap.Inconsistent,
		})
	}

	return result, nil
}

// selinuxEnsureContext generates and persists the SELinux context for this instance.
func (d *qemu) selinuxEnsureContext() (bool, error) {
	if !d.state.OS.SELinuxEnabled {
		return false, nil
	}

	previousCtx := d.localConfig["volatile.selinux.context"]

	allocLevel := func() (string, func(), error) {
		used, err := d.selinuxCollectUsedLevels()
		if err != nil {
			return "", nil, err
		}

		return selinux.AllocateLevel(used)
	}

	ctx, needsPersist, release, err := selinux.InstanceContext(d.state.OS, instancetype.VM, d.localConfig, d.expandedConfig, allocLevel)
	if err != nil {
		return false, err
	}

	defer release()

	if ctx == "" {
		return false, nil
	}

	if needsPersist {
		err = d.VolatileSet(map[string]string{"volatile.selinux.context": ctx})
		if err != nil {
			return false, fmt.Errorf("Failed to persist SELinux context: %w", err)
		}
	}

	// Return true if this is the first time a context was generated.
	return previousCtx == "", nil
}

// selinuxLabelFiles applies SELinux file labels to the VM instance, run and log directories.
func (d *qemu) selinuxLabelFiles(contextIsNew bool) error {
	// The run and log directories are repopulated on every start, so always label them.
	for _, path := range []string{d.RunPath(), d.LogPath()} {
		err := d.selinuxLabelPath(path)
		if err != nil {
			return err
		}
	}

	// Skip the instance directory if still in use by a migration source which already labeled it.
	if d.migrationSharedConfig {
		return nil
	}

	// Skip the instance directory if not first start and level is explicitly set.
	if !contextIsNew && d.localConfig["security.selinux.level"] != "" {
		return nil
	}

	return d.selinuxLabelPath(d.Path())
}

// statePipe returns a pipe for streaming VM state, a confined QEMU process gets a socket pair with its own label.
func (d *qemu) statePipe() (*os.File, *os.File, error) {
	ctx := d.localConfig["volatile.selinux.context"]
	if !d.state.OS.SELinuxEnabled || ctx == "" {
		return os.Pipe()
	}

	return selinux.SocketPair(ctx)
}

// selinuxLabelPath applies the instance SELinux file context to a path when SELinux is enabled.
func (d *qemu) selinuxLabelPath(path string) error {
	if !d.state.OS.SELinuxEnabled || !util.PathExists(path) {
		return nil
	}

	ctx := d.localConfig["volatile.selinux.context"]
	if ctx == "" {
		return nil
	}

	fileCtx := selinux.InstanceFileContext(d.state.OS, ctx, instancetype.VM, d.expandedConfig)
	if fileCtx == "" {
		return fmt.Errorf("Failed to derive file context from %q", ctx)
	}

	return selinux.LabelTree(path, fileCtx, "")
}

// buildDataFileInfo builds the "data-file" field for block device options.
// driveIOMode probes a disk path and returns whether it's a block device and the aio and cache modes to use.
func (d *qemu) driveIOMode(driveConf deviceConfig.MountEntryItem, devPath string, aioMode string, cacheMode string) (bool, string, string, error) {
	devPathInfo, err := os.Stat(devPath)
	if err != nil {
		return false, "", "", fmt.Errorf("Invalid source path %q: %w", devPath, err)
	}

	isBlockDev := linux.IsBlockdev(devPathInfo.Mode())

	// The metadata image only holds bitmaps, the guest data lives in its data file.
	isMetadataImage := driveConf.DataFilePath != "" && devPath != driveConf.DataFilePath

	// Handle I/O mode configuration.
	if !isBlockDev {
		// Disk dev path is a file, check what the backing filesystem is.
		fsType, err := linux.DetectFilesystem(devPath)
		if err != nil {
			return false, "", "", fmt.Errorf("Failed detecting filesystem type of %q: %w", devPath, err)
		}

		// If backing FS is ZFS or BTRFS, avoid using direct I/O and use host page cache only.
		// We've seen ZFS lock up and BTRFS checksum issues when using direct I/O on image files.
		if fsType == "zfs" || fsType == "btrfs" {
			aioMode = "threads"
			cacheMode = "writeback" // Use host cache, with neither O_DSYNC nor O_DIRECT semantics.
		} else {
			// Use host cache, with neither O_DSYNC nor O_DIRECT semantics if filesystem
			// doesn't support Direct I/O.
			f, err := os.OpenFile(devPath, unix.O_DIRECT|unix.O_RDONLY, 0)
			if err != nil {
				cacheMode = "writeback"
			} else {
				_ = f.Close() // Don't leak FD.
			}
		}

		if cacheMode == "writeback" && driveConf.FSType != "iso9660" && !isMetadataImage {
			// Only warn about using writeback cache if the drive image is writable.
			d.logger.Warn("Using writeback cache I/O", logger.Ctx{"device": driveConf.DevName, "devPath": devPath, "fsType": fsType})
		}
	} else if !slices.Contains(driveConf.Opts, device.DiskDirectIO) {
		// If drive config indicates we need to use unsafe I/O then use it.
		d.logger.Warn("Using unsafe cache I/O", logger.Ctx{"device": driveConf.DevName, "devPath": devPath})
		aioMode = "threads"
		cacheMode = "unsafe" // Use host cache, but ignore all sync requests from guest.
	}

	return isBlockDev, aioMode, cacheMode, nil
}

// qemuCacheFlags converts a cache mode into the aio mode and the QMP cache flags.
func qemuCacheFlags(cacheMode string, aioMode string) (string, bool, bool) {
	switch cacheMode {
	case "unsafe":
		// Use host cache, but ignore all sync requests from guest.
		return "threads", false, true
	case "writeback":
		// Use host cache, with neither O_DSYNC nor O_DIRECT semantics.
		return "threads", false, false
	}

	// Bypass host cache, use O_DIRECT semantics by default.
	return aioMode, true, false
}

// driveOpenFlags returns the flags to open a drive file with.
func driveOpenFlags(readonly bool, directCache bool) int {
	flags := unix.O_RDWR
	if readonly {
		flags = unix.O_RDONLY
	}

	if directCache {
		flags |= unix.O_DIRECT
	}

	return flags
}

func buildDataFileInfo(nodeName string, m *qmp.Monitor, driveConf deviceConfig.MountEntryItem, permissions int, readonly bool, aioMode string, directCache bool, noFlushCache bool) (map[string]any, error) {
	if driveConf.DataFilePath == "" {
		return nil, nil
	}

	if !util.PathExists(driveConf.DataFilePath) {
		return nil, fmt.Errorf("qcow2 data-file %q does not exist", driveConf.DataFilePath)
	}

	df, err := os.OpenFile(driveConf.DataFilePath, permissions, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening qcow2 data-file %q: %w", driveConf.DataFilePath, err)
	}

	defer func() { _ = df.Close() }()

	dataInfo, err := m.SendFileWithFDSet(derivedBlockNodeName(nodeName, "raw"), df, readonly)
	if err != nil {
		return nil, fmt.Errorf("Failed sending qcow2 data file descriptor %q: %w", driveConf.DataFilePath, err)
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() {
		_ = m.RemoveFDFromFDSet(derivedBlockNodeName(nodeName, "raw"))
	})

	dataDev := map[string]any{
		"filename": fmt.Sprintf("/dev/fdset/%d", dataInfo.ID),
		"aio":      aioMode,
		"cache": map[string]any{
			"direct":   directCache,
			"no-flush": noFlushCache,
		},
	}

	dataFilePathInfo, err := os.Stat(driveConf.DataFilePath)
	if err != nil {
		return nil, fmt.Errorf("Invalid data-file path %q: %w", driveConf.DataFilePath, err)
	}

	if linux.IsBlockdev(dataFilePathInfo.Mode()) {
		dataDev["driver"] = "host_device"
	} else {
		dataDev["driver"] = "file"
	}

	reverter.Success()
	return dataDev, nil
}

// getNVRAM gets the NVRAM assuming the config volume is mounted and the NVRAM already has been
// initialized.
func (d *qemu) getNVRAM() (*uefi.Store, error) {
	// The NVRAM path is a link, only a known firmware variables file is read.
	name, err := d.nvramFileName()
	if err != nil {
		return nil, fmt.Errorf("Failed opening NVRAM file: %w", err)
	}

	nvRAM, err := readRegularFileInRoot(filepath.Dir(d.nvramEditPath()), name)
	if err != nil {
		return nil, fmt.Errorf("Failed opening NVRAM file: %w", err)
	}

	return uefi.ParseNVRAM(nvRAM)
}

// GetNVRAM gets the NVRAM.
func (d *qemu) GetNVRAM() (*uefi.Store, error) {
	if !d.IsRunning() {
		// Mount the instance's config volume.
		_, err := d.mount()
		if err != nil {
			return nil, err
		}

		defer logger.WarnOnError(d.unmount, "Failed to unmount instance")

		_, err = os.Stat(d.nvramPath())
		if errors.Is(err, os.ErrNotExist) {
			// The NVRAM hasn’t been initialized yet.
			err = d.setupNvram()
			if err != nil {
				return nil, err
			}
		}
	}

	err := d.checkNVRAM()
	if err != nil {
		return nil, err
	}

	return d.getNVRAM()
}

// checkNVRAM returns an error if the selected firmware has no EDK2 variable store.
func (d *qemu) checkNVRAM() error {
	firmware, err := d.selectedFirmware()
	if err != nil {
		return err
	}

	if !firmware.HasNVRAM() {
		return errors.New("The selected firmware doesn’t include an NVRAM")
	}

	return nil
}

// setNVRAM sets the NVRAM assuming the config volume is mounted.
func (d *qemu) setNVRAM(store *uefi.Store) error {
	if !store.Modified() {
		return nil
	}

	b, err := store.Bytes()
	if err != nil {
		return err
	}

	err = os.WriteFile(d.nvramEditPath(), b, 0o600)
	if err != nil {
		return fmt.Errorf("Failed writing NVRAM file: %w", err)
	}

	return nil
}

// SetNVRAM sets the NVRAM.
func (d *qemu) SetNVRAM(store *uefi.Store) error {
	if !store.Modified() {
		return nil
	}

	// Mount the instance's config volume.
	_, err := d.mount()
	if err != nil {
		return err
	}

	defer logger.WarnOnError(d.unmount, "Failed to unmount instance")

	_, err = os.Stat(d.nvramPath())
	if errors.Is(err, os.ErrNotExist) {
		// The NVRAM hasn’t been initialized yet.
		err = d.setupNvram()
		if err != nil {
			return err
		}
	}

	err = d.checkNVRAM()
	if err != nil {
		return err
	}

	return d.setNVRAM(store)
}

// ResetNVRAM resets the NVRAM.
func (d *qemu) ResetNVRAM() error {
	// Mount the instance's config volume.
	_, err := d.mount()
	if err != nil {
		return err
	}

	defer logger.WarnOnError(d.unmount, "Failed to unmount instance")
	return d.setupNvram()
}

// DiscardBitmaps removes the metadata images of a stopped instance along with the dirty bitmaps they hold.
func (d *qemu) DiscardBitmaps() error {
	// Mount the instance's config volume.
	_, err := d.mount()
	if err != nil {
		return err
	}

	defer logger.WarnOnError(d.unmount, "Failed to unmount instance")

	err = os.RemoveAll(d.imageMetadataDir())
	if err != nil {
		return err
	}

	return os.RemoveAll(d.localImageMetadataDir())
}

// hasVFIOMigration returns whether the instance features live-migratable VFIO devices.
func (d *qemu) hasVFIOMigration() bool {
	if !d.CanLiveMigrate() {
		return false
	}

	for _, dev := range d.expandedDevices {
		if dev["type"] != "nic" {
			continue
		}

		if dev["variant"] != "" {
			return true
		}

		if dev["network"] != "" {
			n, err := network.LoadByName(d.state, api.ProjectDefaultName, dev["network"])
			if err == nil && n.Config()["variant"] != "" {
				return true
			}
		}
	}

	return false
}

// checkIOMMUNeighbors checks that the passed device configuration is compatible with VFIO
// passthrough.
func checkIOMMUNeighbors(devConfs ...*deviceConfig.RunConfig) error {
	for _, runConf := range devConfs {
		items := runConf.PCIDevice
		if len(items) == 0 {
			items = runConf.NetworkInterface
		}

		var slot, group, vhostVDPAPath string
		for _, item := range items {
			switch item.Key {
			case "pciSlotName":
				slot = item.Value
			case "pciIOMMUGroup":
				group = item.Value
			case "vhostVDPAPath":
				vhostVDPAPath = item.Value
			}
		}

		if slot == "" || vhostVDPAPath != "" {
			continue
		}

		id, err := strconv.ParseUint(group, 10, 64)
		if err != nil {
			return fmt.Errorf("Invalid IOMMU group for PCI device %q: %w", slot, err)
		}

		err = pcidev.CheckIOMMUNeighbors(id, slot)
		if err != nil {
			return err
		}
	}

	return nil
}
