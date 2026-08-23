package gokhttp_client

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pcapngBlock struct {
	Type uint32
	Body []byte
}

// parsePCAPNG is a deliberately strict reader, if it can walk the stream then so can Wireshark.
func parsePCAPNG(t *testing.T, data []byte) []pcapngBlock {
	t.Helper()

	blocks := make([]pcapngBlock, 0)
	for offset := 0; offset < len(data); {
		require.LessOrEqual(t, offset+12, len(data), "truncated block header")
		blockType := binary.LittleEndian.Uint32(data[offset : offset+4])
		total := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		require.Zero(t, total%4, "block length is not padded to 32 bits")
		require.GreaterOrEqual(t, total, uint32(12), "block length is too small")
		require.LessOrEqual(t, offset+int(total), len(data), "block runs past the end of the stream")
		trailer := binary.LittleEndian.Uint32(data[offset+int(total)-4 : offset+int(total)])
		require.Equal(t, total, trailer, "trailing block length mismatch")

		blocks = append(blocks, pcapngBlock{Type: blockType, Body: data[offset+8 : offset+int(total)-4]})
		offset += int(total)
	}
	return blocks
}

func blocksOfType(blocks []pcapngBlock, blockType uint32) []pcapngBlock {
	result := make([]pcapngBlock, 0)
	for _, block := range blocks {
		if block.Type == blockType {
			result = append(result, block)
		}
	}
	return result
}

// tcpPayload strips the synthetic ethernet/IP/TCP headers off an EPB and returns the payload.
func tcpPayload(t *testing.T, epbBody []byte) []byte {
	t.Helper()

	require.GreaterOrEqual(t, len(epbBody), 20, "EPB is too small")
	capturedLen := binary.LittleEndian.Uint32(epbBody[12:16])
	frame := epbBody[20 : 20+capturedLen]

	require.GreaterOrEqual(t, len(frame), 14, "frame is too small for ethernet")
	etherType := binary.BigEndian.Uint16(frame[12:14])

	var tcpSegment []byte
	switch etherType {
	case 0x0800:
		require.GreaterOrEqual(t, len(frame), 54)
		require.Equal(t, byte(0x45), frame[14], "expected IPv4 with a 20 byte header")
		require.Equal(t, byte(6), frame[23], "expected TCP")
		require.Equal(t, uint16(len(frame)-14), binary.BigEndian.Uint16(frame[16:18]), "IPv4 total length mismatch")
		tcpSegment = frame[34:]
	case 0x86DD:
		require.GreaterOrEqual(t, len(frame), 74)
		require.Equal(t, byte(6), frame[20], "expected TCP")
		require.Equal(t, uint16(len(frame)-54), binary.BigEndian.Uint16(frame[18:20]), "IPv6 payload length mismatch")
		tcpSegment = frame[54:]
	default:
		t.Fatalf("unexpected ethertype %#04x", etherType)
	}

	dataOffset := int(tcpSegment[12]>>4) * 4
	require.GreaterOrEqual(t, len(tcpSegment), dataOffset, "TCP header runs past the frame")
	return tcpSegment[dataOffset:]
}

