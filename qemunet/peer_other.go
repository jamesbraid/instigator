//go:build !windows

package qemunet

import (
	"net"

	"irix.fans/instigator/logging"
)

func checkTCPPeer(*net.TCPConn, *logging.Logger) error { return nil }
