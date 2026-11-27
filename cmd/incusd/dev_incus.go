package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/events"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/internal/server/ucred"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	apiGuest "github.com/lxc/incus/v7/shared/api/guest"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/ws"
)

type hoistFunc func(f func(*Daemon, instance.Instance, http.ResponseWriter, *http.Request) response.Response, d *Daemon) func(http.ResponseWriter, *http.Request)

// DevIncusServer creates an http.Server capable of handling requests against the
// /dev/incus Unix socket endpoint created inside containers.
func devIncusServer(d *Daemon) *http.Server {
	return &http.Server{
		Handler:           devIncusAPI(d, hoistReq),
		ConnState:         pidMapper.ConnStateHandler,
		ConnContext:       request.SaveConnectionInContext,
		IdleTimeout:       30 * time.Second,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       3 * time.Second,
	}
}

type devIncusHandler struct {
	path string

	/*
	 * This API will have to be changed slightly when we decide to support
	 * websocket events upgrading, but since we don't have events on the
	 * server side right now either, I went the simple route to avoid
	 * needless noise.
	 */
	f func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response
}

var devIncusConfigGet = devIncusHandler{"/1.0/config", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if util.IsFalse(c.ExpandedConfig()["security.guestapi"]) {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	filtered := []string{}
	for k := range c.ExpandedConfig() {
		if strings.HasPrefix(k, "user.") || strings.HasPrefix(k, "cloud-init.") {
			filtered = append(filtered, fmt.Sprintf("/1.0/config/%s", k))
		}
	}

	return response.DevIncusResponse(http.StatusOK, filtered, "json", c.Type() == instancetype.VM)
}}

var devIncusConfigKeyGet = devIncusHandler{"/1.0/config/{key}", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if util.IsFalse(c.ExpandedConfig()["security.guestapi"]) {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	key, err := pathVar(r, "key")
	if err != nil {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusBadRequest, "bad request"), c.Type() == instancetype.VM)
	}

	if !strings.HasPrefix(key, "user.") && !strings.HasPrefix(key, "cloud-init.") {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	value, ok := c.ExpandedConfig()[key]
	if !ok {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusNotFound, "not found"), c.Type() == instancetype.VM)
	}

	return response.DevIncusResponse(http.StatusOK, value, "raw", c.Type() == instancetype.VM)
}}

var devIncusImageExport = devIncusHandler{"/1.0/images/{fingerprint}/export", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if util.IsFalse(c.ExpandedConfig()["security.guestapi"]) {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	if util.IsFalseOrEmpty(c.ExpandedConfig()["security.guestapi.images"]) {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	// Use by security checks to distinguish /dev/incus vs REST APs
	r.RemoteAddr = "@dev_incus"

	// Pin the project to the instance's own so the guest can't export other projects' images.
	query := r.URL.Query()
	query.Set("project", c.Project().Name)
	r.URL.RawQuery = query.Encode()

	resp := imageExport(d, r)

	err := resp.Render(w)
	if err != nil {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
	}

	return response.DevIncusResponse(http.StatusOK, "", "raw", c.Type() == instancetype.VM)
}}

var devIncusMetadataGet = devIncusHandler{"/1.0/meta-data", func(d *Daemon, inst instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if util.IsFalse(inst.ExpandedConfig()["security.guestapi"]) {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), inst.Type() == instancetype.VM)
	}

	value := inst.ExpandedConfig()["user.meta-data"]

	return response.DevIncusResponse(http.StatusOK, fmt.Sprintf("#cloud-config\ninstance-id: %s\nlocal-hostname: %s\n%s", inst.CloudInitID(), inst.Name(), value), "raw", inst.Type() == instancetype.VM)
}}

