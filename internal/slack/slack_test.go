package slack

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestClassification(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		sent     bool
		want     string
		definite bool
	}{
		{"dns", &net.DNSError{Err: "test", Name: "secret.invalid", IsNotFound: true}, false, "URLError", true},
		{"refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, false, "URLError", true},
		{"wrapped-refused", &url.Error{Op: "Post", URL: "http://secret.invalid/hook", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}, false, "URLError", true},
		{"wrapped-dns", &url.Error{Op: "Post", URL: "http://secret.invalid/hook", Err: &net.DNSError{Err: "test", Name: "secret.invalid"}}, false, "URLError", true},
		{"connect-timeout", context.DeadlineExceeded, false, "URLError", false},
		{"tls-handshake", &url.Error{Op: "Post", URL: "https://secret.invalid/hook", Err: tls.RecordHeaderError{Msg: "invalid TLS response"}}, false, "URLError", false},
		{"send", &net.OpError{Op: "write", Err: syscall.EPIPE}, false, "URLError", false},
		{"send-reset", &net.OpError{Op: "write", Err: syscall.ECONNRESET}, false, "URLError", false},
		{"response-timeout", context.DeadlineExceeded, true, "TimeoutError", false},
		{"dropped", io.EOF, true, "RemoteDisconnected", false},
		{"reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true, "RemoteDisconnected", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := transportFailure(tc.err, tc.sent)
			if got.Name != tc.want || got.Definite != tc.definite || got.Error() != tc.want {
				t.Fatal(got)
			}
		})
	}
}
func TestDNSFailureThroughPost(t *testing.T) {
	// Deterministic DNS failure; never consult a real resolver or destination.
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "secret.invalid", IsNotFound: true}
	}}
	defer transport.CloseIdleConnections()
	err := post(&http.Client{Transport: transport, Timeout: time.Second}, "http://secret.invalid/private-token", "message")
	if err == nil || !err.Definite || err.Name != "URLError" || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

func TestConnectTimeoutThroughPost(t *testing.T) {
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
	}}
	defer transport.CloseIdleConnections()
	err := post(&http.Client{Transport: transport, Timeout: time.Second}, "http://secret.invalid/private-token", "message")
	if err == nil || err.Definite || err.Name != "URLError" || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (brokenBody) Close() error             { return nil }
func TestHTTPAndBodyClassification(t *testing.T) {
	for _, code := range []int{200, 204, 299, 400, 404, 429, 500, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || !r.Close {
					t.Error("request wire shape")
				}
				body, _ := io.ReadAll(r.Body)
				if string(body) != `{"text":"message"}` {
					t.Error(string(body))
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("arbitrary body")), Header: make(http.Header)}, nil
			})}
			err := post(client, "http://secret.invalid/hook", "message")
			if code < 300 {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || err.Name != "HTTPError" || !err.Definite {
				t.Fatal(err)
			}
		})
	}
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: brokenBody{}, Header: make(http.Header)}, nil
	})}
	if err := post(client, "http://secret.invalid/hook", "message"); err == nil || err.Definite || err.Name != "IncompleteRead" {
		t.Fatal(err)
	}
	if err := post(client, "://invalid", "message"); err == nil || !err.Definite || err.Name != "URLError" {
		t.Fatal(err)
	}
}
