// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/cafecito-games/goenet/internal/core"
	"github.com/cafecito-games/goenet/internal/peer"
	"github.com/cafecito-games/goenet/internal/protocol"
	"github.com/cafecito-games/goenet/internal/socket"
	"github.com/cafecito-games/goenet/internal/timeutil"
)

const (
	protocolMaximumPeerID               = protocol.MaximumPeerID
	peerReliableWindows                 = 16
	peerReliableWindowSize              = 0x1000
	peerFreeReliableWindows             = 8
	peerUnsequencedWindows              = 64
	peerUnsequencedWindowSize           = 1024
	peerFreeUnsequencedWindows          = 32
	protocolMaximumFragmentCount uint32 = 1024 * 1024
	maximumUDPDatagramSize              = 65535
)

type inboundDisposition uint8

const (
	inboundReject inboundDisposition = iota
	inboundIgnore
	inboundAccept
)

// Event is the engine-level service event before public API translation.
type Event struct {
	Type      core.EventType
	Peer      *peer.Peer
	ChannelID uint8
	Data      uint32
	Packet    *core.Packet
}

type peerRuntime struct {
	eventData       uint32
	windowSize      uint32
	disconnectLater bool
}

func defaultPeerRuntime() *peerRuntime {
	return &peerRuntime{
		windowSize: protocol.MaximumWindowSize,
	}
}

// Service advances the engine state machine and returns the next visible event.
func (h *Host) Service(ctx context.Context, timeout uint32) (Event, error) {
	if h.intercepted != nil {
		event := *h.intercepted
		h.intercepted = nil
		return event, nil
	}
	if event, ok := h.dispatchEvent(); ok {
		return event, nil
	}
	if h.throttle.dueAt(h.serviceTime, defaultBandwidthThrottleInterval) {
		if err := h.throttle.Run(h.serviceTime, h.peers, h.queueOutgoingControlCommand, h.logger); err != nil {
			return Event{}, err
		}
	}
	if event, ok := h.checkTimeouts(); ok {
		return event, nil
	}
	if err := h.Flush(ctx); err != nil {
		return Event{}, err
	}
	if err := h.receiveIncoming(ctx, timeout); err != nil {
		return Event{}, err
	}
	if h.intercepted != nil {
		event := *h.intercepted
		h.intercepted = nil
		return event, nil
	}
	if err := h.Flush(ctx); err != nil {
		return Event{}, err
	}
	if event, ok := h.dispatchEvent(); ok {
		return event, nil
	}
	return Event{}, nil
}

func (h *Host) receiveIncoming(ctx context.Context, timeout uint32) error {
	if h.receiveBuffer == nil {
		h.receiveBuffer = make([]byte, maximumUDPDatagramSize)
	}
	buf := h.receiveBuffer
	readCtx := ctx
	var start time.Time
	if timeout == 0 {
		readCtx = socket.WithNonblockingRead(ctx)
	} else {
		start = time.Now()
	}
	for packets := 0; packets < 256; packets++ {
		n, addr, err := h.socket.ReadPacket(readCtx, buf)
		if packets == 0 && timeout > 0 {
			// The first read may block. Include its actual wait in RTT samples
			// and in the timestamps of any replies sent during this tick.
			h.serviceTime += uint32(time.Since(start).Milliseconds()) //nolint:gosec // ENet time wraps at 32 bits.
		}
		if err != nil {
			// EOF or a tick-scoped deadline both mean "no more packets to drain".
			if errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			return err
		}
		if err := h.handleIncomingDatagram(buf[:n], addr); err != nil {
			return err
		}
		if h.intercepted != nil {
			// Leave the remaining datagrams for the next Service call.
			return nil
		}
		// Once one datagram has arrived, drain only what the kernel has already
		// buffered. Waiting again would delay a ready event until the original
		// Service timeout expires.
		readCtx = socket.WithNonblockingRead(ctx)
	}

	return nil
}

func (h *Host) handleIncomingDatagram(payload []byte, addr core.Address) error {
	if h.config.Intercept != nil {
		decision, err := h.config.Intercept.Intercept(addr.AddrPort(), payload)
		if err != nil {
			return err
		}
		if decision.Result == core.InterceptResultConsume && decision.Event != nil {
			// An interceptor may return a slice of the reusable read buffer.
			packet := decision.Event.Packet
			if packet != nil {
				packet = &core.Packet{Data: append([]byte(nil), packet.Data...), Flags: packet.Flags}
			}
			h.intercepted = &Event{
				Type:      decision.Event.Type,
				ChannelID: decision.Event.ChannelID,
				Data:      decision.Event.Data,
				Packet:    packet,
			}
		}
		if decision.Result == core.InterceptResultConsume {
			return nil
		}
	}
	header, ok := parseHeader(payload)
	if !ok {
		h.logger.Debug("datagram rejected", "reason", "parse_header", "len", len(payload), "addr", addr.AddrPort())
		return nil
	}

	protocolHeaderSize := protocolHeaderSizeWithoutSentTime
	if header.Flags&protocol.HeaderFlagSentTime != 0 {
		protocolHeaderSize = protocolHeaderSizeWithSentTime
	}
	offset := protocolHeaderSize
	if h.config.Checksum != nil {
		offset += 4
	}
	if offset > len(payload) {
		h.logger.Debug("datagram rejected", "reason", "header_overflow", "len", len(payload), "addr", addr.AddrPort())
		return nil
	}

	currentPeer, ok := h.lookupPeer(header, addr)
	if !ok {
		h.logger.Debug(
			"datagram rejected",
			"reason", "peer_lookup",
			"peer_id", header.PeerID,
			"session_id", header.SessionID,
			"addr", addr.AddrPort(),
		)
		return nil
	}
	workingPayload := payload
	if header.Flags&protocol.HeaderFlagCompressed != 0 {
		if h.config.Compressor == nil {
			h.logger.Debug("datagram rejected", "reason", "compressed_without_compressor", "addr", addr.AddrPort())
			return nil
		}
		outLimit := int(h.config.MTU) - offset
		if outLimit <= 0 {
			h.logger.Debug("datagram rejected", "reason", "decompress_buffer_zero", "addr", addr.AddrPort())
			return nil
		}
		decompressed := make([]byte, outLimit)
		n, ok := decompressPayload(h.config.Compressor, payload[offset:], decompressed)
		if !ok {
			h.logger.Debug("datagram rejected", "reason", "decompress_failed", "addr", addr.AddrPort())
			return nil
		}

		workingPayload = make([]byte, 0, offset+n)
		workingPayload = append(workingPayload, payload[:offset]...)
		workingPayload = append(workingPayload, decompressed[:n]...)
	} else if h.config.Checksum != nil {
		workingPayload = append([]byte(nil), payload...)
	}

	if h.config.Checksum != nil {
		checksumOffset := protocolHeaderSize
		desired := binary.LittleEndian.Uint32(workingPayload[checksumOffset : checksumOffset+4])
		binary.LittleEndian.PutUint32(workingPayload[checksumOffset:checksumOffset+4], incomingChecksumSeed(currentPeer))
		if h.config.Checksum.Checksum([][]byte{workingPayload}) != desired {
			h.logger.Debug("datagram rejected", "reason", "checksum_mismatch", "addr", addr.AddrPort())
			return nil
		}
	}
	if currentPeer != nil {
		// Only authenticated/decompressed traffic counts toward bandwidth and
		// liveness. Otherwise a bad-checksum datagram could keep a peer alive and
		// distort its throttle accounting.
		currentPeer.IncomingDataTotal += checkedUint32FromInt(len(payload))
		currentPeer.LastReceiveTime = maxUint32(h.serviceTime, 1)
	}

	for offset < len(workingPayload) {
		command, used, ok := parseCommand(workingPayload[offset:])
		if !ok {
			h.logger.Debug("datagram rejected", "reason", "parse_command", "addr", addr.AddrPort())
			return nil
		}
		offset += used

		if currentPeer == nil {
			if _, ok := command.(protocol.Connect); !ok || offset != len(workingPayload) {
				h.logger.Debug(
					"datagram rejected",
					"reason", "non_connect_without_peer",
					"addr", addr.AddrPort(),
				)
				return nil
			}
		}

		disposition := h.handleIncomingCommand(header, &currentPeer, command, addr)
		if disposition == inboundReject {
			h.logger.Debug(
				"datagram aborted",
				"reason", "command_rejected",
				"command", commandHeader(command).Command,
				"addr", addr.AddrPort(),
			)
			return nil
		}

		acknowledgeHeader := commandHeader(command)
		if disposition == inboundReject || acknowledgeHeader.Flags&protocol.CommandFlagAcknowledge == 0 || currentPeer == nil {
			continue
		}
		if header.Flags&protocol.HeaderFlagSentTime == 0 {
			h.logger.Debug(
				"datagram rejected",
				"reason", "ack_without_sent_time",
				"command", acknowledgeHeader.Command,
				"addr", addr.AddrPort(),
			)
			return nil
		}

		h.queueAcknowledgement(currentPeer, acknowledgeHeader, header.SentTime)
	}

	return nil
}