var devIncusEventsGet = devIncusHandler{"/1.0/events", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if util.IsFalse(c.ExpandedConfig()["security.guestapi"]) {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	typeStr := r.FormValue("type")
	if typeStr == "" {
		typeStr = "config,device"
	}

	var listenerConnection events.EventListenerConnection
	var resp response.Response

	// If the client has not requested a websocket connection then fallback to long polling event stream mode.
	if r.Header.Get("Upgrade") == "websocket" {
		conn, err := ws.Upgrader.Upgrade(w, r, nil)
		if err != nil {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		defer logger.WarnOnErrorExcept(conn.Close, []error{net.ErrClosed}, "Failed to close connection") // Ensure listener below ends when this function ends.

		listenerConnection = events.NewWebsocketListenerConnection(conn)

		resp = response.DevIncusResponse(http.StatusOK, "websocket", "websocket", c.Type() == instancetype.VM)
	} else {
		h, ok := w.(http.Hijacker)
		if !ok {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		conn, _, err := h.Hijack()
		if err != nil {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		defer logger.WarnOnErrorExcept(conn.Close, []error{net.ErrClosed}, "Failed to close connection") // Ensure listener below ends when this function ends.

		listenerConnection, err = events.NewStreamListenerConnection(conn)
		if err != nil {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
		}

		resp = response.DevIncusResponse(http.StatusOK, "", "raw", c.Type() == instancetype.VM)
	}

	// Only keep the known event types (each of them once).
	requestedTypes := strings.Split(typeStr, ",")
	types := []string{}
	for _, entry := range []string{"config", "device"} {
		if slices.Contains(requestedTypes, entry) {
			types = append(types, entry)
		}
	}

	listener, err := d.State().DevIncusEvents.AddListener(c.ID(), listenerConnection, types)
	if err != nil {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
	}

	logger.Debug("New container event listener", logger.Ctx{"instance": c.Name(), "project": c.Project().Name, "listener_id": listener.ID})
	listener.Wait(r.Context())

	return resp
}}

var devIncusAPIHandler = devIncusHandler{"/1.0", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	s := d.State()

	switch r.Method {
	case "GET":
		var location string
		if d.serverClustered {
			location = c.Location()
		} else {
			var err error

			location, err = os.Hostname()
			if err != nil {
				return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "internal server error"), c.Type() == instancetype.VM)
			}
		}

		var statusCode api.StatusCode

		if util.IsTrue(c.LocalConfig()["volatile.last_state.ready"]) {
			statusCode = api.Ready
		} else {
			statusCode = api.Started
		}

		return response.DevIncusResponse(http.StatusOK, apiGuest.DevIncusGet{APIVersion: version.APIVersion, Location: location, InstanceType: c.Type().String(), DevIncusPut: apiGuest.DevIncusPut{State: statusCode.String()}}, "json", c.Type() == instancetype.VM)
	case "PATCH":
		if util.IsFalse(c.ExpandedConfig()["security.guestapi"]) {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
		}

		req := apiGuest.DevIncusPut{}

		err := json.NewDecoder(r.Body).Decode(&req)
		if err != nil {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusBadRequest, "%s", err.Error()), c.Type() == instancetype.VM)
		}

		statusCode := api.StatusCodeFromString(req.State)

		if statusCode != api.Started && statusCode != api.Ready {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusBadRequest, "Invalid state %q", req.State), c.Type() == instancetype.VM)
		}

		err = c.VolatileSet(map[string]string{"volatile.last_state.ready": strconv.FormatBool(statusCode == api.Ready)})
		if err != nil {
			return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusInternalServerError, "%s", err.Error()), c.Type() == instancetype.VM)
		}

		if statusCode == api.Ready {
			s.Events.SendLifecycle(c.Project().Name, lifecycle.InstanceReady.Event(c, nil))
		}

		return response.DevIncusResponse(http.StatusOK, "", "raw", c.Type() == instancetype.VM)
	}

	return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusMethodNotAllowed, "%s", fmt.Sprintf("method %q not allowed", r.Method)), c.Type() == instancetype.VM)
}}

var devIncusDevicesGet = devIncusHandler{"/1.0/devices", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
	if util.IsFalse(c.ExpandedConfig()["security.guestapi"]) {
		return response.DevIncusErrorResponse(api.StatusErrorf(http.StatusForbidden, "not authorized"), c.Type() == instancetype.VM)
	}

	// Populate NIC hwaddr from volatile if not explicitly specified.
	// This is so cloud-init running inside the instance can identify the NIC when the interface name is
	// different than the device name (such as when run inside a VM).
	localConfig := c.LocalConfig()
	devices := c.ExpandedDevices()
	for devName, devConfig := range devices {
		if devConfig["type"] == "nic" && devConfig["hwaddr"] == "" && localConfig[fmt.Sprintf("volatile.%s.hwaddr", devName)] != "" {
			devices[devName]["hwaddr"] = localConfig[fmt.Sprintf("volatile.%s.hwaddr", devName)]
		}
	}

	return response.DevIncusResponse(http.StatusOK, c.ExpandedDevices(), "json", c.Type() == instancetype.VM)
}}

var handlers = []devIncusHandler{
	{"/{$}", func(d *Daemon, c instance.Instance, w http.ResponseWriter, r *http.Request) response.Response {
		return response.DevIncusResponse(http.StatusOK, []string{"/1.0"}, "json", c.Type() == instancetype.VM)
	}},
	devIncusAPIHandler,
	devIncusConfigGet,
	devIncusConfigKeyGet,
	devIncusMetadataGet,
	devIncusEventsGet,
	devIncusImageExport,
	devIncusDevicesGet,
}

