// Copyright (c) 2026 Cafecito Games LLC
// SPDX-License-Identifier: MIT

//go:build !linux

package socket

import (
	"net"

	"github.com/cafecito-games/goenet/internal/core"
)

func newPollReader(*net.UDPConn) func([]byte) (int, core.Address, error) { return nil }