func TestPCAPNGOption(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(writer, "hello from the capture test")
	}))
	defer server.Close()

	capture := new(bytes.Buffer)
	opt, err := NewPCAPNGOption(capture)
	require.NoError(t, err)

	client, err := NewHTTPClient(opt, NewDisableTLSVerificationOption())
	require.NoError(t, err)

	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "hello from the capture test", string(body))

	client.CloseIdleConnections()
	require.NoError(t, opt.Close())
	require.NoError(t, opt.Writer.Err())

	blocks := parsePCAPNG(t, capture.Bytes())
	require.NotEmpty(t, blocks)

	// Section Header Block first, then the Interface Description Block, in that order.
	require.Equal(t, uint32(0x0A0D0D0A), blocks[0].Type)
	require.Equal(t, uint32(0x1A2B3C4D), binary.LittleEndian.Uint32(blocks[0].Body[0:4]))
	require.Equal(t, uint32(0x00000001), blocks[1].Type)
	require.Equal(t, uint16(1), binary.LittleEndian.Uint16(blocks[1].Body[0:2]), "expected LINKTYPE_ETHERNET")

	// The TLS secrets have to be in there, otherwise Wireshark cannot decrypt anything.
	secretBlocks := blocksOfType(blocks, 0x0000000A)
	require.NotEmpty(t, secretBlocks, "expected decryption secrets blocks")
	secrets := new(bytes.Buffer)
	for _, block := range secretBlocks {
		require.Equal(t, uint32(0x544C534B), binary.LittleEndian.Uint32(block.Body[0:4]), "expected TLS key log secrets")
		length := binary.LittleEndian.Uint32(block.Body[4:8])
		secrets.Write(block.Body[8 : 8+length])
	}
	// TLS 1.3 logs traffic secrets, TLS 1.2 logs CLIENT_RANDOM, either is a valid key log.
	require.Regexp(t, `(?m)^(CLIENT_RANDOM|CLIENT_TRAFFIC_SECRET_0) [0-9a-f]{64} [0-9a-f]+$`, secrets.String(), "expected NSS key log lines")

	// And the packets, the first one carrying payload has to be the TLS ClientHello.
	packets := blocksOfType(blocks, 0x00000006)
	require.GreaterOrEqual(t, len(packets), 6, "expected at least a handshake, some data and a teardown")

	var firstPayload []byte
	captured := 0
	for _, packet := range packets {
		payload := tcpPayload(t, packet.Body)
		captured += len(payload)
		if len(payload) > 0 && firstPayload == nil {
			firstPayload = payload
		}
	}
	require.NotNil(t, firstPayload, "expected captured payload")
	require.Equal(t, byte(0x16), firstPayload[0], "expected a TLS handshake record")
	require.Equal(t, byte(0x03), firstPayload[1], "expected a TLS record version")
	require.Greater(t, captured, 100, "expected a meaningful amount of captured bytes")

	// Wireshark only applies secrets it has already read, so the DSB has to come before the
	// handshake packets it belongs to.
	firstSecretIdx, firstDataIdx := -1, -1
	for idx, block := range blocks {
		if block.Type == 0x0000000A && firstSecretIdx < 0 {
			firstSecretIdx = idx
		}
		if block.Type == 0x00000006 && firstDataIdx < 0 && len(tcpPayload(t, block.Body)) > 0 {
			firstDataIdx = idx
		}
	}
	require.NotEqual(t, -1, firstSecretIdx)
	require.Less(t, firstSecretIdx, firstDataIdx, "secrets have to precede the packets they decrypt")

	// All of them, not just the first: Wireshark gives up on a session it could not decrypt the
	// moment it dissects the ServerHello, so a single late secret costs us that direction.
	lastSecretIdx := -1
	for idx, block := range blocks {
		if block.Type == 0x0000000A {
			lastSecretIdx = idx
		}
	}
	require.Less(t, lastSecretIdx, firstDataIdx, "every secret of a connection precedes its handshake")
}

func TestPCAPNGOptionPlainHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = fmt.Fprint(writer, "no tls here")
	}))
	defer server.Close()

	capture := new(bytes.Buffer)
	opt, err := NewPCAPNGOption(capture)
	require.NoError(t, err)

	client, err := NewHTTPClient(opt)
	require.NoError(t, err)

	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "no tls here", string(body))

	client.CloseIdleConnections()
	require.NoError(t, opt.Close())
	require.NoError(t, opt.Writer.Err())

	// A connection that never speaks TLS must not get stuck waiting for secrets that never come.
	blocks := parsePCAPNG(t, capture.Bytes())
	require.Empty(t, blocksOfType(blocks, 0x0000000A), "there is nothing to decrypt")

	request, response := new(bytes.Buffer), new(bytes.Buffer)
	for _, packet := range blocksOfType(blocks, 0x00000006) {
		payload := tcpPayload(t, packet.Body)
		if len(payload) == 0 {
			continue
		}
		// Direction is decided by the source port, the client one is whatever is not the server.
		frame := packet.Body[20:]
		if binary.BigEndian.Uint16(frame[34:36]) == uint16(server.Listener.Addr().(*net.TCPAddr).Port) {
			response.Write(payload)
			continue
		}
		request.Write(payload)
	}
	require.Contains(t, request.String(), "GET / HTTP/1.1")
	require.Contains(t, response.String(), "no tls here")
}

func TestPCAPNGOptionStreams(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = fmt.Fprint(writer, "streamed")
	}))
	defer server.Close()

	// A pipe proves we never seek or rewind, which is what makes non os.File sinks work.
	reader, writer := io.Pipe()
	received := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(reader)
		received <- data
	}()

	opt, err := NewPCAPNGOption(writer)
	require.NoError(t, err)

	client, err := NewHTTPClient(opt, NewDisableTLSVerificationOption())
	require.NoError(t, err)

	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	client.CloseIdleConnections()
	require.NoError(t, opt.Close())
	require.NoError(t, writer.Close())

	blocks := parsePCAPNG(t, <-received)
	require.NotEmpty(t, blocksOfType(blocks, 0x00000006))
	require.NotEmpty(t, blocksOfType(blocks, 0x0000000A))
}

