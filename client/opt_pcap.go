package gokhttp_client

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"runtime"
	"sync"
	"time"

	gokhttp_pcap "github.com/BRUHItsABunny/gOkHttp/pcap"
	"golang.org/x/net/http2"
)

// PCAPNGOption captures everything the transport puts on the wire and streams it as a pcapng
// capture into an io.Writer. Any TLS key material the transport negotiates is embedded into
// that same stream as Decryption Secrets Blocks, so the resulting file can be opened in
// Wireshark and decrypted without shipping a separate SSLKEYLOGFILE around.
//
// The capture happens at the socket level, which means the packets contain the raw TLS records.
// This works by taking over the dialing of the (innermost) transport, so it has to be applied
// after any option that replaces the transport itself.
type PCAPNGOption struct {
	// Writer is the pcapng stream we write to, it is exported so callers can hook the capture
	// into transports we cannot reach through reflection.
	Writer *gokhttp_pcap.Writer
	// Dialer is used for the actual connection, a sane default is used when it is nil.
	Dialer *net.Dialer
	// CaptureTLSKeys controls whether we install ourselves as the KeyLogWriter, defaults to true.
	CaptureTLSKeys bool
	// DisableAutoClose turns off closing the capture when the client that owns it is collected,
	// see armAutoClose for what that does and does not buy you.
	DisableAutoClose bool

	autoCloseOnce sync.Once
}

// NewPCAPNGOption streams the capture into the given writer. Call Close on the option once
// you are done so the writer gets flushed, the writer itself is left alone since we do not own it.
func NewPCAPNGOption(writer io.Writer) (*PCAPNGOption, error) {
	pcapWriter, err := gokhttp_pcap.NewWriter(writer)
	if err != nil {
		return nil, fmt.Errorf("gokhttp_pcap.NewWriter: %w", err)
	}
	return &PCAPNGOption{Writer: pcapWriter, CaptureTLSKeys: true}, nil
}

// NewPCAPNGOptionToFile is the os.File flavoured shortcut, Close closes the file too.
func NewPCAPNGOptionToFile(path string) (*PCAPNGOption, error) {
	pcapWriter, err := gokhttp_pcap.NewWriterToFile(path)
	if err != nil {
		return nil, fmt.Errorf("gokhttp_pcap.NewWriterToFile: %w", err)
	}
	return &PCAPNGOption{Writer: pcapWriter, CaptureTLSKeys: true}, nil
}

// Close finishes the capture, it is safe to call more than once.
func (o *PCAPNGOption) Close() error {
	runtime.SetFinalizer(o, nil)
	return o.Writer.Close()
}

// armAutoClose ties the capture to the lifetime of the client we hooked. The dial function we
// install on the transport holds a reference to the option, so the option stays reachable exactly
// as long as the client, its transport and the connections pooled on it do. Once all of those are
// gone the finalizer closes the capture for us.
//
// This is a safety net rather than a guarantee. Finalizers do not run at process exit and a
// transport holding idle connections keeps itself alive, so an explicit Close (or at least a
// CloseIdleConnections) is still the way to be sure. Nothing is lost when the finalizer never
// runs though: the capture is written straight through, so only packets of a handshake that was
// still in flight are missing from the file.
func (o *PCAPNGOption) armAutoClose() {
	o.autoCloseOnce.Do(func() {
		runtime.SetFinalizer(o, func(opt *PCAPNGOption) {
			_ = opt.Close()
		})
	})
}

func (o *PCAPNGOption) Execute(client *http.Client) error {
	return o.HookTransport(client)
}

// HookTransport applies the capture to anything that carries a transport: an *http.Client, an
// *oohttp.Client, or a transport on its own. Execute is this for a plain *http.Client, this is
// what you want for the clients that do not fit that type.
func (o *PCAPNGOption) HookTransport(clientOrTransport any) error {
	transport, err := innermostTransport(clientOrTransport, 1)
	if err != nil {
		return fmt.Errorf("PCAPNGOption: innermostTransport: %w", err)
	}

	if o.CaptureTLSKeys {
		err = o.hookKeyLog(transport)
		if err != nil {
			return fmt.Errorf("PCAPNGOption: hookKeyLog: %w", err)
		}
	}

	err = o.hookDialer(transport)
	if err != nil {
		return fmt.Errorf("PCAPNGOption: hookDialer: %w", err)
	}

	// net/http skips its automatic HTTP/2 upgrade the moment a transport has a custom dialer or
	// TLS config, both of which we just gave it, so ask for HTTP/2 back explicitly.
	forceHTTP2 := transport.FieldByName("ForceAttemptHTTP2")
	if forceHTTP2.IsValid() && forceHTTP2.Kind() == reflect.Bool && forceHTTP2.CanSet() {
		forceHTTP2.SetBool(true)
	}

	if !o.DisableAutoClose {
		o.armAutoClose()
	}
	return nil
}

// ExecuteTLSConfig lets the option double as a TLSConfigOption for callers that manage their
// own tls.Config.
func (o *PCAPNGOption) ExecuteTLSConfig(config *tls.Config) error {
	config.KeyLogWriter = teeKeyLog(config.KeyLogWriter, o.Writer.KeyLogWriter())
	return nil
}

// DialContext dials and wraps the resulting connection in the capture, it can be assigned to
// the DialContext of any transport we do not know how to reach through reflection.
func (o *PCAPNGOption) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := o.dialer().DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return o.Writer.WrapConn(conn), nil
}

