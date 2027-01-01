(network-evpn)=
# EVPN network

An `evpn` network is one VNI on a {ref}`network-vtep`.
Incus gives the network a VLAN on the VTEP's bridge and maps this VLAN to the VNI on the VXLAN device.
Instance NICs with `network=<evpn network>` connect to the VTEP's bridge in this VLAN.

The VLAN is used only on the host.
The VNI and the route target identify the network between the hosts and the switches.

Each `evpn` network is one EVPN instance (VLAN-based service).
The BGP EVPN daemon on the host gives it a route distinguisher and a route target.

(network-evpn-route-targets)=
## Route targets

The default route target is `<asn>:<vni>`.
The `<asn>` comes from `evpn.route_target.asn` on the VTEP, or from the local AS number of the EVPN daemon.

To use a different route target, set `evpn.route_target`.
For example, set it to match the route target that a switch uses for this VNI:

```bash
incus network create red --type=evpn network=vtep0 vxlan.vni=20200 evpn.route_target=65001:200
```

The value is `<asn>:<number>`.
With a 2-byte AS number, the number has 32 bits.
With a 4-byte AS number, the number has 16 bits.

(network-evpn-options)=
## Configuration options

The following configuration key namespaces are currently supported for the `evpn` network type:

- `user` (free-form key/value for user metadata)

The following configuration options are available for the `evpn` network type:

% Include content from [config_options.txt](../config_options.txt)
```{include} ../config_options.txt
    :start-after: <!-- config group network_evpn-common start -->
    :end-before: <!-- config group network_evpn-common end -->
```
