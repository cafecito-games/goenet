// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/netip"
	"strings"
	"testing"

	"github.com/cafecito-games/goenet/internal/core"
	ipeer "github.com/cafecito-games/goenet/internal/peer"
	iprotocol "github.com/cafecito-games/goenet/internal/protocol"
	isocket "github.com/cafecito-games/goenet/internal/socket"
	"github.com/cafecito-games/goenet/internal/testsupport"
	"github.com/stretchr/testify/require"
)

func TestReliableSendQueuesAcknowledgeableCommand(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{Data: []byte("abc"), Flags: core.PacketFlagReliable}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}
	if got := peer.SentReliableCount(); got != 1 {
		t.Fatalf("SentReliableCount = %d", got)
	}
	if sock.WriteCount() != 0 {
		t.Fatalf("writes before flush = %d", sock.WriteCount())
	}

	cmd := peer.mustOutgoingSendReliable(t)
	if cmd.Command.Header.Command != iprotocol.CommandSendReliable {
		t.Fatalf("command = %v", cmd.Command.Header.Command)
	}
	if cmd.Command.Header.Flags != iprotocol.CommandFlagAcknowledge {
		t.Fatalf("flags = 0x%02x", cmd.Command.Header.Flags)
	}
	if cmd.ReliableSequenceNumber != 1 {
		t.Fatalf("reliable sequence = %d", cmd.ReliableSequenceNumber)
	}
	if cmd.UnreliableSequenceNumber != 0 {
		t.Fatalf("unreliable sequence = %d", cmd.UnreliableSequenceNumber)
	}
}

func TestUnreliableSendDoesNotAdvanceReliableCounters(t *testing.T) {
	host, _ := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{Data: []byte("abc")}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}

	if got := peer.SentReliableCount(); got != 0 {
		t.Fatalf("SentReliableCount = %d", got)
	}
	if got := peer.OutgoingCount(); got != 1 {
		t.Fatalf("OutgoingCount = %d", got)
	}

	cmd := peer.mustOutgoing(t)
	if cmd.Command.Header.Command != iprotocol.CommandSendUnreliable {
		t.Fatalf("command = %v", cmd.Command.Header.Command)
	}
	if cmd.Command.Header.Flags != 0 {
		t.Fatalf("flags = 0x%02x", cmd.Command.Header.Flags)
	}
	if cmd.ReliableSequenceNumber != 0 {
		t.Fatalf("reliable sequence = %d", cmd.ReliableSequenceNumber)
	}
	if cmd.UnreliableSequenceNumber != 1 {
		t.Fatalf("unreliable sequence = %d", cmd.UnreliableSequenceNumber)
	}
	if got := peer.Raw.Channels[0].OutgoingReliableSequenceNumber; got != 0 {
		t.Fatalf("channel reliable sequence = %d", got)
	}
}

