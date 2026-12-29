package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

// ownNetworks returns the addresses that programs on this server can connect from: all that the
// kernel has a local route for. That is more than what the interfaces have, for example the
// addresses that a provider passes on to this server.
func ownNetworks() ([]netip.Prefix, error) {
	data, err := syscall.NetlinkRIB(syscall.RTM_GETROUTE, syscall.AF_UNSPEC)
	if err != nil {
		return nil, fmt.Errorf("the local routes: %w", err)
	}
	return localRoutes(data)
}

// localRoutes reads the answer of the kernel to that.
func localRoutes(data []byte) ([]netip.Prefix, error) {
	messages, err := syscall.ParseNetlinkMessage(data)
	if err != nil {
		return nil, fmt.Errorf("the local routes: %w", err)
	}
	var own []netip.Prefix
	done := false
	for _, m := range messages {
		switch m.Header.Type {
		case syscall.NLMSG_DONE:
			done = true
		case syscall.NLMSG_ERROR:
			code := int32(0)
			if len(m.Data) >= 4 {
				code = int32(binary.NativeEndian.Uint32(m.Data))
			}
			return nil, fmt.Errorf("the local routes: %w", syscall.Errno(-code))
		}
		// In struct rtmsg, the second byte is the length of the destination, and the eighth the type.
		if m.Header.Type != syscall.RTM_NEWROUTE || len(m.Data) < syscall.SizeofRtMsg || m.Data[7] != syscall.RTN_LOCAL {
			continue
		}
		attributes, err := syscall.ParseNetlinkRouteAttr(&m)
		if err != nil {
			return nil, fmt.Errorf("the local routes: %w", err)
		}
		for _, attribute := range attributes {
			if attribute.Attr.Type != syscall.RTA_DST {
				continue
			}
			address, ok := netip.AddrFromSlice(attribute.Value)
			network := netip.PrefixFrom(address, int(m.Data[1]))
			if !ok || !network.IsValid() {
				return nil, fmt.Errorf("the local routes: one leads to %x/%d", attribute.Value, m.Data[1])
			}
			own = append(own, network.Masked())
		}
	}
	if !done || len(own) == 0 { // there is always 127.0.0.0/8
		return nil, errors.New("the local routes: the answer of the kernel is not complete")
	}
	return own, nil
}
