package gokhttp_pcap

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Block types as defined by the pcapng specification.
const (
	blockTypeSHB = uint32(0x0A0D0D0A)
	blockTypeIDB = uint32(0x00000001)
	blockTypeEPB = uint32(0x00000006)
	blockTypeDSB = uint32(0x0000000A)

	byteOrderMagic = uint32(0x1A2B3C4D)

	// SecretsTypeTLSKeyLog is the DSB secrets type for NSS/SSLKEYLOGFILE formatted key material.
	SecretsTypeTLSKeyLog = uint32(0x544C534B)

	// LinkTypeEthernet is what we synthesize our frames as, Wireshark is happiest with it.
	LinkTypeEthernet = uint16(1)

	optEndOfOpt   = uint16(0)
	optIfName     = uint16(2)
	optIfTsResol  = uint16(9)
	optShbUserApp = uint16(4)

	appName = "gOkHttp"
)

// Writer streams a pcapng capture into any io.Writer, it is safe for concurrent use.
// Nothing is buffered beyond a single block, so a consumer reading the other end of a pipe
// sees packets as they happen.
type Writer struct {
	mu              sync.Mutex
	w               io.Writer
	closeUnderlying bool
	closed          bool
	err             error

	// SnapLen is the amount of bytes we claim to capture per packet, 0 means unlimited.
	SnapLen uint32
	// MSS is the maximum amount of payload bytes we put in a single synthesized TCP segment.
	MSS int
	// MaxPendingBytes bounds how much of a connection is held back while waiting for its TLS secrets.
	MaxPendingBytes int

	pendingMu       sync.Mutex
	waiters         map[string][]*Conn
	releasedSecrets map[string]bool

	keyLog *keyLogWriter
}

// NewWriter writes the pcapng section header and interface description to w and returns a
// Writer ready to accept packets. The underlying writer is not closed by Close.
func NewWriter(w io.Writer) (*Writer, error) {
	if w == nil {
		return nil, fmt.Errorf("gokhttp_pcap.NewWriter: writer is nil")
	}
	pw := &Writer{w: w, MSS: defaultMSS, MaxPendingBytes: defaultMaxPendingBytes}
	pw.keyLog = &keyLogWriter{w: pw}
	if err := pw.writeHeaders(); err != nil {
		return nil, err
	}
	return pw, nil
}

// NewWriterToFile is a convenience wrapper around NewWriter, the created file is closed by Close.
func NewWriterToFile(path string) (*Writer, error) {
	if path == "" {
		path = fmt.Sprintf("gokhttp_capture_%d.pcapng", time.Now().Unix())
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0666)
	if err != nil {
		return nil, fmt.Errorf("os.OpenFile: %w", err)
	}
	pw, err := NewWriter(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	pw.closeUnderlying = true
	return pw, nil
}

// Err returns the first error we ran into while streaming, capturing itself never fails a request.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Close flushes and, when we own it, closes the underlying writer. Anything a connection writes
// after this point is dropped, so close the capture only once the traffic you care about is done.
func (w *Writer) Close() error {
	w.releaseAll()

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if flusher, ok := w.w.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil && w.err == nil {
			w.err = err
		}
	}
	if w.closeUnderlying {
		if closer, ok := w.w.(io.Closer); ok {
			if err := closer.Close(); err != nil && w.err == nil {
				w.err = err
			}
		}
	}
	return w.err
}

func (w *Writer) writeHeaders() error {
	shb := new(bytes.Buffer)
	_ = binary.Write(shb, binary.LittleEndian, byteOrderMagic)
	_ = binary.Write(shb, binary.LittleEndian, uint16(1)) // major
	_ = binary.Write(shb, binary.LittleEndian, uint16(0)) // minor
	_ = binary.Write(shb, binary.LittleEndian, int64(-1)) // section length: unknown, we stream
	writeOption(shb, optShbUserApp, []byte(appName))
	writeOption(shb, optEndOfOpt, nil)
	if err := w.writeBlock(blockTypeSHB, shb.Bytes()); err != nil {
		return err
	}

	idb := new(bytes.Buffer)
	_ = binary.Write(idb, binary.LittleEndian, LinkTypeEthernet)
	_ = binary.Write(idb, binary.LittleEndian, uint16(0)) // reserved
	_ = binary.Write(idb, binary.LittleEndian, w.SnapLen)
	writeOption(idb, optIfName, []byte(appName))
	writeOption(idb, optIfTsResol, []byte{6}) // microseconds
	writeOption(idb, optEndOfOpt, nil)
	return w.writeBlock(blockTypeIDB, idb.Bytes())
}