func TestPCAPNGOptionConcurrent(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = fmt.Fprintf(writer, "response for %s", request.URL.Path)
	}))
	defer server.Close()

	capture := new(bytes.Buffer)
	opt, err := NewPCAPNGOption(capture)
	require.NoError(t, err)

	client, err := NewHTTPClient(opt, NewDisableTLSVerificationOption())
	require.NoError(t, err)

	// Force every request onto its own connection so several handshakes interleave in the capture.
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	transport.DisableKeepAlives = true

	workers := 16
	waitGroup := new(sync.WaitGroup)
	waitGroup.Add(workers)
	for i := 0; i < workers; i++ {
		go func(worker int) {
			defer waitGroup.Done()
			for request := 0; request < 4; request++ {
				resp, reqErr := client.Get(fmt.Sprintf("%s/%d/%d", server.URL, worker, request))
				if !assert.NoError(t, reqErr) {
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}(i)
	}
	waitGroup.Wait()

	client.CloseIdleConnections()
	require.NoError(t, opt.Close())
	require.NoError(t, opt.Writer.Err())

	blocks := parsePCAPNG(t, capture.Bytes())
	packets := blocksOfType(blocks, 0x00000006)
	secrets := blocksOfType(blocks, 0x0000000A)

	// 64 connections, each with a three packet handshake and a three packet teardown.
	require.GreaterOrEqual(t, len(packets), workers*4*6)
	require.GreaterOrEqual(t, len(secrets), workers*4)
	for _, packet := range packets {
		tcpPayload(t, packet.Body)
	}
}

func TestPCAPNGOptionHTTP2Transport(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = fmt.Fprintf(writer, "served over %s", request.Proto)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	capture := new(bytes.Buffer)
	opt, err := NewPCAPNGOption(capture)
	require.NoError(t, err)

	// An *http2.Transport does its own TLS, so the option has to dial, capture and only then
	// hand the socket to the handshake.
	client := &http.Client{Transport: &http2.Transport{}}
	require.NoError(t, opt.Execute(client))
	require.NoError(t, NewDisableTLSVerificationOption().Execute(client))

	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "served over HTTP/2.0", string(body))

	client.CloseIdleConnections()
	require.NoError(t, opt.Close())
	require.NoError(t, opt.Writer.Err())

	blocks := parsePCAPNG(t, capture.Bytes())
	require.NotEmpty(t, blocksOfType(blocks, 0x0000000A), "expected TLS secrets")

	var firstPayload []byte
	for _, packet := range blocksOfType(blocks, 0x00000006) {
		if payload := tcpPayload(t, packet.Body); len(payload) > 0 {
			firstPayload = payload
			break
		}
	}
	require.NotNil(t, firstPayload)
	require.Equal(t, byte(0x16), firstPayload[0], "captured bytes have to be the encrypted stream")
}

// flushRecorder notices the Close the capture performs on the writer it was handed.
type flushRecorder struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	flushed int32
}

func (f *flushRecorder) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.Write(p)
}

func (f *flushRecorder) Flush() error {
	atomic.AddInt32(&f.flushed, 1)
	return nil
}

func TestPCAPNGOptionAutoCloseWithClient(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = fmt.Fprint(writer, "collected")
	}))
	defer server.Close()

	capture := new(flushRecorder)

	// Neither the client nor the option escape this function, so both become collectable once it
	// returns and the finalizer has to close the capture without anyone asking.
	func() {
		opt, err := NewPCAPNGOption(capture)
		require.NoError(t, err)

		client, err := NewHTTPClient(opt, NewDisableTLSVerificationOption())
		require.NoError(t, err)

		resp, err := client.Get(server.URL)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		// Idle connections keep the transport, and with it the option, reachable.
		client.CloseIdleConnections()
	}()

	deadline := time.Now().Add(10 * time.Second)
	for atomic.LoadInt32(&capture.flushed) == 0 && time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	require.NotZero(t, atomic.LoadInt32(&capture.flushed), "capture should close with the client")

	capture.mu.Lock()
	defer capture.mu.Unlock()
	blocks := parsePCAPNG(t, capture.buf.Bytes())
	require.NotEmpty(t, blocksOfType(blocks, 0x0000000A), "the capture is complete")
}
