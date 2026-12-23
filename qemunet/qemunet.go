package qemunet

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"

	"irix.fans/instigator/logging"
)

const (
	nicID = 1

	// maxFrame bounds a single framed Ethernet frame read off the stream. It
	// caps a corrupt or hostile length prefix; ordinary frames are one MTU.
	maxFrame = 65535

	// channelQueue is how many outbound packets the link endpoint buffers
	// before the endpoint rejects new packets.
	channelQueue = 512

	frameBatchSize = 32
)

// writeStallWarn is how long a write to the stream may block before it is
// logged. A healthy peer drains a flush in microseconds, so a write blocked
// this long means QEMU has stopped reading the socket.
var writeStallWarn = 5 * time.Second

// Config describes the private segment a Network serves on.
type Config struct {
	// ServerIP is Instigator's address on the segment (10.98.0.2). It must
	// be IPv4; the private network is IPv4 only.
	ServerIP netip.Addr
	// PrefixLen is the segment's mask length (24 for a /24).
	PrefixLen int
	// MAC is Instigator's stable Ethernet address on the segment.
	MAC net.HardwareAddr
	// MTU is the link MTU; zero means 1500.
	MTU uint32
	// Logger, when set, receives a WARN when the frame writer has been
	// blocked on the stream for writeStallWarn, and an INFO when it
	// recovers. A nil Logger is silent.
	Logger *logging.Logger
}

// Network is an unprivileged private Ethernet segment backed by a user-space
// IPv4 stack, exchanging frames with a QEMU machine over a stream. It hands
// Instigator's services the sockets they run on. It is safe for the services
// to use concurrently; it is not itself reusable after Close.
type Network struct {
	stack *stack.Stack
	ch    *channel.Endpoint
	conn  io.ReadWriteCloser
	ip    tcpip.Address
	log   *logging.Logger

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	done      chan struct{}
	stopOnce  sync.Once
	closeOnce sync.Once
	errMu     sync.Mutex
	stopErr   error
	closeErr  error
}

// New builds a private-network stack from cfg and attaches it to conn, which
// carries Ethernet frames in QEMU's stream framing (a four-byte big-endian
// length prefix per frame). New owns conn and closes it in Close. The two
// pump goroutines start immediately, so a frame that arrives before any
// service is listening is delivered to the stack and simply has no endpoint.
func New(conn io.ReadWriteCloser, cfg Config) (*Network, error) {
	if !cfg.ServerIP.Is4() {
		return nil, fmt.Errorf("qemunet: server IP %s is not IPv4", cfg.ServerIP)
	}
	if len(cfg.MAC) != 6 {
		return nil, fmt.Errorf("qemunet: MAC %q is not 6 bytes", cfg.MAC)
	}
	if cfg.PrefixLen < 0 || cfg.PrefixLen > 32 {
		return nil, fmt.Errorf("qemunet: prefix length %d out of range", cfg.PrefixLen)
	}
	mtu := cfg.MTU
	if mtu == 0 {
		mtu = 1500
	}

	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{arp.NewProtocol, ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{udp.NewProtocol, tcp.NewProtocol},
	})
	if err := configureTCP(s); err != nil {
		s.Close()
		return nil, err
	}
	ch := channel.New(channelQueue, mtu, tcpip.LinkAddress(cfg.MAC))
	if err := s.CreateNIC(nicID, ethernet.New(ch)); err != nil {
		s.Close()
		return nil, fmt.Errorf("qemunet: create NIC: %s", err)
	}
	addr := tcpip.AddrFrom4(cfg.ServerIP.As4())
	pa := tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: addr, PrefixLen: cfg.PrefixLen},
	}
	if err := s.AddProtocolAddress(nicID, pa, stack.AddressProperties{}); err != nil {
		s.Close()
		return nil, fmt.Errorf("qemunet: add address %s: %s", cfg.ServerIP, err)
	}
	// A default route out the single NIC covers the segment (for ARP-resolved
	// unicast) and the limited broadcast a BOOTP reply uses.
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})

	n := &Network{stack: s, ch: ch, conn: conn, ip: addr, log: cfg.Logger, done: make(chan struct{})}
	n.ctx, n.cancel = context.WithCancel(context.Background())
	n.wg.Add(2)
	go n.readLoop()
	go n.writeLoop()
	go func() {
		n.wg.Wait()
		close(n.done)
	}()
	return n, nil
}

