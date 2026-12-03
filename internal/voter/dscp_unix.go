//go:build !windows

package voter

import (
	"net"
	"syscall"
)

// applySocketDSCP sets IPv4 IP_TOS (or IPv6 IPV6_TCLASS) to DSCP << 2 on the UDP socket.
// Best-effort: returns nil if dscp <= 0; callers should treat permission errors as non-fatal.
func applySocketDSCP(conn *net.UDPConn, dscp int, isIPv6 bool) error {
	if conn == nil || dscp <= 0 || dscp > 63 {
		return nil
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	tos := dscp << 2
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		if isIPv6 {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_TCLASS, tos)
		} else {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TOS, tos)
		}
	}); err != nil {
		return err
	}
	return sockErr
}