// WritePacket writes a single Enhanced Packet Block containing a full link layer frame.
func (w *Writer) WritePacket(ts time.Time, frame []byte) error {
	body := new(bytes.Buffer)
	stamp := uint64(ts.UnixNano() / int64(time.Microsecond))
	_ = binary.Write(body, binary.LittleEndian, uint32(0)) // interface ID
	_ = binary.Write(body, binary.LittleEndian, uint32(stamp>>32))
	_ = binary.Write(body, binary.LittleEndian, uint32(stamp&0xFFFFFFFF))
	_ = binary.Write(body, binary.LittleEndian, uint32(len(frame)))
	_ = binary.Write(body, binary.LittleEndian, uint32(len(frame)))
	body.Write(frame)
	writePadding(body, len(frame))
	return w.writeBlock(blockTypeEPB, body.Bytes())
}

// WriteDecryptionSecrets writes a Decryption Secrets Block, this is what lets Wireshark
// decrypt the TLS records we captured without a separate key log file.
func (w *Writer) WriteDecryptionSecrets(secretsType uint32, secrets []byte) error {
	body := new(bytes.Buffer)
	_ = binary.Write(body, binary.LittleEndian, secretsType)
	_ = binary.Write(body, binary.LittleEndian, uint32(len(secrets)))
	body.Write(secrets)
	writePadding(body, len(secrets))
	return w.writeBlock(blockTypeDSB, body.Bytes())
}

// KeyLogWriter returns an io.Writer that accepts NSS key log lines (the format
// crypto/tls.Config.KeyLogWriter emits) and embeds them into the capture as DSB blocks.
func (w *Writer) KeyLogWriter() io.Writer {
	return w.keyLog
}

func (w *Writer) writeBlock(blockType uint32, body []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		// Connections are torn down in the background, so packets can still trickle in after the
		// capture was closed. Those are dropped rather than turned into an error.
		return nil
	}

	total := uint32(len(body) + 12)
	block := make([]byte, total)
	binary.LittleEndian.PutUint32(block[0:4], blockType)
	binary.LittleEndian.PutUint32(block[4:8], total)
	copy(block[8:], body)
	binary.LittleEndian.PutUint32(block[total-4:], total)

	_, err := w.w.Write(block)
	if err != nil && w.err == nil {
		w.err = err
	}
	return err
}

// record swallows a streaming error, capturing should never break the actual HTTP traffic.
func (w *Writer) record(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
}

func writeOption(buf *bytes.Buffer, code uint16, value []byte) {
	_ = binary.Write(buf, binary.LittleEndian, code)
	_ = binary.Write(buf, binary.LittleEndian, uint16(len(value)))
	if len(value) > 0 {
		buf.Write(value)
		writePadding(buf, len(value))
	}
}

func writePadding(buf *bytes.Buffer, written int) {
	if pad := (4 - (written % 4)) % 4; pad > 0 {
		buf.Write(make([]byte, pad))
	}
}

// keyLogWriter turns the line oriented key log stream into one DSB per line.
// Lines are emitted the moment they are complete so the secrets always land in the
// capture before the application data they decrypt.
type keyLogWriter struct {
	mu  sync.Mutex
	w   *Writer
	buf []byte
}

func (k *keyLogWriter) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	k.buf = append(k.buf, p...)
	for {
		idx := bytes.IndexByte(k.buf, '\n')
		if idx < 0 {
			break
		}
		line := make([]byte, idx+1)
		copy(line, k.buf[:idx+1])
		k.buf = k.buf[idx+1:]
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := k.w.WriteDecryptionSecrets(SecretsTypeTLSKeyLog, line); err != nil {
			k.w.record(err)
		}
		// The line looks like "LABEL <client random> <secret>", remember the client random so the
		// connection it belongs to knows its secrets made it into the file.
		if fields := bytes.Fields(line); len(fields) >= 2 {
			k.w.noteSecret(string(fields[1]))
		}
	}
	return len(p), nil
}