func (h *Host) lookupPeer(header protocol.Header, addr core.Address) (*peer.Peer, bool) {
	if header.PeerID == protocol.MaximumPeerID {
		return nil, true
	}
	if int(header.PeerID) >= len(h.peers) {
		return nil, false
	}

	candidate := h.peers[int(header.PeerID)]
	if candidate == nil {
		return nil, false
	}
	if candidate.State == core.PeerStateDisconnected || candidate.State == core.PeerStateZombie {
		return nil, false
	}
	if candidate.Address != addr {
		return nil, false
	}
	if candidate.OutgoingPeerID < protocol.MaximumPeerID && header.SessionID != candidate.IncomingSessionID {
		return nil, false
	}

	return candidate, true
}

func (h *Host) handleIncomingCommand(
	packetHeader protocol.Header,
	currentPeer **peer.Peer,
	command protocol.PacketCommand,
	addr core.Address,
) inboundDisposition {
	switch cmd := command.(type) {
	case protocol.Acknowledge:
		if *currentPeer == nil {
			return inboundReject
		}
		if h.handleAcknowledge(*currentPeer, cmd) {
			return inboundAccept
		}
		// A malformed-but-recoverable ACK (out-of-window timestamp, mismatched
		// connect-state command code) must not abort the rest of the datagram —
		// later commands in the same packet are still valid.
		return inboundIgnore
	case protocol.Connect:
		if *currentPeer != nil {
			return inboundReject
		}
		connectedPeer := h.handleConnect(addr, cmd)
		if connectedPeer == nil {
			return inboundReject
		}
		*currentPeer = connectedPeer
		return inboundAccept
	case protocol.VerifyConnect:
		if *currentPeer == nil {
			return inboundReject
		}
		return h.handleVerifyConnect(*currentPeer, cmd)
	case protocol.Disconnect:
		if *currentPeer == nil {
			return inboundReject
		}
		return h.handleDisconnect(*currentPeer, cmd)
	case protocol.Ping:
		if *currentPeer == nil {
			return inboundReject
		}
		if (*currentPeer).State != core.PeerStateConnected && (*currentPeer).State != core.PeerStateDisconnectLater {
			return inboundReject
		}
		return inboundAccept
	case protocol.SendReliable:
		if *currentPeer == nil {
			return inboundReject
		}
		return h.handleSendReliable(*currentPeer, cmd)
	case protocol.SendUnreliable:
		if *currentPeer == nil {
			return inboundReject
		}
		return h.handleSendUnreliable(*currentPeer, cmd)
	case protocol.SendUnsequenced:
		if *currentPeer == nil {
			return inboundReject
		}
		return h.handleSendUnsequenced(*currentPeer, cmd)
	case protocol.SendFragment:
		if *currentPeer == nil {
			return inboundReject
		}
		if cmd.Header.Command == protocol.CommandSendUnreliableFragment {
			return h.handleSendUnreliableFragment(*currentPeer, cmd)
		}
		return h.handleSendFragment(*currentPeer, cmd)
	case protocol.BandwidthLimit:
		if *currentPeer == nil {
			return inboundReject
		}
		if h.handleBandwidthLimit(*currentPeer, cmd) {
			return inboundAccept
		}
		return inboundReject
	case protocol.ThrottleConfigure:
		if *currentPeer == nil {
			return inboundReject
		}
		if h.handleThrottleConfigure(*currentPeer, cmd) {
			return inboundAccept
		}
		return inboundReject
	default:
		_ = packetHeader
		return inboundReject
	}
}

