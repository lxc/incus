package ip

import (
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Addr represents arguments for address protocol manipulation.
type Addr struct {
	DevName string
	Address *net.IPNet
	Scope   string
	Family  Family
	Flags   int

	// NetNS is the path of the network namespace the device is in, empty for the current one.
	NetNS string

	// NoBroadcast adds an IPv4 address without a broadcast address.
	NoBroadcast bool
}

// netlinkAddr returns the address as a netlink address on its device.
func (a *Addr) netlinkAddr(h *netlink.Handle) (netlink.Link, *netlink.Addr, error) {
	scope, err := a.scopeNum()
	if err != nil {
		return nil, nil, err
	}

	link, err := h.LinkByName(a.DevName)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to get link %q: %w", a.DevName, err)
	}

	addr := &netlink.Addr{
		IPNet: a.Address,
		Scope: scope,
		Flags: a.Flags,
	}

	if a.NoBroadcast {
		addr.Broadcast = net.IPv4zero
	}

	return link, addr, nil
}

// Add adds new protocol address.
func (a *Addr) Add() error {
	h, err := netnsHandle(a.NetNS)
	if err != nil {
		return err
	}

	defer func() { _ = h.Close() }()

	link, addr, err := a.netlinkAddr(h)
	if err != nil {
		return err
	}

	err = h.AddrAdd(link, addr)
	if err != nil {
		return fmt.Errorf("Failed to add address %q: %w", a.Address.String(), err)
	}

	return nil
}

// Delete removes the protocol address.
func (a *Addr) Delete() error {
	h, err := netnsHandle(a.NetNS)
	if err != nil {
		return err
	}

	defer func() { _ = h.Close() }()

	link, addr, err := a.netlinkAddr(h)
	if err != nil {
		return err
	}

	err = h.AddrDel(link, addr)
	if err != nil {
		return fmt.Errorf("Failed to delete address %q: %w", a.Address.String(), err)
	}

	return nil
}

func (a *Addr) scopeNum() (int, error) {
	var scope netlink.Scope
	switch a.Scope {
	case "global", "universe", "":
		scope = netlink.SCOPE_UNIVERSE
	case "site":
		scope = netlink.SCOPE_SITE
	case "link":
		scope = netlink.SCOPE_LINK
	case "host":
		scope = netlink.SCOPE_HOST
	case "nowhere":
		scope = netlink.SCOPE_NOWHERE
	default:
		return 0, fmt.Errorf("Unknown address scope %q", a.Scope)
	}

	return int(scope), nil
}

// FlushDynamic removes all non-permanent addresses from the device.
func (a *Addr) FlushDynamic() error {
	link, err := linkByName(a.DevName)
	if err != nil {
		return err
	}

	addrs, err := dumpRetry(func() ([]netlink.Addr, error) {
		return netlink.AddrList(link, int(a.Family))
	})
	if err != nil {
		return fmt.Errorf("Failed to get addresses for device %s: %w", a.DevName, err)
	}

	for _, addr := range addrs {
		if addr.Flags&unix.IFA_F_PERMANENT != 0 {
			continue
		}

		err := netlink.AddrDel(link, &addr)
		if err != nil {
			return fmt.Errorf("Failed to delete address %v: %w", addr, err)
		}
	}

	return nil
}

// Flush flushes protocol addresses.
func (a *Addr) Flush() error {
	link, err := linkByName(a.DevName)
	if err != nil {
		return err
	}

	addrs, err := dumpRetry(func() ([]netlink.Addr, error) {
		return netlink.AddrList(link, int(a.Family))
	})
	if err != nil {
		return fmt.Errorf("Failed to get addresses for device %s: %w", a.DevName, err)
	}

	scope, err := a.scopeNum()
	if err != nil {
		return err
	}

	// NOTE: If this becomes a bottleneck, there appears to be support for batching those kind of changes within netlink.

	for _, addr := range addrs {
		if a.Scope != "" && scope != addr.Scope {
			continue
		}

		err := netlink.AddrDel(link, &addr)
		if err != nil {
			return fmt.Errorf("Failed to delete address %v: %w", addr, err)
		}
	}

	return nil
}
