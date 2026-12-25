package rest

import (
	"context"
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

	for name, tc := range map[string]struct {
		address string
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
		"unknown host":        {address: "http://host.invalid/", err: "the address was not found", unsent: true},
		"bad certificate":     {address: untrusted.URL, err: "the certificate is not valid", unsent: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, tc.address+"?token="+secret, strings.NewReader("body"))
			if err != nil {
				t.Fatal(err)
			}
			answer, err := Do(NewClient(), req)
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
