//go:build linux

package main

import (
	"net"

	"golang.org/x/sys/unix"
)

// dscpAF41TOS encodes DSCP AF41 (34 << 2 = 0x88) for WMM AC_VI (Video) QoS priority.
const dscpAF41TOS = 34 << 2

// ApplySocketQoS enables TCP_NODELAY and sets IP_TOS/IPV6_TCLASS = AF41 (0x88)
// on the underlying TCP socket for low-jitter WMM AC_VI media delivery.
func ApplySocketQoS(conn net.Conn) error {
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	if err := tcpConn.SetNoDelay(true); err != nil {
		return err
	}
	raw, err := tcpConn.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	ctrlErr := raw.Control(func(fd uintptr) {
		if err := unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, dscpAF41TOS); err != nil {
			if err6 := unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_TCLASS, dscpAF41TOS); err6 != nil {
				sockErr = err
			}
		} else {
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_TCLASS, dscpAF41TOS)
		}
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PRIORITY, 5)
	})
	if ctrlErr != nil {
		return ctrlErr
	}
	return sockErr
}
