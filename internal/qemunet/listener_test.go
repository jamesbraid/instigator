package qemunet

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jamesbraid/instigator/internal/bootp"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "q-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

// TestListenerAcceptsAndServes drives the whole endpoint path: Instigator
// listens on a Unix socket, a machine connects, and the accepted Network
// carries a real BOOTP exchange.
func TestListenerAcceptsAndServes(t *testing.T) {
	path := shortSocketPath(t)
	l, err := Listen(path, Config{ServerIP: netip.AddrFrom4(testSrvIP), PrefixLen: 24, MAC: net.HardwareAddr([]byte(testSrvMAC))})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer l.Close()

	gstCh := make(chan *Network, 1)
	errCh := make(chan error, 1)
	go func() {
		c, derr := net.Dial("unix", path)
		if derr != nil {
			errCh <- derr
			return
		}
		g, gerr := New(c, Config{ServerIP: netip.AddrFrom4(testGstIP), PrefixLen: 24, MAC: net.HardwareAddr([]byte(testGstMAC))})
		if gerr != nil {
			errCh <- gerr
			return
		}
		gstCh <- g
	}()

	srv, err := l.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer srv.Close()

	var gst *Network
	select {
	case gst = <-gstCh:
		defer gst.Close()
	case err := <-errCh:
		t.Fatalf("guest connect: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("guest never connected")
	}

	pc, err := srv.ListenPacket(67)
	if err != nil {
		t.Fatalf("srv.ListenPacket(67): %v", err)
	}
	defer pc.Close()
	bs := &bootp.Server{
		ServerIP: netip.AddrFrom4(testSrvIP),
		Netmask:  netip.MustParsePrefix("10.98.0.0/24"),
		Clients:  []bootp.Client{{Name: "guest", MAC: net.HardwareAddr([]byte(testGstMAC)), IP: netip.AddrFrom4(testGstIP)}},
	}
	go bs.Serve(pc)

	client, err := gst.ListenPacket(68)
	if err != nil {
		t.Fatalf("gst.ListenPacket(68): %v", err)
	}
	defer client.Close()
	if _, err := client.WriteTo(bootpRequest(testGstMAC, "boot"), &net.UDPAddr{IP: net.IPv4bcast, Port: 67}); err != nil {
		t.Fatalf("guest BOOTREQUEST: %v", err)
	}
	reply := make([]byte, 512)
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := client.ReadFrom(reply); err != nil {
		t.Fatalf("guest never received a BOOTREPLY over the Unix socket: %v", err)
	}
	if reply[0] != 2 || net.IP(reply[16:20]).String() != "10.98.0.65" {
		t.Fatalf("bad reply: op=%d yiaddr=%s", reply[0], net.IP(reply[16:20]))
	}
}

func TestUnixListenerCanReopenAfterClose(t *testing.T) {
	path := shortSocketPath(t)
	cfg := Config{ServerIP: netip.AddrFrom4(testSrvIP), PrefixLen: 24, MAC: net.HardwareAddr([]byte(testSrvMAC))}
	first, err := Listen(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := Listen(path, cfg)
	if err != nil {
		t.Fatalf("reopen after Close: %v", err)
	}
	defer second.Close()
}

// A socket left by a killed run must not block the next start, but a live
// one, or a file that is not a socket, is never removed.
func TestUnixListenerReplacesOnlyAStaleSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("stale sockets are replaced only on Linux")
	}
	cfg := Config{ServerIP: netip.AddrFrom4(testSrvIP), PrefixLen: 24, MAC: net.HardwareAddr([]byte(testSrvMAC))}
	stale := shortSocketPath(t)
	ln, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	l, err := Listen(stale, cfg)
	if err != nil {
		t.Fatalf("Listen over a stale socket: %v", err)
	}
	l.Close()

	live := shortSocketPath(t)
	held, err := net.Listen("unix", live)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if l, err := Listen(live, cfg); err == nil {
		l.Close()
		t.Fatal("Listen took over a socket that is still listening")
	}
	if c, err := net.Dial("unix", live); err != nil {
		t.Fatalf("the live socket no longer accepts: %v", err)
	} else {
		c.Close()
	}

	plain := shortSocketPath(t)
	if err := os.WriteFile(plain, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if l, err := Listen(plain, cfg); err == nil {
		l.Close()
		t.Fatal("Listen replaced a regular file")
	}
	if b, err := os.ReadFile(plain); err != nil || string(b) != "keep" {
		t.Fatalf("regular file = %q, %v; want it untouched", b, err)
	}
}

func TestListenTCPRejectsNonLoopback(t *testing.T) {
	cfg := Config{ServerIP: netip.AddrFrom4(testSrvIP), PrefixLen: 24, MAC: net.HardwareAddr([]byte(testSrvMAC))}
	for _, address := range []string{"0.0.0.0:12345", "192.0.2.1:12345", "localhost:12345", "127.0.0.1:0"} {
		if l, err := ListenTCP(address, cfg); err == nil {
			l.Close()
			t.Errorf("ListenTCP(%q) accepted a non-loopback or unusable address", address)
		}
	}
}

func testListenConfig() Config {
	return Config{
		ServerIP:  netip.AddrFrom4(testSrvIP),
		PrefixLen: 24,
		MAC:       net.HardwareAddr([]byte(testSrvMAC)),
	}
}

func listenUnixTest(t *testing.T) (*Listener, string) {
	t.Helper()
	path := shortSocketPath(t)
	l, err := Listen(path, testListenConfig())
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return l, path
}

func acceptAsync(t *testing.T, l *Listener) <-chan *Network {
	t.Helper()
	ch := make(chan *Network, 1)
	go func() {
		n, err := l.Accept()
		if err != nil {
			return
		}
		ch <- n
	}()
	return ch
}

func mustAccept(t *testing.T, ch <-chan *Network) *Network {
	t.Helper()
	select {
	case n := <-ch:
		t.Cleanup(func() { n.Close() })
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return within 5s")
		return nil
	}
}

func dialUnixTest(t *testing.T, path string) net.Conn {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func assertConnClosed(t *testing.T, c net.Conn) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var buf [1]byte
	if _, err := c.Read(buf[:]); err == nil {
		t.Fatal("expected connection to be closed, but Read succeeded")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("connection was not closed within 5s: %v", err)
	}
}

func udpEthernetFrame(dstPort int, payload []byte) []byte {
	ipLen := 20 + 8 + len(payload)
	frame := make([]byte, 14+ipLen)
	copy(frame[0:6], testSrvMAC)
	copy(frame[6:12], testGstMAC)
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)

	ip := frame[14 : 14+20]
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(ipLen))
	ip[8] = 64
	ip[9] = 17
	copy(ip[12:16], testGstIP[:])
	copy(ip[16:20], testSrvIP[:])
	var sum uint32
	for i := 0; i < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(ip[i : i+2]))
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	binary.BigEndian.PutUint16(ip[10:12], ^uint16(sum))

	udp := frame[14+20 : 14+28]
	binary.BigEndian.PutUint16(udp[0:2], 40000)
	binary.BigEndian.PutUint16(udp[2:4], uint16(dstPort))
	binary.BigEndian.PutUint16(udp[4:6], uint16(8+len(payload)))
	copy(frame[14+28:], payload)
	return frame
}