func (h *Host) handleConnect(addr core.Address, command protocol.Connect) *peer.Peer {
	if command.ChannelCount < protocol.MinimumChannelCount || command.ChannelCount > protocol.MaximumChannelCount {
		h.logger.Debug("connect rejected", "reason", "channel_count_out_of_range", "channel_count", command.ChannelCount)
		return nil
	}

	// Match enet_protocol_handle_connect (enet.h:1855-1866): if a peer already
	// exists for this (address, connectID) tuple in any non-terminal state, the
	// incoming Connect is a retransmit and must not allocate a new slot.
	for _, candidate := range h.peers {
		if candidate == nil {
			continue
		}
		if candidate.State == core.PeerStateDisconnected || candidate.State == core.PeerStateZombie {
			continue
		}
		if candidate.Address == addr && candidate.ConnectID == command.ConnectID {
			h.logger.Debug(
				"connect ignored as duplicate",
				"peer_id", candidate.IncomingPeerID,
				"connect_id", candidate.ConnectID,
			)
			return nil
		}
	}

	var selected *peer.Peer
	for _, candidate := range h.peers {
		if candidate != nil && candidate.State == core.PeerStateDisconnected {
			selected = candidate
			break
		}
	}
	if selected == nil {
		h.logger.Debug("connect rejected", "reason", "no_peer_slot")
		return nil
	}

	channelCount := command.ChannelCount
	if channelCount > uint32(h.config.ChannelLimit) {
		channelCount = uint32(h.config.ChannelLimit)
	}

	selected.Address = addr
	selected.State = core.PeerStateAcknowledgingConnect
	selected.ConnectID = command.ConnectID
	selected.OutgoingPeerID = command.OutgoingPeerID
	selected.MTU = minUint32(h.config.MTU, clampUint32(command.MTU, protocol.MinimumMTU, protocol.MaximumMTU))
	selected.IncomingBandwidth = command.IncomingBandwidth
	selected.OutgoingBandwidth = command.OutgoingBandwidth
	selected.Channels = make([]*peer.Channel, channelCount)
	for i := range selected.Channels {
		selected.Channels[i] = peer.NewChannel()
	}

	incomingSessionID := nextSessionID(selected.OutgoingSessionID, command.IncomingSessionID)
	outgoingSessionID := nextSessionID(selected.IncomingSessionID, command.OutgoingSessionID)
	selected.OutgoingSessionID = incomingSessionID
	selected.IncomingSessionID = outgoingSessionID

	runtime := h.runtime[selected]
	runtime.eventData = command.Data
	runtime.windowSize = negotiatedPeerWindowSize(h.throttle.OutgoingBudget(), selected.IncomingBandwidth)
	selected.PacketThrottleInterval = command.PacketThrottleInterval
	selected.PacketThrottleAcceleration = command.PacketThrottleAcceleration
	selected.PacketThrottleDeceleration = command.PacketThrottleDeceleration

	verifyWindowSize := minUint32(verifyConnectWindowSize(h.throttle.IncomingBudget()), command.WindowSize)
	verifyWindowSize = clampUint32(verifyWindowSize, protocol.MinimumWindowSize, protocol.MaximumWindowSize)

	verify := protocol.VerifyConnect{
		Header: protocol.CommandHeader{
			ChannelID: 0xFF,
		},
		OutgoingPeerID:    selected.IncomingPeerID,
		IncomingSessionID: incomingSessionID,
		OutgoingSessionID: outgoingSessionID,
		MTU:               selected.MTU,
		WindowSize:        verifyWindowSize,
		ChannelCount:      channelCount,
		// Advertise the host's actual bandwidth caps so the remote peer can do its
		// half of the bandwidth/window negotiation (matches enet.h:1972-1973).
		IncomingBandwidth:          h.throttle.IncomingBudget(),
		OutgoingBandwidth:          h.throttle.OutgoingBudget(),
		PacketThrottleInterval:     selected.PacketThrottleInterval,
		PacketThrottleAcceleration: selected.PacketThrottleAcceleration,
		PacketThrottleDeceleration: selected.PacketThrottleDeceleration,
		ConnectID:                  selected.ConnectID,
	}
	if err := h.queueOutgoingControlCommand(selected, peer.Command{
		Header: peer.Header{
			Command:   protocol.CommandVerifyConnect,
			ChannelID: 0xFF,
			Flags:     protocol.CommandFlagAcknowledge,
		},
		Payload: &verify,
	}); err != nil {
		return nil
	}

	return selected
}

func (h *Host) handleVerifyConnect(p *peer.Peer, command protocol.VerifyConnect) inboundDisposition {
	if p.State != core.PeerStateConnecting {
		return inboundIgnore
	}

	runtime := h.runtime[p]
	if command.ChannelCount < protocol.MinimumChannelCount || command.ChannelCount > protocol.MaximumChannelCount {
		h.logger.Info("peer verify connect rejected", "peer_id", p.IncomingPeerID, "reason", "channel_count")
		p.State = core.PeerStateZombie
		h.enqueuePeerDispatch(p)
		return inboundReject
	}
	if command.PacketThrottleInterval != p.PacketThrottleInterval ||
		command.PacketThrottleAcceleration != p.PacketThrottleAcceleration ||
		command.PacketThrottleDeceleration != p.PacketThrottleDeceleration ||
		command.ConnectID != p.ConnectID {
		h.logger.Info("peer verify connect rejected", "peer_id", p.IncomingPeerID, "reason", "parameter_mismatch")
		p.State = core.PeerStateZombie
		h.enqueuePeerDispatch(p)
		return inboundReject
	}

	h.removeSentReliableCommand(p, 1, 0xFF)
	if int(command.ChannelCount) < len(p.Channels) {
		p.Channels = p.Channels[:int(command.ChannelCount)]
	}

	p.OutgoingPeerID = command.OutgoingPeerID
	p.IncomingSessionID = command.IncomingSessionID
	p.OutgoingSessionID = command.OutgoingSessionID
	p.MTU = minUint32(p.MTU, clampUint32(command.MTU, protocol.MinimumMTU, protocol.MaximumMTU))
	p.IncomingBandwidth = command.IncomingBandwidth
	p.OutgoingBandwidth = command.OutgoingBandwidth
	runtime.windowSize = minUint32(runtime.windowSize, clampUint32(command.WindowSize, protocol.MinimumWindowSize, protocol.MaximumWindowSize))

	h.notifyConnect(p)
	return inboundAccept
}

