// Package gokhttp_traffictest checks that the requests a library builds match captured
// traffic, and replays captured responses, so code can be tested against real exchanges
// without a network.
//
// A capture is stored as one JSON file per exchange, see Exchange.
//
// To test a request builder and a parser against a capture:
//
//	exchange := gokhttp_traffictest.Load(t, "testdata/traffic/Foo.json")
//	req, err := FooRequest(ctx, ...)
//	exchange.CompareRequest(t, req)                          // fails once per difference
//	result, err := FooResult(exchange.HTTPResponse(t, req))  // the captured response
//
// To run a client method against captured responses, without comparing requests:
//
//	client := New(gokhttp_traffictest.Replay(t, exchange), ...)
//	result, err := client.Foo(ctx, "123")
//
// How a request is compared is decided by a Comparer. StandardComparer, the default,
// checks what a request for a net/http transport controls. Transports that control more,
// such as the header order of gOkHttp-ja3spoof, ship a Comparer of their own that checks
// that too.
package gokhttp_traffictest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

// Exchange is one captured request and its response.
type Exchange struct {
	// Name is the client method this exchange belongs to.
	Name string `json:"name"`
	// Source says where the capture came from: app and version, date, capture file.
	Source string `json:"source"`
	// Notes holds anything a reader needs to know, such as what was replaced by fake values.
	Notes string `json:"notes,omitempty"`
	// Volatile lists the values that differ on every call. They must be present in the
	// request, but their value is not compared. Each entry is one of:
	//
	//	header:<name>   query:<key>   form:<key>   json:<dotted.path>   body
	Volatile []string `json:"volatile,omitempty"`
	// OrderedQuery also compares the order of the query parameters.
	OrderedQuery bool `json:"orderedQuery,omitempty"`

	Request  Request  `json:"request"`
	Response Response `json:"response"`

	// Comparer decides how a request is compared with this exchange. Nil means
	// StandardComparer. Load and LoadWith set it.
	Comparer Comparer `json:"-"`
}

// Comparer decides whether a request matches a captured one.
//
// Implement it to check more than StandardComparer does, for a transport that gives a
// request control over more of what goes on the wire. An implementation usually calls
// StandardComparer first and appends its own findings.
type Comparer interface {
	// Compare returns one line for each difference between got and the request of the
	// exchange, and nothing when they match. It must leave got usable: a body that is
	// read has to be put back.
	Compare(exchange *Exchange, got *http.Request) []string
}

// StandardComparer compares what a request for a net/http transport controls: method,
// URL, query, headers and body. It does not compare the order of headers, because
// net/http does not let a request choose it.
type StandardComparer struct{}

// Request is the captured request.
type Request struct {
	Method string `json:"method"`
	URL    string `json:"url"`
	// Headers are name and value pairs in the order they were sent.
	Headers [][2]string `json:"headers"`
	// Body is a text body. A binary body goes in BodyBase64.
	Body       string `json:"body,omitempty"`
	BodyBase64 string `json:"bodyBase64,omitempty"`
}

// Response is the captured response.
type Response struct {
	Status     int         `json:"status"`
	Headers    [][2]string `json:"headers"`
	Body       string      `json:"body,omitempty"`
	BodyBase64 string      `json:"bodyBase64,omitempty"`
}

// transportHeaders are written by the HTTP transport, not by the code that builds the
// request, so a request can't be checked for them before it is sent.
var transportHeaders = map[string]bool{
	"host":              true,
	"content-length":    true,
	"connection":        true,
	"transfer-encoding": true,
}

// Load reads an exchange from a JSON file and fails the test when it can't. Requests
// are compared with StandardComparer.
func Load(t testing.TB, path string) *Exchange {
	t.Helper()
	return LoadWith(t, path, StandardComparer{})
}

// LoadWith is Load with the Comparer that requests are compared with.
func LoadWith(t testing.TB, path string, comparer Comparer) *Exchange {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("traffictest: %v", err)
	}
	exchange := new(Exchange)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(exchange); err != nil {
		t.Fatalf("traffictest: %s: %v", path, err)
	}
	if exchange.Request.Method == "" || exchange.Request.URL == "" {
		t.Fatalf("traffictest: %s: the request needs a method and a url", path)
	}
	exchange.Comparer = comparer
	return exchange
}

