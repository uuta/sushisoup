// Package slack sends one bounded webhook request and exposes only safe error names.
package slack

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"syscall"
	"time"
)

type Func func(url, text string) *DeliveryError

func (f Func) Post(url, text string) *DeliveryError { return f(url, text) }

type DeliveryError struct {
	Name     string
	Definite bool
}

func (e *DeliveryError) Error() string { return e.Name }

func transportFailure(err error, sent bool) *DeliveryError {
	if !sent {
		// Python retries only refused connections and DNS failures. Other
		// connect/send errors retain ambiguity even before WroteRequest succeeds.
		var dns *net.DNSError
		return &DeliveryError{"URLError", errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &dns)}
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return &DeliveryError{"TimeoutError", false}
	}
	return &DeliveryError{"RemoteDisconnected", false}
}

func Post(url, text string) *DeliveryError {
	transport := &http.Transport{DisableKeepAlives: true, DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, TLSHandshakeTimeout: 10 * time.Second}
	defer transport.CloseIdleConnections()
	return post(&http.Client{Timeout: 10 * time.Second, Transport: transport}, url, text)
}

func post(client *http.Client, url, text string) *DeliveryError {
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return &DeliveryError{"URLError", true}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Close = true
	var sent atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) { sent.Store(info.Err == nil) }}))
	response, err := client.Do(req)
	if err != nil {
		return transportFailure(err, sent.Load())
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &DeliveryError{"HTTPError", true}
	}
	if _, err = io.Copy(io.Discard, response.Body); err != nil {
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return &DeliveryError{"TimeoutError", false}
		}
		return &DeliveryError{"IncompleteRead", false}
	}
	return nil
}
