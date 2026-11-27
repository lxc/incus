(network-vtep)=
# VTEP network

A `vtep` network is a VXLAN tunnel endpoint (VTEP). It is a VLAN-aware bridge with one VXLAN device.
The VXLAN device carries many VNIs: each {ref}`network-evpn` on the VTEP adds a VLAN to the bridge and maps that VLAN to its VNI.

Incus does not learn or flood remote MAC addresses on the VXLAN device.
A BGP EVPN daemon on the host does this, for example BIRD or FRR.
The daemon reads the `vtep` and `evpn` networks to know the VNIs, the VLANs and the route targets.

```{note}
FRR with `advertise-all-vni` finds the VNIs on the VXLAN device itself and makes its own route targets from its AS number and the VNI.
It does not read `evpn.route_target` or `evpn.route_target.asn`.
On FRR hosts, set the same route targets in the FRR configuration.
```

In a cluster, each member has its own `local` address.
Set it with `--target` on each member before you create the network:

```bash
incus network create vtep0 --type=vtep --target member1 local=10.0.0.1
incus network create vtep0 --type=vtep --target member2 local=10.0.0.2
incus network create vtep0 --type=vtep
```

(network-vtep-route-targets)=
## Route targets

All VTEPs must use the same route target for a VNI.
By default, the route target of an `evpn` network is `<asn>:<vni>`.
The EVPN daemon uses its own local AS number for `<asn>`.

If the members use different AS numbers, set `evpn.route_target.asn` on the `vtep` network.
Then all members use the same route targets:

```bash
incus network set vtep0 evpn.route_target.asn=65000
```

A 4-byte AS number leaves only 16 bits for the VNI.
For a VNI above 65535, use a 2-byte AS number, or set `evpn.route_target` on the `evpn` network.

(network-vtep-options)=
## Configuration options

The following configuration key namespaces are currently supported for the `vtep` network type:

- `user` (free-form key/value for user metadata)

The following configuration options are available for the `vtep` network type:

% Include content from [config_options.txt](../config_options.txt)
```{include} ../config_options.txt
    :start-after: <!-- config group network_vtep-common start -->
    :end-before: <!-- config group network_vtep-common end -->
```
