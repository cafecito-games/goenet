// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

package goenet

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/cafecito-games/goenet/internal/core"
	"github.com/cafecito-games/goenet/internal/peer"
)

// PeerState mirrors ENetPeerState ordinal values.
type PeerState = core.PeerState

const (
	// PeerStateDisconnected reports that no live session exists for the peer.
	PeerStateDisconnected = core.PeerStateDisconnected
	// PeerStateConnecting reports that an outbound connect command was queued.
	PeerStateConnecting = core.PeerStateConnecting
	// PeerStateAcknowledgingConnect reports that the peer is acknowledging an inbound connect.
	PeerStateAcknowledgingConnect = core.PeerStateAcknowledgingConnect
	// PeerStateConnectionPending reports that the peer is waiting for verify-connect.
	PeerStateConnectionPending = core.PeerStateConnectionPending
	// PeerStateConnectionSucceeded reports that the connect handshake has succeeded locally.
	PeerStateConnectionSucceeded = core.PeerStateConnectionSucceeded
	// PeerStateConnected reports that the peer is fully connected.
	PeerStateConnected = core.PeerStateConnected
	// PeerStateDisconnectLater reports that disconnect is deferred until reliable queues drain.
	PeerStateDisconnectLater = core.PeerStateDisconnectLater
	// PeerStateDisconnecting reports that a graceful disconnect is in progress.
	PeerStateDisconnecting = core.PeerStateDisconnecting
	// PeerStateAcknowledgingDisconnect reports that disconnect acknowledgment is pending.
	PeerStateAcknowledgingDisconnect = core.PeerStateAcknowledgingDisconnect
	// PeerStateZombie reports that the peer is awaiting local cleanup after disconnect.
	PeerStateZombie = core.PeerStateZombie
)

// PeerSender is the outbound send capability of a Peer.
//
// Consumers that narrow Peer behind a local interface should embed PeerSender
// instead of redeclaring Send when they need to preserve the upstream method
// identity.
type PeerSender interface {
	Send(channelID uint8, packet *Packet) error
}

// Peer is the public handle for a remote endpoint.
//
// # Lifecycle
//
// A Peer becomes visible to a caller through one of:
//   - Host.Connect, which returns the new outbound peer.
//   - Service-loop EventConnect, which surfaces an inbound peer that just
//     completed the ENet connect handshake.
//
// The handle remains valid up to and including the EventDisconnect or
// EventDisconnectTimeout event for that peer. Once that terminal event is
// returned from Service, the host detaches its internal binding from the
// handle. Any path that resets locally without a terminal event—including
// Reset, DisconnectNow, and handshake-state Disconnect or DisconnectLater—
// detaches the handle immediately after succeeding. Subsequent sends and
// disconnects return ErrNilPeer. State returns PeerStateDisconnected, Stats
// reports false, and remote-address accessors report no address. Reusing a
// slot for a new session allocates a fresh Peer. Stale handles are never rebound.
//
// # Concurrency
//
// All public methods on Peer are safe for concurrent use. Field access on
// Peer (raw, generation, state) is synchronized via the owning Host's mutex;
// never read those fields outside that lock.
//
// state is a cached copy of raw.State. It survives the moment translateEvent
// clears raw on a terminal event so callers holding the handle past that
// event still see PeerStateDisconnected from State() instead of a misleading
// default. While raw is non-nil, State() reads from it directly and refreshes
// the cache as a side effect.
type Peer struct {
	host       *Host
	raw        *peer.Peer
	generation uint64
	state      PeerState
}

// lockedRaw acquires host.mu and returns the peer's currently-bound raw pointer.
// On success the lock is held and the caller must `defer p.host.mu.Unlock()`.
// Returns ErrHostClosed or ErrNilPeer with the lock released on the error path.
func (p *Peer) lockedRaw() (*peer.Peer, error) {
	if p == nil || p.host == nil {
		return nil, ErrNilPeer
	}
	if err := p.host.lockOpen(); err != nil {
		return nil, err
	}
	raw, err := p.host.rawPeerLocked(p)
	if err != nil {
		p.host.mu.Unlock()
	}
	return raw, err
}

// rawPeerLocked checks ownership before reading fields guarded by h.mu.
// The caller must hold h.mu.
func (h *Host) rawPeerLocked(p *Peer) (*peer.Peer, error) {
	if p == nil || p.host != h || p.raw == nil {
		return nil, ErrNilPeer
	}
	if p.generation != p.raw.Generation {
		h.detachPeer(p.raw, p)
		return nil, ErrNilPeer
	}
	return p.raw, nil
}

// State returns the current peer state snapshot. Safe for concurrent use.
func (p *Peer) State() PeerState {
	if p == nil {
		return PeerStateDisconnected
	}
	if p.host == nil {
		return p.state
	}
	p.host.mu.Lock()
	defer p.host.mu.Unlock()
	if p.raw != nil && p.generation != p.raw.Generation {
		p.host.detachPeer(p.raw, p)
	}
	if p.raw != nil {
		p.state = p.raw.State
	}
	return p.state
}

