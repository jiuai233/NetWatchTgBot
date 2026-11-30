//go:build !linux

package collector

import "context"

type sockFilter struct {
	Code   uint16
	Jt, Jf uint8
	K      uint32
}
type noopPacketCounter struct{}

func newPacketCounter(Options) PacketCounter           { return &noopPacketCounter{} }
func (*noopPacketCounter) Start(context.Context) error { return nil }
func (*noopPacketCounter) UpdatePorts([]int)           {}
func (*noopPacketCounter) Snapshot() PacketSnapshot    { return PacketSnapshot{} }
func (*noopPacketCounter) Close() error                { return nil }
