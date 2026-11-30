package collector

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"netwatch/internal/model"
)

func packet4(proto byte, src, dst string, sp, dp uint16) []byte {
	b := make([]byte, 40)
	b[0] = 0x45
	b[9] = proto
	s, d := netip.MustParseAddr(src).As4(), netip.MustParseAddr(dst).As4()
	copy(b[12:16], s[:])
	copy(b[16:20], d[:])
	binary.BigEndian.PutUint16(b[20:22], sp)
	binary.BigEndian.PutUint16(b[22:24], dp)
	return b
}
func packet6(proto byte, src, dst string, sp, dp uint16, ext ...byte) []byte {
	b := make([]byte, 60+8*len(ext))
	b[0] = 0x60
	b[6] = proto
	s, d := netip.MustParseAddr(src).As16(), netip.MustParseAddr(dst).As16()
	copy(b[8:24], s[:])
	copy(b[24:40], d[:])
	for i, h := range ext {
		if i == 0 {
			b[6] = h
		}
		next := proto
		if i+1 < len(ext) {
			next = ext[i+1]
		}
		b[40+i*8] = next
	}
	off := 40 + 8*len(ext)
	binary.BigEndian.PutUint16(b[off:off+2], sp)
	binary.BigEndian.PutUint16(b[off+2:off+4], dp)
	return b
}

type packetCase struct {
	name                       string
	data                       []byte
	protocol                   uint16
	kind                       uint8
	iface                      int
	accepted, parsed, download bool
	ip                         string
}

func packetCases() []packetCase {
	var cases []packetCase
	for _, proto := range []byte{6, 17} {
		for _, v6 := range []bool{false, true} {
			client, node := "198.51.100.2", "192.0.2.1"
			eth := uint16(0x0800)
			build := func(s, d string, sp, dp uint16) []byte { return packet4(proto, s, d, sp, dp) }
			if v6 {
				client, node = "2001:db8::2", "2001:db8::1"
				eth = 0x86dd
				build = func(s, d string, sp, dp uint16) []byte { return packet6(proto, s, d, sp, dp) }
			}
			prefix := fmt.Sprintf("proto%d/v6%v/", proto, v6)
			cases = append(cases,
				packetCase{prefix + "upload", build(client, node, 50000, 443), eth, 0, 2, true, true, false, client},
				packetCase{prefix + "download", build(node, client, 443, 50000), eth, 4, 2, true, true, true, client},
				packetCase{prefix + "upstream request", build(node, client, 50000, 443), eth, 4, 2, false, false, false, ""},
				packetCase{prefix + "upstream response", build(client, node, 443, 50000), eth, 0, 2, false, false, false, ""},
				packetCase{prefix + "wrong port", build(client, node, 50000, 8443), eth, 0, 2, false, false, false, ""},
				packetCase{prefix + "loopback interface", build(client, node, 50000, 443), eth, 0, 1, false, true, false, client},
				packetCase{prefix + "broadcast", build(client, node, 50000, 443), eth, 1, 2, false, false, false, ""},
			)
		}
	}
	first := packet4(6, "198.51.100.2", "192.0.2.1", 50000, 443)
	first[6] = 0x20
	later := append([]byte(nil), first...)
	later[7] = 1
	options := append([]byte(nil), first[:20]...)
	options[0] = 0x46
	options = append(options, 0, 0, 0, 0)
	options = append(options, first[20:]...)
	cases = append(cases,
		packetCase{"v4 first fragment", first, 0x800, 0, 2, true, true, false, "198.51.100.2"},
		packetCase{"v4 later fragment", later, 0x800, 0, 2, false, false, false, ""},
		packetCase{"v4 options", options, 0x800, 0, 2, true, true, false, "198.51.100.2"},
		packetCase{"loopback client", packet4(6, "127.2.3.4", "192.0.2.1", 50000, 443), 0x800, 0, 2, true, false, false, ""},
		packetCase{"unspecified client", packet4(6, "0.0.0.0", "192.0.2.1", 50000, 443), 0x800, 0, 2, true, false, false, ""},
		packetCase{"v6 loopback", packet6(6, "::1", "2001:db8::1", 50000, 443), 0x86dd, 0, 2, true, false, false, ""},
		packetCase{"v6 unspecified", packet6(6, "::", "2001:db8::1", 50000, 443), 0x86dd, 0, 2, true, false, false, ""},
		packetCase{"mapped v4", packet6(6, "::ffff:198.51.100.2", "2001:db8::1", 50000, 443), 0x86dd, 0, 2, true, true, false, "198.51.100.2"},
		packetCase{"v4 ICMP", packet4(1, "198.51.100.2", "192.0.2.1", 50000, 443), 0x800, 0, 2, false, false, false, ""},
		packetCase{"v6 ICMP", packet6(58, "2001:db8::2", "2001:db8::1", 50000, 443), 0x86dd, 0, 2, false, false, false, ""},
		packetCase{"other protocol", first, 0x806, 0, 2, false, false, false, ""},
	)
	for _, h := range []byte{0, 43, 44, 60} {
		data := packet6(6, "2001:db8::2", "2001:db8::1", 50000, 443, h)
		cases = append(cases, packetCase{fmt.Sprintf("extension%d", h), data, 0x86dd, 0, 2, true, true, false, "2001:db8::2"})
	}
	chain := packet6(17, "2001:db8::1", "2001:db8::2", 443, 50000, 0, 43, 44, 60)
	cases = append(cases, packetCase{"extension chain", chain, 0x86dd, 4, 2, true, true, true, "2001:db8::2"})
	frag := packet6(6, "2001:db8::2", "2001:db8::1", 50000, 443, 44)
	frag[43] = 8
	cases = append(cases, packetCase{"v6 later fragment", frag, 0x86dd, 0, 2, true, false, false, ""})
	extUp := packet6(6, "2001:db8::1", "2001:db8::2", 50000, 443, 0)
	cases = append(cases, packetCase{"extension upstream", extUp, 0x86dd, 4, 2, true, false, false, ""})
	return cases
}

