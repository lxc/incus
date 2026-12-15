# Incus threat model

Anthropic's OSS Scanner reads this file before it scans Incus. The project's own
security documentation lives in `doc/explanation/security.md` and `SECURITY.md`.

## What Incus does and where untrusted input enters

Incus is a system container and virtual machine manager. The `incusd` daemon runs as
root on the host, exposes a REST API over a local Unix socket and optionally over
HTTPS, and drives LXC containers and QEMU virtual machines. Clusters of hosts share
a distributed database (cowsql). The `incus` command line tool is a client of that
API, and `incus-agent` runs inside virtual machines to serve exec, file transfer and
metrics requests from the host.

Attacker-controlled:

- **Everything inside an unprivileged container or a virtual machine, including root.**
  Guest data reaches the host through the `/dev/incus` guest API
  (`cmd/incusd/dev_incus.go`, served over a Unix socket in containers and vsock in VMs),
  the agent protocol between `incusd` and `incus-agent` (`cmd/incus-agent`, the QEMU
  driver in `internal/server/instance/drivers`), exec and console sessions, file push
  and pull (SFTP), DHCP and DNS traffic to `dnsmasq` on managed bridges, and the
  network traffic that Incus filters with `nftables`, OVS or OVN.
- **Clients holding a restricted TLS certificate or an OIDC identity.** The API lets
  such clients manage instances inside the projects they are confined to. Project
  restrictions (`restricted.*` keys in `internal/server/project`) are the boundary that
  keeps them from touching the host or other projects: device types and sources they
  may attach, `security.*` instance keys they may change, networks they may use, and
  so on. Authorization is in `internal/server/auth` (TLS, OpenFGA and scriptlets).
- **Images, backups and migration streams.** Image servers (`images:`, OCI registries),
  backup tarballs imported through the API and migration data from another Incus server
  are untrusted archives. Unpacking happens in `shared/archive` and
  `internal/server/instance`, `internal/server/storage` and `cmd/incusd/backup*.go`.
- **Peers on the network.** Routed and bridged NICs, `dnsmasq`, the built-in DNS
  server, BGP sessions, OVN and the HTTPS API itself all face the network.

Trusted: the host root user and members of the `incus-admin` group (anyone who can
reach the local Unix socket has full control, by design), the other members of a
cluster and anyone holding a cluster join token, the storage backends (ZFS, Btrfs,
LVM, Ceph, LINSTOR), the kernel, QEMU and liblxc, and server configuration set by an
administrator. That configuration includes project configuration, the host's user
database (who is in the `incus` group and what their home directory is), the image
servers a project is allowed to use, and the networks an administrator chose to peer.

## Components that matter most / least

Most:

- The API server in `cmd/incusd` and the authorization and project confinement code it
  calls. A restricted client must not escape its project, read another project's data,
  attach a host path or device that `restricted.*` forbids, or reach host root.
- Code that consumes guest input: `cmd/incusd/dev_incus.go`, the agent client in the QEMU
  driver, the SFTP and file transfer paths, `internal/server/device` (device hotplug and
  guest-facing proxy devices) and the instance drivers.
- Archive and image handling: `shared/archive`, image import and unpacking, backup import
  and the migration receivers. Path traversal, symlink following and writes outside the
  target are the issues to look for.
- Network security features: MAC and IP filtering, ACLs for bridged and OVN networks
  (`internal/server/network`, `internal/server/firewall`). A filtered instance must not
  spoof or bypass a configured ACL.
- UID/GID shifting and idmap handling (`shared/idmap`), which keep unprivileged
  containers unprivileged.
- `cmd/incus-user`, a daemon that gives members of the `incus` group their own restricted
  project. It must not let such users reach anything beyond that project.

Least: `doc/`, `test/`, `cmd/generate-*`, `cmd/lxc-to-incus`, `grafana/`, the
documentation tooling and the `incus` CLI itself, which runs with the privileges of the
user invoking it.

## How to exercise it

- `/src` is the checkout, built with `make`. The binaries (`incusd`, `incus`,
  `incus-agent`, `incus-migrate`, ...) are installed in `/go/bin`, which is on `PATH`.
  Go's module and build caches are warm, so `go build ./...` and `go test ./...` work
  offline.
- `go test ./...` is the baseline. The image build runs it and logs failures without
  aborting, so check that output rather than assuming the suite passed. The
  `cmd/lxc-to-incus` tests create a real LXC container and fail where that is not
  possible, and `internal/server/sys` checks for `CAP_MAC_ADMIN`, which the image build
  lacks but the scanner's privileged container has. Those are environment limitations,
  not findings.
- `incusd` can be started for API-level reproducers with
  `INCUS_DIR=/tmp/incus incusd --group root` and queried with `incus` (the `local:`
  remote talks to `$INCUS_DIR/unix.socket`). Use the `dir` storage driver. The container
  has no KVM and no permission to create user namespaces or cgroups, so do not expect
  instances to start; reproducers that need a running instance should say so.
- The shell test suite in `test/` needs a full host with root, kernel features and
  storage tooling and is not provisioned in this image.

## How you rate severity

Severity follows the attacker's starting position:

- **Critical**: escape from an unprivileged container or a virtual machine to the host;
  unauthenticated access to the remote API; a restricted client gaining host root or
  full control of other projects.
- **High**: a restricted client bypassing a `restricted.*` project limit or an
  authorization check; guest-triggered code execution in `incusd` or `incus-agent`
  running as root; path traversal or symlink attacks through file transfer, image, backup
  or migration handling that write or read outside the intended location; TLS or OIDC
  authentication bypass.
