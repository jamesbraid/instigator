package serve

import (
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"irix.fans/instigator/internal/capture"
	"irix.fans/instigator/internal/status"
	"irix.fans/instigator/internal/tftp"
)

func TestTFTPEventsReachStatusAndCapture(t *testing.T) {
	s, err := Start(testConfig(t), testLogger(t), withRSHHighPorts())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := filepath.Join(t.TempDir(), "cap")
	rec, err := capture.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()
	out := &syncBuffer{}
	st := status.New(out)
	octane := netip.MustParseAddr("10.0.0.1")
	on := tftpEvents(s.tree, rec, st, map[netip.Addr]string{octane: "octane"})

	e := tftp.Event{
		Phase: tftp.PhaseStart, Client: netip.AddrPortFrom(octane, 2000),
		Name: "/6.5.30/stand/fx.64", Path: "6.5.30/stand/fx.64", Size: 9,
	}
	on(e)
	e.Phase, e.Result, e.BytesSent, e.BytesAcked, e.Retransmits = tftp.PhaseEnd, tftp.ResultOK, 9, 8, 2
	on(e)
	on(tftp.Event{Phase: tftp.PhaseEnd, Client: netip.MustParseAddrPort("10.0.0.9:2000"), Path: "nope", Result: tftp.ResultNotFound})
	st.Stopped("signal", "")

	lines := out.String()
	for _, want := range []string{
		`"client":"octane","file":"/6.5.30/stand/fx.64","phase":"start","size":9,"bytes_sent":0}`,
		`"client":"octane","file":"/6.5.30/stand/fx.64","phase":"end","size":9,"bytes_sent":9,"result":"ok"}`,
		`"client":"10.0.0.9"`,
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("status lines lack %s:\n%s", want, lines)
		}
	}

	waitForCounts(t, dir, map[string]int{"tftp_transfer_end": 2})
	got := firstEvent(readEvents(t, dir), "tftp_transfer_end")
	for k, want := range map[string]any{
		"client": "octane", "image": "base", "tree_path": "6.5.30/stand/fx.64",
		"bytes_acked": 8.0, "retransmits": 2.0, "result": "ok",
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
}
