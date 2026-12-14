package netx

import "syscall"

// tcpUserTimeout makes the kernel give up on a connection whose sent data has not been acknowledged for 30 seconds,
// instead of retrying for about 15 minutes, so that a connection dropped on the way is found quickly.
func tcpUserTimeout(network, address string, c syscall.RawConn) error {
	const tcpUserTimeoutOpt = 0x12 // TCP_USER_TIMEOUT
	c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeoutOpt, 30000)
	})
	return nil
}
