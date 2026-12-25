package rest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func TestDo(t *testing.T) {
	const secret = "s3cret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // only then does the server notice that the client has gone
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("X-Seen", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusTeapot)
			_, _ = io.WriteString(w, "short and stout")
		case "/moved":
			http.Redirect(w, r, "/ok?token="+secret, http.StatusTemporaryRedirect)
		case "/moved-nowhere":
			w.Header().Set("Location", "http://[::1/?token="+secret)
			w.WriteHeader(http.StatusFound)
		case "/long":
			_, _ = io.Copy(w, io.LimitReader(endless{}, maxAnswer+1))
		case "/just-fits":
			_, _ = io.Copy(w, io.LimitReader(endless{}, maxAnswer))
		case "/cut":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "half")
		case "/reset":
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case "/slow":
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	untrusted := httptest.NewUnstartedServer(http.NotFoundHandler())
	untrusted.Config.ErrorLog = nil
	untrusted.StartTLS()
	defer untrusted.Close()

	unknown := &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "host.invalid", IsNotFound: true}}
	for name, tc := range map[string]struct {
		address string
		dial    error // instead of a connection; the resolver of this machine is not asked
		status  int
		body    int
		err     string
		unsent  bool
	}{
		"answered":            {address: server.URL + "/ok", status: 418, body: 15},
		"redirect":            {address: server.URL + "/moved", status: 307},
		"redirect to nowhere": {address: server.URL + "/moved-nowhere", err: "the connection broke"},
		"longest answer":      {address: server.URL + "/just-fits", status: 200, body: maxAnswer},
		"answer too long":     {address: server.URL + "/long", status: 200, err: "the answer is too long"},
		"cut answer":          {address: server.URL + "/cut", status: 200, err: "the connection broke"},
		"reset":               {address: server.URL + "/reset", err: "the connection broke"},
		"too slow":            {address: server.URL + "/slow", err: "no answer in time"},
		"nobody listens":      {address: "http://" + closed.Addr().String() + "/", err: "no connection", unsent: true},
		"unknown host":        {address: "http://host.invalid/", dial: unknown, err: "the address was not found", unsent: true},
		"bad certificate":     {address: untrusted.URL, err: "the certificate is not valid", unsent: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, tc.address+"?token="+secret, strings.NewReader("body"))
			if err != nil {
				t.Fatal(err)
			}
			client := NewClient()
			if tc.dial != nil {
				client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, tc.dial }
			}
			answer, err := Do(client, req)
			if tc.err == "" {
				if err != nil || answer.Status != tc.status || (tc.body > 0 && len(answer.Body) != tc.body) || answer.Took <= 0 {
					t.Fatalf("status %d, %d bytes, %v", answer.Status, len(answer.Body), err)
				}
				return
			}
			var none *NoAnswer
			if err == nil || !errors.As(err, &none) || err.Error() != tc.err || domain.IsNothingPublic(err) != tc.unsent || answer.Status != tc.status || answer.Body != nil {
				t.Fatalf("status %d, %d bytes, %v (unsent %t), want %q", answer.Status, len(answer.Body), err, domain.IsNothingPublic(err), tc.err)
			}
		})
	}
	t.Run("cut", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/slow", nil)
		if _, err := Do(NewClient(), req); err == nil || err.Error() != "the call was cut" {
			t.Fatal(err)
		}
	})
}

// A platform that stops reading one file, or a connection that has died without a word, holds up no other call.
func TestCallsDoNotShareAConnection(t *testing.T) {
	stuck, over := make(chan struct{}), make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stuck" {
			_, _ = io.ReadFull(r.Body, make([]byte, 10))
			close(stuck)
			<-over // over HTTP/1.1 it would not notice that the client has gone
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, r.Proto)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer close(over)
	client := NewClient()
	transport := client.Transport.(*http.Transport)
	if transport.TLSClientConfig == nil { // otherwise what it offers to the server counts
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, _ := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/stuck", io.LimitReader(endless{}, 64<<20))
	ended := make(chan error, 1)
	go func() {
		_, err := Do(client, first)
		ended <- err
	}()
	select {
	case <-stuck:
	case err := <-ended:
		t.Fatalf("set-up: %v", err)
	}
	time.Sleep(50 * time.Millisecond) // whatever the server is willing to buffer is full
	soon, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	second, _ := http.NewRequestWithContext(soon, http.MethodPost, server.URL+"/", strings.NewReader("body"))
	if answer, err := Do(client, second); err != nil || string(answer.Body) != "HTTP/1.1" {
		t.Errorf("%q, %v", answer.Body, err)
	}
	cancel()
	if err := <-ended; err == nil || err.Error() != "the call was cut" {
		t.Errorf("the first call: %v", err)
	}
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

func TestSafeAddress(t *testing.T) {
	for address, want := range map[string]bool{
		"https://www.googleapis.com/upload": true, "http://127.0.0.1:8080": true, "http://localhost": true, "http://[::1]:80/x": true,
		"http://www.googleapis.com": false, "http://127.0.0.1.example.com": false, "ftp://localhost": false, "https://": false, "": false,
		"//localhost": false, "https://user:pass@www.googleapis.com": false, "http://10.0.0.1": false, "http://localhost.example.com": false,
	} {
		if got := SafeAddress(address); got != want {
			t.Errorf("%s: %t", address, got)
		}
	}
}
