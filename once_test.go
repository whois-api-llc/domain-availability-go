package domainavailability

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// paidCall makes one API call, and paidAnswer is an answer that it accepts.
func paidCall(ctx context.Context, client *Client) error {
	_, _, err := client.Get(ctx, "example.com")
	return err
}

const paidAnswer = `{}`

// An answer costs credits, so a call has to be one request whatever the host does with it. net/http sends a request
// again by itself: without end while an HTTP/2 server turns it away (GOAWAY) and closes each new connection too, again
// each time a kept connection breaks, and wherever a redirect points.
func TestCallIsSentOnce(t *testing.T) {
	const (
		data      = 0x0 // HTTP/2 frame types
		headers   = 0x1
		rstStream = 0x3
		settings  = 0x4
		goAway    = 0x7
	)
	hangUp := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	// The body is an answer that works, for a call that doesn't look at the status.
	redirect := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = io.WriteString(w, paidAnswer)
	}

	tests := []struct {
		name string
		// http2 breaks off a request over HTTP/2; the host then closes the connection. Nil for a host without HTTP/2.
		http2 func(conn io.Writer, stream uint32)
		http1 http.HandlerFunc
		// The caller's client, nil for a caller who brings none.
		client *http.Client
	}{
		{"HTTP2 GOAWAY", func(conn io.Writer, stream uint32) {
			writeFrame(conn, goAway, 0, 0, append(uint32Bytes(stream-1), uint32Bytes(0)...))
		}, hangUp, nil},
		{"HTTP2 GOAWAY, own timeout", func(conn io.Writer, stream uint32) {
			writeFrame(conn, goAway, 0, 0, append(uint32Bytes(stream-1), uint32Bytes(0)...))
		}, hangUp, &http.Client{Timeout: time.Minute}},
		{"HTTP2 stream refused", func(conn io.Writer, stream uint32) {
			writeFrame(conn, rstStream, 0, stream, uint32Bytes(0x7))
		}, hangUp, nil},
		{"HTTP2 no answer", func(io.Writer, uint32) {}, hangUp, nil},
		{"HTTP1 no answer", nil, hangUp, nil},
		{"HTTP1 redirect", nil, redirect, nil},
	}

	for _, tt := range tests {
		tt := tt
		for answered, connection := range []string{"new connection", "used connection"} {
			answered := int64(answered)
			t.Run(tt.name+"/"+connection, func(t *testing.T) {
				var requests int64
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if atomic.AddInt64(&requests, 1) > answered {
						tt.http1(w, r)
						return
					}
					_, _ = io.WriteString(w, paidAnswer)
				}))
				if tt.http2 != nil {
					server.EnableHTTP2 = true
					server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
						"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
							_, _ = io.CopyN(io.Discard, conn, 24) // the client's preface
							writeFrame(conn, settings, 0, 0, nil)
							for {
								kind, stream, err := readFrame(conn)
								if err != nil {
									return
								}
								if kind != headers {
									continue
								}
								if atomic.AddInt64(&requests, 1) > answered {
									tt.http2(conn, stream)
									return
								}
								writeFrame(conn, headers, 0x4, stream, []byte{0x88})    // the end of the headers; ":status: 200"
								writeFrame(conn, data, 0x1, stream, []byte(paidAnswer)) // the end of the answer
							}
						},
					}
				}
				server.StartTLS()
				defer server.Close()
				defer server.CloseClientConnections()

				// The client under test is the one that a caller gets who brings no transport.
				transport := server.Client().Transport.(*http.Transport).Clone()
				old := http.DefaultTransport
				http.DefaultTransport = transport
				defer func() { http.DefaultTransport = old }()

				serverURL, err := url.Parse(server.URL)
				if err != nil {
					t.Fatal(err)
				}
				client := NewClient(apiKey, ClientParams{HTTPClient: tt.client, DomainAvailabilityBaseURL: serverURL})
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				for i := int64(0); i < answered; i++ {
					if err := paidCall(ctx, client); err != nil {
						t.Fatalf("the call before the failure: %v", err)
					}
				}
				err = paidCall(ctx, client)
				if got := atomic.LoadInt64(&requests) - answered; got != 1 {
					t.Errorf("one call sent %d requests, want 1", got)
				}
				if err == nil {
					t.Error("the call that the host broke off counts as one that worked")
				}
			})
		}
	}
}

