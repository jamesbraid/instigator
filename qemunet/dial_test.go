package qemunet

import (
	"context"
	"io"
	"net/netip"
	"testing"
	"time"
)

func TestDialReachesAGuestService(t *testing.T) {
	srv, gst := pipedNetworks(t)
	ln, err := gst.Listen(22)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		io.WriteString(c, "hello")
		c.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := srv.Dial(ctx, netip.AddrPortFrom(netip.AddrFrom4(testGstIP), 22))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if b, err := io.ReadAll(c); err != nil || string(b) != "hello" {
		t.Errorf("read %q, %v; want hello", b, err)
	}
	if _, err := srv.Dial(ctx, netip.AddrPortFrom(netip.AddrFrom4(testGstIP), 23)); err == nil {
		t.Error("dialing a closed port succeeded")
	}
}