func TestSendRejectsInvalidInputs(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(t *testing.T, host *Host) (*ipeer.Peer, uint8, *core.Packet)
		wantErr error
	}{
		{
			name: "nil peer",
			arrange: func(t *testing.T, host *Host) (*ipeer.Peer, uint8, *core.Packet) {
				t.Helper()
				return nil, 0, &core.Packet{Data: []byte("abc")}
			},
			wantErr: ErrNilPeer,
		},
		{
			name: "nil packet",
			arrange: func(t *testing.T, host *Host) (*ipeer.Peer, uint8, *core.Packet) {
				t.Helper()
				return mustConnectedPeer(t, host), 0, nil
			},
			wantErr: ErrNilPacket,
		},
		{
			name: "peer not connected",
			arrange: func(t *testing.T, host *Host) (*ipeer.Peer, uint8, *core.Packet) {
				t.Helper()
				raw := mustConnectedPeer(t, host)
				raw.State = core.PeerStateDisconnected
				return raw, 0, &core.Packet{Data: []byte("abc")}
			},
			wantErr: ErrPeerNotConnected,
		},
		{
			name: "channel out of range",
			arrange: func(t *testing.T, host *Host) (*ipeer.Peer, uint8, *core.Packet) {
				t.Helper()
				return mustConnectedPeer(t, host), 1, &core.Packet{Data: []byte("abc")}
			},
			wantErr: ErrChannelOutOfRange,
		},
		{
			name: "packet too large",
			arrange: func(t *testing.T, host *Host) (*ipeer.Peer, uint8, *core.Packet) {
				t.Helper()
				host.config.MaximumPacketSize = 3
				return mustConnectedPeer(t, host), 0, &core.Packet{Data: []byte("four")}
			},
			wantErr: ErrPacketTooLarge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, _ := newTestHost(t)
			raw, channelID, packet := tt.arrange(t, host)

			err := host.Send(raw, channelID, packet)

			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestFlushWritesOnlyWhenCommandsAreQueued(t *testing.T) {
	host, sock := newTestHost(t)

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sock.WriteCount(); got != 0 {
		t.Fatalf("writes after empty flush = %d", got)
	}

	peer := &testPeer{Raw: mustConnectedPeer(t, host)}
	packet := &core.Packet{Data: []byte("abc"), Flags: core.PacketFlagReliable}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sock.WriteCount(); got != 1 {
		t.Fatalf("writes after queued flush = %d", got)
	}
}

func TestFlushWithoutReliableCommandsOmitsSentTimeMetadata(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{Data: []byte("abc")}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}
	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	write := sock.MustWrite(t, 0)
	header, err := iprotocol.ParseHeader(write.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if header.Flags != 0 {
		t.Fatalf("header flags = 0x%04x", header.Flags)
	}
	if header.SentTime != 0 {
		t.Fatalf("header sent time = %d", header.SentTime)
	}
	if header.PeerID != peer.Raw.OutgoingPeerID {
		t.Fatalf("header peer id = %d", header.PeerID)
	}
	if header.SessionID != peer.Raw.OutgoingSessionID {
		t.Fatalf("header session id = %d", header.SessionID)
	}

	if got := write.Payload[2]; iprotocol.Command(got&byte(iprotocol.CommandMask)) != iprotocol.CommandSendUnreliable {
		t.Fatalf("wire command = 0x%02x", got)
	}
	if got := binary.BigEndian.Uint16(write.Payload[4:6]); got != 0 {
		t.Fatalf("wire reliable sequence = %d", got)
	}
	if got := binary.BigEndian.Uint16(write.Payload[6:8]); got != 1 {
		t.Fatalf("wire unreliable sequence = %d", got)
	}
}

func TestFlushMovesReliableCommandsInFlightWithWireMetadata(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{Data: []byte("abc"), Flags: core.PacketFlagReliable}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}
	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := peer.SentReliableCount(); got != 0 {
		t.Fatalf("queued reliable count = %d", got)
	}
	if got := peer.InFlightReliableCount(); got != 1 {
		t.Fatalf("in-flight reliable count = %d", got)
	}

	cmd := peer.mustInFlightReliable(t)
	if cmd.SendAttempts != 1 {
		t.Fatalf("send attempts = %d", cmd.SendAttempts)
	}
	if cmd.SentTime != 77 {
		t.Fatalf("sent time = %d", cmd.SentTime)
	}
	if cmd.RoundTripTimeout != 500 {
		t.Fatalf("round trip timeout = %d", cmd.RoundTripTimeout)
	}

	write := sock.MustWrite(t, 0)
	header, err := iprotocol.ParseHeader(write.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if header.Flags != iprotocol.HeaderFlagSentTime {
		t.Fatalf("header flags = 0x%04x", header.Flags)
	}
	if header.SentTime != 77 {
		t.Fatalf("header sent time = %d", header.SentTime)
	}
	if header.PeerID != peer.Raw.OutgoingPeerID {
		t.Fatalf("header peer id = %d", header.PeerID)
	}
	if header.SessionID != peer.Raw.OutgoingSessionID {
		t.Fatalf("header session id = %d", header.SessionID)
	}

	if got := write.Payload[4]; iprotocol.Command(got&byte(iprotocol.CommandMask)) != iprotocol.CommandSendReliable {
		t.Fatalf("wire command = 0x%02x", got)
	}
	if got := write.Payload[5]; got != 0 {
		t.Fatalf("wire channel id = %d", got)
	}
	if got := binary.BigEndian.Uint16(write.Payload[6:8]); got != 1 {
		t.Fatalf("wire reliable sequence = %d", got)
	}
	if got := binary.BigEndian.Uint16(write.Payload[8:10]); got != uint16(len(packet.Data)) {
		t.Fatalf("wire data length = %d", got)
	}
	if got := string(write.Payload[10:]); got != "abc" {
		t.Fatalf("wire payload = %q", got)
	}
}

func TestFlushMovesAckCommandFromGeneralQueueInFlightWithWireMetadata(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	peer.Raw.OutgoingReliableSequenceNumber = 8
	err := host.queueOutgoingControlCommand(peer.Raw, ipeer.Command{
		Header: ipeer.Header{
			Command:   iprotocol.CommandPing,
			ChannelID: 0xff,
			Flags:     iprotocol.CommandFlagAcknowledge,
		},
		Payload: &protocolCommand{
			command:   iprotocol.CommandPing,
			flags:     iprotocol.CommandFlagAcknowledge,
			channelID: 0xff,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := peer.OutgoingCount(); got != 0 {
		t.Fatalf("OutgoingCount = %d", got)
	}
	if got := peer.InFlightReliableCount(); got != 1 {
		t.Fatalf("InFlightReliableCount = %d", got)
	}

	cmd := peer.mustInFlightReliable(t)
	if cmd.Command.Header.Command != iprotocol.CommandPing {
		t.Fatalf("command = %v", cmd.Command.Header.Command)
	}
	if cmd.Command.Header.Flags != iprotocol.CommandFlagAcknowledge {
		t.Fatalf("flags = 0x%02x", cmd.Command.Header.Flags)
	}
	if cmd.ReliableSequenceNumber != 9 {
		t.Fatalf("reliable sequence = %d", cmd.ReliableSequenceNumber)
	}
	if cmd.SendAttempts != 1 {
		t.Fatalf("send attempts = %d", cmd.SendAttempts)
	}
	if cmd.SentTime != 77 {
		t.Fatalf("sent time = %d", cmd.SentTime)
	}
	if cmd.RoundTripTimeout != 500 {
		t.Fatalf("round trip timeout = %d", cmd.RoundTripTimeout)
	}

	write := sock.MustWrite(t, 0)
	header, err := iprotocol.ParseHeader(write.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if header.Flags != iprotocol.HeaderFlagSentTime {
		t.Fatalf("header flags = 0x%04x", header.Flags)
	}
	if header.SentTime != 77 {
		t.Fatalf("header sent time = %d", header.SentTime)
	}
	if header.PeerID != peer.Raw.OutgoingPeerID {
		t.Fatalf("header peer id = %d", header.PeerID)
	}
	if header.SessionID != peer.Raw.OutgoingSessionID {
		t.Fatalf("header session id = %d", header.SessionID)
	}
}

func TestReliableSendQueuesFragmentsWhenPacketExceedsPeerMTU(t *testing.T) {
	host, _ := newSizedTestHost(t, 60)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{
		Data:  bytesOfLen(80, 'x'),
		Flags: core.PacketFlagReliable,
	}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}
	if got := peer.OutgoingCount(); got != 0 {
		t.Fatalf("OutgoingCount = %d", got)
	}
	if got := peer.SentReliableCount(); got != 3 {
		t.Fatalf("SentReliableCount = %d", got)
	}

	reliableSequence := uint16(1)
	offset := uint32(0)
	for elem := peer.Raw.OutgoingSendReliableCommands.Front(); elem != nil; elem = elem.Next() {
		cmd := elem.Value()
		if cmd.Command.Header.Command != iprotocol.CommandSendFragment {
			t.Fatalf("command = %v", cmd.Command.Header.Command)
		}
		payload, ok := cmd.Command.Payload.(*iprotocol.SendFragment)
		if !ok {
			t.Fatalf("payload type = %T", cmd.Command.Payload)
		}
		if cmd.ReliableSequenceNumber != reliableSequence {
			t.Fatalf("reliable sequence = %d, want %d", cmd.ReliableSequenceNumber, reliableSequence)
		}
		if payload.StartSequenceNumber != 1 {
			t.Fatalf("start sequence = %d", payload.StartSequenceNumber)
		}
		if payload.FragmentCount != 3 {
			t.Fatalf("fragment count = %d", payload.FragmentCount)
		}
		if payload.FragmentNumber != uint32(reliableSequence-1) {
			t.Fatalf("fragment number = %d", payload.FragmentNumber)
		}
		if payload.TotalLength != uint32(len(packet.Data)) {
			t.Fatalf("total length = %d", payload.TotalLength)
		}
		if payload.FragmentOffset != offset {
			t.Fatalf("fragment offset = %d, want %d", payload.FragmentOffset, offset)
		}
		offset += uint32(len(payload.Data))
		reliableSequence++
	}
}

func TestReliableSendRejectsFragmentationThatWouldWrapReliableSequenceSpace(t *testing.T) {
	host, _ := newSizedTestHost(t, 60)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}
	peer.Raw.Channels[0].OutgoingReliableSequenceNumber = math.MaxUint16 - 1

	packet := &core.Packet{
		Data:  bytesOfLen(80, 'x'),
		Flags: core.PacketFlagReliable,
	}
	err := host.Send(peer.Raw, 0, packet)
	if err == nil {
		t.Fatal("expected reliable fragmentation sequence error")
	}
	if !strings.Contains(err.Error(), "reliable sequence space") {
		t.Fatalf("error = %v", err)
	}
	if got := peer.OutgoingCount(); got != 0 {
		t.Fatalf("OutgoingCount = %d", got)
	}
	if got := peer.SentReliableCount(); got != 0 {
		t.Fatalf("SentReliableCount = %d", got)
	}
}

func TestUnreliableSendFragmentsPacketsExceedingMTU(t *testing.T) {
	host, _ := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{
		Data: bytesOfLen(int(peer.Raw.MTU)+512, 'x'),
	}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatalf("Send returned %v", err)
	}
	if got := peer.OutgoingCount(); got < 2 {
		t.Fatalf("OutgoingCount = %d, want >= 2 fragments", got)
	}
	if got := peer.SentReliableCount(); got != 0 {
		t.Fatalf("SentReliableCount = %d", got)
	}
}

func TestUnreliableSendRejectsUnsequencedPacketAboveMTU(t *testing.T) {
	host, _ := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{
		Data:  bytesOfLen(int(peer.Raw.MTU)+1, 'x'),
		Flags: core.PacketFlagUnsequenced,
	}
	err := host.Send(peer.Raw, 0, packet)
	if err == nil {
		t.Fatal("expected oversize unsequenced error")
	}
	if !errors.Is(err, ErrNoFragmentation) {
		t.Fatalf("error = %v, want ErrNoFragmentation", err)
	}
}

func TestUnreliableSendRejectsTinyMTUTooSmallToFragment(t *testing.T) {
	host, _ := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}
	peer.Raw.MTU = 20

	err := host.Send(peer.Raw, 0, &core.Packet{
		Data: bytesOfLen(11, 'x'),
	})
	if err == nil {
		t.Fatal("expected fragmentation MTU error")
	}
	if !errors.Is(err, ErrNoFragmentation) {
		t.Fatalf("error = %v, want ErrNoFragmentation", err)
	}
}

func TestFlushStopsBeforeExceedingMTUBudget(t *testing.T) {
	host, sock := newSizedTestHost(t, 20)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	first := &core.Packet{Data: []byte("1234567890")}
	second := &core.Packet{Data: []byte("abcdefghij")}
	if err := host.Send(peer.Raw, 0, first); err != nil {
		t.Fatal(err)
	}
	if err := host.Send(peer.Raw, 0, second); err != nil {
		t.Fatal(err)
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := sock.WriteCount(); got != 2 {
		t.Fatalf("WriteCount after flush = %d", got)
	}

	firstWrite := sock.MustWrite(t, 0)
	if len(firstWrite.Payload) != 20 {
		t.Fatalf("first datagram length = %d", len(firstWrite.Payload))
	}
	if got := countWireCommands(t, firstWrite.Payload); got != 1 {
		t.Fatalf("first datagram command count = %d", got)
	}
	secondWrite := sock.MustWrite(t, 1)
	if len(secondWrite.Payload) != 20 {
		t.Fatalf("second datagram length = %d", len(secondWrite.Payload))
	}
	if got := countWireCommands(t, secondWrite.Payload); got != 1 {
		t.Fatalf("second datagram command count = %d", got)
	}
	if got := peer.OutgoingCount(); got != 0 {
		t.Fatalf("OutgoingCount after flush = %d", got)
	}
}

func TestFlushStopsAtMaximumCommandCount(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	for i := 0; i < int(iprotocol.MaximumPacketCommands)+1; i++ {
		if err := host.Send(peer.Raw, 0, &core.Packet{Data: []byte{'a' + byte(i%26)}}); err != nil {
			t.Fatal(err)
		}
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := sock.WriteCount(); got != 2 {
		t.Fatalf("WriteCount after flush = %d", got)
	}
	if got := countWireCommands(t, sock.MustWrite(t, 0).Payload); got != int(iprotocol.MaximumPacketCommands) {
		t.Fatalf("first datagram command count = %d", got)
	}
	if got := countWireCommands(t, sock.MustWrite(t, 1).Payload); got != 1 {
		t.Fatalf("second datagram command count = %d", got)
	}
	if got := peer.OutgoingCount(); got != 0 {
		t.Fatalf("OutgoingCount after flush = %d", got)
	}
}

func TestFlushMergesQueuesByQueueTime(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	if err := host.Send(peer.Raw, 0, &core.Packet{Data: []byte("r1"), Flags: core.PacketFlagReliable}); err != nil {
		t.Fatal(err)
	}
	if err := host.Send(peer.Raw, 0, &core.Packet{Data: []byte("u2")}); err != nil {
		t.Fatal(err)
	}
	if err := host.Send(peer.Raw, 0, &core.Packet{Data: []byte("r3"), Flags: core.PacketFlagReliable}); err != nil {
		t.Fatal(err)
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	commands := parseWireCommands(t, sock.MustWrite(t, 0).Payload)
	if len(commands) != 3 {
		t.Fatalf("wire command count = %d", len(commands))
	}
	if got := string(commands[0].payload); got != "r1" {
		t.Fatalf("command 0 payload = %q", got)
	}
	if got := string(commands[1].payload); got != "u2" {
		t.Fatalf("command 1 payload = %q", got)
	}
	if got := string(commands[2].payload); got != "r3" {
		t.Fatalf("command 2 payload = %q", got)
	}
}

func TestFlushDoesNotMutateQueuesWhenContextCanceled(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{Data: []byte("abc"), Flags: core.PacketFlagReliable}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := host.Flush(ctx)
	if err == nil {
		t.Fatal("expected flush error")
	}
	if got := sock.WriteCount(); got != 0 {
		t.Fatalf("WriteCount = %d", got)
	}
	if got := peer.SentReliableCount(); got != 1 {
		t.Fatalf("SentReliableCount = %d", got)
	}
	if got := peer.InFlightReliableCount(); got != 0 {
		t.Fatalf("InFlightReliableCount = %d", got)
	}

	cmd := peer.mustOutgoingSendReliable(t)
	if cmd.SendAttempts != 0 {
		t.Fatalf("send attempts = %d", cmd.SendAttempts)
	}
	if cmd.SentTime != 0 {
		t.Fatalf("sent time = %d", cmd.SentTime)
	}
	if cmd.RoundTripTimeout != 0 {
		t.Fatalf("round trip timeout = %d", cmd.RoundTripTimeout)
	}
}

func TestFlushDoesNotMutateQueuesWhenWriteFails(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	packet := &core.Packet{Data: []byte("abc"), Flags: core.PacketFlagReliable}
	if err := host.Send(peer.Raw, 0, packet); err != nil {
		t.Fatal(err)
	}
	sock.SetWriteError(assertErr("write failed"))

	err := host.Flush(context.Background())
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("error = %v", err)
	}
	if got := sock.WriteCount(); got != 0 {
		t.Fatalf("WriteCount = %d", got)
	}
	if got := peer.SentReliableCount(); got != 1 {
		t.Fatalf("SentReliableCount = %d", got)
	}
	if got := peer.InFlightReliableCount(); got != 0 {
		t.Fatalf("InFlightReliableCount = %d", got)
	}

	cmd := peer.mustOutgoingSendReliable(t)
	if cmd.SendAttempts != 0 {
		t.Fatalf("send attempts = %d", cmd.SendAttempts)
	}
	if cmd.SentTime != 0 {
		t.Fatalf("sent time = %d", cmd.SentTime)
	}
	if cmd.RoundTripTimeout != 0 {
		t.Fatalf("round trip timeout = %d", cmd.RoundTripTimeout)
	}
}

func TestFlushErrorsWhenQueuedCommandCannotFitWithinPeerMTU(t *testing.T) {
	host, sock := newSizedTestHost(t, 7)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	err := host.queueOutgoingControlCommand(peer.Raw, ipeer.Command{
		Header: ipeer.Header{
			Command:   iprotocol.CommandPing,
			ChannelID: 0xff,
			Flags:     iprotocol.CommandFlagAcknowledge,
		},
		Payload: &protocolCommand{
			command:   iprotocol.CommandPing,
			flags:     iprotocol.CommandFlagAcknowledge,
			channelID: 0xff,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	err = host.Flush(context.Background())
	if err == nil {
		t.Fatal("expected unsendable command error")
	}
	if !errors.Is(err, ErrCommandExceedsMTU) {
		t.Fatalf("error = %v", err)
	}
	if got := sock.WriteCount(); got != 0 {
		t.Fatalf("WriteCount = %d", got)
	}
	if got := peer.OutgoingCount(); got != 1 {
		t.Fatalf("OutgoingCount = %d", got)
	}
	if got := peer.InFlightReliableCount(); got != 0 {
		t.Fatalf("InFlightReliableCount = %d", got)
	}

	cmd := peer.mustOutgoing(t)
	if cmd.SendAttempts != 0 {
		t.Fatalf("send attempts = %d", cmd.SendAttempts)
	}
	if cmd.SentTime != 0 {
		t.Fatalf("sent time = %d", cmd.SentTime)
	}
	if cmd.RoundTripTimeout != 0 {
		t.Fatalf("round trip timeout = %d", cmd.RoundTripTimeout)
	}
}

func TestFlushPreservesQueueStateWhenLaterQueuedCommandCannotFitWithinPeerMTU(t *testing.T) {
	host, sock := newSizedTestHost(t, 10)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	if err := host.queueOutgoingControlCommand(peer.Raw, ipeer.Command{
		Header: ipeer.Header{
			Command:   iprotocol.CommandPing,
			ChannelID: 0xff,
			Flags:     iprotocol.CommandFlagAcknowledge,
		},
		Payload: &protocolCommand{
			command:   iprotocol.CommandPing,
			flags:     iprotocol.CommandFlagAcknowledge,
			channelID: 0xff,
		},
	}); err != nil {
		t.Fatal(err)
	}
	err := host.queueOutgoingControlCommand(peer.Raw, ipeer.Command{
		Header: ipeer.Header{
			Command:   iprotocol.CommandPing,
			ChannelID: 0xff,
			Flags:     iprotocol.CommandFlagAcknowledge,
		},
		Payload: &sizedProtocolCommand{
			protocolCommand: protocolCommand{
				command:   iprotocol.CommandPing,
				flags:     iprotocol.CommandFlagAcknowledge,
				channelID: 0xff,
			},
			extra: []byte("xyz"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	err = host.Flush(context.Background())
	if err == nil {
		t.Fatal("expected unsendable command error")
	}
	if !errors.Is(err, ErrCommandExceedsMTU) {
		t.Fatalf("error = %v", err)
	}
	if got := sock.WriteCount(); got != 0 {
		t.Fatalf("WriteCount = %d", got)
	}
	if got := peer.SentReliableCount(); got != 0 {
		t.Fatalf("SentReliableCount = %d", got)
	}
	if got := peer.OutgoingCount(); got != 2 {
		t.Fatalf("OutgoingCount = %d", got)
	}
	if got := peer.InFlightReliableCount(); got != 0 {
		t.Fatalf("InFlightReliableCount = %d", got)
	}

	for elem := peer.Raw.OutgoingCommands.Front(); elem != nil; elem = elem.Next() {
		control := elem.Value()
		if control.SendAttempts != 0 {
			t.Fatalf("control send attempts = %d", control.SendAttempts)
		}
		if control.SentTime != 0 {
			t.Fatalf("control sent time = %d", control.SentTime)
		}
	}
}

func TestUnsequencedSendQueuesOutboundCommandAndFlushes(t *testing.T) {
	host, sock := newTestHost(t)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	err := host.Send(peer.Raw, 0, &core.Packet{
		Data:  []byte("abc"),
		Flags: core.PacketFlagUnsequenced,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := peer.OutgoingCount(); got != 1 {
		t.Fatalf("OutgoingCount = %d", got)
	}
	if got := peer.SentReliableCount(); got != 0 {
		t.Fatalf("SentReliableCount = %d", got)
	}
	if got := peer.Raw.Channels[0].OutgoingUnreliableSequenceNumber; got != 0 {
		t.Fatalf("channel unreliable sequence = %d", got)
	}
	if got := peer.Raw.OutgoingReliableSequenceNumber; got != 0 {
		t.Fatalf("peer reliable sequence = %d", got)
	}
	if got := peer.Raw.OutgoingUnsequencedGroup; got != 1 {
		t.Fatalf("peer unsequenced group = %d", got)
	}

	cmd := peer.mustOutgoing(t)
	if cmd.Command.Header.Command != iprotocol.CommandSendUnsequenced {
		t.Fatalf("command = %v", cmd.Command.Header.Command)
	}
	if cmd.Command.Header.Flags != iprotocol.CommandFlagUnsequenced {
		t.Fatalf("flags = 0x%02x", cmd.Command.Header.Flags)
	}
	if cmd.ReliableSequenceNumber != 0 {
		t.Fatalf("reliable sequence = %d", cmd.ReliableSequenceNumber)
	}
	if cmd.UnreliableSequenceNumber != 0 {
		t.Fatalf("unreliable sequence = %d", cmd.UnreliableSequenceNumber)
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	write := sock.MustWrite(t, 0)
	header, err := iprotocol.ParseHeader(write.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if header.Flags != 0 {
		t.Fatalf("header flags = 0x%04x", header.Flags)
	}
	if got := write.Payload[2]; iprotocol.Command(got&byte(iprotocol.CommandMask)) != iprotocol.CommandSendUnsequenced {
		t.Fatalf("wire command = 0x%02x", got)
	}
	if got := write.Payload[2] &^ byte(iprotocol.CommandMask); got != byte(iprotocol.CommandFlagUnsequenced) {
		t.Fatalf("wire command flags = 0x%02x", got)
	}
	if got := binary.BigEndian.Uint16(write.Payload[4:6]); got != 0 {
		t.Fatalf("wire reliable sequence = %d", got)
	}
	if got := binary.BigEndian.Uint16(write.Payload[6:8]); got != 1 {
		t.Fatalf("wire unsequenced group = %d", got)
	}
	if got := string(write.Payload[10:]); got != "abc" {
		t.Fatalf("wire payload = %q", got)
	}
}

func TestFlushCapsDatagramsPerCall(t *testing.T) {
	host, sock := newSizedTestHost(t, 24)
	peer := &testPeer{Raw: mustConnectedPeer(t, host)}

	for i := 0; i < int(iprotocol.MaximumPacketCommands)+1; i++ {
		if err := host.Send(peer.Raw, 0, &core.Packet{Data: []byte("1234567890")}); err != nil {
			t.Fatal(err)
		}
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := sock.WriteCount(), int(iprotocol.MaximumPacketCommands); got != want {
		t.Fatalf("first Flush() wrote %d datagrams, want %d", got, want)
	}
	if got := peer.OutgoingCount(); got != 1 {
		t.Fatalf("remaining queued commands after first Flush = %d, want 1", got)
	}

	if err := host.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sock.WriteCount(); got != int(iprotocol.MaximumPacketCommands)+1 {
		t.Fatalf("total writes after second Flush = %d, want %d", got, int(iprotocol.MaximumPacketCommands)+1)
	}
}

func TestCommandWireSizePrefersExplicitWireSizer(t *testing.T) {
	cmd := &ipeer.OutgoingCommand{
		Command: ipeer.Command{
			Header: ipeer.Header{Command: iprotocol.CommandPing, ChannelID: 0},
			Payload: wireSizedOnlyCommand{
				size: 17,
			},
		},
	}

	if got := commandWireSize(cmd); got != 17 {
		t.Fatalf("commandWireSize() = %d, want 17", got)
	}
}

func newTestHost(t *testing.T) (*Host, *testsupport.FakeSocket) {
	t.Helper()

	addr, err := core.NewAddress(netip.MustParseAddrPort("127.0.0.1:9001"), 0)
	if err != nil {
		t.Fatal(err)
	}

	cfg := core.DefaultConfig()
	cfg.ChannelLimit = 1

	sock := testsupport.NewFakeSocket()
	host := NewHost(cfg, sock, 77)
	host.AddPeer(addr, core.PeerStateConnected)
	return host, sock
}

func mustConnectedPeer(t *testing.T, host *Host) *ipeer.Peer {
	t.Helper()

	for _, p := range host.peers {
		if p.State == core.PeerStateConnected {
			return p
		}
	}

	t.Fatal("expected connected peer")
	return nil
}

func newSizedTestHost(t *testing.T, mtu uint32) (*Host, *testsupport.FakeSocket) {
	t.Helper()

	addr, err := core.NewAddress(netip.MustParseAddrPort("127.0.0.1:9001"), 0)
	if err != nil {
		t.Fatal(err)
	}

	cfg := core.DefaultConfig()
	cfg.ChannelLimit = 1
	cfg.MTU = mtu

	sock := testsupport.NewFakeSocket()
	host := NewHost(cfg, sock, 77)
	host.AddPeer(addr, core.PeerStateConnected)
	return host, sock
}

func countWireCommands(t *testing.T, payload []byte) int {
	t.Helper()

	return len(parseWireCommands(t, payload))
}

type wireCommand struct {
	command iprotocol.Command
	payload []byte
}

func parseWireCommands(t *testing.T, payload []byte) []wireCommand {
	t.Helper()

	header, err := iprotocol.ParseHeader(payload)
	if err != nil {
		t.Fatal(err)
	}

	offset := 2
	if header.Flags&iprotocol.HeaderFlagSentTime != 0 {
		offset = 4
	}

	var commands []wireCommand
	for offset < len(payload) {
		cmd := iprotocol.Command(payload[offset] & byte(iprotocol.CommandMask))
		switch cmd {
		case iprotocol.CommandSendReliable:
			if offset+6 > len(payload) {
				t.Fatalf("truncated reliable command at offset %d", offset)
			}
			dataLen := int(binary.BigEndian.Uint16(payload[offset+4 : offset+6]))
			if offset+6+dataLen > len(payload) {
				t.Fatalf("truncated reliable payload at offset %d", offset)
			}
			commands = append(commands, wireCommand{
				command: cmd,
				payload: append([]byte(nil), payload[offset+6:offset+6+dataLen]...),
			})
			offset += 6 + dataLen
		case iprotocol.CommandSendUnreliable:
			if offset+8 > len(payload) {
				t.Fatalf("truncated unreliable command at offset %d", offset)
			}
			dataLen := int(binary.BigEndian.Uint16(payload[offset+6 : offset+8]))
			if offset+8+dataLen > len(payload) {
				t.Fatalf("truncated unreliable payload at offset %d", offset)
			}
			commands = append(commands, wireCommand{
				command: cmd,
				payload: append([]byte(nil), payload[offset+8:offset+8+dataLen]...),
			})
			offset += 8 + dataLen
		case iprotocol.CommandPing:
			if offset+4 > len(payload) {
				t.Fatalf("truncated ping command at offset %d", offset)
			}
			commands = append(commands, wireCommand{command: cmd})
			offset += 4
		default:
			t.Fatalf("unexpected command %d at offset %d", cmd, offset)
		}
	}

	if offset != len(payload) {
		t.Fatalf("wire payload ended at %d of %d", offset, len(payload))
	}

	return commands
}

type protocolCommand struct {
	command                iprotocol.Command
	flags                  iprotocol.CommandFlag
	channelID              uint8
	reliableSequenceNumber uint16
}

func (c *protocolCommand) setOutgoingSequenceNumbers(reliable, _ uint16) {
	c.reliableSequenceNumber = reliable
}

func (c *protocolCommand) AppendBinary(dst []byte) ([]byte, error) {
	start := len(dst)
	dst = append(dst, make([]byte, 4)...)
	dst[start] = byte(c.command | iprotocol.Command(c.flags))
	dst[start+1] = c.channelID
	binary.BigEndian.PutUint16(dst[start+2:start+4], c.reliableSequenceNumber)
	return dst, nil
}

func (c *protocolCommand) WireSize() int { return 4 }

type sizedProtocolCommand struct {
	protocolCommand
	extra []byte
}

func (c *sizedProtocolCommand) setOutgoingSequenceNumbers(reliable, unreliable uint16) {
	c.protocolCommand.setOutgoingSequenceNumbers(reliable, unreliable)
}

func (c *sizedProtocolCommand) AppendBinary(dst []byte) ([]byte, error) {
	dst, err := c.protocolCommand.AppendBinary(dst)
	if err != nil {
		return nil, err
	}
	return append(dst, c.extra...), nil
}

func (c *sizedProtocolCommand) WireSize() int {
	return c.protocolCommand.WireSize() + len(c.extra)
}

type assertErr string

func (e assertErr) Error() string {
	return string(e)
}

func bytesOfLen(n int, b byte) []byte {
	if n <= 0 {
		return nil
	}

	if n > math.MaxInt32 {
		panic("test payload too large")
	}

	buf := make([]byte, n)
	for i := range buf {
		buf[i] = b
	}
	return buf
}

type wireSizedOnlyCommand struct {
	size int
}

func (c wireSizedOnlyCommand) AppendBinary([]byte) ([]byte, error) {
	panic("AppendBinary should not be called when WireSize is available")
}

func (c wireSizedOnlyCommand) WireSize() int {
	return c.size
}

type testPeer struct {
	Raw *ipeer.Peer
}

func (p *testPeer) SentReliableCount() int {
	return p.Raw.OutgoingSendReliableCommands.Len()
}

func (p *testPeer) OutgoingCount() int {
	return p.Raw.OutgoingCommands.Len()
}

func (p *testPeer) InFlightReliableCount() int {
	return p.Raw.SentReliableCommands.Len()
}

func (p *testPeer) mustOutgoingSendReliable(t *testing.T) *ipeer.OutgoingCommand {
	t.Helper()
	elem := p.Raw.OutgoingSendReliableCommands.Front()
	if elem == nil {
		t.Fatal("expected queued reliable command")
	}
	return elem.Value()
}

func (p *testPeer) mustOutgoing(t *testing.T) *ipeer.OutgoingCommand {
	t.Helper()
	elem := p.Raw.OutgoingCommands.Front()
	if elem == nil {
		t.Fatal("expected queued command")
	}
	return elem.Value()
}

func (p *testPeer) mustInFlightReliable(t *testing.T) *ipeer.OutgoingCommand {
	t.Helper()
	elem := p.Raw.SentReliableCommands.Front()
	if elem == nil {
		t.Fatal("expected in-flight reliable command")
	}
	return elem.Value()
}

var _ isocket.DatagramSocket = (*testsupport.FakeSocket)(nil)

func TestSendUnreliableFragmentsPromotedBeforeSequenceWrap(t *testing.T) {
	host, _ := newSizedTestHost(t, 1400)
	p := mustConnectedPeer(t, host)
	channel := p.Channels[0]
	channel.OutgoingUnreliableSequenceNumber = math.MaxUint16
	packet := &core.Packet{Data: make([]byte, 2000)}
	require.NoError(t, host.Send(p, 0, packet))
	require.Zero(t, packet.Flags)
	require.Zero(t, channel.OutgoingUnreliableSequenceNumber)
	require.Equal(t, uint16(2), channel.OutgoingReliableSequenceNumber)
	require.Zero(t, p.OutgoingCommands.Len())
	require.Equal(t, 2, p.OutgoingSendReliableCommands.Len())
	for elem := p.OutgoingSendReliableCommands.Front(); elem != nil; elem = elem.Next() {
		require.Equal(t, iprotocol.CommandSendFragment, elem.Value().Command.Header.Command)
	}
}

func TestFlushHonorsReliableWindowAndResumesAfterAcknowledgement(t *testing.T) {
	host, sock := newSizedTestHost(t, 1400)
	p := mustConnectedPeer(t, host)
	host.runtime[p].windowSize = 4096
	for range 8 {
		require.NoError(t, host.Send(p, 0, &core.Packet{Flags: core.PacketFlagReliable, Data: make([]byte, 600)}))
	}
	require.NoError(t, host.Flush(t.Context()))
	require.Equal(t, uint32(3600), p.ReliableDataInTransit)
	require.Equal(t, 2, p.OutgoingSendReliableCommands.Len())
	queueTestAcknowledgement(p, 42)
	before := sock.WriteCount()
	require.NoError(t, host.Flush(t.Context()))
	require.Equal(t, before+1, sock.WriteCount())
	require.Equal(t, iprotocol.CommandSendReliable, host.removeSentReliableCommand(p, 1, 0))
	require.NoError(t, host.Flush(t.Context()))
	require.Equal(t, uint32(3600), p.ReliableDataInTransit)
	require.Equal(t, 1, p.OutgoingSendReliableCommands.Len())
}

func TestFlushThrottlesWholeUnreliablePackets(t *testing.T) {
	host, sock := newSizedTestHost(t, 1400)
	p := mustConnectedPeer(t, host)
	p.PacketThrottle = packetThrottleScale / 2
	for range packetThrottleScale {
		require.NoError(t, host.Send(p, 0, &core.Packet{Data: make([]byte, 2000)}))
	}
	require.NoError(t, host.Flush(t.Context()))
	require.Zero(t, p.OutgoingCommands.Len())
	require.Equal(t, 32, sock.WriteCount())
	for i := 0; i < sock.WriteCount(); i += 2 {
		_, first := mustSingleCommand(t, sock.MustWrite(t, i).Payload)
		_, last := mustSingleCommand(t, sock.MustWrite(t, i+1).Payload)
		require.Equal(t, first.(iprotocol.SendFragment).StartSequenceNumber, last.(iprotocol.SendFragment).StartSequenceNumber)
	}
}

func TestFlushZeroThrottleStillDisconnects(t *testing.T) {
	host, sock := newSizedTestHost(t, 1400)
	p := mustConnectedPeer(t, host)
	p.PacketThrottle = 0
	for range packetThrottleScale {
		require.NoError(t, host.Send(p, 0, &core.Packet{Data: []byte("drop")}))
	}
	require.NoError(t, host.DisconnectLater(t.Context(), p, 123))
	require.NoError(t, host.Flush(t.Context()))
	require.Equal(t, 1, sock.WriteCount())
	_, cmd := mustSingleCommand(t, sock.MustWrite(t, 0).Payload)
	require.IsType(t, iprotocol.Disconnect{}, cmd)
}
