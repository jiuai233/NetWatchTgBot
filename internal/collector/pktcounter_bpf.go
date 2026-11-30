package collector

// Linux cBPF opcodes and ancillary offsets are kept portable for filter tests.
const (
	bpfLDW     = 0x20
	bpfLDH     = 0x28
	bpfLDB     = 0x30
	bpfLDHI    = 0x48
	bpfMSH     = 0xb1
	bpfAND     = 0x54
	bpfJEQ     = 0x15
	bpfJA      = 0x05
	bpfRET     = 0x06
	adProtocol = 0xfffff000
	adPktType  = 0xfffff004
	adIfIndex  = 0xfffff008
)

func buildPortFilterBPF(ports []uint16, loIfIndex int) []sockFilter {
	if len(ports) == 0 {
		return []sockFilter{{Code: bpfRET}}
	}
	var p []sockFilter
	labels := map[string]int{}
	type fixup struct {
		at    int
		label string
	}
	var fixes []fixup
	emit := func(code uint16, k uint32) { p = append(p, sockFilter{Code: code, K: k}) }
	label := func(s string) { labels[s] = len(p) }
	jump := func(s string) { fixes = append(fixes, fixup{len(p), s}); emit(bpfJA, 0) }
	eq := func(k uint32, s string) { p = append(p, sockFilter{Code: bpfJEQ, K: k, Jf: 1}); jump(s) }
	if loIfIndex > 0 {
		emit(bpfLDW, adIfIndex)
		eq(uint32(loIfIndex), "deny")
	}
	emit(bpfLDW, adPktType)
	eq(0, "protocol")
	eq(4, "protocol")
	jump("deny")
	label("protocol")
	emit(bpfLDW, adProtocol)
	eq(0x0800, "v4")
	eq(0x86dd, "v6")
	jump("deny")
	label("v4")
	emit(bpfLDB, 9)
	eq(6, "fragment")
	eq(17, "fragment")
	jump("deny")
	label("fragment")
	emit(bpfLDH, 6)
	emit(bpfAND, 0x1fff)
	eq(0, "v4ports")
	jump("deny")
	label("v4ports")
	emit(bpfMSH, 0)
	emit(bpfLDW, adPktType)
	eq(4, "v4out")
	emit(bpfLDHI, 2)
	jump("ports")
	label("v4out")
	emit(bpfLDHI, 0)
	jump("ports")
	label("v6")
	emit(bpfLDB, 6)
	eq(6, "v6ports")
	eq(17, "v6ports")
	for _, h := range []uint32{0, 43, 44, 60} {
		eq(h, "accept")
	}
	jump("deny")
	label("v6ports")
	emit(bpfLDW, adPktType)
	eq(4, "v6out")
	emit(bpfLDH, 42)
	jump("ports")
	label("v6out")
	emit(bpfLDH, 40)
	label("ports")
	for _, port := range ports {
		eq(uint32(port), "accept")
	}
	jump("deny")
	label("accept")
	emit(bpfRET, 96)
	label("deny")
	emit(bpfRET, 0)
	for _, f := range fixes {
		p[f.at].K = uint32(labels[f.label] - f.at - 1)
	}
	return p
}