func writeFramedUDP(t *testing.T, c net.Conn, dstPort int, payload []byte) {
	t.Helper()
	if err := (&frameWriter{w: c}).write(udpEthernetFrame(dstPort, payload)); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func readUDPPayload(t *testing.T, pc net.PacketConn) []byte {
	t.Helper()
	pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	return buf[:n]
}

func waitForSlotState(t *testing.T, l *Listener, check func(*streamSlot) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		s := l.slot
		l.mu.Unlock()
		if s != nil {
			s.mu.Lock()
			ok := check(s)
			s.mu.Unlock()
			if ok {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("listener slot did not reach expected state within 5s")
}

func TestListenerIgnoresStrayConnections(t *testing.T) {
	t.Run("http_before_client", func(t *testing.T) {
		l, path := listenUnixTest(t)
		acc := acceptAsync(t, l)

		stray := dialUnixTest(t, path)
		srv := mustAccept(t, acc)
		if _, err := stray.Write([]byte("GET / HTTP/1.1\r\n\r\n")); err != nil {
			t.Fatalf("write stray HTTP: %v", err)
		}
		assertConnClosed(t, stray)

		pc, err := srv.ListenPacket(9001)
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()

		real := dialUnixTest(t, path)
		writeFramedUDP(t, real, 9001, []byte("first-frame"))
		writeFramedUDP(t, real, 9001, []byte("second-frame"))

		if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("first-frame")) {
			t.Fatalf("first payload = %q, want %q", got, "first-frame")
		}
		if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("second-frame")) {
			t.Fatalf("second payload = %q, want %q", got, "second-frame")
		}
	})

	t.Run("invalid_lengths_while_waiting", func(t *testing.T) {
		l, path := listenUnixTest(t)
		acc := acceptAsync(t, l)

		idle := dialUnixTest(t, path)
		srv := mustAccept(t, acc)

		tooShort := dialUnixTest(t, path)
		if err := (&frameWriter{w: tooShort}).write(bytes.Repeat([]byte{0xaa}, 13)); err != nil {
			t.Fatal(err)
		}
		assertConnClosed(t, tooShort)

		tooLong := dialUnixTest(t, path)
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], maxFrame+1)
		if _, err := tooLong.Write(hdr[:]); err != nil {
			t.Fatal(err)
		}
		assertConnClosed(t, tooLong)

		pc, err := srv.ListenPacket(9002)
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()

		real := dialUnixTest(t, path)
		writeFramedUDP(t, real, 9002, []byte("valid-first"))
		assertConnClosed(t, idle)

		if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("valid-first")) {
			t.Fatalf("first payload = %q, want %q", got, "valid-first")
		}
	})
}

