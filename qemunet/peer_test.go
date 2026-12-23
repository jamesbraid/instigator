package qemunet

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestCheckPeerRows(t *testing.T) {
	srv := netip.MustParseAddrPort("127.0.0.1:19000")
	cli := netip.MustParseAddrPort("127.0.0.1:54321")

	t.Run("same_user_allowed", func(t *testing.T) {
		rows := []tcpRow{
			{local: srv, remote: cli, state: tcpStateEstablished, pid: 100}, // server side
			{local: cli, remote: srv, state: tcpStateEstablished, pid: 200}, // peer side
		}
		var checked []uint32
		pid, err := checkPeerRows(rows, srv, cli, func(p uint32) (bool, error) {
			checked = append(checked, p)
			return true, nil
		})
		if err != nil {
			t.Fatalf("checkPeerRows: %v", err)
		}
		if pid != 200 || len(checked) != 1 || checked[0] != 200 {
			t.Fatalf("pid=%d checked=%v, want 200", pid, checked)
		}
	})

	t.Run("ipv4_mapped_ipv6_matches_ipv4", func(t *testing.T) {
		mappedCli := netip.MustParseAddrPort("[::ffff:127.0.0.1]:54321")
		mappedSrv := netip.MustParseAddrPort("[::ffff:127.0.0.1]:19000")
		rows := []tcpRow{
			{local: mappedCli, remote: mappedSrv, state: tcpStateEstablished, pid: 321},
		}
		pid, err := checkPeerRows(rows, srv, cli, func(p uint32) (bool, error) {
			return p == 321, nil
		})
		if err != nil || pid != 321 {
			t.Fatalf("pid=%d err=%v, want (321, nil)", pid, err)
		}
	})

	t.Run("duplicate_same_pid_allowed", func(t *testing.T) {
		rows := []tcpRow{
			{local: cli, remote: srv, state: tcpStateEstablished, pid: 444},
			{local: cli, remote: srv, state: tcpStateEstablished, pid: 444},
		}
		pid, err := checkPeerRows(rows, srv, cli, func(uint32) (bool, error) {
			return true, nil
		})
		if err != nil || pid != 444 {
			t.Fatalf("pid=%d err=%v, want (444, nil)", pid, err)
		}
	})

	t.Run("missing_peer_row_denied", func(t *testing.T) {
		rows := []tcpRow{
			{local: srv, remote: cli, state: tcpStateEstablished, pid: 100},
		}
		pid, err := checkPeerRows(rows, srv, cli, func(uint32) (bool, error) {
			t.Fatal("sameUser should not be called without a matching row")
			return false, nil
		})
		if err == nil || pid != 0 {
			t.Fatalf("pid=%d err=%v, want (0, non-nil)", pid, err)
		}
	})

	t.Run("non_established_ignored", func(t *testing.T) {
		rows := []tcpRow{
			{local: cli, remote: srv, state: 11, pid: 200}, // TIME_WAIT
			{local: cli, remote: srv, state: 2, pid: 200},  // LISTEN
		}
		if _, err := checkPeerRows(rows, srv, cli, func(uint32) (bool, error) { return true, nil }); err == nil {
			t.Fatal("expected error when only non-ESTABLISHED rows match")
		}
	})

	t.Run("multiple_distinct_pids_denied", func(t *testing.T) {
		rows := []tcpRow{
			{local: cli, remote: srv, state: tcpStateEstablished, pid: 200},
			{local: cli, remote: srv, state: tcpStateEstablished, pid: 201},
		}
		pid, err := checkPeerRows(rows, srv, cli, func(uint32) (bool, error) {
			t.Fatal("sameUser should not be called on ambiguous PIDs")
			return false, nil
		})
		if err == nil || pid != 0 {
			t.Fatalf("pid=%d err=%v, want (0, non-nil)", pid, err)
		}
	})

	t.Run("different_user_denied", func(t *testing.T) {
		rows := []tcpRow{
			{local: cli, remote: srv, state: tcpStateEstablished, pid: 555},
		}
		pid, err := checkPeerRows(rows, srv, cli, func(uint32) (bool, error) {
			return false, nil
		})
		if err == nil || !strings.Contains(err.Error(), "different user") || pid != 555 {
			t.Fatalf("pid=%d err=%v, want (555, different user)", pid, err)
		}
	})

	t.Run("lookup_error_denied", func(t *testing.T) {
		rows := []tcpRow{
			{local: cli, remote: srv, state: tcpStateEstablished, pid: 666},
		}
		pid, err := checkPeerRows(rows, srv, cli, func(uint32) (bool, error) {
			return true, errors.New("access denied")
		})
		if err == nil || !strings.Contains(err.Error(), "access denied") || pid != 666 {
			t.Fatalf("pid=%d err=%v, want (666, access denied)", pid, err)
		}
	})

	t.Run("invalid_endpoints_denied", func(t *testing.T) {
		if _, err := checkPeerRows(nil, netip.AddrPort{}, cli, func(uint32) (bool, error) { return true, nil }); err == nil {
			t.Fatal("expected error for invalid local AddrPort")
		}
	})
}

func TestParseTCPTables(t *testing.T) {
	t.Run("ipv4", func(t *testing.T) {
		buf := make([]byte, 4+24)
		binary.LittleEndian.PutUint32(buf[0:4], 1)
		row := buf[4:]
		binary.LittleEndian.PutUint32(row[0:4], tcpStateEstablished)
		copy(row[4:8], []byte{127, 0, 0, 1})
		binary.BigEndian.PutUint16(row[8:10], 54321)
		copy(row[12:16], []byte{127, 0, 0, 1})
		binary.BigEndian.PutUint16(row[16:18], 19000)
		binary.LittleEndian.PutUint32(row[20:24], 4242)

		rows, err := parseTCP4Table(buf)
		if err != nil {
			t.Fatalf("parseTCP4Table: %v", err)
		}
		if len(rows) != 1 || rows[0].pid != 4242 || rows[0].state != tcpStateEstablished ||
			rows[0].local != netip.MustParseAddrPort("127.0.0.1:54321") ||
			rows[0].remote != netip.MustParseAddrPort("127.0.0.1:19000") {
			t.Fatalf("unexpected parsed row: %+v", rows)
		}
		if _, err := parseTCP4Table(buf[:10]); err == nil {
			t.Fatal("expected error for truncated TCP4 table")
		}
	})

	t.Run("ipv6", func(t *testing.T) {
		buf := make([]byte, 4+56)
		binary.LittleEndian.PutUint32(buf[0:4], 1)
		row := buf[4:]
		row[15] = 1 // ::1
		binary.BigEndian.PutUint16(row[20:22], 51111)
		row[39] = 1 // ::1
		binary.BigEndian.PutUint16(row[44:46], 19000)
		binary.LittleEndian.PutUint32(row[48:52], tcpStateEstablished)
		binary.LittleEndian.PutUint32(row[52:56], 7373)

		rows, err := parseTCP6Table(buf)
		if err != nil {
			t.Fatalf("parseTCP6Table: %v", err)
		}
		if len(rows) != 1 || rows[0].pid != 7373 || rows[0].state != tcpStateEstablished ||
			rows[0].local != netip.MustParseAddrPort("[::1]:51111") ||
			rows[0].remote != netip.MustParseAddrPort("[::1]:19000") {
			t.Fatalf("unexpected parsed row: %+v", rows)
		}
		if _, err := parseTCP6Table(buf[:20]); err == nil {
			t.Fatal("expected error for truncated TCP6 table")
		}
	})
}