func decodeBody(text, encoded string) ([]byte, error) {
	if encoded != "" {
		return base64.StdEncoding.DecodeString(encoded)
	}
	return []byte(text), nil
}

// IsVolatile reports whether a value is listed as volatile. The kind is "header",
// "query", "form", "json" or "body", the name is empty for "body".
func (e *Exchange) IsVolatile(kind, name string) bool {
	want := kind
	if name != "" {
		want = kind + ":" + strings.ToLower(name)
	}
	for _, entry := range e.Volatile {
		if strings.ToLower(strings.TrimSpace(entry)) == want {
			return true
		}
	}
	return false
}

// CompareRequest fails the test once for every difference between got and the captured
// request. The body of got is read and put back, so the request can still be sent.
func (e *Exchange) CompareRequest(t testing.TB, got *http.Request) {
	t.Helper()
	for _, difference := range e.Diff(got) {
		t.Errorf("traffictest: %s: %s", e.Name, difference)
	}
}

// Diff returns every difference between got and the captured request, one per line, as
// found by the exchange's Comparer.
func (e *Exchange) Diff(got *http.Request) []string {
	if e.Comparer == nil {
		return StandardComparer{}.Compare(e, got)
	}
	return e.Comparer.Compare(e, got)
}

// Compare implements Comparer.
func (StandardComparer) Compare(e *Exchange, got *http.Request) []string {
	var diffs []string
	report := func(format string, args ...any) {
		diffs = append(diffs, fmt.Sprintf(format, args...))
	}

	if got.Method != e.Request.Method {
		report("method: got %s, captured %s", got.Method, e.Request.Method)
	}

	want, err := url.Parse(e.Request.URL)
	if err != nil {
		return append(diffs, fmt.Sprintf("the captured url does not parse: %v", err))
	}
	if got.URL.Scheme != want.Scheme || got.URL.Host != want.Host {
		report("host: got %s://%s, captured %s://%s", got.URL.Scheme, got.URL.Host, want.Scheme, want.Host)
	}
	if got.URL.EscapedPath() != want.EscapedPath() {
		report("path: got %s, captured %s", got.URL.EscapedPath(), want.EscapedPath())
	}

	e.diffValues("query", got.URL.Query(), want.Query(), report)
	if e.OrderedQuery {
		gotOrder, wantOrder := queryKeys(got.URL.RawQuery), queryKeys(want.RawQuery)
		if !reflect.DeepEqual(gotOrder, wantOrder) {
			report("query order: got %v, captured %v", gotOrder, wantOrder)
		}
	}

	e.diffHeaders(got, report)
	e.diffBody(got, report)
	return diffs
}

// diffValues compares two sets of keys and values, as found in a query or a form body.
func (e *Exchange) diffValues(kind string, got, want url.Values, report func(string, ...any)) {
	for _, key := range sortedKeys(want) {
		gotValues, ok := got[key]
		switch {
		case !ok:
			report("%s %q: missing, captured %q", kind, key, want[key])
		case e.IsVolatile(kind, key):
		case !reflect.DeepEqual(gotValues, want[key]):
			report("%s %q: got %q, captured %q", kind, key, gotValues, want[key])
		}
	}
	for _, key := range sortedKeys(got) {
		if _, ok := want[key]; !ok {
			report("%s %q: not in the capture, got %q", kind, key, got[key])
		}
	}
}

