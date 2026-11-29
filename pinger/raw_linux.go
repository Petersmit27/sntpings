package pinger

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/net/icmp"
	"golang.org/x/sys/unix"
)

const (
	rawFrameLen = 14 + 40 + 8
	rawBatch    = 64
	// relinkEvery is how often the route and gateway are looked up again,
	// and the gateway is pinged through the kernel so its neighbour entry
	// stays fresh even though raw frames bypass neighbour discovery.
	relinkEvery = 10 * time.Second
)

// rawLink is how packets leave the machine: an Ethernet interface, the
// gateway's MAC and our source address, baked into a frame template.
type rawLink struct {
	ifindex int
	desc    string
	frame   [rawFrameLen]byte
	sum     uint32 // ICMPv6 checksum of the frame without the last 8 address bytes
}

func newRawLink(ifindex int, desc string, src net.IP, srcMAC, dstMAC net.HardwareAddr, prefix [8]byte) *rawLink {
	l := &rawLink{ifindex: ifindex, desc: desc}
	f := l.frame[:]
	copy(f[0:6], dstMAC)
	copy(f[6:12], srcMAC)
	binary.BigEndian.PutUint16(f[12:], unix.ETH_P_IPV6)
	ip := f[14:]
	ip[0] = 0x60
	binary.BigEndian.PutUint16(ip[4:], 8)
	ip[6] = unix.IPPROTO_ICMPV6
	ip[7] = 64
	copy(ip[8:24], src.To16())
	copy(ip[24:32], prefix[:])
	echo := ip[40:]
	echo[0] = 128
	binary.BigEndian.PutUint16(echo[4:], 1)
	binary.BigEndian.PutUint16(echo[6:], 1)

	sum := uint32(8 + unix.IPPROTO_ICMPV6)
	for i := 8; i < 32; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(ip[i:]))
	}
	for i := 0; i < 8; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(echo[i:]))
	}
	l.sum = sum
	return l
}

// fill points frame f, already holding this link's template, at target t.
func (l *rawLink) fill(f []byte, t uint64) {
	binary.BigEndian.PutUint64(f[46:54], t)
	sum := l.sum + uint32(t>>48) + uint32(t>>32&0xFFFF) + uint32(t>>16&0xFFFF) + uint32(t&0xFFFF)
	sum = sum>>16 + sum&0xFFFF
	sum += sum >> 16
	binary.BigEndian.PutUint16(f[56:58], ^uint16(sum))
}

func (l *rawLink) same(o *rawLink) bool {
	return o != nil && l.ifindex == o.ifindex && l.frame == o.frame
}

// resolveRawLink finds the interface, source address and gateway MAC the
// kernel would use for the prefix.
func resolveRawLink(prefix [8]byte) (*rawLink, error) {
	dst := make(net.IP, 16)
	copy(dst, prefix[:])
	oif, gw, src, err := routeGet(dst)
	if err != nil {
		return nil, fmt.Errorf("route lookup: %w", err)
	}
	if gw == nil {
		return nil, errors.New("the prefix is on-link, not behind a gateway")
	}
	ifi, err := net.InterfaceByIndex(oif)
	if err != nil {
		return nil, err
	}
	if len(ifi.HardwareAddr) != 6 || ifi.Flags&net.FlagUp == 0 {
		return nil, fmt.Errorf("%s is not an Ethernet interface that is up", ifi.Name)
	}
	if src == nil {
		return nil, fmt.Errorf("no source address for the prefix on %s", ifi.Name)
	}
	mac, err := neighbour(oif, gw)
	if err != nil {
		return nil, err
	}
	desc := fmt.Sprintf("%s from %s via %s (%s)", ifi.Name, src, gw, mac)
	return newRawLink(oif, desc, src, ifi.HardwareAddr, mac, prefix), nil
}

func routeGet(dst net.IP) (oif int, gw, src net.IP, err error) {
	body := make([]byte, unix.SizeofRtMsg+unix.SizeofRtAttr+16)
	rtm := (*unix.RtMsg)(unsafe.Pointer(&body[0]))
	rtm.Family = unix.AF_INET6
	rtm.Dst_len = 128
	putAttr(body[unix.SizeofRtMsg:], unix.RTA_DST, dst.To16())
	msgs, err := netlink(unix.RTM_GETROUTE, unix.NLM_F_REQUEST, body)
	if err != nil {
		return 0, nil, nil, err
	}
	for _, m := range msgs {
		if m.Header.Type != unix.RTM_NEWROUTE || len(m.Data) < unix.SizeofRtMsg {
			continue
		}
		for typ, v := range attrs(m.Data[unix.SizeofRtMsg:]) {
			switch typ {
			case unix.RTA_OIF:
				oif = int(binary.NativeEndian.Uint32(v))
			case unix.RTA_GATEWAY:
				gw = net.IP(v)
			case unix.RTA_PREFSRC:
				src = net.IP(v)
			}
		}
		return oif, gw, src, nil
	}
	return 0, nil, nil, errors.New("no route")
}

