package gokhttp_pcap

import (
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// TCP flags
const (
	flagFIN = uint8(0x01)
	flagSYN = uint8(0x02)
	flagPSH = uint8(0x08)
	flagACK = uint8(0x10)
)

const (
	etherTypeIPv4 = uint16(0x0800)
	etherTypeIPv6 = uint16(0x86DD)

	protoTCP = uint8(6)

	defaultMSS = 1460
)

// Fake MAC addresses, locally administered so they can never collide with a real NIC.
var (
	macClient = [6]byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01}
	macServer = [6]byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x02}
)

// fakePort hands out synthetic client ports for connections whose local address we cannot resolve.
var fakePort = uint32(40000)

// Conn wraps a net.Conn and mirrors everything that crosses it into a pcapng capture.
// The bytes we see here are whatever the transport puts on the socket, so for HTTPS this
// is the raw TLS record stream, which combined with the key log DSB blocks is exactly what
// Wireshark needs to decrypt the session.
type Conn struct {
	net.Conn

	w *Writer

	mu       sync.Mutex
	srcIP    net.IP
	dstIP    net.IP
	srcPort  uint16
	dstPort  uint16
	isV6     bool
	seqOut   uint32
	seqIn    uint32
	mss      int
	finished bool

	// Packets are held back until the TLS secrets for this connection are in the capture, see pending.go.
	buffering    bool
	clientRandom string
	helloPrefix  []byte
	pending      []pendingPacket
	pendingBytes int
	maxPending   int
}

// WrapConn returns a net.Conn that captures every byte read from and written to c.
// A synthetic TCP handshake is emitted immediately so Wireshark sees a complete stream.
func (w *Writer) WrapConn(c net.Conn) net.Conn {
	if c == nil {
		return c
	}

	mss := w.MSS
	if mss <= 0 {
		mss = defaultMSS
	}

	maxPending := w.MaxPendingBytes
	if maxPending <= 0 {
		maxPending = defaultMaxPendingBytes
	}

	cc := &Conn{Conn: c, w: w, mss: mss, seqOut: 1, seqIn: 1, buffering: true, maxPending: maxPending}
	cc.resolveAddrs(c.LocalAddr(), c.RemoteAddr())
	cc.handshake()
	return cc
}

func (c *Conn) resolveAddrs(local, remote net.Addr) {
	c.srcIP, c.srcPort = addrParts(local, true)
	c.dstIP, c.dstPort = addrParts(remote, false)

	// Both endpoints have to live in the same address family for the frame to make sense.
	if c.srcIP.To4() == nil || c.dstIP.To4() == nil {
		c.isV6 = true
		if c.srcIP.To16() == nil {
			c.srcIP = net.IPv6loopback
		}
		if c.dstIP.To16() == nil {
			c.dstIP = net.IPv6loopback
		}
	}
}

func addrParts(addr net.Addr, local bool) (net.IP, uint16) {
	if tcpAddr, ok := addr.(*net.TCPAddr); ok && tcpAddr.IP != nil {
		return tcpAddr.IP, uint16(tcpAddr.Port)
	}
	if addr != nil {
		if host, port, err := net.SplitHostPort(addr.String()); err == nil {
			if ip := net.ParseIP(host); ip != nil {
				return ip, parsePort(port)
			}
		}
	}
	// Unix sockets, in memory pipes and friends: make something up that still reassembles.
	if local {
		return net.IPv4(127, 0, 0, 1), uint16(atomic.AddUint32(&fakePort, 1))
	}
	return net.IPv4(127, 0, 0, 2), 443
}

func parsePort(port string) uint16 {
	result := 0
	for _, char := range port {
		if char < '0' || char > '9' {
			return 0
		}
		result = result*10 + int(char-'0')
	}
	return uint16(result)
}

func (c *Conn) handshake() {
	now := time.Now()
	c.emit(now, true, flagSYN, nil)
	c.emit(now, false, flagSYN|flagACK, nil)
	c.emit(now, true, flagACK, nil)
}

func (c *Conn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.emit(time.Now(), false, flagPSH|flagACK, b[:n])
	}
	// Only EOF ends the stream, a timeout or a temporary error can still be followed by more data.
	if err == io.EOF {
		c.teardown()
	}
	return n, err
}

func (c *Conn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.inspectOutbound(b[:n])
		c.emit(time.Now(), true, flagPSH|flagACK, b[:n])
	}
	return n, err
}

func (c *Conn) Close() error {
	c.teardown()
	return c.Conn.Close()
}

// NetConn exposes the wrapped connection, mostly so callers can type assert on it.
func (c *Conn) NetConn() net.Conn {
	return c.Conn
}

func (c *Conn) teardown() {
	c.mu.Lock()
	if c.finished {
		c.mu.Unlock()
		return
	}
	c.finished = true
	c.mu.Unlock()

	now := time.Now()
	c.emit(now, true, flagFIN|flagACK, nil)
	c.emit(now, false, flagFIN|flagACK, nil)
	c.emit(now, true, flagACK, nil)

	// A connection that died before its handshake produced any secrets still deserves to be in the file.
	c.stopBuffering()
}

// emit segments payload according to the MSS and writes each segment as its own packet.
func (c *Conn) emit(ts time.Time, outbound bool, flags uint8, payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(payload) == 0 {
		c.emitSegment(ts, outbound, flags, nil)
		return
	}
	for offset := 0; offset < len(payload); offset += c.mss {
		end := offset + c.mss
		if end > len(payload) {
			end = len(payload)
		}
		c.emitSegment(ts, outbound, flags, payload[offset:end])
	}
}