func TestParseL3Packet(t *testing.T) {
	ports := map[uint16]struct{}{443: {}}
	for _, tc := range packetCases() {
		t.Run(tc.name, func(t *testing.T) {
			ip, down, n, ok := parseL3Packet(tc.data, 65000, tc.protocol, tc.kind, ports)
			if ok != tc.parsed {
				t.Fatalf("parsed=%v want %v", ok, tc.parsed)
			}
			if ok && (ip != tc.ip || down != tc.download || n != 65000) {
				t.Fatalf("got %s down=%v bytes=%d", ip, down, n)
			}
		})
	}
	b := packet4(6, "198.51.100.2", "192.0.2.1", 50000, 443)
	// tot_len intentionally remains zero, as with TSO/GSO packets.
	for _, wire := range []int{0, -1, 65536} {
		_, _, n, ok := parseL3Packet(b, wire, 0x800, 0, ports)
		want := wire
		if wire <= 0 {
			want = len(b)
		}
		if !ok || n != int64(want) {
			t.Fatalf("wireLen=%d: got %d, %v", wire, n, ok)
		}
	}
	for _, proto := range []uint16{0x800, 0x86dd} {
		for size := 0; size < 44; size++ {
			data := b
			if proto == 0x86dd {
				data = packet6(6, "2001:db8::2", "2001:db8::1", 50000, 443)
			}
			if size > len(data) {
				continue
			}
			_, _, _, _ = parseL3Packet(data[:size], 0, proto, 0, ports)
		}
	}
	bad := append([]byte(nil), b...)
	bad[0] = 0x44
	if _, _, _, ok := parseL3Packet(bad, 40, 0x800, 0, ports); ok {
		t.Fatal("invalid IHL accepted")
	}
	bad[0] = 0x65
	if _, _, _, ok := parseL3Packet(bad, 40, 0x800, 0, ports); ok {
		t.Fatal("invalid version accepted")
	}
}

