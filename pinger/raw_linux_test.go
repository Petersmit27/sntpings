package pinger

import (
	"encoding/binary"
	"math/rand"
	"net"
	"testing"
)

func TestRawFrameChecksum(t *testing.T) {
	prefix, _ := ParsePrefix("2001:610:5ea:221e::/64")
	l := newRawLink(2, "", net.ParseIP("2a01:4f8:c013:4a5e::1"), net.HardwareAddr{2, 0, 0, 0, 0, 1}, net.HardwareAddr{2, 0, 0, 0, 0, 2}, prefix)
	f := l.frame
	rng := rand.New(rand.NewSource(1))
	for i, v := range append([]uint64{0, ^uint64(0), 0xFFFF0000FFFF0000}, make([]uint64, 100000)...) {
		if i >= 3 {
			v = rng.Uint64()
		}
		l.fill(f[:], v)
		if got := binary.BigEndian.Uint64(f[46:54]); got != v {
			t.Fatalf("destination %x, want %x", got, v)
		}
		if sum := icmpv6Checksum(f[14:]); sum != 0 {
			t.Fatalf("target %x: checksum does not verify (%#x)", v, sum)
		}
	}
}

func icmpv6Checksum(ip []byte) uint16 {
	var sum uint32
	add := func(b []byte) {
		for i := 0; i < len(b); i += 2 {
			sum += uint32(binary.BigEndian.Uint16(b[i:]))
		}
	}
	add(ip[8:40])
	add([]byte{0, 0, 0, 8, 0, 0, 0, 58})
	add(ip[40:48])
	for sum>>16 != 0 {
		sum = sum>>16 + sum&0xFFFF
	}
	return ^uint16(sum)
}
