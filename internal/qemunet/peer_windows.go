//go:build windows

package qemunet

import (
	"errors"
	"fmt"
	"net"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/jamesbraid/instigator/internal/logging"
)

var (
	iphlpapi            = windows.NewLazySystemDLL("iphlpapi.dll")
	getExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
)

const tcpTableOwnerPIDAll = 5

func checkTCPPeer(tc *net.TCPConn, log *logging.Logger) error {
	la, ok1 := tc.LocalAddr().(*net.TCPAddr)
	ra, ok2 := tc.RemoteAddr().(*net.TCPAddr)
	if !ok1 || !ok2 {
		err := fmt.Errorf("couldn't be checked: unexpected address types (%T, %T)", tc.LocalAddr(), tc.RemoteAddr())
		log.Warnf("qemunet: refused TCP connection (pid 0): %v", err)
		return err
	}
	local := normalizeAddrPort(la.AddrPort())
	remote := normalizeAddrPort(ra.AddrPort())

	var (
		rows []tcpRow
		err  error
	)
	if local.Addr().Is4() {
		rows, err = readTCPTable(windows.AF_INET, parseTCP4Table)
	} else {
		rows, err = readTCPTable(windows.AF_INET6, parseTCP6Table)
	}
	if err != nil {
		log.Warnf("qemunet: refused TCP connection from %s (pid 0): couldn't be checked: %v", remote, err)
		return err
	}

	pid, err := checkPeerRows(rows, local, remote, sameWindowsUser)
	if err != nil {
		log.Warnf("qemunet: refused TCP connection from %s (pid %d): %v", remote, pid, err)
		return err
	}
	return nil
}

func readTCPTable(af uint32, parse func([]byte) ([]tcpRow, error)) ([]tcpRow, error) {
	var size uint32 = 16 * 1024
	for range 4 {
		buf := make([]byte, size)
		r1, _, _ := getExtendedTcpTable.Call(
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&size)),
			0,
			uintptr(af),
			tcpTableOwnerPIDAll,
			0,
		)
		switch windows.Errno(r1) {
		case windows.ERROR_SUCCESS:
			return parse(buf[:min(int(size), len(buf))])
		case windows.ERROR_INSUFFICIENT_BUFFER:
			if size == 0 {
				return nil, errors.New("GetExtendedTcpTable returned size 0")
			}
			continue
		default:
			return nil, fmt.Errorf("GetExtendedTcpTable(af=%d): %w", af, windows.Errno(r1))
		}
	}
	return nil, fmt.Errorf("GetExtendedTcpTable(af=%d): buffer kept growing", af)
}

func sameWindowsUser(pid uint32) (bool, error) {
	if pid == 0 {
		return false, errors.New("zero peer pid")
	}
	mine, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, fmt.Errorf("current process token user: %w", err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false, fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(h)

	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return false, fmt.Errorf("open process %d token: %w", pid, err)
	}
	defer tok.Close()

	theirs, err := tok.GetTokenUser()
	if err != nil {
		return false, fmt.Errorf("process %d token user: %w", pid, err)
	}
	return windows.EqualSid(mine.User.Sid, theirs.User.Sid), nil
}