func (h *Host) handleAcknowledge(p *peer.Peer, command protocol.Acknowledge) bool {
	if p.State == core.PeerStateDisconnected || p.State == core.PeerStateZombie {
		return true
	}

	// Reconstruct the 32-bit sent time from a 16-bit wire field. The MSB-of-low-word
	// heuristic mirrors C ENet's enet_protocol_handle_acknowledge: if the received
	// low-word bit-15 is set above the corresponding bit in the *low 16 bits* of
	// serviceTime, the wire timestamp belongs to the previous 16-bit epoch.
	receivedSentTime := uint32(command.ReceivedSentTime) | (h.serviceTime & 0xFFFF0000)
	if (receivedSentTime & 0x8000) > (h.serviceTime & 0xFFFF & 0x8000) {
		receivedSentTime -= 0x10000
	}
	if timeutil.Less(h.serviceTime, receivedSentTime) {
		return false
	}

	commandNumber := h.removeSentReliableCommand(p, command.ReceivedReliableSequenceNumber, command.Header.ChannelID)
	if commandNumber == protocol.CommandNone {
		// Duplicate or unmatched acknowledgements carry no new sample.
		return false
	}

	// LastReceiveTime also advances for datagrams without acknowledgements.
	// Seed the estimator with the first sample instead of smoothing in 500 ms.
	roundTripTime := maxUint32(timeutil.Difference(h.serviceTime, receivedSentTime), 1)
	if p.RTTMeasured {
		peerThrottle(p, roundTripTime)
		p.RoundTripTimeVariance -= p.RoundTripTimeVariance / 4
		if roundTripTime >= p.RoundTripTime {
			diff := roundTripTime - p.RoundTripTime
			p.RoundTripTimeVariance += diff / 4
			p.RoundTripTime += diff / 8
		} else {
			diff := p.RoundTripTime - roundTripTime
			p.RoundTripTimeVariance += diff / 4
			p.RoundTripTime -= diff / 8
		}
	} else {
		p.RoundTripTime = roundTripTime
		p.RoundTripTimeVariance = (roundTripTime + 1) / 2
		p.RTTMeasured = true
	}

	if p.RoundTripTime < p.LowestRoundTripTime {
		p.LowestRoundTripTime = p.RoundTripTime
	}
	if p.RoundTripTimeVariance > p.HighestRoundTripTimeVariance {
		p.HighestRoundTripTimeVariance = p.RoundTripTimeVariance
	}
	if p.PacketThrottleEpoch == 0 || timeutil.Difference(h.serviceTime, p.PacketThrottleEpoch) >= p.PacketThrottleInterval {
		p.LastRoundTripTime = p.LowestRoundTripTime
		p.LastRoundTripTimeVariance = maxUint32(p.HighestRoundTripTimeVariance, 1)
		p.LowestRoundTripTime = p.RoundTripTime
		p.HighestRoundTripTimeVariance = p.RoundTripTimeVariance
		p.PacketThrottleEpoch = h.serviceTime
	}

	p.LastReceiveTime = maxUint32(h.serviceTime, 1)
	p.EarliestTimeout = 0

	if p.State == core.PeerStateAcknowledgingConnect {
		if commandNumber != protocol.CommandVerifyConnect {
			return false
		}
		h.notifyConnect(p)
	} else if p.State == core.PeerStateDisconnecting {
		if commandNumber != protocol.CommandDisconnect {
			return false
		}
		// The disconnect payload is for the remote peer. ENet reports zero data
		// when the locally initiated disconnect completes.
		h.runtime[p].eventData = 0
		p.State = core.PeerStateZombie
		h.enqueuePeerDispatch(p)
	} else if h.runtime[p].disconnectLater && p.State == core.PeerStateDisconnectLater && !h.hasOutgoingCommands(p) {
		// In-receive Disconnect path always lands on the Connected/DisconnectLater
		// branch which queues the bye-bye command without flushing, so it cannot
		// recurse into the synchronous-flush path. Background ctx is therefore
		// safe and never reaches the socket.
		if err := h.Disconnect(context.Background(), p, h.runtime[p].eventData); err != nil {
			return false
		}
	}

	return true
}

func (h *Host) handleDisconnect(p *peer.Peer, command protocol.Disconnect) inboundDisposition {
	if p.State == core.PeerStateDisconnected || p.State == core.PeerStateZombie || p.State == core.PeerStateAcknowledgingDisconnect {
		return inboundIgnore
	}

	h.clearPeerQueues(p)
	previousState := p.State

	switch p.State {
	case core.PeerStateConnectionSucceeded, core.PeerStateDisconnecting, core.PeerStateConnecting:
		h.runtime[p].eventData = command.Data
		p.State = core.PeerStateZombie
		h.enqueuePeerDispatch(p)
	case core.PeerStateConnected, core.PeerStateDisconnectLater:
		h.runtime[p].eventData = command.Data
		if command.Header.Flags&protocol.CommandFlagAcknowledge != 0 {
			p.State = core.PeerStateAcknowledgingDisconnect
		} else {
			p.State = core.PeerStateZombie
			h.enqueuePeerDispatch(p)
		}
	default:
		h.resetPeer(p)
	}

	if h.logger.Enabled(context.Background(), slog.LevelDebug) {
		h.logger.Debug(
			"peer disconnect transition",
			"peer_id", p.IncomingPeerID,
			"from_state", previousState.String(),
			"to_state", p.State.String(),
		)
	}

	return inboundAccept
}

func (h *Host) handleSendReliable(p *peer.Peer, command protocol.SendReliable) inboundDisposition {
	if !canReceiveOnChannel(p, command.Header.ChannelID) {
		return inboundReject
	}
	if len(command.Data) > int(h.config.MaximumPacketSize) {
		return inboundReject
	}

	packet := &core.Packet{
		Data:  append([]byte(nil), command.Data...),
		Flags: core.PacketFlagReliable,
	}
	cmd := &peer.IncomingCommand{
		ReliableSequenceNumber: command.Header.ReliableSequenceNumber,
		Command: peer.Command{
			Header: peer.Header{
				Command:                protocol.CommandSendReliable,
				ChannelID:              command.Header.ChannelID,
				Flags:                  command.Header.Flags,
				ReliableSequenceNumber: command.Header.ReliableSequenceNumber,
			},
		},
		Packet: packet,
	}

	return h.queueReliableIncomingCommand(p, cmd)
}

func (h *Host) handleSendUnreliable(p *peer.Peer, command protocol.SendUnreliable) inboundDisposition {
	if !canReceiveOnChannel(p, command.Header.ChannelID) {
		return inboundReject
	}
	if len(command.Data) > int(h.config.MaximumPacketSize) {
		return inboundReject
	}

	packet := &core.Packet{Data: append([]byte(nil), command.Data...)}
	cmd := &peer.IncomingCommand{
		ReliableSequenceNumber:   command.Header.ReliableSequenceNumber,
		UnreliableSequenceNumber: command.UnreliableSequenceNumber,
		Command: peer.Command{
			Header: peer.Header{
				Command:                protocol.CommandSendUnreliable,
				ChannelID:              command.Header.ChannelID,
				Flags:                  command.Header.Flags,
				ReliableSequenceNumber: command.Header.ReliableSequenceNumber,
			},
		},
		Packet: packet,
	}

	return h.queueUnreliableIncomingCommand(p, cmd)
}