// minRTO is the floor on the TCP retransmit timeout. RFC 6298 section 2.4
// asks for one second; Linux uses 200ms, which still sits well above the
// pauses an emulated guest takes while its round trip measures a fraction
// of a millisecond.
const minRTO = 200 * time.Millisecond

// configureTCP tunes the stack's TCP for a guest NIC that loses whole bursts.
// An emulated SGI Ethernet with a 32-entry receive ring overruns on a burst
// of small segments, resets, and drops most of the burst while
// acknowledging, with SACK, the few that landed.
//
// gVisor's default loss detection, RACK with tail loss probes, handles that
// badly: its probes resend after twice the smoothed RTT - a few
// milliseconds here - and after a timeout it marks the whole hole lost yet
// counts it as still in flight, so it resends one or two segments per
// timeout while the timeout doubles to its two-minute cap. The classic
// RFC 6675 SACK recovery it falls back to without RACK restarts in slow
// start after a timeout (RFC 5681 section 3.1) and resends the rest of the
// window as the acknowledgements return.
func configureTCP(s *stack.Stack) error {
	recovery := tcpip.TCPRecovery(0)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &recovery); err != nil {
		return fmt.Errorf("qemunet: set tcp loss recovery: %s", err)
	}
	rto := tcpip.TCPMinRTOOption(minRTO)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &rto); err != nil {
		return fmt.Errorf("qemunet: set tcp minimum rto: %s", err)
	}
	return nil
}

// readLoop moves frames from the stream into the stack.
func (n *Network) readLoop() {
	defer n.wg.Done()
	r := frameReader{r: bufio.NewReader(n.conn)}
	for {
		frame, err := r.read(maxFrame)
		if err != nil {
			n.stop(fmt.Errorf("read frame: %w", err))
			return
		}
		// MakeWithData copies into stack-owned storage before the next read
		// reuses the stream reader's scratch buffer.
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(frame),
		})
		// ethernet.Endpoint re-parses the frame's own ethertype; the protocol
		// number here is ignored.
		n.ch.InjectInbound(header.IPv4ProtocolNumber, pkt)
		pkt.DecRef()
	}
}

// writeLoop moves frames from the stack onto the stream.
func (n *Network) writeLoop() {
	defer n.wg.Done()
	w := frameWriter{w: n.conn}
	watch := newWriteWatch(n.log, writeStallWarn)
	defer watch.close()
	for {
		pkt := n.ch.ReadContext(n.ctx)
		if pkt == nil {
			return // Close cancelled the context
		}
		// Drain only packets already queued. Bound the batch so continuous
		// traffic cannot postpone a flush, and never wait to fill a batch.
		for count := 0; pkt != nil; count++ {
			frame := stack.PayloadSince(pkt.LinkHeader())
			pkt.DecRef()
			if frame != nil {
				data := frame.AsSlice()
				// Stream links omit FCS but still carry Ethernet minimum frames.
				if len(data) < 60 {
					var padded [60]byte
					copy(padded[:], data)
					w.append(padded[:])
				} else {
					w.append(data)
				}
				frame.Release()
			}
			if count == frameBatchSize-1 {
				break
			}
			pkt = n.ch.Read()
		}
		watch.arm()
		err := w.flush()
		watch.disarm(err)
		if err != nil {
			n.stop(fmt.Errorf("write frame: %w", err))
			return
		}
	}
}

