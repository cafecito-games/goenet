// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

package goenet

import (
	"context"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cafecito-games/goenet/internal/core"
	"github.com/cafecito-games/goenet/internal/testsupport"
	"github.com/stretchr/testify/require"
)

type delayedSocket struct {
	*testsupport.FakeSocket
	delay time.Duration
}

func (s *delayedSocket) ReadPacket(ctx context.Context, buf []byte) (int, core.Address, error) {
	n, addr, err := s.FakeSocket.ReadPacket(ctx, buf)
	if err == nil {
		time.Sleep(s.delay)
	}
	return n, addr, err
}

func TestPeerStatsRejectsReusedSlotBeforeRewrap(t *testing.T) {
	host, sock := newTestHost()
	stale := mustConnectAndVerifyPeer(t, host, sock, "127.0.0.1:9001", 1)
	raw := stale.raw
	host.engine.Reset(raw)
	reused, err := host.engine.Connect(core.Address{}, 1, 2)
	require.NoError(t, err)
	require.Same(t, raw, reused)
	stats, ok := stale.Stats()
	require.False(t, ok)
	require.Zero(t, stats)
}

func TestPeerStatsOverDelayedLossyLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, clientSocket := newTestHost()
		serverSocket := &delayedSocket{testsupport.NewFakeSocket(), 20 * time.Millisecond}
		server, err := newHostWithSocket(Config{PeerCount: 1, ChannelLimit: 1}, serverSocket)
		require.NoError(t, err)
		clientAddr := netip.MustParseAddrPort("127.0.0.1:9001")
		serverAddr := netip.MustParseAddrPort("127.0.0.1:9002")
		// The server blocks in Service for one leg. The client polls after the other.
		toServer := func(want EventType) Event {
			t.Helper()
			serverSocket.QueueInbound(clientAddr, clientSocket.MustWrite(t, clientSocket.WriteCount()-1).Payload)
			event, err := server.Service(t.Context(), time.Second)
			require.NoError(t, err)
			require.Equal(t, want, event.Type)
			return event
		}
		toClient := func(want EventType) {
			t.Helper()
			time.Sleep(serverSocket.delay)
			clientSocket.QueueInbound(serverAddr, serverSocket.MustWrite(t, serverSocket.WriteCount()-1).Payload)
			event, err := client.Service(t.Context(), 0)
			require.NoError(t, err)
			require.Equal(t, want, event.Type)
		}

		outbound, err := client.Connect(serverAddr.String(), 1, 0)
		require.NoError(t, err)
		require.NoError(t, client.Flush(t.Context()))
		toServer(EventNone)
		toClient(EventConnect)
		// VERIFY_CONNECT is inbound traffic, but the client has no RTT sample yet.
		initial, ok := outbound.Stats()
		require.True(t, ok)
		require.Equal(t, PeerStats{RoundTripTime: 500 * time.Millisecond}, initial)

		inbound := toServer(EventConnect).Peer
		first, ok := inbound.Stats()
		require.True(t, ok)
		require.True(t, first.RTTMeasured)
		require.Equal(t, 2*serverSocket.delay, first.RoundTripTime)
		require.Equal(t, serverSocket.delay, first.RoundTripTimeVariance)

		// Drop one reliable datagram. Only deliver the retransmission.
		packet := &Packet{Data: []byte("ping"), Flags: PacketFlagReliable}
		require.NoError(t, inbound.Send(0, packet))
		require.NoError(t, server.Flush(t.Context()))
		beforeRetry := serverSocket.WriteCount()
		time.Sleep(200 * time.Millisecond)
		_, err = server.Service(t.Context(), 0)
		require.NoError(t, err)
		require.Equal(t, beforeRetry+1, serverSocket.WriteCount())
		toClient(EventReceive)
		toServer(EventNone)
		pending, ok := inbound.Stats()
		require.True(t, ok)
		require.False(t, pending.PacketLossMeasured)

		time.Sleep(10 * time.Second)
		_, err = server.Service(t.Context(), 0)
		require.NoError(t, err)
		lossy, ok := inbound.Stats()
		require.True(t, ok)
		require.True(t, lossy.PacketLossMeasured)
		// One timeout in three sends (verify, original, retry), weighted by 1/8.
		require.InDelta(t, 1.0/24, lossy.PacketLoss, 1.0/65536)

		serverSocket.delay = 40 * time.Millisecond
		for range 32 {
			require.NoError(t, inbound.Send(0, packet))
			require.NoError(t, server.Flush(t.Context()))
			toClient(EventReceive)
			toServer(EventNone)
		}
		time.Sleep(10 * time.Second)
		_, err = server.Service(t.Context(), 0)
		require.NoError(t, err)
		final, ok := inbound.Stats()
		require.True(t, ok)
		// ENet's integer RTT adjustment rounds down to zero below 8 ms.
		require.InDelta(t, (2 * serverSocket.delay).Milliseconds(), final.RoundTripTime.Milliseconds(), 7)
		require.InDelta(t, lossy.PacketLoss*7/8, final.PacketLoss, 1.0/65536)
	})
}
