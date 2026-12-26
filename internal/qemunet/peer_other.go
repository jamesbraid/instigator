//go:build !windows

package qemunet

import (
	"net"

	"github.com/jamesbraid/instigator/internal/logging"
)

func checkTCPPeer(*net.TCPConn, *logging.Logger) error { return nil }
