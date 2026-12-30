package cli

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"testing"
)

// fakeTailscaleDNS answers every A query with 127.0.0.1 and every other query with no records.
func fakeTailscaleDNS(t *testing.T, queries *atomic.Int32) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			queries.Add(1)
			q := buf[:n]
			end := 12
			for end < n && q[end] != 0 {
				end += int(q[end]) + 1
			}
			end += 5 // zero label, qtype, qclass
			if end > n {
				continue
			}
			isA := binary.BigEndian.Uint16(q[end-4:]) == 1
			resp := append([]byte{}, q[:end]...)
			resp[2], resp[3] = 0x81, 0x80
			binary.BigEndian.PutUint16(resp[6:], 0)
			binary.BigEndian.PutUint16(resp[8:], 0)
			binary.BigEndian.PutUint16(resp[10:], 0)
			if isA {
				binary.BigEndian.PutUint16(resp[6:], 1)
				resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
			}
			pc.WriteTo(resp, addr)
		}
	}()
	return pc.LocalAddr().String()
}

// A server running Tailscale with DNS off cannot resolve its own *.ts.net name; the client asks Tailscale's resolver.
func TestTsNetNameResolvesThroughTailscaleDNS(t *testing.T) {
	// The system's DNS fails here whatever this machine's real DNS says: some networks answer for every name.
	system := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no system DNS in this test")
	}}
	t.Cleanup(func() { net.DefaultResolver = system })
	old := tailscaleDNS
	var queries atomic.Int32
	tailscaleDNS = fakeTailscaleDNS(t, &queries)
	t.Cleanup(func() { tailscaleDNS = old })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	conn, err := dialRelay(t.Context(), "tcp", net.JoinHostPort("relay.Your-Tailnet.TS.net", port))
	if err != nil {
		t.Fatalf("dial through Tailscale DNS: %v", err)
	}
	conn.Close()
	if queries.Load() == 0 {
		t.Fatal("the dial did not ask Tailscale's resolver")
	}
	if addrs, err := lookupHost(t.Context(), "relay.your-tailnet.ts.net"); err != nil || len(addrs) == 0 || addrs[0] != "127.0.0.1" {
		t.Fatalf("lookupHost through Tailscale DNS = %v, %v", addrs, err)
	}
	before := queries.Load()
	if _, err := lookupHost(t.Context(), "relay.example.invalid"); err == nil {
		t.Fatal("a name outside ts.net must resolve only through the system")
	}
	if _, err := dialRelay(t.Context(), "tcp", net.JoinHostPort("relay.example.invalid", port)); err == nil {
		t.Fatal("a dial outside ts.net must resolve only through the system")
	}
	if queries.Load() != before {
		t.Fatal("a name outside ts.net must not use Tailscale's resolver")
	}
}