func (h *Host) handleSendUnsequenced(p *peer.Peer, command protocol.SendUnsequenced) inboundDisposition {
	if !canReceiveOnChannel(p, command.Header.ChannelID) {
		return inboundReject
	}
	if len(command.Data) > int(h.config.MaximumPacketSize) {
		return inboundReject
	}
	if p.State == core.PeerStateDisconnectLater {
		return inboundIgnore
	}

	unsequencedGroup := uint32(command.UnsequencedGroup)
	index := unsequencedGroup % peerUnsequencedWindowSize
	if unsequencedGroup < uint32(p.IncomingUnsequencedGroup) {
		unsequencedGroup += 0x10000
	}
	if unsequencedGroup >= uint32(p.IncomingUnsequencedGroup)+peerFreeUnsequencedWindows*peerUnsequencedWindowSize {
		return inboundIgnore
	}

	groupBase := lowUint16FromUint32(unsequencedGroup - index)
	if groupBase != p.IncomingUnsequencedGroup {
		p.IncomingUnsequencedGroup = groupBase
		for i := range p.UnsequencedWindow {
			p.UnsequencedWindow[i] = 0
		}
	} else if p.UnsequencedWindow[index/32]&(uint32(1)<<(index%32)) != 0 {
		return inboundIgnore
	}
	if !p.CanQueueWaitingData(checkedUint32FromInt(len(command.Data)), h.config.MaximumWaitingData) {
		return inboundReject
	}

	cmd := &peer.IncomingCommand{
		Command: peer.Command{
			Header: peer.Header{
				Command:   protocol.CommandSendUnsequenced,
				ChannelID: command.Header.ChannelID,
				Flags:     command.Header.Flags,
			},
		},
		Packet: &core.Packet{
			Data:  append([]byte(nil), command.Data...),
			Flags: core.PacketFlagUnsequenced,
		},
	}
	p.AddWaitingData(checkedUint32FromInt(len(cmd.Packet.Data)))
	p.QueueDispatchedCommand(cmd)
	p.UnsequencedWindow[index/32] |= uint32(1) << (index % 32)
	h.enqueuePeerDispatch(p)
	return inboundAccept
}

func (h *Host) handleSendFragment(p *peer.Peer, command protocol.SendFragment) inboundDisposition {
	if !canReceiveOnChannel(p, command.Header.ChannelID) {
		return inboundReject
	}
	if p.State == core.PeerStateDisconnectLater {
		return inboundIgnore
	}

	channel := p.Channels[command.Header.ChannelID]
	startSequence := command.StartSequenceNumber
	if !reliableSequenceWithinWindow(channel.IncomingReliableSequenceNumber, startSequence) {
		return inboundIgnore
	}
	if command.FragmentCount == 0 ||
		command.FragmentCount > protocolMaximumFragmentCount ||
		command.FragmentNumber >= command.FragmentCount ||
		command.TotalLength > h.config.MaximumPacketSize ||
		command.TotalLength < command.FragmentCount ||
		command.FragmentOffset >= command.TotalLength ||
		len(command.Data) == 0 ||
		checkedUint32FromInt(len(command.Data)) > command.TotalLength-command.FragmentOffset {
		return inboundReject
	}

	start := h.findReliableFragmentCommand(channel, startSequence)
	if start == nil {
		if !p.CanQueueWaitingData(command.TotalLength, h.config.MaximumWaitingData) {
			return inboundReject
		}
		start = &peer.IncomingCommand{
			ReliableSequenceNumber: startSequence,
			Command: peer.Command{
				Header: peer.Header{
					Command:                protocol.CommandSendFragment,
					ChannelID:              command.Header.ChannelID,
					Flags:                  command.Header.Flags,
					ReliableSequenceNumber: startSequence,
				},
			},
			Packet: &core.Packet{
				Data:  make([]byte, int(command.TotalLength)),
				Flags: core.PacketFlagReliable,
			},
		}
		start.SetFragmentCount(command.FragmentCount)
		p.AddWaitingData(command.TotalLength)
		channel.InsertIncomingReliableOrdered(start)
	} else if start.FragmentCount != command.FragmentCount || checkedUint32FromInt(len(start.Packet.Data)) != command.TotalLength {
		return inboundReject
	}

	if !start.MarkFragmentReceived(command.FragmentNumber) {
		return inboundIgnore
	}
	copy(start.Packet.Data[int(command.FragmentOffset):int(command.FragmentOffset)+len(command.Data)], command.Data)
	if start.IsComplete() {
		h.dispatchReliableCommands(p, channel)
	}
	return inboundAccept
}

func (h *Host) handleSendUnreliableFragment(p *peer.Peer, command protocol.SendFragment) inboundDisposition {
	if !canReceiveOnChannel(p, command.Header.ChannelID) {
		return inboundReject
	}
	if p.State == core.PeerStateDisconnectLater {
		return inboundIgnore
	}

	channel := p.Channels[command.Header.ChannelID]
	if !reliableSequenceWithinWindow(channel.IncomingReliableSequenceNumber, command.Header.ReliableSequenceNumber) {
		return inboundIgnore
	}
	if command.Header.ReliableSequenceNumber == channel.IncomingReliableSequenceNumber &&
		command.StartSequenceNumber <= channel.IncomingUnreliableSequenceNumber {
		return inboundIgnore
	}
	if command.FragmentCount == 0 ||
		command.FragmentCount > protocolMaximumFragmentCount ||
		command.FragmentNumber >= command.FragmentCount ||
		command.TotalLength > h.config.MaximumPacketSize ||
		command.TotalLength < command.FragmentCount ||
		command.FragmentOffset >= command.TotalLength ||
		len(command.Data) == 0 ||
		checkedUint32FromInt(len(command.Data)) > command.TotalLength-command.FragmentOffset {
		return inboundReject
	}

	start := h.findUnreliableFragmentCommand(channel, command.Header.ReliableSequenceNumber, command.StartSequenceNumber)
	if start == nil {
		if !p.CanQueueWaitingData(command.TotalLength, h.config.MaximumWaitingData) {
			return inboundReject
		}
		start = &peer.IncomingCommand{
			ReliableSequenceNumber:   command.Header.ReliableSequenceNumber,
			UnreliableSequenceNumber: command.StartSequenceNumber,
			Command: peer.Command{
				Header: peer.Header{
					Command:                protocol.CommandSendUnreliableFragment,
					ChannelID:              command.Header.ChannelID,
					Flags:                  command.Header.Flags,
					ReliableSequenceNumber: command.Header.ReliableSequenceNumber,
				},
			},
			Packet: &core.Packet{Data: make([]byte, int(command.TotalLength))},
		}
		start.SetFragmentCount(command.FragmentCount)
		p.AddWaitingData(command.TotalLength)
		channel.InsertIncomingUnreliableOrdered(start)
	} else if start.FragmentCount != command.FragmentCount || checkedUint32FromInt(len(start.Packet.Data)) != command.TotalLength {
		return inboundReject
	}

	if !start.MarkFragmentReceived(command.FragmentNumber) {
		return inboundIgnore
	}
	copy(start.Packet.Data[int(command.FragmentOffset):int(command.FragmentOffset)+len(command.Data)], command.Data)
	if start.IsComplete() {
		h.dispatchUnreliableCommands(p, channel)
	}
	return inboundAccept
}

