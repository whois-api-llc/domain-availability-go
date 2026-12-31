package domainavailability

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The API key is a part of the address, and net/http puts the address into its errors. A program that logs them must
// not log the key.
func TestErrorsHideTheAPIKey(t *testing.T) {
	const key = "at_secret+key/1" // the address has it escaped

	tests := []struct {
		name    string
		handler http.HandlerFunc
		client  *http.Client
		address string // what is left of it in the error, "" for the server's
	}{
		{"no answer", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, nil, ""},
		{"no answer, own transport", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}, ""},
		{"own transport with a broken error", nil, &http.Client{Transport: brokenTransport{}}, ""},
		{"too late", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, nil, ""},
		{"redirect with the key", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/new?"+r.URL.RawQuery)
			w.WriteHeader(http.StatusFound)
		}, nil, "/new"},
		{"redirect with the key after a #", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/new#"+r.URL.RawQuery)
			w.WriteHeader(http.StatusFound)
		}, nil, "/new"},
		{"redirect to an unreadable address", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/%zz?"+r.URL.RawQuery)
			w.WriteHeader(http.StatusFound)
		}, nil, ""},
		{"redirect to a login page", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/new?from="+url.QueryEscape(r.URL.String()))
			w.WriteHeader(http.StatusFound)
		}, nil, "/new"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.RawQuery, url.QueryEscape(key)) {
					t.Errorf("the request had no key: %q", r.URL.RawQuery)
				}
				tt.handler(w, r)
			}))
			defer server.Close()
			serverURL, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			limit := time.Minute
			if tt.name == "too late" {
				limit = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()

			err = paidCall(ctx, NewClient(key, ClientParams{HTTPClient: tt.client, DomainAvailabilityBaseURL: serverURL}))
			if err == nil {
				t.Fatal("the call worked, want an error")
			}
			var urlErr *url.Error
			want := tt.address
			if want == "" {
				want = server.URL
			}
			if !errors.As(err, &urlErr) || urlErr.URL != want {
				t.Errorf("error = %v, want one of net/http with the address %s", err, want)
			}
			if tt.name == "too late" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("error = %v, want context.DeadlineExceeded in it", err)
			}
			// Some programs log each of the errors inside, too.
			for e := err; e != nil; e = errors.Unwrap(e) {
				if strings.Contains(fmt.Sprint(e), "secret") {
					t.Errorf("the API key is in the error: %v", e)
				}
			}
		})
	}
}

// brokenTransport returns an error that panics when it is asked for its text, a nil pointer, as a faulty program may.
type brokenTransport struct{}

func (brokenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, (*brokenError)(nil)
}

type brokenError struct{ text string }

func (e *brokenError) Error() string { return e.text }
