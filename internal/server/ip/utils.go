package ip

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// Family can be { FamilyAll, FamilyV4, FamilyV6 }.
type Family int

const (
	// FamilyAll specifies any/all family.
	FamilyAll Family = unix.AF_UNSPEC

	// FamilyV4 specifies the IPv4 family.
	FamilyV4 Family = unix.AF_INET

	// FamilyV6 specifies the IPv6 family.
	FamilyV6 Family = unix.AF_INET6
)

// netnsHandle returns a netlink handle in the network namespace at the path, or in the current one if empty.
func netnsHandle(path string) (*netlink.Handle, error) {
	if path == "" {
		return netlink.NewHandle()
	}

	ns, err := netns.GetFromPath(path)
	if err != nil {
		return nil, fmt.Errorf("Failed to open network namespace %q: %w", path, err)
	}

	defer func() { _ = ns.Close() }()

	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, fmt.Errorf("Failed to get netlink handle in network namespace %q: %w", path, err)
	}

	return h, nil
}

// linkByNameWith looks the link up through the handle, or in the current network namespace if nil.
func linkByNameWith(h *netlink.Handle, name string) (netlink.Link, error) {
	if h == nil {
		return linkByName(name)
	}

	link, err := h.LinkByName(name)
	if err != nil {
		return nil, fmt.Errorf("Failed to get link %q: %w", name, err)
	}

	return link, nil
}

func linkByName(name string) (netlink.Link, error) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, fmt.Errorf("Failed to get link %q: %w", name, err)
	}

	return link, nil
}

// dumpRetry reruns a netlink dump that got interrupted by a concurrent change.
func dumpRetry[T any](dump func() (T, error)) (T, error) {
	var ret T
	var err error

	for range 10 {
		ret, err = dump()
		if !errors.Is(err, netlink.ErrDumpInterrupted) {
			break
		}
	}

	return ret, err
}

func parseHandle(id string) (uint32, error) {
	if id == "root" {
		return netlink.HANDLE_ROOT, nil
	}

	majorStr, minorStr, found := strings.Cut(id, ":")

	if !found {
		return 0, fmt.Errorf("Invalid handle %q", id)
	}

	major, err := strconv.ParseUint(majorStr, 16, 16)
	if err != nil {
		return 0, fmt.Errorf("Invalid handle %q: %w", id, err)
	}

	minor, err := strconv.ParseUint(minorStr, 16, 16)
	if err != nil {
		return 0, fmt.Errorf("Invalid handle %q: %w", id, err)
	}

	return netlink.MakeHandle(uint16(major), uint16(minor)), nil
}

// ParseIPNet parses a CIDR string and returns a *net.IPNet containing both the full address and the netmask,
// Unlike net.ParseCIDR which zeroes out the host part in the returned *net.IPNet and returns the full address separately.
func ParseIPNet(addr string) (*net.IPNet, error) {
	return netlink.ParseIPNet(addr)
}
