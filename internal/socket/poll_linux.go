// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

package socket

import (
	"context"
	"net"
	"net/netip"
	"syscall"

	"github.com/cafecito-games/goenet/internal/core"
)

// Service holds the host mutex while draining UDP. A future deadline
// on every poll lets arriving packets extend that critical section.
// Control keeps the descriptor alive but never waits for readability.
func newPollReader(conn *net.UDPConn) func([]byte) (int, core.Address, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil
	}
	return func(buf []byte) (int, core.Address, error) {
		var n int
		var from syscall.Sockaddr
		var readErr error
		err := raw.Control(func(fd uintptr) {
			for {
				n, from, readErr = syscall.Recvfrom(int(fd), buf, syscall.MSG_DONTWAIT) //nolint:gosec // Linux descriptors are nonnegative C ints.
				if readErr != syscall.EINTR {
					return
				}
			}
		})
		if err != nil {
			return 0, core.Address{}, err
		}
		if readErr == syscall.EAGAIN {
			return 0, core.Address{}, context.DeadlineExceeded
		}
		if readErr != nil {
			return 0, core.Address{}, readErr
		}
		var addr netip.AddrPort
		var scope uint32
		switch a := from.(type) {
		case *syscall.SockaddrInet4:
			addr = netip.AddrPortFrom(netip.AddrFrom4(a.Addr), uint16(a.Port)) //nolint:gosec // The kernel supplies a 16-bit UDP port.
		case *syscall.SockaddrInet6:
			addr = netip.AddrPortFrom(netip.AddrFrom16(a.Addr).Unmap(), uint16(a.Port)) //nolint:gosec // The kernel supplies a 16-bit UDP port.
			scope = a.ZoneId
		default:
			return 0, core.Address{}, syscall.EAFNOSUPPORT
		}
		source, err := core.NewAddress(addr, scope)
		return n, source, err
	}
}