- **Medium**: a guest or a restricted client crashing or hanging `incusd`, exhausting
  host resources beyond the instance's limits, or reading metadata that belongs to
  another project; network filtering or ACL bypass that only affects the instance's own
  segment.
- **Low**: issues requiring an administrator's cooperation, non-default configuration
  that the documentation already calls unsafe, or a purely theoretical path. Missing
  defense in depth with no way to reach it (a check that could be stricter, a value
  that is validated later than it could be) belongs here as hardening, if anywhere.

Rate what the attacker gains over what the configuration already grants. A restricted
client that could already do the same thing through a documented feature has gained
nothing, and denial of service against the attacker's own instances or project is not
a finding.

Not vulnerabilities:

- Anything available to host root, `incus-admin` members or anyone else with access to
  the local Unix socket. They already have full control.
- Escapes from privileged containers (`security.privileged=true`). Incus does not
  consider privileged containers root safe; see `SECURITY.md`.
- Consequences of an administrator disabling a security feature, such as
  `security.nesting`, `security.syscalls.intercept.*`, `raw.lxc`, `raw.qemu` or
  disk devices with `shift=true` or host paths, unless a restricted project is supposed
  to prevent that setting and does not.
- Bugs in the kernel, QEMU, liblxc, OVN or other dependencies without an Incus-specific
  path. Report dependency-caused findings separately and explain how Incus reaches them.

## Intended behavior that is not a vulnerability

These have all been reported before and were closed as working as designed. Don't report
them again, and don't report variations that rest on the same assumption.

- **`restricted.devices.<type>` gates the Incus device type and nothing else.**
  `restricted.devices.usb=block` forbids devices of `type=usb`; it makes no promise about
  USB hardware. Reaching the same hardware through another device type that the project
  allows (a `/dev/bus/usb` node through `unix-hotplug` or `unix-char`, a USB controller
  through `pci`) is not a bypass. The same goes for every other pair of device types.
- **Setting a `restricted.*` key to `allow` is an explicit opt-in to whatever that
  feature can do.** Several of them hand out access to the host by their nature:
  `restricted.devices.disk=allow` without `restricted.devices.disk.paths`,
  `restricted.devices.unix-char`, `unix-block` and `unix-hotplug`,
  `restricted.devices.proxy=allow` (a proxy device can connect to any address or Unix
  socket the host can reach, including the Incus socket), `restricted.devices.nic=allow`,
  `restricted.containers.privilege=allow`, `restricted.containers.lowlevel=allow` and
  `restricted.virtual-machines.lowlevel=allow`. Only report what a project can do with
  the key at its default or at a value documented as safe (`block`, `managed`,
  `unprivileged`, `isolated`).
- **Projects with a `features.*` key turned off share the default project's objects.**
  With `features.profiles`, `features.images`, `features.storage.volumes`,
  `features.storage.buckets`, `features.networks` or `features.networks.zones` set to
  `false`, the project's users read and change the default project's profiles, images,
  volumes and so on. That is what the setting means, not a cross-project access.
- **OVN network peering is a trust relationship.** Both sides create the peering on
  purpose, and distributing the peer's subnets and external routes across it is the
  feature. A peer announcing more than the other side expected is not a route hijack.
- **A bridge without filtering is a plain layer 2 segment.** Instances on a managed
  bridge can spoof MAC and IP addresses of other instances on that bridge unless their
  NIC sets `security.mac_filtering`, `security.ipv4_filtering` and
  `security.ipv6_filtering`. Stateful ACLs, DHCP leases, DNS records and BGP
  announcements all rely on that filtering for untrusted instances, as documented.
  Report a way around the filtering once it is enabled, not its absence.
- **Image servers are trusted to serve images.** Downloads follow HTTP redirects to
  any host, which the public image server depends on, and `restricted.images.servers`
  limits which servers a project may name, not where those servers send the client.
  A server able to redirect a download could serve a bad image directly.
- **Users inside an instance can interfere with file operations on paths they own.**
  `incus file push`, `pull` and `mount`, templates and other operator-triggered file
  operations run as root inside the instance. An unprivileged user in the guest racing
  them on a path that user controls can gain privileges or damage files inside that
  instance, or inside a custom volume shared between instances. That is only a
  vulnerability when it reaches the host or data the instance has no access to.
- **`incus-user` trusts the host's account database.** Group membership, UIDs and
  home directories come from the administrator. An account with an unusual home
  directory (`/`, empty, someone else's) is an administrator's choice.
- **The `incus` command line tool trusts its own user.** Arguments, remote names,
  aliases, local configuration files and environment variables come from the person
  running it. What a remote server sends back to the client is untrusted; what the
  user types is not.
- **`--debug` and `--verbose` are not production settings.** Extra buffering, logging
  or slower paths that only exist when the daemon runs in debug mode are not findings.
- **Bugs that cross no boundary are bugs.** Slow instance start or stop, quadratic
  loops over an instance's own devices, a limit that is rounded differently than
  documented, wrong cleanup of the attacker's own resources and similar issues only
  hurt the instance or project that triggers them. Report them as ordinary bugs,
  clearly labeled as not security relevant, or leave them out.

## Reports and patches

Name the scanned commit, the attacker's position, the configuration needed, the entry
point and the full path to the impact. Include a deterministic reproducer, expected
versus actual behavior, and a focused patch with a regression test where the Go unit
tests can hold one. Follow `AGENTS.md` for code style: short one-line comments, no
single-line define-and-test `if`, `gofumpt` formatting. Deduplicate reports that share
a root cause: one report for a missing check, listing every entry point that reaches
it, rather than one report per entry point. State which steps of the path were run and
which were only read from the code, and don't claim an impact that the reproducer did
not show. For each `restricted.*` or `security.*` key the path depends on, give the
value it needs and say whether that is the default.
