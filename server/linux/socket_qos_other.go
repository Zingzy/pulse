//go:build !linux && !darwin

package main

import "net"

const dscpAF41TOS = 34 << 2

func ApplySocketQoS(conn net.Conn) error {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		return tcpConn.SetNoDelay(true)
	}
	return nil
}
