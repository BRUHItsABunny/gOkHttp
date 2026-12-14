# Golang HTTP Client

[![Go Report Card](https://goreportcard.com/badge/BRUHItsABunny/gOkHttp)](https://goreportcard.com/report/BRUHItsABunny/gOkHttp)
[![License](http://img.shields.io/badge/license-mit-blue.svg?style=flat-square)](https://raw.githubusercontent.com/BRUHItsABunny/gOkHttp/master/LICENSE)

## Introduction

gOkHttp is HTTP Client written in Golang inspired by Java's (now Kotlin's) [OkHTTP](https://github.com/square/okhttp) and also slightly inspired by Python's [Requests](https://github.com/kennethreitz/requests). 

This library has been written with handling cookies (in-memory, on-disk, encrypted on-disk), headers, parameters, post fields, post multipart bodies, post files and SSL pinning in mind.

* Inspired by okhttp
    * SSL Pinning implementation and ease of using it
* Inspired by requests
    * Response processing (eg: `responses.ResponseText(httpResp)` to return response body as a string)
    * Making requests with headers and parameters as maps (there where in Python it's dicts)

#### Features
This library has the following features in its ecosystem:
* Easy client construction
* Easy request construction
* Easy response parsing
* HTML parsing (and soon other advanced formats) with [goquery](https://github.com/PuerkitoBio/goquery) found [here](https://github.com/BRUHItsABunny/gOkHttp-advanced-responses)
* Cookie handling (in-memory, on-disk, encrypted on-disk) found [here](https://github.com/BRUHItsABunny/gOkHttp-cookiejar)
* SSL Pinning found [here](https://github.com/BRUHItsABunny/gOkHttp-sslpinning)
* HTTP3 client support (theoretical) found [here](https://github.com/BRUHItsABunny/gOkHttp-http3)
* Easy to use downloader implementations (multi-threaded, HLS stream downloader) found [here](https://github.com/BRUHItsABunny/gOkHttp-download)
* JA3 fingerprint spoofing found [here](https://github.com/BRUHItsABunny/gOkHttp-ja3spoof)
* Traffic capture as a Wireshark ready pcapng, TLS keys included

#### Why are some features split into another repository?
In order to keep the main library lightweight I needed these dependencies to be optional, if you need them you can import them as-needed.
This will result in smaller binary sizes and fewer dependencies to scan for licensing issues.

##### Warning

This library is a lot more stable than it was back when I first wrote it, though it's far from perfect so do not use it for mission critical stuff

## Installation

The package can be installed using "go get".

```bash
go get -u github.com/BRUHItsABunny/gOkHttp
```

## Usage

There is a file filled with examples [here](https://github.com/BRUHItsABunny/gOkHttp/blob/master/lib_test.go), and you can find the Go docs [here](https://pkg.go.dev/github.com/BRUHItsABunny/gOkHttp)


### Capturing traffic as pcapng

`PCAPNGOption` takes over the dialing of the transport and mirrors every byte that crosses the
socket into a pcapng stream, TLS key material included as Decryption Secrets Blocks. That means a
single file you can open in Wireshark and read decrypted, no `SSLKEYLOGFILE` to pass around.

```go
capture, err := os.Create("capture.pcapng")
// handle err

opt, err := gokhttp_client.NewPCAPNGOption(capture)
// handle err
defer opt.Close()

client, err := gokhttp_client.NewHTTPClient(opt)
// handle err

resp, err := client.Get("https://example.com/")
```

Use `NewPCAPNGOptionToFile("capture.pcapng")` if you just want a file, it closes the file for you.
The capture is written as a stream and never seeks, so any `io.Writer` works: a pipe, a socket, an
S3 upload, a `gzip.Writer`, whatever you point it at.

A few things worth knowing:

* Apply the option after anything that replaces the transport, it hooks whatever transport the
  client has at the time it runs.
* Packets are held back until the TLS secrets of their connection are in the file, because
  Wireshark ignores secrets that show up after the ServerHello it needs them for. The delay lasts
  until the handshake finishes, non-TLS connections are never held back.
* Call `Close` once your traffic is done, anything captured after that is dropped. As a safety net
  the capture also closes itself when the client that owns it gets garbage collected, which is
  best effort: finalizers do not run at process exit, and a transport still holding idle
  connections keeps itself alive. Set `DisableAutoClose` if you do not want that.
* Clients that are not an `*http.Client` (an `*oohttp.Client` for example) go through
  `opt.HookTransport(client)` instead of the option list.
* The frames are synthesized around the byte stream (fake ethernet, real IPs and ports, sequence
  numbers that reassemble), so this is a capture of your client its traffic, not of the wire.

The test client helpers pick it up from the environment as well, `USE_PCAPNG=true` with an optional
`PCAPNG_FILE=capture.pcapng`.

### Testing against captured traffic

The `traffictest` package (`gokhttp_traffictest`) checks that the requests your code builds match traffic captured from the real client, without any network.

A capture is one JSON file per exchange, holding the request and its response. Make one from a HAR export:

```sh
go run github.com/BRUHItsABunny/gOkHttp/traffictest/har2fixture@latest -har session.har -match data/foo       # list entries
go run github.com/BRUHItsABunny/gOkHttp/traffictest/har2fixture@latest -har session.har -entry 14 -name Foo   # write api/testdata/traffic/Foo.json
```

Replace credentials in the file with fake values before committing it.

```go
func TestFooTraffic(t *testing.T) {
	exchange := gokhttp_traffictest.Load(t, "testdata/traffic/Foo.json")

	req, err := FooRequest(context.Background(), "test-key", "123")
	if err != nil {
		t.Fatal(err)
	}
	exchange.CompareRequest(t, req) // fails once per difference, and names it

	result, err := FooResult(exchange.HTTPResponse(t, req)) // the captured response
	// ...
}
```

- Method, host, path, query, headers and body are compared. JSON and form bodies are compared by content, other bodies byte for byte.
- Values that differ on every call are listed in the capture as `"volatile": ["header:x-request-id", "query:ts", "json:device.time"]`. They must be present, but their value is not compared.
- `gokhttp_traffictest.Replay(t, exchanges...)` returns an `*http.Client` that answers each request with the next captured response, for testing code that sits on top of the requests.
- How requests are compared is decided by a `Comparer`. `StandardComparer` is the default. gOkHttp-ja3spoof ships one that also checks header order and HTTP/2 pseudo-header order.

### NOTE for HLS streams
If the .ts file is broken, run it through FFmpeg in order to fix it real quick: `ffmpeg -i file.ts -c copy file_fixed.ts`

## Contributions

Feel free to fork this repository and open up pull requests.

## Todo