// executeBPF implements only the classic BPF instructions emitted by the generator.
// Loads beyond captured packet data reject, matching the kernel interpreter.
func executeBPF(t *testing.T, p []sockFilter, data []byte, proto uint16, kind uint8, iface int) uint32 {
	t.Helper()
	var a, x uint32
	load := func(off uint32, size int) (uint32, bool) {
		if uint64(off)+uint64(size) > uint64(len(data)) {
			return 0, false
		}
		switch size {
		case 1:
			return uint32(data[off]), true
		case 2:
			return uint32(binary.BigEndian.Uint16(data[off:])), true
		default:
			return binary.BigEndian.Uint32(data[off:]), true
		}
	}
	for pc, steps := 0, 0; pc < len(p); pc, steps = pc+1, steps+1 {
		if steps > len(p)*2 {
			t.Fatal("BPF loop")
		}
		in := p[pc]
		var ok bool
		switch in.Code {
		case bpfLDW:
			switch in.K {
			case adProtocol:
				a = uint32(proto)
			case adPktType:
				a = uint32(kind)
			case adIfIndex:
				a = uint32(iface)
			default:
				a, ok = load(in.K, 4)
				if !ok {
					return 0
				}
			}
		case bpfLDH:
			a, ok = load(in.K, 2)
			if !ok {
				return 0
			}
		case bpfLDB:
			a, ok = load(in.K, 1)
			if !ok {
				return 0
			}
		case bpfLDHI:
			a, ok = load(x+in.K, 2)
			if !ok {
				return 0
			}
		case bpfMSH:
			var v uint32
			v, ok = load(in.K, 1)
			if !ok {
				return 0
			}
			x = (v & 15) * 4
		case bpfAND:
			a &= in.K
		case bpfJEQ:
			if a == in.K {
				pc += int(in.Jt)
			} else {
				pc += int(in.Jf)
			}
		case bpfJA:
			pc += int(in.K)
		case bpfRET:
			return in.K
		default:
			t.Fatalf("unknown instruction %#x", in.Code)
		}
	}
	t.Fatal("BPF fell off end")
	return 0
}
func TestBuildPortFilterBPF(t *testing.T) {
	p := buildPortFilterBPF([]uint16{80, 443, 9443}, 1)
	for _, tc := range packetCases() {
		t.Run(tc.name, func(t *testing.T) {
			got := executeBPF(t, p, tc.data, tc.protocol, tc.kind, tc.iface)
			want := uint32(0)
			if tc.accepted {
				want = 96
			}
			if got != want {
				t.Fatalf("filter=%d want %d", got, want)
			}
		})
	}
	for _, ports := range [][]uint16{nil, {80, 8443}, {443}} {
		program := buildPortFilterBPF(ports, 0)
		data := packet4(6, "198.51.100.2", "192.0.2.1", 50000, 443)
		got := executeBPF(t, program, data, 0x800, 0, 1)
		if (got == 96) != (len(ports) == 1) {
			t.Fatalf("ports=%v result=%d", ports, got)
		}
	}
	ports := make([]uint16, 1000)
	for i := range ports {
		ports[i] = uint16(i + 1)
	}
	if got := executeBPF(t, buildPortFilterBPF(ports, 1), packet4(17, "198.51.100.2", "192.0.2.1", 50000, 1000), 0x800, 0, 2); got != 96 {
		t.Fatal("long filter jumps")
	}
}

func TestIPTrafficTrackerQualification(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name   string
		first  int64
		second int64
		down   bool
		active bool
	}{
		{"one way", 100, 64*1024 - 100, false, false},
		{"bidirectional", 100, 16*1024 - 100, true, false},
		{"active", 100, 0, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var tr ipTrafficTracker
			tr.add("198.51.100.2", false, tc.first, now)
			if len(tr.snapshot(now)) != 0 {
				t.Fatal("scanner reported")
			}
			if tc.active {
				tr.MarkActive([]string{"198.51.100.2"})
			} else {
				tr.add("198.51.100.2", tc.down, tc.second, now)
			}
			e := tr.snapshot(now)["198.51.100.2"]
			if !e.Qualified || e.RxBytes+e.TxBytes != tc.first+tc.second {
				t.Fatalf("first packet lost: %+v", e)
			}
			if len(tr.snapshot(now.Add(10*time.Minute))) != 1 {
				t.Fatal("qualified counter expired")
			}
		})
	}
	var tr ipTrafficTracker
	tr.MarkActive([]string{"198.51.100.2"})
	tr.add("198.51.100.2", true, 1, now)
	if len(tr.snapshot(now)) != 1 {
		t.Fatal("active before first packet not qualified")
	}
	tr.add("198.51.100.3", false, 100, now)
	tr.snapshot(now.Add(6 * time.Minute))
	if len(tr.entries) != 1 {
		t.Fatal("noise not expired")
	}
}
func TestIPTrafficTrackerCapacity(t *testing.T) {
	now := time.Now()
	var tr ipTrafficTracker
	tr.add("qualified", true, 65536, now.Add(-time.Hour))
	for i := 0; i < maxTrackedIPs+10; i++ {
		tr.add(fmt.Sprint(i), false, 40, now.Add(time.Duration(i)*time.Millisecond))
	}
	if len(tr.entries) != maxTrackedIPs {
		t.Fatalf("capacity=%d", len(tr.entries))
	}
	if _, ok := tr.entries["0"]; ok {
		t.Fatal("oldest noise retained")
	}
	if !tr.entries["qualified"].Qualified {
		t.Fatal("qualified evicted")
	}
	var full ipTrafficTracker
	for i := 0; i < maxTrackedIPs; i++ {
		full.add(fmt.Sprint(i), true, 65536, now)
	}
	full.add("overflow", true, 65536, now)
	if len(full.entries) != maxTrackedIPs {
		t.Fatal("qualified-only capacity exceeded")
	}
}

