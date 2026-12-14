// Command har2fixture turns one entry of a HAR capture into a capture file for the
// gokhttp_traffictest package.
//
// List the entries of a capture, optionally only those whose URL contains -match:
//
//	go run github.com/BRUHItsABunny/gOkHttp/traffictest/har2fixture@latest -har capture.har -match data/foo
//
// Write entry 12 as api/testdata/traffic/Foo.json:
//
//	go run github.com/BRUHItsABunny/gOkHttp/traffictest/har2fixture@latest -har capture.har -entry 12 -name Foo
//
// The fixture holds the capture as it is. Replace credentials with fake values before
// committing it.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

type harFile struct {
	Log struct {
		Entries []harEntry `json:"entries"`
	} `json:"log"`
}

type harEntry struct {
	StartedDateTime string `json:"startedDateTime"`
	Request         struct {
		Method   string      `json:"method"`
		URL      string      `json:"url"`
		Headers  []harHeader `json:"headers"`
		PostData *struct {
			Text     string `json:"text"`
			Encoding string `json:"encoding"`
		} `json:"postData"`
	} `json:"request"`
	Response struct {
		Status  int         `json:"status"`
		Headers []harHeader `json:"headers"`
		Content struct {
			Text     string `json:"text"`
			Encoding string `json:"encoding"`
		} `json:"content"`
	} `json:"response"`
}

type harHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// The types below mirror gokhttp_traffictest.Exchange, with one message type for both
// directions so that the output keeps a fixed field order.
type exchange struct {
	Name     string   `json:"name"`
	Source   string   `json:"source"`
	Notes    string   `json:"notes,omitempty"`
	Volatile []string `json:"volatile,omitempty"`
	Request  message  `json:"request"`
	Response message  `json:"response"`
}

type message struct {
	Method     string      `json:"method,omitempty"`
	URL        string      `json:"url,omitempty"`
	Status     int         `json:"status,omitempty"`
	Headers    [][2]string `json:"headers"`
	Body       string      `json:"body,omitempty"`
	BodyBase64 string      `json:"bodyBase64,omitempty"`
}

func main() {
	harPath := flag.String("har", "", "path of the HAR file")
	match := flag.String("match", "", "only list entries whose URL contains this text")
	entry := flag.Int("entry", -1, "index of the entry to write, as shown in the list")
	name := flag.String("name", "", "name of the client method, also the file name")
	out := flag.String("out", "api/testdata/traffic", "directory to write the fixture to")
	flag.Parse()

	if err := run(*harPath, *match, *entry, *name, *out); err != nil {
		fmt.Fprintln(os.Stderr, "har2fixture:", err)
		os.Exit(1)
	}
}

func run(harPath, match string, entry int, name, out string) error {
	if harPath == "" {
		return fmt.Errorf("-har is required")
	}
	data, err := os.ReadFile(harPath)
	if err != nil {
		return err
	}
	// Some tools write a UTF-8 byte order mark, which encoding/json refuses.
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	har := new(harFile)
	if err = json.Unmarshal(data, har); err != nil {
		return fmt.Errorf("%s is not a HAR file: %w", harPath, err)
	}

	if entry < 0 {
		for index, item := range har.Log.Entries {
			if strings.Contains(item.Request.URL, match) {
				fmt.Printf("%4d  %-6s %3d  %s\n", index, item.Request.Method, item.Response.Status, item.Request.URL)
			}
		}
		return nil
	}

	if entry >= len(har.Log.Entries) {
		return fmt.Errorf("the capture has %d entries, there is no entry %d", len(har.Log.Entries), entry)
	}
	if name == "" {
		return fmt.Errorf("-name is required with -entry")
	}
	item := har.Log.Entries[entry]

	result := exchange{
		Name:   name,
		Source: fmt.Sprintf("%s, entry %d, %s", filepath.Base(harPath), entry, item.StartedDateTime),
		Request: message{
			Method:  item.Request.Method,
			URL:     item.Request.URL,
			Headers: headers(item.Request.Headers),
		},
		Response: message{
			Status:  item.Response.Status,
			Headers: headers(item.Response.Headers),
		},
	}
	if item.Request.PostData != nil {
		result.Request.Body, result.Request.BodyBase64 = body(item.Request.PostData.Text, item.Request.PostData.Encoding)
	}
	result.Response.Body, result.Response.BodyBase64 = body(item.Response.Content.Text, item.Response.Content.Encoding)

	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false) // keep "&" in URLs readable
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(result); err != nil {
		return err
	}
	if err = os.MkdirAll(out, 0o750); err != nil {
		return err
	}
	target := filepath.Join(out, name+".json")
	if _, err = os.Stat(target); err == nil {
		return fmt.Errorf("%s exists already, delete it first", target)
	}
	if err = os.WriteFile(target, encoded.Bytes(), 0o600); err != nil {
		return err
	}
	fmt.Println("wrote", target)
	fmt.Println("replace credentials with fake values before committing it")
	return nil
}

func headers(in []harHeader) [][2]string {
	result := make([][2]string, 0, len(in))
	for _, header := range in {
		result = append(result, [2]string{header.Name, header.Value})
	}
	return result
}

// body returns a HAR body as text when it is text, and as base64 when it is binary.
func body(text, encoding string) (plain, encoded string) {
	if strings.EqualFold(encoding, "base64") {
		raw, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return "", text
		}
		if isText(raw) {
			return string(raw), ""
		}
		return "", text
	}
	return text, ""
}

// isText reports whether a body can be stored as readable text. Protobuf is often valid
// UTF-8 by accident, so control characters count as binary too.
func isText(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for _, b := range raw {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return false
		}
	}
	return true
}