// A caller's program may have set up http.DefaultClient and http.DefaultTransport, which its other requests use too.
func TestOnceClientKeepsTheProgramsSettings(t *testing.T) {
	oldClient, oldTransport := *http.DefaultClient, http.DefaultTransport
	defer func() { *http.DefaultClient, http.DefaultTransport = oldClient, oldTransport }()

	shared := oldTransport.(*http.Transport).Clone()
	shared.ResponseHeaderTimeout = time.Minute
	http.DefaultTransport = shared
	http.DefaultClient.Timeout = time.Hour
	client := onceClient(http.DefaultClient)
	if client.Timeout != time.Hour {
		t.Errorf("Timeout = %v, want the program's", client.Timeout)
	}
	own := client.Transport.(*http.Transport)
	if own == shared || shared.DisableKeepAlives || http.DefaultClient.CheckRedirect != nil {
		t.Error("the program's own client or transport was changed")
	}
	if own.ResponseHeaderTimeout != time.Minute {
		t.Error("the program's transport settings were dropped")
	}
	// Each request has a copy of its own, so a connection that it kept would stay open and serve nobody.
	if !own.DisableKeepAlives {
		t.Error("the connection is kept after the answer")
	}

	policy := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	callers := &http.Client{Timeout: time.Second, CheckRedirect: policy}
	client = onceClient(callers)
	if client.Timeout != time.Second || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Error("the caller's own timeout or redirect policy was dropped")
	}
	if callers.Transport != nil {
		t.Error("the caller's own client was changed")
	}

	// From Go 1.24 on, a program can choose the protocols there, HTTP/2 too.
	if protocols := reflect.ValueOf(shared).Elem().FieldByName("Protocols"); protocols.IsValid() {
		protocols.Set(reflect.New(protocols.Type().Elem()))
		if !reflect.ValueOf(onceClient(http.DefaultClient).Transport).Elem().FieldByName("Protocols").IsNil() {
			t.Error("the program's choice of protocols stayed")
		}
	}

	dial := (&net.Dialer{}).DialContext
	for _, transport := range []*http.Transport{
		{DialTLSContext: dial},
		{DialTLS: func(network, address string) (net.Conn, error) { return dial(context.Background(), network, address) }},
	} {
		http.DefaultTransport = transport
		if got := onceClient(http.DefaultClient).Transport; got != nil {
			t.Errorf("Transport = %v, want nil: a transport that opens its own TLS connections stays", got)
		}
	}

	http.DefaultTransport = answering{}
	if err := paidCall(context.Background(), NewBasicClient(apiKey)); err != nil {
		t.Errorf("the program's own http.DefaultTransport was not asked: %v", err)
	}

	// A client with a transport is used as it is, http.DefaultClient too. A copy would not have the handler.
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("the request went to the network")
	}}
	http.DefaultTransport = transport.Clone()
	transport.RegisterProtocol("https", answering{})
	http.DefaultClient.Transport = transport
	if err := paidCall(context.Background(), NewBasicClient(apiKey)); err != nil {
		t.Errorf("the client's own transport was changed: %v", err)
	}
}

// answering answers each request without a network, as a mock in a caller's tests does.
type answering struct{}

func (answering) RoundTrip(*http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	_, _ = io.WriteString(recorder, paidAnswer)
	return recorder.Result(), nil
}

func uint32Bytes(n uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, n)
	return b
}

// writeFrame writes an HTTP/2 frame: its length in 3 bytes, its type, its flags, its stream and the payload.
func writeFrame(w io.Writer, kind, flags byte, stream uint32, payload []byte) {
	frame := append(uint32Bytes(uint32(len(payload)))[1:], kind, flags)
	frame = append(frame, uint32Bytes(stream)...)
	_, _ = w.Write(append(frame, payload...))
}

func readFrame(r io.Reader) (kind byte, stream uint32, err error) {
	var head [9]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return 0, 0, err
	}
	length := int64(head[0])<<16 | int64(head[1])<<8 | int64(head[2])
	_, err = io.CopyN(io.Discard, r, length)
	return head[3], binary.BigEndian.Uint32(head[5:]) & 0x7fffffff, err
}
