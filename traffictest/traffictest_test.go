package gokhttp_traffictest

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixture = `{
  "name": "SubmitBar",
  "source": "unit test",
  "volatile": ["header:x-request-id", "query:ts", "json:device.time"],
  "request": {
    "method": "POST",
    "url": "https://api.example.com/data/submit-bar?key=K&ts=1700000000",
    "headers": [
      [":method", "POST"],
      ["user-agent", "App/1.0"],
      ["content-type", "application/json; charset=UTF-8"],
      ["x-request-id", "captured-id"],
      ["accept-encoding", "gzip"],
      ["content-length", "58"]
    ],
    "body": "{\"lat\":1.5,\"device\":{\"model\":\"Pixel\",\"time\":1700000000},\"tags\":[\"a\"]}"
  },
  "response": {
    "status": 200,
    "headers": [["content-type", "application/json"], ["content-encoding", "gzip"]],
    "body": "{\"ok\":true}"
  }
}`

func load(t *testing.T, content string) *Exchange {
	t.Helper()
	path := filepath.Join(t.TempDir(), "exchange.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(t, path)
}

func request(t *testing.T, method, target, body string, header http.Header) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header
	return req
}

func matching(t *testing.T) *http.Request {
	return request(t, http.MethodPost,
		"https://api.example.com/data/submit-bar?ts=1800000000&key=K",
		`{"tags":["a"],"device":{"time":1800000000,"model":"Pixel"},"lat":1.5}`,
		http.Header{
			"User-Agent":   {"App/1.0"},
			"content-type": {"application/json; charset=UTF-8"},
			"X-Request-Id": {"a-new-id"},
		})
}

func TestDiffAcceptsAMatchingRequest(t *testing.T) {
	exchange := load(t, fixture)
	req := matching(t)
	if diffs := exchange.Diff(req); len(diffs) != 0 {
		t.Fatalf("expected no differences, got:\n%s", strings.Join(diffs, "\n"))
	}
	// The body must still be readable afterwards.
	body, _ := io.ReadAll(req.Body)
	if !strings.Contains(string(body), "Pixel") {
		t.Fatalf("the body was not put back: %q", body)
	}
}

func TestDiffNamesEachDifference(t *testing.T) {
	cases := []struct {
		name   string
		change func(req *http.Request)
		want   string
	}{
		{"method", func(r *http.Request) { r.Method = http.MethodPut }, "method: got PUT"},
		{"host", func(r *http.Request) { r.URL.Host = "other.example.com" }, "host: got https://other.example.com"},
		{"path", func(r *http.Request) { r.URL.Path = "/data/other" }, "path: got /data/other"},
		{"query value", func(r *http.Request) { r.URL.RawQuery = "key=WRONG&ts=1" }, `query "key": got ["WRONG"]`},
		{"query missing", func(r *http.Request) { r.URL.RawQuery = "key=K" }, `query "ts": missing`},
		{"query extra", func(r *http.Request) { r.URL.RawQuery = "key=K&ts=1&extra=1" }, `query "extra": not in the capture`},
		{"header value", func(r *http.Request) { r.Header.Set("User-Agent", "Go-http-client/1.1") }, `header "user-agent": got`},
		{"header missing", func(r *http.Request) { r.Header.Del("User-Agent") }, `header "user-agent": missing`},
		{"volatile header missing", func(r *http.Request) { r.Header.Del("X-Request-Id") }, `header "x-request-id": missing`},
		{"header extra", func(r *http.Request) { r.Header.Set("X-Extra", "1") }, `header "x-extra": not in the capture`},
		{"json value", func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(`{"lat":2,"device":{"model":"Pixel","time":1},"tags":["a"]}`))
		}, "json lat: got 2, captured 1.5"},
		{"json missing", func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(`{"lat":1.5,"device":{"time":1},"tags":["a"]}`))
		}, "json device.model: missing"},
		{"json extra", func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(`{"lat":1.5,"device":{"model":"Pixel","time":1},"tags":["a"],"x":1}`))
		}, "json x: not in the capture"},
		{"json array", func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(`{"lat":1.5,"device":{"model":"Pixel","time":1},"tags":["b"]}`))
		}, `json tags.0: got "b"`},
		{"no body", func(r *http.Request) { r.Body = http.NoBody }, "body: got 0 bytes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			exchange := load(t, fixture)
			req := matching(t)
			c.change(req)
			diffs := exchange.Diff(req)
			if len(diffs) != 1 || !strings.Contains(diffs[0], c.want) {
				t.Fatalf("expected one difference containing %q, got %q", c.want, diffs)
			}
		})
	}
}

func TestDiffFormBody(t *testing.T) {
	exchange := load(t, `{"name":"Form","source":"unit test","volatile":["form:nonce"],
		"request":{"method":"POST","url":"https://api.example.com/login",
		"headers":[["Content-Type","application/x-www-form-urlencoded"]],"body":"user=a&nonce=1&lang=en"},
		"response":{"status":204,"headers":[]}}`)
	header := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}

	ok := request(t, http.MethodPost, "https://api.example.com/login", "lang=en&nonce=999&user=a", header)
	if diffs := exchange.Diff(ok); len(diffs) != 0 {
		t.Fatalf("expected no differences, got %q", diffs)
	}
	bad := request(t, http.MethodPost, "https://api.example.com/login", "lang=nl&nonce=999", header)
	diffs := exchange.Diff(bad)
	if len(diffs) != 2 || !strings.Contains(diffs[0], `form "lang": got ["nl"]`) || !strings.Contains(diffs[1], `form "user": missing`) {
		t.Fatalf("unexpected differences: %q", diffs)
	}
}

