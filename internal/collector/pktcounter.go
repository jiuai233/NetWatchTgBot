package collector

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync"
	"time"
)

type PacketCounter interface {
	Start(context.Context) error
	UpdatePorts([]int)
	Snapshot() PacketSnapshot
	Close() error
}

type PacketSnapshot struct {
	Epoch   string
	Drops   uint64
	Entries map[string]IPTrafficCounter
}

type IPTrafficCounter struct {
	RxBytes, TxBytes     int64
	RxPackets, TxPackets uint64
	Qualified            bool
	LastSeen             time.Time
}

func parseL3Packet(data []byte, wireLen int, ethProto uint16, pktType uint8, watchPorts map[uint16]struct{}) (string, bool, int64, bool) {
	if pktType != 0 && pktType != 4 {
		return "", false, 0, false
	}
	var src, dst netip.Addr
	var off int
	var proto byte
	switch ethProto {
	case 0x0800:
		if len(data) < 20 || data[0]>>4 != 4 {
			return "", false, 0, false
		}
		off = int(data[0]&15) * 4
		if off < 20 || len(data) < off+4 || binary.BigEndian.Uint16(data[6:8])&0x1fff != 0 {
			return "", false, 0, false
		}
		src = netip.AddrFrom4([4]byte(data[12:16]))
		dst = netip.AddrFrom4([4]byte(data[16:20]))
		proto = data[9]
	case 0x86dd:
		if len(data) < 40 || data[0]>>4 != 6 {
			return "", false, 0, false
		}
		src = netip.AddrFrom16([16]byte(data[8:24]))
		dst = netip.AddrFrom16([16]byte(data[24:40]))
		off = 40
		proto = data[6]
		for proto != 6 && proto != 17 {
			if len(data) < off+2 {
				return "", false, 0, false
			}
			next := data[off]
			size := 0
			switch proto {
			case 0, 43, 60:
				size = (int(data[off+1]) + 1) * 8
			case 44:
				size = 8
				if len(data) < off+8 || binary.BigEndian.Uint16(data[off+2:off+4])&0xfff8 != 0 {
					return "", false, 0, false
				}
			default:
				return "", false, 0, false
			}
			if len(data) < off+size {
				return "", false, 0, false
			}
			off += size
			proto = next
		}
	default:
		return "", false, 0, false
	}
	if (proto != 6 && proto != 17) || len(data) < off+4 {
		return "", false, 0, false
	}
	download := pktType == 4
	ip := src
	port := binary.BigEndian.Uint16(data[off+2 : off+4])
	if download {
		ip = dst
		port = binary.BigEndian.Uint16(data[off : off+2])
	}
	if _, ok := watchPorts[port]; !ok {
		return "", false, 0, false
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsUnspecified() {
		return "", false, 0, false
	}
	if wireLen <= 0 {
		wireLen = len(data)
	}
	return ip.String(), download, int64(wireLen), true
}

const maxTrackedIPs = 4096

type ipTrafficTracker struct {
	mu      sync.Mutex
	entries map[string]IPTrafficCounter
	active  map[string]bool
}

func (t *ipTrafficTracker) cleanup(now time.Time) {
	for ip, e := range t.entries {
		if !e.Qualified && now.Sub(e.LastSeen) > 5*time.Minute {
			delete(t.entries, ip)
		}
	}
}
func (t *ipTrafficTracker) add(ip string, download bool, n int64, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[string]IPTrafficCounter)
	}
	e, exists := t.entries[ip]
	if !exists && len(t.entries) >= maxTrackedIPs {
		t.cleanup(now)
		if len(t.entries) >= maxTrackedIPs {
			oldest := ""
			var at time.Time
			for k, v := range t.entries {
				if !v.Qualified && (oldest == "" || v.LastSeen.Before(at)) {
					oldest = k
					at = v.LastSeen
				}
			}
			if oldest == "" {
				return
			}
			delete(t.entries, oldest)
		}
	}
	if download {
		e.RxBytes += n
		e.RxPackets++
	} else {
		e.TxBytes += n
		e.TxPackets++
	}
	e.LastSeen = now
	total := e.RxBytes + e.TxBytes
	e.Qualified = e.Qualified || t.active[ip] || total >= 64*1024 || (e.RxPackets > 0 && e.TxPackets > 0 && total >= 16*1024)
	t.entries[ip] = e
}
func (t *ipTrafficTracker) MarkActive(ips []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active = make(map[string]bool, len(ips))
	for _, ip := range ips {
		t.active[ip] = true
		if e, ok := t.entries[ip]; ok {
			e.Qualified = true
			t.entries[ip] = e
		}
	}
}
func (t *ipTrafficTracker) snapshot(now time.Time) map[string]IPTrafficCounter {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanup(now)
	out := make(map[string]IPTrafficCounter)
	for ip, e := range t.entries {
		if e.Qualified {
			out[ip] = e
		}
	}
	return out
}
