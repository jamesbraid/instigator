package qemunet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
)

const (
	// minFrame is a bare Ethernet header without payload or FCS.
	minFrame = 14

	// maxPendingWaiters caps unproven connections waiting behind an unproven
	// holder so idle peers cannot exhaust file descriptors.
	maxPendingWaiters = 8
)

// DefaultServerMAC is Instigator's stable Ethernet address on a private
// segment. It uses SGI's 08:00:69 OUI with a low byte distinct from any
// configured guest.
var DefaultServerMAC = net.HardwareAddr{0x08, 0x00, 0x69, 0x00, 0x00, 0x02}

// Listener owns the stream endpoint a QEMU machine connects to, attaching
// its virtual Ethernet segment to Instigator. Instigator creates the endpoint
// before the machine connects. The serving command exits if it disconnects.
type Listener struct {
	ln  net.Listener
	cfg Config

	mu     sync.Mutex
	closed bool
	slot   *streamSlot
}

// Listen creates and owns the Unix socket at path. It fails now - before any
// guest could boot - if the path is taken or the directory is unwritable, so
// a bad endpoint is reported at startup rather than mid-install.
func Listen(path string, cfg Config) (*Listener, error) {
	ln, err := net.Listen("unix", path)
	if runtime.GOOS == "linux" && errors.Is(err, syscall.EADDRINUSE) && removeStaleSocket(path) {
		ln, err = net.Listen("unix", path)
	}
	if err != nil {
		return nil, fmt.Errorf("qemunet: listen %s: %w", path, err)
	}
	return &Listener{ln: ln, cfg: cfg}, nil
}

// removeStaleSocket removes the socket at path if connecting is refused, which
// only Linux guarantees means nothing listens: BSDs also refuse a full backlog.
func removeStaleSocket(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return false
	}
	c, err := net.Dial("unix", path)
	if err == nil {
		c.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED) && os.Remove(path) == nil
}

// ListenTCP accepts one QEMU stream connection on a loopback address.
// An explicit port keeps the address stable across separate installer and
// machine commands. Remote interfaces and ephemeral ports are refused.
func ListenTCP(address string, cfg Config) (*Listener, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("qemunet: invalid TCP address %q: %w", address, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("qemunet: TCP address must use a loopback IP: %q", address)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, fmt.Errorf("qemunet: TCP address needs a port from 1 to 65535: %q", address)
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("qemunet: listen %s: %w", address, err)
	}
	return &Listener{ln: ln, cfg: cfg}, nil
}

// Accept waits for one machine to connect and returns its private Network.
// An unproven holder receives frames immediately but yields to the first valid Ethernet sender.
func (l *Listener) Accept() (*Network, error) {
	c, err := l.acceptConn()
	if err != nil {
		return nil, err
	}
	initial := &pendingConn{conn: c}
	s := newStreamSlot(initial)

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		s.Close()
		return nil, net.ErrClosed
	}
	l.slot = s
	l.mu.Unlock()

	n, err := New(s, l.cfg)
	if err != nil {
		l.mu.Lock()
		if l.slot == s {
			l.slot = nil
		}
		l.mu.Unlock()
		s.Close()
		return nil, err
	}
	go l.probe(s, initial)
	go l.acceptLoop(s)
	return n, nil
}

// Addr returns the socket's address.
func (l *Listener) Addr() net.Addr { return l.ln.Addr() }

// Close stops listening, removes any Unix socket file, and closes waiting unproven peers.
// An already-accepted holder remains owned by its Network until Network.Close.
func (l *Listener) Close() error {
	l.mu.Lock()
	l.closed = true
	s := l.slot
	l.mu.Unlock()
	if s != nil {
		s.closeWaiters()
	}
	return l.ln.Close()
}

func (l *Listener) acceptLoop(s *streamSlot) {
	for {
		c, err := l.acceptConn()
		if err != nil {
			return
		}
		if !s.add(c, l) {
			c.Close()
		}
	}
}

func (l *Listener) acceptConn() (net.Conn, error) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return nil, err
		}
		if tc, ok := c.(*net.TCPConn); ok {
			if err := checkTCPPeer(tc, l.cfg.Logger); err != nil {
				c.Close()
				continue
			}
		}
		return c, nil
	}
}