func TestDiffBinaryBody(t *testing.T) {
	exchange := load(t, `{"name":"Proto","source":"unit test",
		"request":{"method":"POST","url":"https://api.example.com/sync",
		"headers":[["content-type","application/x-protobuf"]],"bodyBase64":"CAESA2FiYw=="},
		"response":{"status":200,"headers":[],"bodyBase64":"CAE="}}`)
	header := http.Header{"content-type": {"application/x-protobuf"}}

	ok := request(t, http.MethodPost, "https://api.example.com/sync", "\x08\x01\x12\x03abc", header)
	if diffs := exchange.Diff(ok); len(diffs) != 0 {
		t.Fatalf("expected no differences, got %q", diffs)
	}
	bad := request(t, http.MethodPost, "https://api.example.com/sync", "\x08\x01\x12\x03abd", header)
	if diffs := exchange.Diff(bad); len(diffs) != 1 || !strings.Contains(diffs[0], "first difference at byte 6") {
		t.Fatalf("unexpected differences: %q", diffs)
	}
}

func TestDiffQueryOrder(t *testing.T) {
	ordered := strings.Replace(fixture, `"source": "unit test",`, `"source": "unit test", "orderedQuery": true,`, 1)
	exchange := load(t, ordered)
	diffs := exchange.Diff(matching(t)) // sends ts before key
	if len(diffs) != 1 || !strings.Contains(diffs[0], "query order: got [ts key], captured [key ts]") {
		t.Fatalf("unexpected differences: %q", diffs)
	}
}

func TestSettingsKeysAreNotHeaders(t *testing.T) {
	exchange := load(t, fixture)
	req := matching(t)
	req.Header["Header-Order:"] = []string{"user-agent", "content-type"}
	req.Header["PHeader-Order:"] = []string{":method", ":path"}
	if diffs := exchange.Diff(req); len(diffs) != 0 {
		t.Fatalf("keys that are not header names should be ignored, got %q", diffs)
	}
}

type extraComparer struct{}

func (extraComparer) Compare(e *Exchange, got *http.Request) []string {
	return append(StandardComparer{}.Compare(e, got), "extra finding")
}

func TestLoadWithUsesTheComparer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exchange.json")
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	exchange := LoadWith(t, path, extraComparer{})
	diffs := exchange.Diff(matching(t))
	if len(diffs) != 1 || diffs[0] != "extra finding" {
		t.Fatalf("unexpected differences: %q", diffs)
	}
}

func TestClientReplaysTheResponse(t *testing.T) {
	exchange := load(t, fixture)
	resp, err := Client(t, exchange).Do(matching(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatal("content-encoding should be dropped, the stored body is already decoded")
	}
}

func TestReplayDoesNotCompare(t *testing.T) {
	exchange := load(t, fixture)
	rec := &recorder{}
	other := request(t, http.MethodGet, "https://other.example.com/", "", http.Header{})
	resp, err := Replay(rec, exchange).Do(other)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(rec.errors) != 0 {
		t.Fatalf("Replay should not compare requests, got %v", rec.errors)
	}

	strict := &recorder{}
	resp, err = Client(strict, exchange).Do(request(t, http.MethodGet, "https://other.example.com/", "", http.Header{}))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(strict.errors) == 0 {
		t.Fatal("Client should report the differences")
	}
}

func TestHTTPResponse(t *testing.T) {
	exchange := load(t, fixture)
	resp := exchange.HTTPResponse(t, nil)
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, body)
	}
}

// recorder stands in for *testing.T to observe failures the helpers report.
type recorder struct {
	testing.TB
	errors   []string
	cleanups []func()
}

func (r *recorder) Helper()                           {}
func (r *recorder) Error(args ...any)                 { r.errors = append(r.errors, "error") }
func (r *recorder) Errorf(format string, args ...any) { r.errors = append(r.errors, format) }
func (r *recorder) Cleanup(f func())                  { r.cleanups = append(r.cleanups, f) }

func TestClientReportsUnexpectedAndMissingRequests(t *testing.T) {
	exchange := load(t, fixture)

	t.Run("a request beyond the capture", func(t *testing.T) {
		rec := &recorder{}
		client := Client(rec, exchange)
		first, err := client.Do(matching(t))
		if err != nil {
			t.Fatal(err)
		}
		_ = first.Body.Close()
		second, err := client.Do(matching(t))
		if err == nil {
			_ = second.Body.Close()
		}
		if err == nil || len(rec.errors) != 1 {
			t.Fatalf("a second request should fail, err=%v errors=%v", err, rec.errors)
		}
	})

	t.Run("an exchange that was never requested", func(t *testing.T) {
		rec := &recorder{}
		Client(rec, exchange)
		for _, cleanup := range rec.cleanups {
			cleanup()
		}
		if len(rec.errors) != 1 {
			t.Fatalf("expected one failure, got %v", rec.errors)
		}
	})
}