func TestListenerIdleHolderDisplacedByValidClient(t *testing.T) {
	l, path := listenUnixTest(t)
	acc := acceptAsync(t, l)

	// An idle connection takes the empty slot at once before sending anything,
	// so outbound traffic from Instigator reaches it immediately.
	idle := dialUnixTest(t, path)
	srv := mustAccept(t, acc)

	sender, err := srv.ListenPacket(0)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if _, err := sender.WriteTo([]byte("wake"), &net.UDPAddr{IP: net.IPv4bcast, Port: 68}); err != nil {
		t.Fatalf("WriteTo unproven holder: %v", err)
	}
	r := frameReader{r: idle}
	idle.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := r.read(maxFrame); err != nil {
		t.Fatalf("idle holder did not receive outbound frame immediately: %v", err)
	}
	idle.SetReadDeadline(time.Time{})

	pc, err := srv.ListenPacket(9003)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	// A real client sending a valid frame displaces the silent holder.
	real := dialUnixTest(t, path)
	writeFramedUDP(t, real, 9003, []byte("first-from-real"))
	writeFramedUDP(t, real, 9003, []byte("second-from-real"))

	assertConnClosed(t, idle)
	if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("first-from-real")) {
		t.Fatalf("first payload = %q, want %q", got, "first-from-real")
	}
	if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("second-from-real")) {
		t.Fatalf("second payload = %q, want %q", got, "second-from-real")
	}
}

func TestListenerProvenHolderNotDisplaced(t *testing.T) {
	l, path := listenUnixTest(t)
	acc := acceptAsync(t, l)

	first := dialUnixTest(t, path)
	srv := mustAccept(t, acc)
	pc, err := srv.ListenPacket(9004)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	writeFramedUDP(t, first, 9004, []byte("proven-first"))
	if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("proven-first")) {
		t.Fatalf("first payload = %q, want %q", got, "proven-first")
	}

	second := dialUnixTest(t, path)
	// Write may succeed into the local socket buffer or fail with reset/pipe
	// once rejected; either way it must be closed and never displace first.
	_, _ = second.Write(append([]byte{0, 0, 0, 50}, bytes.Repeat([]byte{'z'}, 50)...))
	assertConnClosed(t, second)

	writeFramedUDP(t, first, 9004, []byte("still-first"))
	if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("still-first")) {
		t.Fatalf("subsequent payload = %q, want %q", got, "still-first")
	}
}

func TestListenerDropsOldestWaiterAtCap(t *testing.T) {
	l, path := listenUnixTest(t)
	acc := acceptAsync(t, l)

	holder := dialUnixTest(t, path)
	srv := mustAccept(t, acc)

	waiters := make([]net.Conn, maxPendingWaiters)
	for i := range maxPendingWaiters {
		waiters[i] = dialUnixTest(t, path)
		want := i + 1
		waitForSlotState(t, l, func(s *streamSlot) bool {
			return len(s.waiters) == want
		})
	}

	newest := dialUnixTest(t, path)
	assertConnClosed(t, waiters[0])

	// Confirm the unproven holder was not evicted when the waiter queue filled.
	waitForSlotState(t, l, func(s *streamSlot) bool {
		return s.holder != nil && len(s.waiters) == maxPendingWaiters
	})

	pc, err := srv.ListenPacket(9005)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	writeFramedUDP(t, newest, 9005, []byte("winner"))
	assertConnClosed(t, holder)
	for i := 1; i < maxPendingWaiters; i++ {
		assertConnClosed(t, waiters[i])
	}
	if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("winner")) {
		t.Fatalf("winner payload = %q, want %q", got, "winner")
	}
}

func TestListenerNoShortTimeoutOnUnprovenConnection(t *testing.T) {
	l, path := listenUnixTest(t)
	acc := acceptAsync(t, l)

	client := dialUnixTest(t, path)
	srv := mustAccept(t, acc)
	pc, err := srv.ListenPacket(9006)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	time.Sleep(150 * time.Millisecond)
	writeFramedUDP(t, client, 9006, []byte("delayed-first"))
	if got := readUDPPayload(t, pc); !bytes.Equal(got, []byte("delayed-first")) {
		t.Fatalf("delayed payload = %q, want %q", got, "delayed-first")
	}
}

func TestListenerCloseStopsWaitingAndPending(t *testing.T) {
	t.Run("before_accept", func(t *testing.T) {
		l, _ := listenUnixTest(t)
		errCh := make(chan error, 1)
		go func() {
			_, err := l.Accept()
			errCh <- err
		}()
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("Accept succeeded after Close")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Accept did not stop after Close")
		}
	})

	t.Run("closes_pending_waiters", func(t *testing.T) {
		l, path := listenUnixTest(t)
		acc := acceptAsync(t, l)

		holder := dialUnixTest(t, path)
		srv := mustAccept(t, acc)
		w1 := dialUnixTest(t, path)
		w2 := dialUnixTest(t, path)
		waitForSlotState(t, l, func(s *streamSlot) bool {
			return len(s.waiters) == 2
		})

		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		assertConnClosed(t, w1)
		assertConnClosed(t, w2)

		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		assertConnClosed(t, holder)
	})
}
