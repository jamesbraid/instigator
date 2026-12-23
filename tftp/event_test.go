package tftp

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// startWithEvents starts s with OnEvent feeding the returned channel.
func startWithEvents(t *testing.T, s *Server) (*net.UDPAddr, <-chan Event) {
	t.Helper()
	ch := make(chan Event, 64)
	s.OnEvent = func(e Event) { ch <- e }
	return startServer(t, s), ch
}

// untilEnd collects one transfer's events, its end last.
func untilEnd(t *testing.T, ch <-chan Event) []Event {
	t.Helper()
	var evs []Event
	timeout := time.After(2 * time.Second)
	for {
		select {
		case e := <-ch:
			evs = append(evs, e)
			if e.Phase == PhaseEnd {
				return evs
			}
		case <-timeout:
			t.Fatalf("no end event; got %+v", evs)
		}
	}
}

func TestEventsTrackTheTransfer(t *testing.T) {
	defer func(d time.Duration) { progressEvery = d }(progressEvery)
	progressEvery = 0
	addr, ch := startWithEvents(t, &Server{FS: memFS{"f": bytes.Repeat([]byte("z"), 1100)}})
	fetch(t, addr, "/f")

	evs := untilEnd(t, ch)
	var phases []Phase
	for _, e := range evs {
		phases = append(phases, e.Phase)
		if e.Name != "/f" || e.Path != "f" || e.Size != 1100 || e.BlockSize != 512 {
			t.Errorf("event %+v, want name /f, path f, size 1100, block size 512", e)
		}
		if e.Client.Addr() != netip.MustParseAddr("127.0.0.1") {
			t.Errorf("client = %v, want 127.0.0.1", e.Client)
		}
		if e.Phase != PhaseEnd && e.Result != "" {
			t.Errorf("%s event carries result %q", e.Phase, e.Result)
		}
	}
	if want := []Phase{PhaseStart, PhaseProgress, PhaseProgress, PhaseProgress, PhaseEnd}; !slices.Equal(phases, want) {
		t.Errorf("phases %v, want %v", phases, want)
	}
	end := evs[len(evs)-1]
	if end.Result != ResultOK || end.Blocks != 3 || end.BytesSent != 1100 || end.BytesAcked != 1100 {
		t.Errorf("end = %+v, want ok, 3 blocks, 1100 bytes sent and acked", end)
	}
}

// An SGI PROM stops listening once it has the file and never acks the last
// block. That is not a failure, so it has its own result.
func TestEventUnackedFinalBlock(t *testing.T) {
	addr, ch := startWithEvents(t, &Server{
		FS:           memFS{"f": bytes.Repeat([]byte("z"), 700)}, // 512 (full) + 188 (final)
		FinalTimeout: 30 * time.Millisecond, FinalRetries: 1,
	})
	fetchNoFinalAck(t, addr, "f")

	evs := untilEnd(t, ch)
	end := evs[len(evs)-1]
	if end.Result != ResultUnackedFinal || end.BytesSent != 700 || end.BytesAcked != 512 {
		t.Errorf("end = %+v, want unacked_final with 700 sent, 512 acked", end)
	}
	if end.Retransmits != 1 {
		t.Errorf("retransmits = %d, want 1", end.Retransmits)
	}
}

// fetchNoFinalAck reads a transfer but acks only the full (512-byte)
// blocks, going silent on the first short block - the final one - to
// mimic an SGI PROM that stops listening once it has the file.
func fetchNoFinalAck(t *testing.T, addr *net.UDPAddr, file string) {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.WriteTo(rrq(file, "octet"), addr); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1500)
	for {
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return
		}
		if binary.BigEndian.Uint16(buf[0:2]) != 3 {
			return
		}
		payload := n - 4
		if payload < 512 {
			return // final block: leave it unacked
		}
		block := binary.BigEndian.Uint16(buf[2:4])
		ack := make([]byte, 4)
		binary.BigEndian.PutUint16(ack, 4)
		binary.BigEndian.PutUint16(ack[2:], block)
		c.WriteTo(ack, from)
	}
}

func TestEventNotFound(t *testing.T) {
	addr, ch := startWithEvents(t, &Server{FS: memFS{}})
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.WriteTo(rrq("nope", "octet"), addr); err != nil {
		t.Fatal(err)
	}

	evs := untilEnd(t, ch)
	if len(evs) != 1 || evs[0].Result != ResultNotFound {
		t.Errorf("events = %+v, want a lone end with notfound", evs)
	}
}
