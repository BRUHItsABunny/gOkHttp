package gokhttp_pcap

import (
	"encoding/hex"
	"time"
)

// defaultMaxPendingBytes bounds how much of a connection we are willing to hold on to while we
// wait for its TLS secrets, a handshake is a few kilobytes so this is generous.
const defaultMaxPendingBytes = 4 << 20

type pendingPacket struct {
	ts    time.Time
	frame []byte
}

// Wireshark builds its decryption state the moment it dissects a ServerHello, if the secrets for
// that session show up later in the file they are never applied. Since key material only exists
// once the handshake is under way, we hold a connection its packets back until its secrets are in
// the capture, which puts the Decryption Secrets Blocks ahead of the handshake they belong to.
//
// inspectOutbound is called for every outbound write, it first picks the client random out of the
// ClientHello and then waits for the write that follows the handshake. Every TLS version logs its
// key material before the client sends its Finished, so by the time we see a second write the
// whole set of secrets for this connection is already in the file and we can release the packets.
func (c *Conn) inspectOutbound(payload []byte) {
	c.mu.Lock()
	if !c.buffering {
		c.mu.Unlock()
		return
	}

	if c.clientRandom != "" {
		random := c.clientRandom
		c.mu.Unlock()
		if c.w.secretSeen(random) {
			c.stopBuffering()
		}
		return
	}

	// A ClientHello can in theory be split over multiple writes, so collect a prefix first.
	c.helloPrefix = append(c.helloPrefix, payload...)
	if len(c.helloPrefix) < 43 {
		if isTLSClientHelloPrefix(c.helloPrefix) {
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		c.stopBuffering()
		return
	}

	if !isTLSClientHelloPrefix(c.helloPrefix) {
		c.mu.Unlock()
		c.stopBuffering()
		return
	}

	c.clientRandom = hex.EncodeToString(c.helloPrefix[11:43])
	c.helloPrefix = nil
	random := c.clientRandom
	c.mu.Unlock()

	c.w.registerWaiter(random, c)
}

// isTLSClientHelloPrefix reports whether data can still be the start of a TLS ClientHello,
// a partial prefix is accepted so we can keep collecting.
func isTLSClientHelloPrefix(data []byte) bool {
	checks := []struct {
		index int
		value byte
	}{
		{0, 0x16}, // handshake record
		{1, 0x03}, // SSL/TLS record version major
		{5, 0x01}, // ClientHello
	}
	for _, check := range checks {
		if len(data) > check.index && data[check.index] != check.value {
			return false
		}
	}
	return true
}

// stopBuffering releases the connection from the waiting list and writes out whatever we held on to.
func (c *Conn) stopBuffering() {
	c.w.unregisterWaiter(c)
	c.flushPending()
}

func (c *Conn) flushPending() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushPendingLocked()
}

func (c *Conn) flushPendingLocked() {
	if !c.buffering {
		return
	}
	c.buffering = false
	c.helloPrefix = nil
	pending := c.pending
	c.pending = nil
	c.pendingBytes = 0
	for _, packet := range pending {
		c.w.record(c.w.WritePacket(packet.ts, packet.frame))
	}
}

// registerWaiter parks a connection until the secrets for its client random show up.
func (w *Writer) registerWaiter(clientRandom string, c *Conn) {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()

	if w.waiters == nil {
		w.waiters = map[string][]*Conn{}
	}
	w.waiters[clientRandom] = append(w.waiters[clientRandom], c)
}

// secretSeen reports whether we already wrote key material for the given client random.
func (w *Writer) secretSeen(clientRandom string) bool {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	return w.releasedSecrets[clientRandom]
}

func (w *Writer) unregisterWaiter(c *Conn) {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()

	for random, conns := range w.waiters {
		remaining := conns[:0]
		for _, waiting := range conns {
			if waiting != c {
				remaining = append(remaining, waiting)
			}
		}
		if len(remaining) == 0 {
			delete(w.waiters, random)
			continue
		}
		w.waiters[random] = remaining
	}
}

// noteSecret is called right after a DSB hit the stream, the connection it belongs to is released
// on its next write, by which point the rest of its key material has been written too.
func (w *Writer) noteSecret(clientRandom string) {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()

	if w.releasedSecrets == nil {
		w.releasedSecrets = map[string]bool{}
	}
	w.releasedSecrets[clientRandom] = true
}

// releaseAll writes out every connection we are still holding, used when the capture is closed
// before those connections ever completed a handshake.
func (w *Writer) releaseAll() {
	w.pendingMu.Lock()
	conns := make([]*Conn, 0)
	for random, waiting := range w.waiters {
		conns = append(conns, waiting...)
		delete(w.waiters, random)
	}
	w.pendingMu.Unlock()

	for _, conn := range conns {
		conn.flushPending()
	}
}