func (h *Host) handleBandwidthLimit(p *peer.Peer, command protocol.BandwidthLimit) bool {
	if p.State != core.PeerStateConnected && p.State != core.PeerStateDisconnectLater {
		return false
	}
	if p.IncomingBandwidth != 0 {
		h.throttle.DecrementLimitedPeers()
	}
	p.IncomingBandwidth = command.IncomingBandwidth
	p.OutgoingBandwidth = command.OutgoingBandwidth
	if p.IncomingBandwidth != 0 {
		h.throttle.IncrementLimitedPeers()
	}
	// Recompute the per-peer window from the negotiated bandwidth pair so we
	// don't blanket-reset to MaximumWindowSize on every BandwidthLimit command.
	h.runtime[p].windowSize = negotiatedPeerWindowSize(h.throttle.OutgoingBudget(), p.IncomingBandwidth)
	h.throttle.MarkRecalculate()
	return true
}

func (h *Host) handleThrottleConfigure(p *peer.Peer, command protocol.ThrottleConfigure) bool {
	if p.State != core.PeerStateConnected && p.State != core.PeerStateDisconnectLater {
		return false
	}
	p.PacketThrottleInterval = command.PacketThrottleInterval
	p.PacketThrottleAcceleration = command.PacketThrottleAcceleration
	p.PacketThrottleDeceleration = command.PacketThrottleDeceleration
	return true
}

func (h *Host) queueReliableIncomingCommand(p *peer.Peer, cmd *peer.IncomingCommand) inboundDisposition {
	if p.State == core.PeerStateDisconnectLater {
		return inboundIgnore
	}
	channel := p.Channels[cmd.Command.Header.ChannelID]
	if !reliableSequenceWithinWindow(channel.IncomingReliableSequenceNumber, cmd.ReliableSequenceNumber) {
		return inboundIgnore
	}
	if cmd.ReliableSequenceNumber == channel.IncomingReliableSequenceNumber {
		return inboundIgnore
	}
	for elem := channel.IncomingReliableCommands.Back(); elem != nil; elem = elem.Prev() {
		existing := elem.Value()
		if existing.ReliableSequenceNumber == cmd.ReliableSequenceNumber {
			return inboundIgnore
		}
		if sequenceDistance(channel.IncomingReliableSequenceNumber, existing.ReliableSequenceNumber) <
			sequenceDistance(channel.IncomingReliableSequenceNumber, cmd.ReliableSequenceNumber) {
			break
		}
	}
	if !p.CanQueueWaitingData(checkedUint32FromInt(len(cmd.Packet.Data)), h.config.MaximumWaitingData) {
		return inboundReject
	}

	p.AddWaitingData(checkedUint32FromInt(len(cmd.Packet.Data)))
	channel.InsertIncomingReliableOrdered(cmd)
	h.dispatchReliableCommands(p, channel)
	return inboundAccept
}

func (h *Host) queueUnreliableIncomingCommand(p *peer.Peer, cmd *peer.IncomingCommand) inboundDisposition {
	if p.State == core.PeerStateDisconnectLater {
		return inboundIgnore
	}
	channel := p.Channels[cmd.Command.Header.ChannelID]
	if !reliableSequenceWithinWindow(channel.IncomingReliableSequenceNumber, cmd.ReliableSequenceNumber) {
		return inboundIgnore
	}
	if cmd.ReliableSequenceNumber == channel.IncomingReliableSequenceNumber &&
		cmd.UnreliableSequenceNumber <= channel.IncomingUnreliableSequenceNumber {
		return inboundIgnore
	}
	// Scan the full queue for an exact duplicate. An early-exit comparison on
	// raw uint16 values is incorrect when reliable sequence numbers straddle
	// 0xFFFF/0x0000 and can admit the same unreliable command twice.
	for elem := channel.IncomingUnreliableCommands.Back(); elem != nil; elem = elem.Prev() {
		existing := elem.Value()
		if existing.ReliableSequenceNumber == cmd.ReliableSequenceNumber &&
			existing.UnreliableSequenceNumber == cmd.UnreliableSequenceNumber {
			return inboundIgnore
		}
	}
	if !p.CanQueueWaitingData(checkedUint32FromInt(len(cmd.Packet.Data)), h.config.MaximumWaitingData) {
		return inboundReject
	}

	p.AddWaitingData(checkedUint32FromInt(len(cmd.Packet.Data)))
	channel.InsertIncomingUnreliableOrdered(cmd)
	h.dispatchUnreliableCommands(p, channel)
	return inboundAccept
}

func (h *Host) dispatchReliableCommands(p *peer.Peer, channel *peer.Channel) {
	moved := false
	for {
		front := channel.IncomingReliableCommands.Front()
		if front == nil {
			break
		}
		cmd := front.Value()
		if !cmd.IsComplete() || cmd.ReliableSequenceNumber != channel.IncomingReliableSequenceNumber+1 {
			break
		}

		channel.IncomingReliableCommands.Remove(front)
		channel.MarkIncomingReliableDispatched(cmd)
		p.QueueDispatchedCommand(cmd)
		moved = true
	}
	if moved {
		h.enqueuePeerDispatch(p)
	}
	if channel.IncomingUnreliableCommands.Len() > 0 {
		h.dispatchUnreliableCommands(p, channel)
	}
}

func (h *Host) dispatchUnreliableCommands(p *peer.Peer, channel *peer.Channel) {
	// Walk backwards so a newer complete packet can supersede incomplete
	// fragments on the current reliable anchor. Keep an unfinished tail:
	// its remaining fragments can still arrive out of order.
	newerComplete := false
	for elem := channel.IncomingUnreliableCommands.Back(); elem != nil; {
		cmd := elem.Value()
		prev := elem.Prev()
		if cmd.Command.Header.Command != protocol.CommandSendUnsequenced {
			drop := shouldDropUnreliable(channel, cmd)
			if !drop && cmd.ReliableSequenceNumber == channel.IncomingReliableSequenceNumber {
				if cmd.IsComplete() {
					newerComplete = true
				} else {
					drop = newerComplete
				}
			}
			if drop {
				channel.IncomingUnreliableCommands.Remove(elem)
				if cmd.Packet != nil {
					p.ReleaseWaitingData(checkedUint32FromInt(len(cmd.Packet.Data)))
				}
			}
		}
		elem = prev
	}

	moved := false
	for {
		front := channel.IncomingUnreliableCommands.Front()
		if front == nil {
			break
		}
		cmd := front.Value()
		if cmd.Command.Header.Command == protocol.CommandSendUnsequenced {
			channel.IncomingUnreliableCommands.Remove(front)
			p.QueueDispatchedCommand(cmd)
			moved = true
			continue
		}
		if cmd.ReliableSequenceNumber != channel.IncomingReliableSequenceNumber || !cmd.IsComplete() {
			break
		}
		channel.MarkIncomingUnreliableDispatched(cmd)
		channel.IncomingUnreliableCommands.Remove(front)
		p.QueueDispatchedCommand(cmd)
		moved = true
	}
	if moved {
		h.enqueuePeerDispatch(p)
	}
}