// DialTLSContext dials, wraps the raw connection in the capture and only then performs the TLS
// handshake, which is what keeps the captured bytes encrypted (and therefore replayable) instead
// of plaintext. It is used for transports that do their own TLS, like *http2.Transport.
func (o *PCAPNGOption) DialTLSContext(ctx context.Context, network, addr string, config *tls.Config) (net.Conn, error) {
	conn, err := o.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	if config == nil {
		config = &tls.Config{}
	} else {
		config = config.Clone()
	}
	if config.ServerName == "" {
		host, _, splitErr := net.SplitHostPort(addr)
		if splitErr == nil {
			config.ServerName = host
		}
	}
	if len(config.NextProtos) == 0 {
		config.NextProtos = []string{http2.NextProtoTLS}
	}
	if o.CaptureTLSKeys {
		config.KeyLogWriter = teeKeyLog(config.KeyLogWriter, o.Writer.KeyLogWriter())
	}

	tlsConn := tls.Client(conn, config)
	err = tlsConn.HandshakeContext(ctx)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("tlsConn.HandshakeContext: %w", err)
	}
	return tlsConn, nil
}

func (o *PCAPNGOption) dialer() *net.Dialer {
	if o.Dialer != nil {
		return o.Dialer
	}
	return &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
}

// hookKeyLog sets (or tees onto) the KeyLogWriter of the transport its TLS config, allocating
// the config when the transport does not have one yet. Reflection is used here so this also
// works for transports carrying a *utls.Config instead of a *tls.Config.
func (o *PCAPNGOption) hookKeyLog(transport reflect.Value) error {
	configField := transport.FieldByName("TLSClientConfig")
	if !configField.IsValid() || configField.Kind() != reflect.Ptr || !configField.CanSet() {
		return fmt.Errorf("TLSClientConfig field not found")
	}

	if configField.IsNil() {
		configField.Set(reflect.New(configField.Type().Elem()))
	}

	keyLogField := configField.Elem().FieldByName("KeyLogWriter")
	if !keyLogField.IsValid() || !keyLogField.CanSet() {
		return fmt.Errorf("KeyLogWriter field not found")
	}

	keyLog := o.Writer.KeyLogWriter()
	if !keyLogField.IsNil() {
		existing, ok := keyLogField.Interface().(io.Writer)
		if ok {
			keyLog = teeKeyLog(existing, keyLog)
		}
	}
	if !reflect.TypeOf(keyLog).Implements(keyLogField.Type()) {
		return fmt.Errorf("KeyLogWriter field is not an io.Writer")
	}
	keyLogField.Set(reflect.ValueOf(keyLog))
	return nil
}

// hookDialer takes over the dialing of the transport, preferring the plain dialer since that
// one hands us the raw socket. Transports that do their own TLS (*http2.Transport and friends)
// only expose a TLS dialer, in which case we do the handshake on top of a captured socket.
func (o *PCAPNGOption) hookDialer(transport reflect.Value) error {
	if field, ok := settableFuncField(transport, "DialContext", 3, 2); ok {
		return setDialFunc(field, func(args []reflect.Value) []reflect.Value {
			ctx, _ := args[0].Interface().(context.Context)
			conn, err := o.DialContext(ctx, args[1].String(), args[2].String())
			return dialResults(field.Type(), conn, err)
		})
	}

	if field, ok := settableFuncField(transport, "DialTLSContext", 4, 2); ok {
		if field.Type().In(3) == reflect.TypeOf(&tls.Config{}) {
			return setDialFunc(field, func(args []reflect.Value) []reflect.Value {
				ctx, _ := args[0].Interface().(context.Context)
				config, _ := args[3].Interface().(*tls.Config)
				conn, err := o.DialTLSContext(ctx, args[1].String(), args[2].String(), config)
				return dialResults(field.Type(), conn, err)
			})
		}
	}

	if field, ok := settableFuncField(transport, "Dial", 2, 2); ok {
		return setDialFunc(field, func(args []reflect.Value) []reflect.Value {
			conn, err := o.DialContext(context.Background(), args[0].String(), args[1].String())
			return dialResults(field.Type(), conn, err)
		})
	}

	return fmt.Errorf("no dial function found on transport %s", transport.Type().String())
}

func setDialFunc(field reflect.Value, implementation func(args []reflect.Value) []reflect.Value) error {
	fieldType := field.Type()
	if !fieldType.Out(0).Implements(reflect.TypeOf((*net.Conn)(nil)).Elem()) &&
		fieldType.Out(0) != reflect.TypeOf((*net.Conn)(nil)).Elem() {
		return fmt.Errorf("dial function does not return a net.Conn")
	}
	field.Set(reflect.MakeFunc(fieldType, implementation))
	return nil
}

func dialResults(fieldType reflect.Type, conn net.Conn, err error) []reflect.Value {
	results := make([]reflect.Value, 2)
	if err != nil {
		results[0] = reflect.Zero(fieldType.Out(0))
		results[1] = reflect.ValueOf(&err).Elem()
		return results
	}
	results[0] = reflect.ValueOf(conn).Convert(fieldType.Out(0))
	results[1] = reflect.Zero(fieldType.Out(1))
	return results
}

func teeKeyLog(existing, ours io.Writer) io.Writer {
	if existing == nil {
		return ours
	}
	if existing == ours {
		return ours
	}
	return io.MultiWriter(existing, ours)
}