func (n *Network) stop(err error) {
	n.stopOnce.Do(func() {
		n.errMu.Lock()
		n.stopErr = err
		n.errMu.Unlock()
		n.cancel()
		n.closeErr = n.conn.Close()
	})
}

// Done closes when the frame pumps have stopped. A peer disconnect or a
// malformed frame also closes the stream and stops the other pump.
func (n *Network) Done() <-chan struct{} { return n.done }

// Err reports the first cause that stopped the pumps. It is nil if Close
// initiated shutdown before a pump reported an error.
func (n *Network) Err() error {
	n.errMu.Lock()
	defer n.errMu.Unlock()
	return n.stopErr
}

// ListenPacket binds a broadcast-capable UDP conn on the segment to port
// (0 = ephemeral). bootp uses port 67, tftp port 69 and each data transfer.
func (n *Network) ListenPacket(port int) (net.PacketConn, error) {
	var wq waiter.Queue
	ep, err := n.stack.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		return nil, fmt.Errorf("qemunet: udp endpoint: %s", err)
	}
	ep.SocketOptions().SetBroadcast(true)
	// Some firmware rejects DF even when the datagram fits the link MTU.
	if err := ep.SetSockOptInt(tcpip.MTUDiscoverOption, int(tcpip.PMTUDiscoveryDont)); err != nil {
		ep.Close()
		return nil, fmt.Errorf("qemunet: configure udp fragmentation: %s", err)
	}
	if err := ep.Bind(tcpip.FullAddress{NIC: nicID, Port: uint16(port)}); err != nil {
		ep.Close()
		return nil, fmt.Errorf("qemunet: bind udp :%d: %s", port, err)
	}
	return gonet.NewUDPConn(&wq, ep), nil
}

// Listen binds a TCP listener on the segment to port (rsh uses 514).
func (n *Network) Listen(port int) (net.Listener, error) {
	ln, err := gonet.ListenTCP(n.stack, tcpip.FullAddress{NIC: nicID, Addr: n.ip, Port: uint16(port)}, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("qemunet: listen tcp :%d: %w", port, err)
	}
	return ln, nil
}

// DialStderr opens the rsh stderr callback to the guest, from a reserved
// source port (512-1023) as classic rcmd requires, falling back to an
// ephemeral port. On this segment no port is privileged, so the reserved
// bind succeeds without elevation.
func (n *Network) DialStderr(ip net.IP, port int) (net.Conn, error) {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return nil, fmt.Errorf("qemunet: bad callback address %v", ip)
	}
	a = a.Unmap()
	if !a.Is4() {
		return nil, fmt.Errorf("qemunet: callback address %s is not IPv4", a)
	}
	dst := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(a.As4()), Port: uint16(port)}
	for local := 1023; local >= 512; local-- {
		c, err := gonet.DialTCPWithBind(n.ctx, n.stack,
			tcpip.FullAddress{NIC: nicID, Addr: n.ip, Port: uint16(local)}, dst, ipv4.ProtocolNumber)
		if err == nil {
			return c, nil
		}
	}
	c, err := gonet.DialContextTCP(n.ctx, n.stack, dst, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("qemunet: dial callback %s:%d: %w", ip, port, err)
	}
	return c, nil
}

// Dial opens a TCP connection to a service on the guest.
func (n *Network) Dial(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
	ip := addr.Addr().Unmap()
	if !ip.Is4() {
		return nil, fmt.Errorf("qemunet: dial %s: not an IPv4 address", addr)
	}
	dst := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(ip.As4()), Port: addr.Port()}
	c, err := gonet.DialContextTCP(ctx, n.stack, dst, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("qemunet: dial %s: %w", addr, err)
	}
	return c, nil
}

// Close stops the frame pumps, closes the stream, and tears down the stack.
func (n *Network) Close() error {
	n.stop(nil)
	<-n.done
	n.closeOnce.Do(func() {
		n.stack.Close()
		n.ch.Close()
	})
	return n.closeErr
}