func (e *Exchange) diffHeaders(got *http.Request, report func(string, ...any)) {
	gotHeaders := map[string][]string{}
	for name, values := range got.Header {
		if !IsHeaderName(name) {
			// Not a header: transports such as oohttp keep settings under keys like
			// "Header-Order:", which are never sent.
			continue
		}
		lower := strings.ToLower(name)
		gotHeaders[lower] = append(gotHeaders[lower], values...)
	}

	wantHeaders := map[string][]string{}
	var wantOrder []string
	for _, pair := range e.Request.Headers {
		lower := strings.ToLower(pair[0])
		if !IsHeaderName(lower) || transportHeaders[lower] {
			continue
		}
		if _, seen := wantHeaders[lower]; !seen {
			wantOrder = append(wantOrder, lower)
		}
		wantHeaders[lower] = append(wantHeaders[lower], pair[1])
	}

	for _, name := range wantOrder {
		gotValues, ok := gotHeaders[name]
		switch {
		case !ok && name == "accept-encoding" && reflect.DeepEqual(wantHeaders[name], []string{"gzip"}):
			// net/http adds exactly this header by itself when the request sets none.
		case !ok:
			report("header %q: missing, captured %q", name, wantHeaders[name])
		case e.IsVolatile("header", name):
		case !reflect.DeepEqual(gotValues, wantHeaders[name]):
			report("header %q: got %q, captured %q", name, gotValues, wantHeaders[name])
		}
	}
	for _, name := range sortedKeys(gotHeaders) {
		if _, ok := wantHeaders[name]; !ok && !transportHeaders[name] {
			report("header %q: not in the capture, got %q", name, gotHeaders[name])
		}
	}

}

// IsHeaderName reports whether a key of a header map is a header that can be sent.
// HTTP/2 pseudo-headers (":method") and the keys transports use for their own settings
// ("Header-Order:") are not.
func IsHeaderName(name string) bool {
	return name != "" && !strings.ContainsAny(name, ": \t\r\n")
}

func (e *Exchange) diffBody(got *http.Request, report func(string, ...any)) {
	wantBody, err := decodeBody(e.Request.Body, e.Request.BodyBase64)
	if err != nil {
		report("the captured body does not decode: %v", err)
		return
	}

	var gotBody []byte
	if got.Body != nil && got.Body != http.NoBody {
		gotBody, err = io.ReadAll(got.Body)
		_ = got.Body.Close()
		if err != nil {
			report("body: could not be read: %v", err)
			return
		}
		got.Body = io.NopCloser(bytes.NewReader(gotBody))
	}

	if len(wantBody) == 0 || len(gotBody) == 0 {
		if len(wantBody) != len(gotBody) {
			report("body: got %d bytes, captured %d bytes", len(gotBody), len(wantBody))
		}
		return
	}
	if e.IsVolatile("body", "") {
		return
	}

	mediaType, _, _ := mime.ParseMediaType(e.headerValue("content-type"))
	switch {
	case mediaType == "application/x-www-form-urlencoded":
		gotForm, gotErr := url.ParseQuery(string(gotBody))
		wantForm, wantErr := url.ParseQuery(string(wantBody))
		if gotErr != nil || wantErr != nil {
			report("form body: does not parse (got: %v, captured: %v)", gotErr, wantErr)
			return
		}
		e.diffValues("form", gotForm, wantForm, report)
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		var gotJSON, wantJSON any
		if err = json.Unmarshal(wantBody, &wantJSON); err != nil {
			report("the captured JSON body does not parse: %v", err)
			return
		}
		if err = json.Unmarshal(gotBody, &gotJSON); err != nil {
			report("json body: does not parse: %v", err)
			return
		}
		e.diffJSON("", gotJSON, wantJSON, report)
	default:
		if !bytes.Equal(gotBody, wantBody) {
			report("body: %d bytes differ from the %d captured bytes (first difference at byte %d)",
				len(gotBody), len(wantBody), firstDifference(gotBody, wantBody))
		}
	}
}

// diffJSON compares two decoded JSON values and names each difference by its dotted path.
func (e *Exchange) diffJSON(path string, got, want any, report func(string, ...any)) {
	if path != "" && e.IsVolatile("json", path) {
		return
	}
	name := path
	if name == "" {
		name = "(root)"
	}

	switch wantValue := want.(type) {
	case map[string]any:
		gotValue, ok := got.(map[string]any)
		if !ok {
			report("json %s: got %T, captured an object", name, got)
			return
		}
		for _, key := range sortedKeys(wantValue) {
			child := joinPath(path, key)
			if _, present := gotValue[key]; !present {
				report("json %s: missing, captured %s", child, compactJSON(wantValue[key]))
				continue
			}
			e.diffJSON(child, gotValue[key], wantValue[key], report)
		}
		for _, key := range sortedKeys(gotValue) {
			if _, present := wantValue[key]; !present {
				report("json %s: not in the capture, got %s", joinPath(path, key), compactJSON(gotValue[key]))
			}
		}
	case []any:
		gotValue, ok := got.([]any)
		if !ok {
			report("json %s: got %T, captured an array", name, got)
			return
		}
		if len(gotValue) != len(wantValue) {
			report("json %s: got %d items, captured %d", name, len(gotValue), len(wantValue))
			return
		}
		for index := range wantValue {
			e.diffJSON(joinPath(path, fmt.Sprint(index)), gotValue[index], wantValue[index], report)
		}
	default:
		if !reflect.DeepEqual(got, want) {
			report("json %s: got %s, captured %s", name, compactJSON(got), compactJSON(want))
		}
	}
}