func neighbour(ifindex int, ip net.IP) (net.HardwareAddr, error) {
	body := make([]byte, unix.SizeofNdMsg)
	body[0] = unix.AF_INET6
	msgs, err := netlink(unix.RTM_GETNEIGH, unix.NLM_F_REQUEST|unix.NLM_F_DUMP, body)
	if err != nil {
		return nil, fmt.Errorf("neighbour lookup: %w", err)
	}
	const usable = unix.NUD_REACHABLE | unix.NUD_STALE | unix.NUD_DELAY | unix.NUD_PROBE | unix.NUD_PERMANENT
	for _, m := range msgs {
		if m.Header.Type != unix.RTM_NEWNEIGH || len(m.Data) < unix.SizeofNdMsg {
			continue
		}
		nd := (*unix.NdMsg)(unsafe.Pointer(&m.Data[0]))
		if int(nd.Ifindex) != ifindex || nd.State&usable == 0 {
			continue
		}
		var dst net.IP
		var mac net.HardwareAddr
		for typ, v := range attrs(m.Data[unix.SizeofNdMsg:]) {
			switch typ {
			case unix.NDA_DST:
				dst = net.IP(v)
			case unix.NDA_LLADDR:
				mac = net.HardwareAddr(v)
			}
		}
		if dst.Equal(ip) && len(mac) == 6 {
			return mac, nil
		}
	}
	return nil, fmt.Errorf("gateway %s has no known MAC address yet", ip)
}

func netlink(typ uint16, flags uint16, body []byte) ([]syscall.NetlinkMessage, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	req := make([]byte, unix.NLMSG_HDRLEN+len(body))
	*(*unix.NlMsghdr)(unsafe.Pointer(&req[0])) = unix.NlMsghdr{Len: uint32(len(req)), Type: typ, Flags: flags, Seq: 1}
	copy(req[unix.NLMSG_HDRLEN:], body)
	if err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	var out []syscall.NetlinkMessage
	buf := make([]byte, 1<<16)
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			return nil, err
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			switch m.Header.Type {
			case unix.NLMSG_DONE:
				return out, nil
			case unix.NLMSG_ERROR:
				if len(m.Data) >= 4 {
					if errno := -int32(binary.NativeEndian.Uint32(m.Data)); errno != 0 {
						return nil, syscall.Errno(errno)
					}
				}
				return out, nil
			}
			out = append(out, m)
		}
		if flags&unix.NLM_F_DUMP == 0 {
			return out, nil
		}
	}
}

func putAttr(b []byte, typ uint16, v []byte) {
	binary.NativeEndian.PutUint16(b[0:], uint16(unix.SizeofRtAttr+len(v)))
	binary.NativeEndian.PutUint16(b[2:], typ)
	copy(b[unix.SizeofRtAttr:], v)
}

func attrs(b []byte) map[uint16][]byte {
	out := map[uint16][]byte{}
	for len(b) >= unix.SizeofRtAttr {
		l := int(binary.NativeEndian.Uint16(b))
		if l < unix.SizeofRtAttr || l > len(b) {
			break
		}
		out[binary.NativeEndian.Uint16(b[2:])] = b[unix.SizeofRtAttr:l]
		b = b[min(len(b), (l+unix.RTA_ALIGNTO-1)&^(unix.RTA_ALIGNTO-1)):]
	}
	return out
}

// runRaw sends Ethernet frames straight to the interface over AF_PACKET,
// skipping the kernel's IP and ICMP layers, which are what limit the packet
// rate of ping sockets. It returns false, having sent nothing, when that is
// not possible here, so the caller can fall back to ping sockets.
func (s *Sender) runRaw(ctx context.Context, lim *limiter) bool {
	link, err := resolveRawLink(s.prefix)
	if err != nil {
		s.pokeGateway()
		time.Sleep(time.Second)
		link, err = resolveRawLink(s.prefix)
	}
	if err == nil {
		var fd int
		if fd, err = openPacketSocket(link.ifindex); err == nil {
			unix.Close(fd)
		}
	}
	if err != nil {
		fmt.Fprintf(s.o.Stderr, "raw frames unavailable (%v), using ping sockets\n", err)
		return false
	}
	fmt.Fprintf(s.o.Stderr, "sending raw frames on %s\n", link.desc)
	s.link.Store(link)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.keepLink(ctx)
	s.runWorkers(func(id int) { s.rawWorker(ctx, id, lim) })
	return true
}