func shouldDropUnreliable(channel *peer.Channel, cmd *peer.IncomingCommand) bool {
	reliableWindow := cmd.ReliableSequenceNumber / peerReliableWindowSize
	currentWindow := channel.IncomingReliableSequenceNumber / peerReliableWindowSize
	if cmd.ReliableSequenceNumber < channel.IncomingReliableSequenceNumber {
		reliableWindow += peerReliableWindows
	}
	if reliableWindow < currentWindow || reliableWindow >= currentWindow+peerFreeReliableWindows-1 {
		return true
	}
	if cmd.ReliableSequenceNumber != channel.IncomingReliableSequenceNumber {
		return false
	}
	return cmd.UnreliableSequenceNumber <= channel.IncomingUnreliableSequenceNumber
}

func (h *Host) dispatchEvent() (Event, bool) {
	for len(h.dispatchQ) > 0 {
		p := h.dispatchQ[0]
		// Nil the popped slot so the backing array does not retain a peer
		// pointer past its useful life (lets GC reclaim reset peers).
		h.dispatchQ[0] = nil
		h.dispatchQ = h.dispatchQ[1:]
		delete(h.dispatchSet, p)

		switch p.State {
		case core.PeerStateConnectionPending, core.PeerStateConnectionSucceeded:
			p.State = core.PeerStateConnected
			// A peer has one dispatch slot. Data queued behind the handshake
			// needs another turn after the application sees EventConnect.
			if p.DispatchedCommands.Len() > 0 {
				h.enqueuePeerDispatch(p)
			}
			return Event{
				Type: core.EventConnect,
				Peer: p,
				Data: h.runtime[p].eventData,
			}, true
		case core.PeerStateConnected:
			cmd := p.PopDispatchedCommand()
			if cmd == nil {
				continue
			}
			// Nil-packet entries should not exist on the dispatch queue (every
			// queueing path constructs a packet); if one ever lands here, log
			// loudly and skip so the caller does not see EventReceive with a
			// nil Packet, but otherwise treat it as zero waiting bytes.
			if cmd.Packet == nil {
				h.logger.Warn("dispatch dropped nil-packet receive", "peer_id", p.IncomingPeerID)
				continue
			}
			p.ReleaseWaitingData(checkedUint32FromInt(len(cmd.Packet.Data)))
			if p.DispatchedCommands.Len() > 0 {
				h.enqueuePeerDispatch(p)
			}
			return Event{
				Type:      core.EventReceive,
				Peer:      p,
				ChannelID: cmd.Command.Header.ChannelID,
				Packet:    cmd.Packet,
			}, true
		case core.PeerStateZombie:
			h.throttle.MarkRecalculate()
			data := h.runtime[p].eventData
			h.resetPeer(p)
			return Event{
				Type: core.EventDisconnect,
				Peer: p,
				Data: data,
			}, true
		}
	}

	return Event{}, false
}

func parseHeader(payload []byte) (protocol.Header, bool) {
	header, err := protocol.ParseHeader(payload)
	return header, err == nil
}

func parseCommand(payload []byte) (protocol.PacketCommand, int, bool) {
	command, _, used, err := protocol.ParseCommand(payload)
	return command, used, err == nil
}

func decompressPayload(compressor core.Compressor, in, out []byte) (int, bool) {
	n, err := compressor.Decompress(in, out)
	return n, err == nil && n > 0 && n <= len(out)
}

func (h *Host) enqueuePeerDispatch(p *peer.Peer) {
	if _, ok := h.dispatchSet[p]; ok {
		return
	}
	h.dispatchSet[p] = struct{}{}
	h.dispatchQ = append(h.dispatchQ, p)
}

func (h *Host) removePeerDispatch(p *peer.Peer) {
	delete(h.dispatchSet, p)
	filtered := h.dispatchQ[:0]
	for _, queued := range h.dispatchQ {
		if queued != p {
			filtered = append(filtered, queued)
		}
	}
	h.dispatchQ = filtered
}

func (h *Host) notifyConnect(p *peer.Peer) {
	h.throttle.MarkRecalculate()
	previousState := p.State
	if p.State == core.PeerStateConnecting {
		p.State = core.PeerStateConnectionSucceeded
	} else {
		p.State = core.PeerStateConnectionPending
	}
	if h.logger.Enabled(context.Background(), slog.LevelDebug) {
		h.logger.Debug(
			"peer connect transition",
			"peer_id", p.IncomingPeerID,
			"from_state", previousState.String(),
			"to_state", p.State.String(),
		)
	}
	h.enqueuePeerDispatch(p)
}

func (h *Host) clearPeerQueues(p *peer.Peer) {
	h.removePeerDispatch(p)
	p.ResetQueues()
}

func (h *Host) resetPeer(p *peer.Peer) {
	incomingPeerID := p.IncomingPeerID
	connectID := p.ConnectID
	previousState := p.State

	h.removePeerDispatch(p)
	h.initializePeer(p, int(incomingPeerID), core.Address{}, core.PeerStateDisconnected, protocolMaximumPeerID, 0xFF, 0xFF)
	p.ConnectID = connectID
	h.runtime[p] = defaultPeerRuntime()

	if previousState != core.PeerStateDisconnected {
		h.logger.Info(
			"peer reset",
			"peer_id", incomingPeerID,
			"from_state", previousState.String(),
		)
	}
}

func (h *Host) queueAcknowledgement(p *peer.Peer, header protocol.CommandHeader, sentTime uint16) {
	switch p.State {
	case core.PeerStateDisconnecting, core.PeerStateAcknowledgingConnect, core.PeerStateDisconnected, core.PeerStateZombie:
		return
	case core.PeerStateAcknowledgingDisconnect:
		if header.Command != protocol.CommandDisconnect {
			return
		}
	}
	if int(header.ChannelID) < len(p.Channels) {
		channel := p.Channels[header.ChannelID]
		reliableWindow := header.ReliableSequenceNumber / peerReliableWindowSize
		currentWindow := channel.IncomingReliableSequenceNumber / peerReliableWindowSize
		if header.ReliableSequenceNumber < channel.IncomingReliableSequenceNumber {
			reliableWindow += peerReliableWindows
		}
		if reliableWindow >= currentWindow+peerFreeReliableWindows-1 &&
			reliableWindow <= currentWindow+peerFreeReliableWindows {
			return
		}
	}

	ack := &peer.Acknowledgement{
		SentTime: uint32(sentTime),
		Command: peer.Command{
			Header: peer.Header{
				Command:                header.Command,
				ChannelID:              header.ChannelID,
				Flags:                  header.Flags,
				ReliableSequenceNumber: header.ReliableSequenceNumber,
			},
		},
	}
	p.OutgoingDataTotal += checkedUint32FromInt(marshalAcknowledgement(ack).WireSize())
	p.Acknowledgements.PushBack(ack)
}