// RemoteAddr returns the peer's remote network address when available.
//
// The returned net.Addr is a defensive copy so callers cannot mutate peer state.
// Prefer RemoteAddrPort for new code when you want an immutable address value.
func (p *Peer) RemoteAddr() net.Addr {
	return cloneNetAddr(p.remoteUDPAddr())
}

// RemoteAddrPort returns the peer's remote address as an immutable netip.AddrPort.
func (p *Peer) RemoteAddrPort() netip.AddrPort {
	raw, err := p.lockedRaw()
	if err != nil {
		return netip.AddrPort{}
	}
	defer p.host.mu.Unlock()
	return raw.Address.AddrPort()
}

// PeerStats is a snapshot of the local host's estimates for one peer session.
type PeerStats struct {
	// RoundTripTime and RoundTripTimeVariance are ENet's smoothed RTT and
	// deviation estimates, with millisecond resolution. Until RTTMeasured
	// is true they hold the initial values of 500 ms and zero.
	RoundTripTime         time.Duration
	RoundTripTimeVariance time.Duration

	// PacketLoss is a ratio from 0 to 1. Each window divides reliable command
	// timeouts by all outgoing commands sent, including retries and unreliable
	// traffic but excluding acknowledgements. ENet weights the new ratio by
	// 1/8 and the previous estimate by 7/8, starting at zero, in units of 1/65536.
	PacketLoss float64

	// RTTMeasured reports whether an acknowledgement has supplied an RTT sample.
	RTTMeasured bool
	// PacketLossMeasured reports whether a window has completed. A window
	// starts with the first send and closes on the first Service or Flush
	// that processes the peer at least 10 seconds later.
	PacketLossMeasured bool
}

// Stats returns a snapshot of the peer's connection statistics. It is safe
// for concurrent use. The second result is false for a nil or detached peer,
// a reused slot, or a closed host. A valid peer can still be waiting for
// its first measurement. See [PeerStats].
func (p *Peer) Stats() (PeerStats, bool) {
	raw, err := p.lockedRaw()
	if err != nil {
		return PeerStats{}, false
	}
	defer p.host.mu.Unlock()
	return PeerStats{
		RoundTripTime:         time.Duration(raw.RoundTripTime) * time.Millisecond,
		RoundTripTimeVariance: time.Duration(raw.RoundTripTimeVariance) * time.Millisecond,
		PacketLoss:            float64(raw.PacketLoss) / peer.PacketLossScale,
		RTTMeasured:           raw.RTTMeasured,
		PacketLossMeasured:    raw.PacketLossMeasured,
	}, true
}

// Send queues a packet for transmission to the peer.
func (p *Peer) Send(channelID uint8, packet *Packet) error {
	corePacket := copyPacketIn(packet)
	raw, err := p.lockedRaw()
	if err != nil {
		return err
	}
	defer p.host.mu.Unlock()
	p.host.engine.SetServiceTime(p.host.nowMs())
	return p.host.engine.SendOwned(raw, channelID, corePacket)
}

// Disconnect queues a graceful ENet-compatible disconnect request.
func (p *Peer) Disconnect(ctx context.Context, data uint32) error {
	raw, err := p.lockedRaw()
	if err != nil {
		return err
	}
	defer p.host.mu.Unlock()
	p.host.engine.SetServiceTime(p.host.nowMs())
	if err := p.host.engine.Disconnect(ctx, raw, data); err != nil {
		return err
	}
	p.state = raw.State
	if raw.State == core.PeerStateDisconnected {
		p.host.detachPeer(raw, p)
	}
	return nil
}

// DisconnectNow forcefully notifies the remote peer, flushes immediately,
// resets locally, and invalidates this handle.
func (p *Peer) DisconnectNow(ctx context.Context, data uint32) error {
	raw, err := p.lockedRaw()
	if err != nil {
		return err
	}
	defer p.host.mu.Unlock()
	p.host.engine.SetServiceTime(p.host.nowMs())
	if err := p.host.engine.DisconnectNow(ctx, raw, data); err != nil {
		return err
	}
	p.state = raw.State
	if raw.State == core.PeerStateDisconnected {
		p.host.detachPeer(raw, p)
	}
	return nil
}

// DisconnectLater defers disconnect until outbound reliable work drains.
func (p *Peer) DisconnectLater(ctx context.Context, data uint32) error {
	raw, err := p.lockedRaw()
	if err != nil {
		return err
	}
	defer p.host.mu.Unlock()
	p.host.engine.SetServiceTime(p.host.nowMs())
	if err := p.host.engine.DisconnectLater(ctx, raw, data); err != nil {
		return err
	}
	p.state = raw.State
	if raw.State == core.PeerStateDisconnected {
		p.host.detachPeer(raw, p)
	}
	return nil
}

// Reset immediately drops local peer state without a wire notification and
// invalidates this handle.
func (p *Peer) Reset() {
	raw, err := p.lockedRaw()
	if err != nil {
		return
	}
	defer p.host.mu.Unlock()
	p.host.engine.Reset(raw)
	p.host.detachPeer(raw, p)
}

func (p *Peer) remoteUDPAddr() *net.UDPAddr {
	raw, err := p.lockedRaw()
	if err != nil {
		return nil
	}
	defer p.host.mu.Unlock()
	return core.UDPAddrFromAddress(raw.Address)
}