func hoistReq(f func(*Daemon, instance.Instance, http.ResponseWriter, *http.Request) response.Response, d *Daemon) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		conn := ucred.GetConnFromContext(r.Context())
		peer := pidMapper.GetConnPeer(conn.(*net.UnixConn))
		if peer == nil {
			http.Error(w, errPIDNotInContainer.Error(), http.StatusInternalServerError)
			return
		}

		s := d.State()

		c, err := findContainerForPid(peer.cred.Pid, s)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// A PID can't be reused while its process exists, so the lookup was about our peer if it's still there.
		err = unix.PidfdSendSignal(peer.pidfd, 0, nil, 0)
		if err != nil {
			http.Error(w, errPIDNotInContainer.Error(), http.StatusInternalServerError)
			return
		}

		// Access control
		rootUID := uint32(0)

		idmapset, err := c.CurrentIdmap()
		if err == nil && idmapset != nil {
			uid, _ := idmapset.ShiftIntoNS(0, 0)
			rootUID = uint32(uid)
		}

		if rootUID != peer.cred.Uid {
			http.Error(w, "Access denied for non-root user", http.StatusUnauthorized)
			return
		}

		resp := f(d, c, w, r)
		_ = resp.Render(w)
	}
}

func devIncusAPI(d *Daemon, f hoistFunc) http.Handler {
	router := http.NewServeMux()

	for _, handler := range handlers {
		router.HandleFunc(handler.path, f(handler.f, d))
	}

	// Limit request body size like the main API.
	return http.MaxBytesHandler(router, 1024*1024)
}

/*
 * Everything below here is the guts of the unix socket bits. Unfortunately,
 * golang's API does not make this easy. What happens is:
 *
 * 1. We install a ConnState listener on the http.Server, which does the
 *    initial unix socket credential exchange. When we get a connection started
 *    event, we use SO_PEERCRED to extract the creds for the socket.
 *
 * 2. We store a map from the connection pointer to the pid for that
 *    connection, so that once the HTTP negotiation occurs and we get a
 *    ResponseWriter, we know (because we negotiated on the first byte) which
 *    pid the connection belongs to.
 *
 * 3. Regular HTTP negotiation and dispatch occurs via net/http.
 *
 * 4. When rendering the response via ResponseWriter, we match its underlying
 *    connection against what we stored in step (2) to figure out which container
 *    it came from.
 */

/*
 * We keep this in a global so that we can reference it from the server and
 * from our http handlers, since there appears to be no way to pass information
 * around here.
 */
var pidMapper = ConnPidMapper{m: map[*net.UnixConn]*devIncusPeer{}}

// devIncusPeer is the identity of a connection's peer, pinned for the lifetime of the connection.
type devIncusPeer struct {
	cred  *unix.Ucred
	pidfd int
}

type ConnPidMapper struct {
	m     map[*net.UnixConn]*devIncusPeer
	mLock sync.Mutex
}

// GetConnPeer returns the peer identity for the provided connection, if any.
func (m *ConnPidMapper) GetConnPeer(conn *net.UnixConn) *devIncusPeer {
	m.mLock.Lock()
	defer m.mLock.Unlock()

	return m.m[conn]
}

func (m *ConnPidMapper) forget(conn *net.UnixConn) {
	m.mLock.Lock()
	defer m.mLock.Unlock()

	peer, ok := m.m[conn]
	if !ok {
		return
	}

	_ = unix.Close(peer.pidfd)
	delete(m.m, conn)
}

func (m *ConnPidMapper) ConnStateHandler(conn net.Conn, connState http.ConnState) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}

	switch connState {
	case http.StateNew:
		cred, err := linux.GetUcred(unixConn)
		if err != nil {
			logger.Debugf("Error getting ucred for conn %s", err)
			return
		}

		// Hold a pidfd on the peer so requests can tell it apart from a later owner of its PID.
		pidfd, err := linux.GetPeerPidfd(unixConn)
		if err != nil {
			logger.Debugf("Error getting peer pidfd for conn %s", err)
			return
		}

		m.mLock.Lock()
		m.m[unixConn] = &devIncusPeer{cred: cred, pidfd: pidfd}
		m.mLock.Unlock()

	case http.StateActive:
		return
	case http.StateIdle:
		return
	case http.StateHijacked:
		/*
		 * The "Hijacked" state indicates that the connection has been
		 * taken over from net/http. This is useful for things like
		 * developing websocket libraries, who want to upgrade the
		 * connection to a websocket one, and not use net/http any
		 * more. Whatever the case, we want to forget about it since we
		 * won't see it either.
		 */
		m.forget(unixConn)
	case http.StateClosed:
		m.forget(unixConn)
	default:
		logger.Debugf("Unknown state for connection %s", connState)
	}
}