func (h *Host) removeSentReliableCommand(p *peer.Peer, reliableSequenceNumber uint16, channelID uint8) protocol.Command {
	if indexed := p.RemoveIndexedSentReliableCommand(reliableSequenceNumber, channelID); indexed != nil {
		cmd := p.SentReliableCommands.Remove(indexed)
		if cmd.Packet != nil {
			if uint32(cmd.FragmentLength) >= p.ReliableDataInTransit {
				p.ReliableDataInTransit = 0
			} else {
				p.ReliableDataInTransit -= uint32(cmd.FragmentLength)
			}
		}
		h.updateNextTimeout(p)
		return cmd.Command.Header.Command
	}

	for elem := p.SentReliableCommands.Front(); elem != nil; elem = elem.Next() {
		cmd := elem.Value()
		if cmd.ReliableSequenceNumber != reliableSequenceNumber || cmd.Command.Header.ChannelID != channelID {
			continue
		}
		p.UnindexSentReliableCommand(cmd)
		p.SentReliableCommands.Remove(elem)
		if cmd.Packet != nil {
			if uint32(cmd.FragmentLength) >= p.ReliableDataInTransit {
				p.ReliableDataInTransit = 0
			} else {
				p.ReliableDataInTransit -= uint32(cmd.FragmentLength)
			}
		}
		h.updateNextTimeout(p)
		return cmd.Command.Header.Command
	}

	return protocol.CommandNone
}

// peerThrottle adjusts the peer's packet-throttle counter based on the latest
// round-trip sample, mirroring enet_peer_throttle. The C version returns a
// direction code (-1/0/1) that no current call site uses, so this Go port
// returns nothing.
func peerThrottle(p *peer.Peer, roundTripTime uint32) {
	if p.LastRoundTripTime <= p.LastRoundTripTimeVariance {
		p.PacketThrottle = p.PacketThrottleLimit
		return
	}
	if roundTripTime <= p.LastRoundTripTime {
		p.PacketThrottle += p.PacketThrottleAcceleration
		if p.PacketThrottle > p.PacketThrottleLimit {
			p.PacketThrottle = p.PacketThrottleLimit
		}
		return
	}
	if roundTripTime > p.LastRoundTripTime+2*p.LastRoundTripTimeVariance {
		if p.PacketThrottle > p.PacketThrottleDeceleration {
			p.PacketThrottle -= p.PacketThrottleDeceleration
		} else {
			p.PacketThrottle = 0
		}
	}
}

func (h *Host) findReliableFragmentCommand(channel *peer.Channel, startSequence uint16) *peer.IncomingCommand {
	for elem := channel.IncomingReliableCommands.Back(); elem != nil; elem = elem.Prev() {
		cmd := elem.Value()
		if cmd.ReliableSequenceNumber == startSequence {
			return cmd
		}
		if sequenceDistance(channel.IncomingReliableSequenceNumber, cmd.ReliableSequenceNumber) <
			sequenceDistance(channel.IncomingReliableSequenceNumber, startSequence) {
			break
		}
	}

	return nil
}

func (h *Host) findUnreliableFragmentCommand(channel *peer.Channel, reliableSequence, startSequence uint16) *peer.IncomingCommand {
	for elem := channel.IncomingUnreliableCommands.Back(); elem != nil; elem = elem.Prev() {
		cmd := elem.Value()
		if cmd.ReliableSequenceNumber == reliableSequence && cmd.UnreliableSequenceNumber == startSequence {
			return cmd
		}
	}

	return nil
}

func commandHeader(command protocol.PacketCommand) protocol.CommandHeader {
	switch cmd := command.(type) {
	case protocol.Acknowledge:
		return cmd.Header
	case protocol.Connect:
		return cmd.Header
	case protocol.VerifyConnect:
		return cmd.Header
	case protocol.Disconnect:
		return cmd.Header
	case protocol.Ping:
		return cmd.Header
	case protocol.SendReliable:
		return cmd.Header
	case protocol.SendUnreliable:
		return cmd.Header
	case protocol.SendUnsequenced:
		return cmd.Header
	case protocol.SendFragment:
		return cmd.Header
	case protocol.BandwidthLimit:
		return cmd.Header
	case protocol.ThrottleConfigure:
		return cmd.Header
	default:
		return protocol.CommandHeader{}
	}
}

func canReceiveOnChannel(p *peer.Peer, channelID uint8) bool {
	if int(channelID) >= len(p.Channels) {
		return false
	}
	// Both post-handshake states have completed verification. The first
	// payload can follow the ACK in the same datagram or receive drain,
	// before dispatchEvent publishes EventConnect.
	switch p.State {
	case core.PeerStateConnectionPending, core.PeerStateConnectionSucceeded,
		core.PeerStateConnected, core.PeerStateDisconnectLater:
		return true
	default:
		return false
	}
}

func reliableSequenceWithinWindow(anchor, sequence uint16) bool {
	reliableWindow := sequence / peerReliableWindowSize
	currentWindow := anchor / peerReliableWindowSize
	if sequence < anchor {
		reliableWindow += peerReliableWindows
	}

	return reliableWindow >= currentWindow && reliableWindow < currentWindow+peerFreeReliableWindows-1
}

func nextSessionID(current, requested uint8) uint8 {
	const sessionMask = uint8(protocol.HeaderSessionMask >> protocol.HeaderSessionShift)

	sessionID := requested
	if sessionID == 0xFF {
		sessionID = current
	}
	sessionID = (sessionID + 1) & sessionMask
	if sessionID == current {
		sessionID = (sessionID + 1) & sessionMask
	}
	return sessionID
}

func clampUint32(value, minimum, maximum uint32) uint32 {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func minUint32(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}

func maxUint32(a, b uint32) uint32 {
	if a > b {
		return a
	}
	return b
}

func incomingChecksumSeed(p *peer.Peer) uint32 {
	if p == nil {
		return 0
	}

	return p.ConnectID
}

func sequenceDistance(anchor, sequence uint16) uint32 {
	if sequence >= anchor {
		return uint32(sequence - anchor)
	}

	return uint32(sequence) + (1 << 16) - uint32(anchor)
}