func (l *Listener) probe(s *streamSlot, pc *pendingConn) {
	var hdr [4]byte
	if _, err := io.ReadFull(pc.conn, hdr[:]); err != nil {
		s.failProbe(pc, err, false)
		return
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n < minFrame || n > maxFrame {
		s.failProbe(pc, fmt.Errorf("qemunet: framed length %d out of range [%d, %d]", n, minFrame, maxFrame), false)
		return
	}
	frame := make([]byte, 4+n)
	copy(frame[:4], hdr[:])
	if _, err := io.ReadFull(pc.conn, frame[4:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		s.failProbe(pc, err, true)
		return
	}
	s.promote(pc, frame)
}

type pendingConn struct {
	conn net.Conn
}

// streamSlot serializes Network's active stream until a holder sends a valid frame,
// then passes Read and Write straight through to the winning connection.
type streamSlot struct {
	mu           sync.Mutex
	cond         *sync.Cond
	holder       *pendingConn
	waiters      []*pendingConn
	proven       bool
	buffered     []byte
	err          error
	closed       bool
	acceptClosed bool
}

func newStreamSlot(initial *pendingConn) *streamSlot {
	s := &streamSlot{holder: initial}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *streamSlot) add(c net.Conn, l *Listener) bool {
	pc := &pendingConn{conn: c}

	s.mu.Lock()
	if s.closed || s.acceptClosed || s.proven {
		s.mu.Unlock()
		return false
	}
	var evicted *pendingConn
	if s.holder == nil {
		s.holder = pc
	} else if len(s.waiters) >= maxPendingWaiters {
		// Drop the oldest waiting connection rather than the active holder so
		// an idle flood cannot evict a passive guest already using the slot.
		evicted = s.waiters[0]
		s.waiters = append(s.waiters[1:], pc)
	} else {
		s.waiters = append(s.waiters, pc)
	}
	s.mu.Unlock()

	if evicted != nil {
		evicted.conn.Close()
	}
	go l.probe(s, pc)
	return true
}

func (s *streamSlot) promote(pc *pendingConn, frame []byte) {
	s.mu.Lock()
	if s.closed || s.proven {
		s.mu.Unlock()
		pc.conn.Close()
		return
	}
	var displaced *pendingConn
	if pc != s.holder {
		i := slices.Index(s.waiters, pc)
		if i < 0 {
			s.mu.Unlock()
			pc.conn.Close()
			return
		}
		displaced = s.holder
		s.waiters = slices.Delete(s.waiters, i, i+1)
	}
	waiters := s.waiters
	s.waiters = nil
	s.holder = pc
	s.proven = true
	s.buffered = frame
	s.cond.Broadcast()
	s.mu.Unlock()

	if displaced != nil {
		displaced.conn.Close()
	}
	for _, w := range waiters {
		w.conn.Close()
	}
}

func (s *streamSlot) failProbe(pc *pendingConn, err error, validHdr bool) {
	pc.conn.Close()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.proven {
		return
	}
	if pc == s.holder {
		// Surface a mid-frame EOF on an otherwise empty slot so a broken link
		// after a valid frame header still fails the session.
		if validHdr && errors.Is(err, io.ErrUnexpectedEOF) && len(s.waiters) == 0 {
			s.holder = nil
			s.err = err
			s.cond.Broadcast()
			return
		}
		s.dropHolderLocked()
		return
	}
	if i := slices.Index(s.waiters, pc); i >= 0 {
		s.waiters = slices.Delete(s.waiters, i, i+1)
	}
}

func (s *streamSlot) dropHolderLocked() {
	s.holder = nil
	if len(s.waiters) > 0 {
		s.holder = s.waiters[0]
		s.waiters = s.waiters[1:]
	}
}

func (s *streamSlot) Read(p []byte) (int, error) {
	s.mu.Lock()
	for !s.closed && !s.proven && s.err == nil {
		s.cond.Wait()
	}
	if s.closed {
		s.mu.Unlock()
		return 0, net.ErrClosed
	}
	if len(s.buffered) > 0 {
		n := copy(p, s.buffered)
		s.buffered = s.buffered[n:]
		if len(s.buffered) == 0 {
			s.buffered = nil
		}
		s.mu.Unlock()
		return n, nil
	}
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return 0, err
	}
	conn := s.holder.conn
	s.mu.Unlock()
	return conn.Read(p)
}

func (s *streamSlot) Write(p []byte) (int, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return 0, net.ErrClosed
		}
		pc := s.holder
		proven := s.proven
		s.mu.Unlock()

		if pc == nil {
			// Drop outbound frames while the slot is temporarily empty after an
			// unproven stray exited so the stack stays alive for the real peer.
			return len(p), nil
		}
		n, err := pc.conn.Write(p)
		if err == nil {
			return n, nil
		}
		if proven {
			return n, err
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return n, err
		}
		if s.holder == pc && s.proven {
			s.mu.Unlock()
			return n, err
		}
		if s.holder != pc {
			s.mu.Unlock()
			if n == 0 {
				continue
			}
			// Never resume a partial frame on the promoted connection.
			return len(p), nil
		}
		s.dropHolderLocked()
		s.mu.Unlock()
		pc.conn.Close()
		return len(p), nil
	}
}

func (s *streamSlot) closeWaiters() {
	s.mu.Lock()
	s.acceptClosed = true
	waiters := s.waiters
	s.waiters = nil
	s.mu.Unlock()

	for _, w := range waiters {
		w.conn.Close()
	}
}

func (s *streamSlot) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.acceptClosed = true
	holder := s.holder
	s.holder = nil
	waiters := s.waiters
	s.waiters = nil
	s.buffered = nil
	s.cond.Broadcast()
	s.mu.Unlock()

	var err error
	if holder != nil {
		err = holder.conn.Close()
	}
	for _, w := range waiters {
		w.conn.Close()
	}
	return err
}
