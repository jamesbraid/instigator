package qemunet

import (
	"encoding/binary"
	"fmt"
	"net/netip"
)

const tcpStateEstablished uint32 = 5

type tcpRow struct {
	local  netip.AddrPort
	remote netip.AddrPort
	state  uint32
	pid    uint32
}

func normalizeAddrPort(ap netip.AddrPort) netip.AddrPort {
	if !ap.IsValid() {
		return ap
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

// checkPeerRows matches the peer's ESTABLISHED remote -> local row and verifies same-user
// ownership, failing closed on missing rows, ambiguous PIDs, lookup errors, or differing users.
func checkPeerRows(rows []tcpRow, local, remote netip.AddrPort, sameUser func(pid uint32) (bool, error)) (uint32, error) {
	local = normalizeAddrPort(local)
	remote = normalizeAddrPort(remote)
	if !local.IsValid() || !remote.IsValid() {
		return 0, fmt.Errorf("couldn't be checked: invalid endpoints (%v, %v)", local, remote)
	}

	var (
		matchedPID uint32
		found      bool
	)
	for _, row := range rows {
		if row.state != tcpStateEstablished {
			continue
		}
		if normalizeAddrPort(row.local) != remote || normalizeAddrPort(row.remote) != local {
			continue
		}
		if !found {
			matchedPID = row.pid
			found = true
		} else if row.pid != matchedPID {
			return 0, fmt.Errorf("couldn't be checked: multiple matching peer PIDs (%d, %d)", matchedPID, row.pid)
		}
	}
	if !found {
		return 0, fmt.Errorf("couldn't be checked: no established row for %s -> %s", remote, local)
	}

	ok, err := sameUser(matchedPID)
	if err != nil {
		return matchedPID, fmt.Errorf("couldn't be checked: %w", err)
	}
	if !ok {
		return matchedPID, fmt.Errorf("different user")
	}
	return matchedPID, nil
}

func parseTCP4Table(b []byte) ([]tcpRow, error) {
	const rowSize = 24
	if len(b) < 4 {
		return nil, fmt.Errorf("short TCP4 table (%d bytes)", len(b))
	}
	count := int(binary.LittleEndian.Uint32(b[:4]))
	if count > (len(b)-4)/rowSize {
		return nil, fmt.Errorf("truncated TCP4 table (%d entries in %d bytes)", count, len(b))
	}
	rows := make([]tcpRow, count)
	for i := range count {
		off := 4 + i*rowSize
		r := b[off : off+rowSize]
		rows[i] = tcpRow{
			state:  binary.LittleEndian.Uint32(r[0:4]),
			local:  netip.AddrPortFrom(netip.AddrFrom4([4]byte(r[4:8])), binary.BigEndian.Uint16(r[8:10])),
			remote: netip.AddrPortFrom(netip.AddrFrom4([4]byte(r[12:16])), binary.BigEndian.Uint16(r[16:18])),
			pid:    binary.LittleEndian.Uint32(r[20:24]),
		}
	}
	return rows, nil
}

func parseTCP6Table(b []byte) ([]tcpRow, error) {
	const rowSize = 56
	if len(b) < 4 {
		return nil, fmt.Errorf("short TCP6 table (%d bytes)", len(b))
	}
	count := int(binary.LittleEndian.Uint32(b[:4]))
	if count > (len(b)-4)/rowSize {
		return nil, fmt.Errorf("truncated TCP6 table (%d entries in %d bytes)", count, len(b))
	}
	rows := make([]tcpRow, count)
	for i := range count {
		off := 4 + i*rowSize
		r := b[off : off+rowSize]
		rows[i] = tcpRow{
			local:  netip.AddrPortFrom(netip.AddrFrom16([16]byte(r[0:16])), binary.BigEndian.Uint16(r[20:22])),
			remote: netip.AddrPortFrom(netip.AddrFrom16([16]byte(r[24:40])), binary.BigEndian.Uint16(r[44:46])),
			state:  binary.LittleEndian.Uint32(r[48:52]),
			pid:    binary.LittleEndian.Uint32(r[52:56]),
		}
	}
	return rows, nil
}
