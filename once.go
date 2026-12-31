package domainavailability

import (
	"crypto/tls"
	"errors"
	"net/http"
	"reflect"
)

// onceClient returns a copy of client that sends one API request once. client.Transport must be nil.
//
// An answer costs credits, and net/http sends a request again by itself: without end while an HTTP/2 server
// turns it away (GOAWAY) and closes each new connection too, again each time a kept connection breaks, and wherever a
// redirect points. So this one speaks HTTP/1.1 only, on a new connection, and fails on a redirect.
func onceClient(client *http.Client) *http.Client {
	once := *client
	if once.CheckRedirect == nil {
		once.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("the API answered with a redirect, which is not followed")
		}
	}

	// A program can put its own http.RoundTripper here, to trace its requests or to answer them in a test. That one
	// stays as it is, and so does a transport that opens its own TLS connections: those may have agreed on HTTP/2,
	// and HTTP/1.1 would fail on them.
	transport, ok := http.DefaultTransport.(*http.Transport)
	if ok && transport.DialTLSContext == nil && transport.DialTLS == nil {
		transport = transport.Clone()
		transport.DisableKeepAlives = true
		// These three together turn HTTP/2 off. Protocols, new in Go 1.24, would win over TLSNextProto.
		if protocols := reflect.ValueOf(transport).Elem().FieldByName("Protocols"); protocols.IsValid() {
			protocols.Set(reflect.Zero(protocols.Type()))
		}
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
		once.Transport = transport
	}
	return &once
}
