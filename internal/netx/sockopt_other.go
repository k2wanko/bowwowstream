//go:build !linux

package netx

import "syscall"

func tcpUserTimeout(network, address string, c syscall.RawConn) error { return nil }