var errPIDNotInContainer = errors.New("pid not in container?")

// parseMonitorName splits a monitor name into its project and instance names.
func parseMonitorName(name string) (string, string) {
	projectName, instName, found := strings.Cut(name, "_")
	if !found {
		return api.ProjectDefaultName, name
	}

	return projectName, instName
}

func loadContainerForMonitorName(name string, s *state.State) (instance.Container, error) {
	projectName, name := parseMonitorName(name)

	return loadContainer(projectName, name, s)
}

func loadContainer(projectName string, name string, s *state.State) (instance.Container, error) {
	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return nil, err
	}

	c, ok := inst.(instance.Container)
	if !ok {
		return nil, errors.New("Instance is not container type")
	}

	return c, nil
}

// containerNameFromCgroup extracts the container name from a /proc/<pid>/cgroup content.
// Only the first lxc.payload. or lxc.monitor. path component is trusted, as a container
// can create arbitrarily named cgroups below its own payload cgroup.
func containerNameFromCgroup(content string) (string, bool) {
	for line := range strings.SplitSeq(content, "\n") {
		_, path, found := strings.Cut(line, ":/")
		if !found {
			continue
		}

		for component := range strings.SplitSeq(path, "/") {
			for _, prefix := range []string{"lxc.payload.", "lxc.monitor."} {
				name, found := strings.CutPrefix(component, prefix)
				if found && name != "" {
					return name, true
				}
			}
		}
	}

	return "", false
}

// readCmdline reads the start of a process command line, which the process itself controls.
func readCmdline(pid int32) ([]byte, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	return io.ReadAll(io.LimitReader(f, 16*1024))
}

// statusInOwnPIDNamespace checks whether a /proc/<pid>/status content is that of a process in our own PID namespace.
func statusInOwnPIDNamespace(status string, pid int32) bool {
	expected := fmt.Sprintf("NSpid:\t%d", pid)

	// Match the whole line, the process controls its Name line.
	for line := range strings.SplitSeq(status, "\n") {
		if line == expected {
			return true
		}
	}

	return false
}

// devIncusNSCacheTTL is how long a PID namespace is remembered as belonging to a container.
const devIncusNSCacheTTL = 30 * time.Second

// devIncusNSCacheMax bounds the number of namespace file descriptors held by the cache.
const devIncusNSCacheMax = 1024

// devIncusNSKey identifies a PID namespace.
type devIncusNSKey struct {
	dev uint64
	ino uint64
}

type devIncusNSEntry struct {
	// Held open so the inode number can't be reused by another namespace.
	file    *os.File
	project string
	name    string
}

// devIncusNSCache remembers which container a PID namespace belongs to.
type devIncusNSCache struct {
	mu      sync.Mutex
	entries map[devIncusNSKey]*devIncusNSEntry
}

var pidNSCache = devIncusNSCache{entries: map[devIncusNSKey]*devIncusNSEntry{}}

func (c *devIncusNSCache) get(key devIncusNSKey) (string, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[key]
	if !ok {
		return "", "", false
	}

	return entry.project, entry.name, true
}

// add records the namespace and takes ownership of the file when it returns true.
func (c *devIncusNSCache) add(key devIncusNSKey, file *os.File, project string, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, ok := c.entries[key]
	if ok || len(c.entries) >= devIncusNSCacheMax {
		return false
	}

	entry := &devIncusNSEntry{file: file, project: project, name: name}
	c.entries[key] = entry

	time.AfterFunc(devIncusNSCacheTTL, func() {
		c.mu.Lock()
		defer c.mu.Unlock()

		if c.entries[key] == entry {
			delete(c.entries, key)
		}

		_ = entry.file.Close()
	})

	return true
}

