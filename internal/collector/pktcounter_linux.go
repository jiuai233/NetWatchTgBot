//go:build linux

package collector

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

type sockFilter = unix.SockFilter

type linuxPacketCounter struct {
	mu       sync.Mutex
	opts     Options
	fd       int
	ring     []byte
	ports    map[uint16]struct{}
	excluded map[int32]bool
	lo       int
	epoch    string
	drops    uint64
	tracker  ipTrafficTracker
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	block    int
}

func newPacketCounter(opts Options) PacketCounter {
	p := &linuxPacketCounter{opts: opts, fd: -1}
	p.UpdatePorts(opts.WatchPorts)
	return p
}
func htons(v uint16) uint16 {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return binary.NativeEndian.Uint16(b[:])
}
func (p *linuxPacketCounter) attach(ports map[uint16]struct{}) error {
	list := make([]uint16, 0, len(ports))
	for port := range ports {
		list = append(list, port)
	}
	sort.Slice(list, func(i, j int) bool { return list[i] < list[j] })
	f := buildPortFilterBPF(list, p.lo)
	return unix.SetsockoptSockFprog(p.fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]})
}
func (p *linuxPacketCounter) UpdatePorts(ports []int) {
	next := make(map[uint16]struct{})
	for _, port := range ports {
		if port > 0 && port <= 65535 {
			next[uint16(port)] = struct{}{}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if reflect.DeepEqual(next, p.ports) {
		return
	}
	if p.fd >= 0 {
		if err := p.attach(next); err != nil {
			log.Printf("packet counter: update filter: %v", err)
			return
		}
	}
	p.ports = next
}
func (p *linuxPacketCounter) Start(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fd >= 0 {
		return nil
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM, int(htons(unix.ETH_P_ALL)))
	if err != nil {
		return fmt.Errorf("packet counter disabled (requires root or CAP_NET_RAW): %w", err)
	}
	p.fd = fd
	fail := func(err error) error {
		unix.Close(fd)
		p.fd = -1
		return fmt.Errorf("packet counter disabled: %w", err)
	}
	p.excluded = make(map[int32]bool)
	if p.opts.Interface != "" {
		iface, err := net.InterfaceByName(p.opts.Interface)
		if err != nil {
			return fail(err)
		}
		if err = unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: iface.Index}); err != nil {
			return fail(err)
		}
	} else {
		ifaces, err := net.Interfaces()
		if err != nil {
			return fail(err)
		}
		for _, iface := range ifaces {
			if iface.Name == "lo" || strings.HasPrefix(iface.Name, "docker") || strings.HasPrefix(iface.Name, "veth") {
				p.excluded[int32(iface.Index)] = true
				if iface.Name == "lo" {
					p.lo = iface.Index
				}
			}
		}
	}
	if err = p.attach(p.ports); err != nil {
		return fail(err)
	}
	if err = unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_VERSION, unix.TPACKET_V3); err != nil {
		return fail(err)
	}
	req := unix.TpacketReq3{Block_size: 64 * 1024, Block_nr: 64, Frame_size: 256, Frame_nr: 64 * 1024 * 64 / 256, Retire_blk_tov: 100}
	if err = unix.SetsockoptTpacketReq3(fd, unix.SOL_PACKET, unix.PACKET_RX_RING, &req); err != nil {
		return fail(err)
	}
	ring, err := unix.Mmap(fd, 0, int(req.Block_size*req.Block_nr), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return fail(err)
	}
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		unix.Munmap(ring)
		return fail(err)
	}
	p.tracker.mu.Lock()
	p.tracker.entries = nil
	p.tracker.active = nil
	p.tracker.mu.Unlock()
	p.drops = 0
	p.ring = ring
	p.epoch = hex.EncodeToString(id[:])
	p.block = 0
	p.ctx, p.cancel = context.WithCancel(ctx)
	p.done = make(chan struct{})
	go p.run()
	return nil
}
func (p *linuxPacketCounter) MarkActive(ips []string) { p.tracker.MarkActive(ips) }
func (p *linuxPacketCounter) Snapshot() PacketSnapshot {
	p.mu.Lock()
	ctx, done := p.ctx, p.done
	p.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		<-done
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return PacketSnapshot{Epoch: p.epoch, Drops: p.drops, Entries: p.tracker.snapshot(time.Now())}
}
func (p *linuxPacketCounter) stats() {
	stats, err := unix.GetsockoptTpacketStatsV3(p.fd, unix.SOL_PACKET, unix.PACKET_STATISTICS)
	if err == nil {
		p.mu.Lock()
		p.drops += uint64(stats.Drops)
		p.mu.Unlock()
		if stats.Drops > 0 {
			log.Printf("packet counter: dropped %d packets", stats.Drops)
		}
	}
}
func (p *linuxPacketCounter) drain() {
	for i := 0; i < 64; i++ {
		base := p.block * 64 * 1024
		desc := (*unix.TpacketBlockDesc)(unsafe.Pointer(&p.ring[base]))
		block := (*unix.TpacketHdrV1)(unsafe.Pointer(&desc.Hdr[0]))
		if atomic.LoadUint32(&block.Block_status)&unix.TP_STATUS_USER == 0 {
			break
		}
		p.mu.Lock()
		ports := p.ports
		p.mu.Unlock()
		off := base + int(block.Offset_to_first_pkt)
		end := base + 64*1024
		for n := uint32(0); n < block.Num_pkts; n++ {
			if off < base || off+unix.SizeofTpacket3Hdr+int(unsafe.Sizeof(unix.RawSockaddrLinklayer{})) > end {
				break
			}
			hdr := (*unix.Tpacket3Hdr)(unsafe.Pointer(&p.ring[off]))
			// TPACKET_ALIGN(sizeof(tpacket3_hdr)) precedes sockaddr_ll; only Protocol is network endian.
			sa := (*unix.RawSockaddrLinklayer)(unsafe.Pointer(&p.ring[off+((unix.SizeofTpacket3Hdr+15)&^15)]))
			start := off + int(hdr.Net)
			stop := start + int(hdr.Snaplen)
			if hdr.Mac > 0 && hdr.Net >= hdr.Mac {
				stop = off + int(hdr.Mac) + int(hdr.Snaplen)
			}
			if !p.excluded[sa.Ifindex] && start >= off && stop <= end && stop >= start {
				if ip, download, count, ok := parseL3Packet(p.ring[start:stop], int(hdr.Len), htons(sa.Protocol), sa.Pkttype, ports); ok {
					p.tracker.add(ip, download, count, time.Now())
				}
			}
			if hdr.Next_offset == 0 {
				break
			}
			off += int(hdr.Next_offset)
		}
		atomic.StoreUint32(&block.Block_status, unix.TP_STATUS_KERNEL)
		p.block = (p.block + 1) % 64
	}
}
func (p *linuxPacketCounter) run() {
	defer close(p.done)
	last := time.Now()
	for {
		p.drain()
		if p.ctx.Err() != nil {
			// Allow the partially filled block to retire before the final snapshot.
			time.Sleep(120 * time.Millisecond)
			p.drain()
			p.stats()
			return
		}
		if time.Since(last) >= 10*time.Second {
			p.stats()
			last = time.Now()
		}
		_, err := unix.Poll([]unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}}, 200)
		if err != nil && err != unix.EINTR {
			log.Printf("packet counter poll: %v", err)
			p.mu.Lock()
			p.epoch = ""
			p.mu.Unlock()
			return
		}
	}
}
func (p *linuxPacketCounter) Close() error {
	p.mu.Lock()
	if p.fd < 0 {
		p.mu.Unlock()
		return nil
	}
	p.cancel()
	done := p.done
	p.mu.Unlock()
	<-done
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fd < 0 {
		return nil
	}
	err := unix.Munmap(p.ring)
	closeErr := unix.Close(p.fd)
	p.fd = -1
	p.ring = nil
	p.epoch = ""
	if err != nil {
		return err
	}
	return closeErr
}
