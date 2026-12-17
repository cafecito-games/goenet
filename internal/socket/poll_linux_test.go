// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

package socket

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLinuxPollDoesNotArmDeadline(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1"} {
		t.Run(ip, func(t *testing.T) {
			conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(ip)})
			require.NoError(t, err)
			defer conn.Close()
			sock := NewUDP(conn, nil)
			sock.setReadDeadline = func(time.Time) error { t.Fatal("a poll must not arm a read timer"); return nil }
			ctx := WithNonblockingRead(t.Context())
			buf := make([]byte, 32)
			_, _, err = sock.ReadPacket(ctx, buf)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			addr := conn.LocalAddr().(*net.UDPAddr).AddrPort()
			for _, msg := range []string{"first", "", "last"} {
				_, err = conn.WriteToUDPAddrPort([]byte(msg), addr)
				require.NoError(t, err)
			}
			for _, msg := range []string{"first", "", "last"} {
				n, source, err := sock.ReadPacket(ctx, buf)
				require.NoError(t, err)
				require.Equal(t, addr, source.AddrPort())
				require.Equal(t, msg, string(buf[:n]))
			}
			_, _, err = sock.ReadPacket(ctx, buf)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NoError(t, conn.Close())
			_, _, err = sock.ReadPacket(ctx, buf)
			require.ErrorIs(t, err, net.ErrClosed)
		})
	}
}
