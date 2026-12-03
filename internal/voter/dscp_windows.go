//go:build windows

package voter

import (
	"net"
	"syscall"
)

// applySocketDSCP sets IPv4 IP_TOS to DSCP << 2 on Windows UDP sockets (best-effort).
func applySocketDSCP(conn *net.UDPConn, dscp int, isIPv6 bool) error {
	if conn == nil || dscp <= 0 || dscp > 63 || isIPv6 {
		return nil
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	tos := dscp << 2
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_TOS, tos)
	}); err != nil {
		return err
	}
	return sockErr
}