func (c *Conn) emitSegment(ts time.Time, outbound bool, flags uint8, payload []byte) {
	var seq, ack uint32
	if outbound {
		seq, ack = c.seqOut, c.seqIn
	} else {
		seq, ack = c.seqIn, c.seqOut
	}

	frame := c.buildFrame(outbound, flags, seq, ack, payload)
	if c.buffering {
		c.pending = append(c.pending, pendingPacket{ts: ts, frame: frame})
		c.pendingBytes += len(frame)
		if c.pendingBytes > c.maxPending {
			// Whatever this connection is doing, it is not a handshake we are going to see keys for.
			c.flushPendingLocked()
		}
	} else {
		c.w.record(c.w.WritePacket(ts, frame))
	}

	consumed := uint32(len(payload))
	if flags&flagSYN != 0 || flags&flagFIN != 0 {
		consumed++
	}
	if consumed == 0 {
		return
	}
	if outbound {
		c.seqOut += consumed
	} else {
		c.seqIn += consumed
	}
}

func (c *Conn) buildFrame(outbound bool, flags uint8, seq, ack uint32, payload []byte) []byte {
	srcIP, dstIP := c.srcIP, c.dstIP
	srcPort, dstPort := c.srcPort, c.dstPort
	srcMAC, dstMAC := macClient, macServer
	if !outbound {
		srcIP, dstIP = dstIP, srcIP
		srcPort, dstPort = dstPort, srcPort
		srcMAC, dstMAC = macServer, macClient
	}

	tcp := buildTCP(srcIP, dstIP, srcPort, dstPort, seq, ack, flags, payload, c.isV6)

	var ipPacket []byte
	if c.isV6 {
		ipPacket = buildIPv6(srcIP, dstIP, tcp)
	} else {
		ipPacket = buildIPv4(srcIP, dstIP, tcp)
	}

	frame := make([]byte, 14+len(ipPacket))
	copy(frame[0:6], dstMAC[:])
	copy(frame[6:12], srcMAC[:])
	if c.isV6 {
		binary.BigEndian.PutUint16(frame[12:14], etherTypeIPv6)
	} else {
		binary.BigEndian.PutUint16(frame[12:14], etherTypeIPv4)
	}
	copy(frame[14:], ipPacket)
	return frame
}

func buildTCP(srcIP, dstIP net.IP, srcPort, dstPort uint16, seq, ack uint32, flags uint8, payload []byte, isV6 bool) []byte {
	tcp := make([]byte, 20+len(payload))
	binary.BigEndian.PutUint16(tcp[0:2], srcPort)
	binary.BigEndian.PutUint16(tcp[2:4], dstPort)
	binary.BigEndian.PutUint32(tcp[4:8], seq)
	binary.BigEndian.PutUint32(tcp[8:12], ack)
	tcp[12] = 5 << 4 // data offset, no options
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 65535) // window
	copy(tcp[20:], payload)

	binary.BigEndian.PutUint16(tcp[16:18], tcpChecksum(srcIP, dstIP, tcp, isV6))
	return tcp
}

func buildIPv4(srcIP, dstIP net.IP, payload []byte) []byte {
	packet := make([]byte, 20+len(payload))
	packet[0] = 0x45 // version 4, IHL 5
	binary.BigEndian.PutUint16(packet[2:4], uint16(20+len(payload)))
	binary.BigEndian.PutUint16(packet[6:8], 0x4000) // do not fragment
	packet[8] = 64                                  // TTL
	packet[9] = protoTCP
	copy(packet[12:16], srcIP.To4())
	copy(packet[16:20], dstIP.To4())
	binary.BigEndian.PutUint16(packet[10:12], checksum(packet[:20]))
	copy(packet[20:], payload)
	return packet
}

func buildIPv6(srcIP, dstIP net.IP, payload []byte) []byte {
	packet := make([]byte, 40+len(payload))
	packet[0] = 0x60 // version 6
	binary.BigEndian.PutUint16(packet[4:6], uint16(len(payload)))
	packet[6] = protoTCP
	packet[7] = 64 // hop limit
	copy(packet[8:24], srcIP.To16())
	copy(packet[24:40], dstIP.To16())
	copy(packet[40:], payload)
	return packet
}

func tcpChecksum(srcIP, dstIP net.IP, tcp []byte, isV6 bool) uint16 {
	var pseudo []byte
	if isV6 {
		pseudo = make([]byte, 40)
		copy(pseudo[0:16], srcIP.To16())
		copy(pseudo[16:32], dstIP.To16())
		binary.BigEndian.PutUint32(pseudo[32:36], uint32(len(tcp)))
		pseudo[39] = protoTCP
	} else {
		pseudo = make([]byte, 12)
		copy(pseudo[0:4], srcIP.To4())
		copy(pseudo[4:8], dstIP.To4())
		pseudo[9] = protoTCP
		binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(tcp)))
	}
	return checksum(append(pseudo, tcp...))
}

func checksum(data []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(data); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(data[i : i+2]))
	}
	if len(data)%2 == 1 {
		sum += uint32(data[len(data)-1]) << 8
	}
	for sum>>16 > 0 {
		sum = (sum & 0xFFFF) + (sum >> 16)
	}
	return ^uint16(sum)
}