func (e *Exchange) headerValue(name string) string {
	for _, pair := range e.Request.Headers {
		if strings.EqualFold(pair[0], name) {
			return pair[1]
		}
	}
	return ""
}

// HTTPResponse returns the captured response as an answer to req, which may be nil.
func (e *Exchange) HTTPResponse(t testing.TB, req *http.Request) *http.Response {
	t.Helper()
	resp, err := e.httpResponse(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (e *Exchange) httpResponse(req *http.Request) (*http.Response, error) {
	body, err := decodeBody(e.Response.Body, e.Response.BodyBase64)
	if err != nil {
		return nil, fmt.Errorf("traffictest: %s: the captured response body does not decode: %w", e.Name, err)
	}
	header := http.Header{}
	for _, pair := range e.Response.Headers {
		lower := strings.ToLower(pair[0])
		// The stored body is already decoded and has its final length.
		if strings.HasPrefix(lower, ":") || lower == "content-encoding" || lower == "content-length" || lower == "transfer-encoding" {
			continue
		}
		header.Add(pair[0], pair[1])
	}
	status := e.Response.Status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

// Replay returns an *http.Client that answers each request with the next captured
// response, in order. The requests themselves are not compared, use Client for that.
// A request beyond the last exchange fails the test, and so does an exchange that was
// never requested.
func Replay(t testing.TB, exchanges ...*Exchange) *http.Client {
	t.Helper()
	return newClient(t, false, exchanges)
}

// Client is Replay, and also compares each request with the captured one. Use it when
// the test is about what a sequence of calls sends, such as a token from one response
// being carried into the next request.
func Client(t testing.TB, exchanges ...*Exchange) *http.Client {
	t.Helper()
	return newClient(t, true, exchanges)
}

func newClient(t testing.TB, compare bool, exchanges []*Exchange) *http.Client {
	t.Helper()
	transport := &replayTransport{t: t, compare: compare, exchanges: exchanges}
	t.Cleanup(func() {
		transport.mux.Lock()
		defer transport.mux.Unlock()
		for _, exchange := range transport.exchanges[minInt(transport.next, len(transport.exchanges)):] {
			t.Errorf("traffictest: %s: the client never sent this request", exchange.Name)
		}
	})
	return &http.Client{
		Transport: transport,
		// Redirects are part of the capture, the client must not follow them by itself.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type replayTransport struct {
	t         testing.TB
	compare   bool
	mux       sync.Mutex
	exchanges []*Exchange
	next      int
}

func (r *replayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mux.Lock()
	index := r.next
	r.next++
	r.mux.Unlock()

	if index >= len(r.exchanges) {
		err := fmt.Errorf("traffictest: unexpected request %s %s, the capture has only %d exchange(s)", req.Method, req.URL, len(r.exchanges))
		r.t.Error(err)
		return nil, err
	}
	exchange := r.exchanges[index]
	if r.compare {
		exchange.CompareRequest(r.t, req)
	}
	return exchange.httpResponse(req)
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// queryKeys returns the keys of a raw query in the order they appear.
func queryKeys(rawQuery string) []string {
	var keys []string
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		key, _, _ := strings.Cut(pair, "=")
		if unescaped, err := url.QueryUnescape(key); err == nil {
			key = unescaped
		}
		keys = append(keys, key)
	}
	return keys
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func compactJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	if len(data) > 120 {
		return string(data[:120]) + "..."
	}
	return string(data)
}

func firstDifference(a, b []byte) int {
	limit := minInt(len(a), len(b))
	for index := 0; index < limit; index++ {
		if a[index] != b[index] {
			return index
		}
	}
	return limit
}

// minInt exists because this module still builds with Go versions that have no min.
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
