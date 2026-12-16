// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

package goenet

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cafecito-games/goenet/internal/core"
	"github.com/cafecito-games/goenet/internal/protocol"
)

func TestSendBatchRetrySuffix(t *testing.T) {
	host, sock := newConfiguredTestHost(Config{PeerCount: 2, ChannelLimit: 1})
	first := mustConnectAndVerifyPeer(t, host, sock, "127.0.0.1:9001", 1)
	second := mustConnectAndVerifyPeer(t, host, sock, "127.0.0.1:9002", 2)
	before := sock.WriteCount()
	packets := []OutgoingPacket{
		{Peer: first, Packet: &Packet{Data: []byte("one"), Flags: PacketFlagReliable}},
		{Peer: second, ChannelID: 1, Packet: &Packet{Data: []byte("two")}},
		{Peer: first, Packet: &Packet{Data: []byte("three"), Flags: PacketFlagReliable}},
	}

	queued, err := host.SendBatch(packets)
	require.ErrorIs(t, err, ErrChannelOutOfRange)
	require.Equal(t, 1, queued)
	require.Equal(t, 1, first.raw.OutgoingSendReliableCommands.Len())
	require.Zero(t, second.raw.OutgoingCommands.Len())

	remaining := packets[queued:]
	remaining[0].ChannelID = 0
	queued, err = host.SendBatch(remaining)
	require.NoError(t, err)
	require.Equal(t, 2, queued)
	require.Equal(t, before, sock.WriteCount())
	for _, out := range packets {
		clear(out.Packet.Data)
	}
	require.NoError(t, host.Flush(t.Context()))
	require.Equal(t, before+2, sock.WriteCount())

	write := sock.MustWrite(t, before)
	require.Equal(t, "127.0.0.1:9001", write.Addr.AddrPort().String())
	body := write.Payload[protocol.HeaderSizeWithSentTime:]
	for _, want := range []string{"one", "three"} {
		cmd, _, used, err := protocol.ParseCommand(body)
		require.NoError(t, err)
		reliable, ok := cmd.(protocol.SendReliable)
		require.True(t, ok)
		require.Equal(t, want, string(reliable.Data))
		body = body[used:]
	}
	require.Empty(t, body)

	write = sock.MustWrite(t, before+1)
	require.Equal(t, "127.0.0.1:9002", write.Addr.AddrPort().String())
	_, cmd := mustSingleCommand(t, write.Payload)
	unreliable, ok := cmd.(protocol.SendUnreliable)
	require.True(t, ok)
	require.Equal(t, "two", string(unreliable.Data))
}

func TestSendBatchValidation(t *testing.T) {
	host, sock := newTestHost()
	other, otherSock := newTestHost()
	foreign := mustConnectAndVerifyPeer(t, other, otherSock, "127.0.0.1:9002", 1)
	p := mustConnectAndVerifyPeer(t, host, sock, "127.0.0.1:9001", 1)
	packet := &Packet{Data: []byte("data")}

	n, err := host.SendBatch(nil)
	require.NoError(t, err)
	require.Zero(t, n)
	for _, invalid := range []*Peer{nil, {}, foreign} {
		n, err = host.SendBatch([]OutgoingPacket{{Peer: invalid, Packet: packet}})
		require.ErrorIs(t, err, ErrNilPeer)
		require.Zero(t, n)
	}
	n, err = host.SendBatch([]OutgoingPacket{{Peer: p}})
	require.ErrorIs(t, err, ErrNilPacket)
	require.Zero(t, n)

	host.engine.Reset(p.raw)
	n, err = host.SendBatch([]OutgoingPacket{{Peer: p, Packet: packet}})
	require.ErrorIs(t, err, ErrNilPeer)
	require.Zero(t, n)
	require.Nil(t, p.raw)

	require.NoError(t, host.Close())
	n, err = host.SendBatch([]OutgoingPacket{{Peer: p, Packet: packet}})
	require.ErrorIs(t, err, ErrHostClosed)
	require.Zero(t, n)
}

