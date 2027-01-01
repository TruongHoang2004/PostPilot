// Package rest holds what the HTTP clients of the platform adapters have in common. Its errors have fixed texts: what
// net/http says can quote an address, and an address can be a secret.
package rest

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// maxAnswer bounds what is read of an answer.
const maxAnswer = 8 << 20

// NewClient returns a client that follows no redirect, because the request would take its token along. It has no time
// limit: every request needs a context that has one. It speaks HTTP/1.1, so that no two calls share a connection: over
// HTTP/2 a file the platform stops reading would hold up every other call, and a connection that has died silently would
// take each new one.
func NewClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 8
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	transport.TLSClientConfig = nil // the copy would go on offering HTTP/2 to the server
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Answer is what a platform has answered.
type Answer struct {
	Status int
	Header http.Header
	Body   []byte
	Took   time.Duration
}

// NoAnswer means that the platform did not answer, or that its answer could not be read to the end.
type NoAnswer struct{ text string }

func (e *NoAnswer) Error() string { return e.text }

// Do sends the request. Every error is or wraps a *NoAnswer; domain.IsNothingPublic says that the request was not even
// sent. Answer.Took is always set.
func Do(client *http.Client, req *http.Request) (Answer, error) {
	started := time.Now()
	answer := Answer{}
	resp, err := client.Do(req)
	if err != nil {
		answer.Took = time.Since(started)
		return answer, noAnswer(req.Context(), err)
	}
	defer resp.Body.Close()
	answer.Status, answer.Header = resp.StatusCode, resp.Header
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	answer.Took = time.Since(started)
	switch {
	case err != nil:
		return answer, noAnswer(req.Context(), err)
	case len(body) > maxAnswer:
		return answer, &NoAnswer{"the answer is too long"}
	}
	answer.Body = body
	return answer, nil
}

func noAnswer(ctx context.Context, err error) error {
	var (
		dial    *net.OpError
		lookup  *net.DNSError
		timeout interface{ Timeout() bool }
		cert    *tls.CertificateVerificationError
	)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return &NoAnswer{"the call was cut"}
	case errors.As(err, &lookup):
		return domain.NothingPublic(&NoAnswer{"the address was not found"})
	case errors.As(err, &cert):
		return domain.NothingPublic(&NoAnswer{"the certificate is not valid"})
	case errors.As(err, &dial) && dial.Op == "dial":
		return domain.NothingPublic(&NoAnswer{"no connection"})
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return &NoAnswer{"no answer in time"}
	}
	return &NoAnswer{"the connection broke"}
}

// SafeAddress reports whether tokens may be sent to the address: https, or plain http to this machine for tests.
func SafeAddress(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
	}
	return false
}