// pidNSKey returns the identity of the PID namespace behind an open namespace file.
func pidNSKey(file *os.File) (devIncusNSKey, error) {
	var st unix.Stat_t

	err := unix.Fstat(int(file.Fd()), &st)
	if err != nil {
		return devIncusNSKey{}, err
	}

	return devIncusNSKey{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// monitorNameForPid walks up the process tree looking for a container's monitor or cgroup.
// It returns an empty name when the process doesn't descend from a container.
func monitorNameForPid(pid int32) (string, error) {
	re, err := regexp.Compile(`^PPid:\s+([0-9]+)$`)
	if err != nil {
		return "", err
	}

	for pid > 1 {
		cmdline, err := readCmdline(pid)
		if err != nil {
			return "", err
		}

		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			return "", err
		}

		if strings.HasPrefix(string(cmdline), "[lxc monitor]") && statusInOwnPIDNamespace(string(status), pid) {
			// container names can't have spaces
			parts := strings.Split(string(cmdline), " ")
			return strings.TrimSuffix(parts[len(parts)-1], "\x00"), nil
		}

		// In containerized deployments the monitor's cmdline can be empty, fall back to its cgroup path.
		cgroup, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		if err == nil {
			name, found := containerNameFromCgroup(string(cgroup))
			if found {
				return name, nil
			}
		}

		parent := int32(0)

		for line := range strings.SplitSeq(string(status), "\n") {
			m := re.FindStringSubmatch(line)
			if len(m) > 1 {
				result, err := strconv.ParseInt(m[1], 10, 32)
				if err != nil {
					return "", err
				}

				parent = int32(result)
				break
			}
		}

		pid = parent
	}

	return "", nil
}

func findContainerForPid(pid int32, s *state.State) (instance.Container, error) {
	/*
	 * Try and figure out which container a pid is in:
	 *
	 * 1. Walk up the process tree until you see something that looks like
	 *    an lxc monitor process or a container cgroup and extract the
	 *    name from there.
	 *
	 * 2. If this fails, the process may have entered the container from
	 *    the outside (nsenter), so it isn't a descendant of the container's
	 *    init. In this case we ask the kernel for the init process of its
	 *    pid namespace and repeat the walk from there.
	 *
	 * 3. On kernels which can't tell us, we look through all the containers
	 *    until we find an init with a matching pid namespace. This is
	 *    expensive, so the result is cached for a short while.
	 */

	monitorName, err := monitorNameForPid(pid)
	if err != nil {
		return nil, err
	}

	if monitorName != "" {
		return loadContainerForMonitorName(monitorName, s)
	}

	nsFile, err := os.Open(fmt.Sprintf("/proc/%d/ns/pid", pid))
	if err != nil {
		return nil, err
	}

	nsCached := false

	defer func() {
		if !nsCached {
			_ = nsFile.Close()
		}
	}()

	nsKey, err := pidNSKey(nsFile)
	if err != nil {
		return nil, err
	}

	projectName, name, ok := pidNSCache.get(nsKey)
	if ok {
		return loadContainer(projectName, name, s)
	}

	initPID, err := linux.GetPIDNamespaceInit(nsFile)
	if errors.Is(err, unix.ESRCH) {
		// The namespace is dead or isn't below ours.
		return nil, errPIDNotInContainer
	}

	if err == nil {
		monitorName, err := monitorNameForPid(int32(initPID))
		if err != nil {
			return nil, err
		}

		if monitorName == "" {
			return nil, errPIDNotInContainer
		}

		// A dead namespace can't get new members, so this fails if the init PID got reused during the walk.
		initNSFile, err := os.Open(fmt.Sprintf("/proc/%d/ns/pid", initPID))
		if err != nil {
			return nil, err
		}

		defer func() { _ = initNSFile.Close() }()

		initNSKey, err := pidNSKey(initNSFile)
		if err != nil {
			return nil, err
		}

		if initNSKey != nsKey {
			return nil, errPIDNotInContainer
		}

		projectName, name = parseMonitorName(monitorName)

		c, err := loadContainer(projectName, name, s)
		if err != nil {
			return nil, err
		}

		nsCached = pidNSCache.add(nsKey, nsFile, projectName, name)

		return c, nil
	}

	instances, err := instance.LoadNodeAll(s, instancetype.Container)
	if err != nil {
		return nil, err
	}

	for _, inst := range instances {
		if inst.Type() != instancetype.Container {
			continue
		}

		if !inst.IsRunning() {
			continue
		}

		initNSFile, err := os.Open(fmt.Sprintf("/proc/%d/ns/pid", inst.InitPID()))
		if err != nil {
			return nil, err
		}

		initNSKey, err := pidNSKey(initNSFile)
		_ = initNSFile.Close()
		if err != nil {
			return nil, err
		}

		if initNSKey == nsKey {
			c, ok := inst.(instance.Container)
			if !ok {
				return nil, errors.New("Instance is not container type")
			}

			nsCached = pidNSCache.add(nsKey, nsFile, inst.Project().Name, inst.Name())

			return c, nil
		}
	}

	return nil, errPIDNotInContainer
}