func TestSendBatchCountsFragmentedPacketOnce(t *testing.T) {
	host, _ := newConfiguredTestHost(Config{PeerCount: 1, ChannelLimit: 2})
	addr, err := core.AddressFromAddrPort(netip.MustParseAddrPort("127.0.0.1:9001"))
	require.NoError(t, err)
	p := host.wrapPeer(host.engine.AddPeer(addr, PeerStateConnected))
	packet := &Packet{Data: make([]byte, 2*int(p.raw.MTU)), Flags: PacketFlagReliable}
	n, err := host.SendBatch([]OutgoingPacket{{Peer: p, ChannelID: 1, Packet: packet}})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Greater(t, p.raw.OutgoingSendReliableCommands.Len(), 1)
	require.Zero(t, p.raw.Channels[0].OutgoingReliableSequenceNumber)
	require.NotZero(t, p.raw.Channels[1].OutgoingReliableSequenceNumber)
}

// BenchmarkConcurrentEnqueue measures 32 reliable submissions per operation.
// Workers share the host mutex but each owns a separate peer queue. No Service
// or Flush runs, so only the owning worker touches its queue between batches.
func BenchmarkConcurrentEnqueue(b *testing.B) {
	for _, method := range []string{"Peer.Send", "Host.SendBatch"} {
		b.Run(method, func(b *testing.B) {
			host, _ := newTestHost()
			addr, err := core.AddressFromAddrPort(netip.MustParseAddrPort("127.0.0.1:9001"))
			require.NoError(b, err)
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				host.mu.Lock()
				p := host.wrapPeer(host.engine.AddPeer(addr, PeerStateConnected))
				host.mu.Unlock()

				packet := &Packet{Data: make([]byte, 64), Flags: PacketFlagReliable}
				batch := make([]OutgoingPacket, 32)
				for i := range batch {
					batch[i] = OutgoingPacket{Peer: p, Packet: packet}
				}
				queue := &p.raw.OutgoingSendReliableCommands
				for pb.Next() {
					if method == "Host.SendBatch" {
						if _, err := host.SendBatch(batch); err != nil {
							b.Error(err)
							return
						}
					} else {
						for _, out := range batch {
							if err := out.Peer.Send(out.ChannelID, out.Packet); err != nil {
								b.Error(err)
								return
							}
						}
					}
					for queue.Len() > 0 {
						queue.Remove(queue.Front())
					}
				}
			})
		})
	}
}

func TestSendBatchRejectedPrefixSkipsPayloadCopies(t *testing.T) {
	host, _ := newTestHost()
	packet := &Packet{Data: make([]byte, 4096)}
	batch := []OutgoingPacket{{Packet: packet}, {Packet: packet}}
	allocs := testing.AllocsPerRun(100, func() {
		if n, err := host.SendBatch(batch); n != 0 || !errors.Is(err, ErrNilPeer) {
			t.Fatalf("SendBatch returned (%d, %v)", n, err)
		}
	})
	require.Zero(t, allocs)
}

func TestSendBatchFragmentsShareSingleSnapshot(t *testing.T) {
	host, sock := newTestHost()
	p := mustConnectAndVerifyPeer(t, host, sock, "127.0.0.1:9001", 1)
	packet := &Packet{Data: make([]byte, 2*int(p.raw.MTU)), Flags: PacketFlagReliable}
	for i := range packet.Data {
		packet.Data[i] = 42
	}
	n, err := host.SendBatch([]OutgoingPacket{{Peer: p, Packet: packet}})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	clear(packet.Data)
	queue := &p.raw.OutgoingSendReliableCommands
	require.Greater(t, queue.Len(), 1)
	snapshot := queue.Front().Value().Packet
	for elem := queue.Front(); elem != nil; elem = elem.Next() {
		cmd := elem.Value()
		require.Same(t, snapshot, cmd.Packet)
		fragment := cmd.Command.Payload.(*protocol.SendFragment)
		require.Same(t, &snapshot.Data[fragment.FragmentOffset], &fragment.Data[0])
		require.Equal(t, byte(42), fragment.Data[0])
	}
}