// keepLink follows route and gateway changes.
func (s *Sender) keepLink(ctx context.Context) {
	for sleepCtx(ctx, relinkEvery) {
		s.pokeGateway()
		link, err := resolveRawLink(s.prefix)
		if err != nil {
			s.logError(fmt.Errorf("keeping the last known link: %w", err))
			continue
		}
		if old := s.link.Load(); !link.same(old) {
			fmt.Fprintf(s.o.Stderr, "sending raw frames on %s\n", link.desc)
			s.link.Store(link)
		}
	}
}

// pokeGateway sends one transparent pixel through the kernel, which makes
// it resolve the gateway's MAC address and keep it in the neighbour table.
func (s *Sender) pokeGateway() {
	c, err := icmp.ListenPacket(s.o.Network, s.o.Bind)
	if err != nil {
		return
	}
	defer c.Close()
	dst := make(net.IP, 16)
	copy(dst, s.prefix[:])
	c.WriteTo(buildPacket(), &net.UDPAddr{IP: dst})
}

func openPacketSocket(ifindex int) (int, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("packet socket: %w", err)
	}
	// A blocking send that never times out would hold up shutdown.
	tv := unix.NsecToTimeval(int64(100 * time.Millisecond))
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv); err != nil {
		unix.Close(fd)
		return -1, err
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Ifindex: ifindex}); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("packet socket: %w", err)
	}
	return fd, nil
}

type mmsghdr struct {
	hdr unix.Msghdr
	len uint32
	_   [4]byte
}

func (s *Sender) rawWorker(ctx context.Context, id int, lim *limiter) {
	frames := make([]byte, rawBatch*rawFrameLen)
	iovs := make([]unix.Iovec, rawBatch)
	hdrs := make([]mmsghdr, rawBatch)
	for k := range hdrs {
		iovs[k].Base = &frames[k*rawFrameLen]
		iovs[k].SetLen(rawFrameLen)
		hdrs[k].hdr.Iov = &iovs[k]
		hdrs[k].hdr.SetIovlen(1)
	}
	fd, boundTo := -1, 0
	defer func() {
		if fd >= 0 {
			unix.Close(fd)
		}
	}()
	var shown *rawLink
	nw := s.o.Workers

	var sent, failed int64
	flush := func() {
		s.Sent.Add(sent)
		s.Failed.Add(failed)
		sent, failed = 0, 0
	}
	defer flush()

	for ctx.Err() == nil {
		tp := s.cur.Load()
		if tp == nil || len(*tp) == 0 {
			if !sleepCtx(ctx, 50*time.Millisecond) {
				return
			}
			continue
		}
		t := *tp
		for i := id; i < len(t) && ctx.Err() == nil && s.cur.Load() == tp; {
			link := s.link.Load()
			if fd < 0 || boundTo != link.ifindex {
				if fd >= 0 {
					unix.Close(fd)
				}
				var err error
				if fd, err = openPacketSocket(link.ifindex); err != nil {
					s.logError(err)
					sleepCtx(ctx, time.Second)
					continue
				}
				boundTo = link.ifindex
			}
			if link != shown {
				for k := 0; k < rawBatch; k++ {
					copy(frames[k*rawFrameLen:], link.frame[:])
				}
				shown = link
			}
			n := 0
			for ; n < rawBatch && i < len(t); n, i = n+1, i+nw {
				link.fill(frames[n*rawFrameLen:], t[i])
				if lim != nil && lim.wait(ctx) != nil {
					return
				}
			}
			ok, err := sendFrames(ctx, fd, hdrs[:n])
			sent += int64(ok)
			if err != nil {
				failed += int64(n - ok)
				s.logError(err)
				sleepCtx(ctx, 10*time.Millisecond)
			}
			flush()
		}
	}
}

// sendFrames hands every frame to the kernel, waiting while the interface
// queue is full, and returns how many were accepted.
func sendFrames(ctx context.Context, fd int, hdrs []mmsghdr) (int, error) {
	done := 0
	for done < len(hdrs) && ctx.Err() == nil {
		r, _, errno := unix.Syscall6(unix.SYS_SENDMMSG, uintptr(fd), uintptr(unsafe.Pointer(&hdrs[done])), uintptr(len(hdrs)-done), 0, 0, 0)
		switch errno {
		case 0:
			done += int(r)
		case unix.ENOBUFS, unix.EAGAIN, unix.EINTR:
			time.Sleep(50 * time.Microsecond)
		default:
			return done, errno
		}
	}
	return done, nil
}