type fakePacketCounter struct {
	snap            PacketSnapshot
	ports           []int
	active          []string
	startErr        error
	started, closed bool
}

func (f *fakePacketCounter) Start(context.Context) error { f.started = true; return f.startErr }
func (f *fakePacketCounter) UpdatePorts(ports []int)     { f.ports = append([]int(nil), ports...) }
func (f *fakePacketCounter) Snapshot() PacketSnapshot    { return f.snap }
func (f *fakePacketCounter) Close() error                { f.closed = true; return nil }
func (f *fakePacketCounter) MarkActive(ips []string)     { f.active = append([]string(nil), ips...) }

func TestCollectorConnectionSourcesNeverSupplyTraffic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"connections":[{"download":999999,"upload":999999,"metadata":{"sourceIP":"::ffff:198.51.100.2"}}]}`)
	}))
	defer srv.Close()
	pc := &fakePacketCounter{startErr: errors.New("CAP_NET_RAW unavailable")}
	c := New(Options{ClashAPIURL: srv.URL, PacketCounter: pc})
	// Collecting without Start and without packet privileges remains usable.
	report := c.Collect(false)
	if report.ClientTrafficSource != "" || len(report.Clients) != 1 || report.Clients[0].SessionRx != 0 || report.Clients[0].RxBps != 0 {
		t.Fatalf("legacy traffic leaked: %+v", report)
	}
	c.Start(context.Background())
	if len(pc.active) != 1 || pc.active[0] != "198.51.100.2" {
		t.Fatalf("active set=%v", pc.active)
	}
	pc.snap = PacketSnapshot{Epoch: "working", Drops: 7, Entries: map[string]IPTrafficCounter{"198.51.100.2": {Qualified: true, RxBytes: 100, TxBytes: 200}}}
	report = c.Collect(false)
	if report.ClientTrafficSource != "packet" || report.ClientTrafficEpoch != "working" || report.ClientPacketDrops != 7 || report.Clients[0].SessionRx != 100 || report.Clients[0].SessionTx != 200 || report.Clients[0].ActiveConns != 1 {
		t.Fatalf("packet report=%+v", report)
	}
	c.UpdateRuntime([]int{443}, nil)
	if len(pc.ports) != 1 || pc.ports[0] != 443 {
		t.Fatal("ports not forwarded")
	}
	if err := c.Close(); err != nil || !pc.closed {
		t.Fatal("close not forwarded")
	}
}

func TestCollectorPacketRates(t *testing.T) {
	c := New(Options{})
	now := time.Now()
	sample := func(epoch string, rx, tx int64, at time.Time) *model.ClientSample {
		byIP := map[string]*model.ClientSample{}
		c.applyPacketSnapshot(byIP, PacketSnapshot{Epoch: epoch, Entries: map[string]IPTrafficCounter{"ip": {RxBytes: rx, TxBytes: tx, Qualified: true}}}, at)
		return byIP["ip"]
	}
	if s := sample("a", 100, 200, now); s.RxBps != 0 || s.TxBps != 0 {
		t.Fatal("initial speed")
	}
	if s := sample("a", 300, 300, now.Add(2*time.Second)); s.RxBps != 100 || s.TxBps != 50 {
		t.Fatalf("speed %+v", s)
	}
	if s := sample("a", 300, 300, now.Add(4*time.Second)); s.RxBps != 0 || s.TxBps != 0 {
		t.Fatal("idle speed")
	}
	if s := sample("b", 900000, 900000, now.Add(6*time.Second)); s.RxBps != 0 || s.TxBps != 0 {
		t.Fatal("epoch speed spike")
	}
	if s := sample("b", 1, 1, now.Add(8*time.Second)); s.RxBps != 0 || s.TxBps != 0 {
		t.Fatal("decreased counter speed")
	}
	c.applyPacketSnapshot(map[string]*model.ClientSample{}, PacketSnapshot{}, now)
	if len(c.clientRates) != 0 {
		t.Fatal("stale rate cache")
	}
}
