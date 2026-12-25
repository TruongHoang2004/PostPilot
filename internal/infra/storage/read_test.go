package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// fakeBucket is a storage that checks signatures the way S3 does: from the request it receives, not from our code.
type fakeBucket struct {
	*httptest.Server
	objects map[string]string // by path, e.g. "/media/uploads/a.mp4"
	answer  http.HandlerFunc  // instead of the object, if set
	refused []string
}

func newFakeBucket(t *testing.T) (*fakeBucket, *S3Service) {
	t.Helper()
	b := &fakeBucket{objects: map[string]string{}}
	b.Server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.Close)
	return b, NewS3Service(b.URL, "https://cdn.example.com", "auto", "media", "test-access", "test-secret")
}

func (b *fakeBucket) serve(w http.ResponseWriter, r *http.Request) {
	if want, got := signatureOf(r, "test-secret"), r.URL.Query().Get("X-Amz-Signature"); want != got {
		b.refused = append(b.refused, r.Method+" "+r.URL.Path)
		http.Error(w, "<Code>SignatureDoesNotMatch</Code>", http.StatusForbidden)
		return
	}
	if b.answer != nil {
		b.answer(w, r)
		return
	}
	data, ok := b.objects[r.URL.Path]
	if !ok {
		http.Error(w, "<Code>NoSuchKey</Code>", http.StatusNotFound)
		return
	}
	sum := sha256.Sum256([]byte(data))
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:4])+`"`)
	http.ServeContent(w, r, "", written, strings.NewReader(data))
}

var written = time.Date(2026, 12, 25, 10, 12, 30, 0, time.UTC)

func signatureOf(r *http.Request, secret string) string {
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	query := r.URL.Query()
	query.Del("X-Amz-Signature")
	scope := strings.SplitN(query.Get("X-Amz-Credential"), "/", 2)[1] // day/region/s3/aws4_request
	canonical := sha256.Sum256([]byte(strings.Join([]string{r.Method, r.URL.EscapedPath(), query.Encode(), "host:" + r.Host + "\n", "host", "UNSIGNED-PAYLOAD"}, "\n")))
	key := []byte("AWS4" + secret)
	for _, part := range strings.Split(scope, "/") {
		key = mac(key, part)
	}
	return hex.EncodeToString(mac(key, strings.Join([]string{"AWS4-HMAC-SHA256", query.Get("X-Amz-Date"), scope, hex.EncodeToString(canonical[:])}, "\n")))
}

func TestOpenReadsFromTheOffset(t *testing.T) {
	bucket, service := newFakeBucket(t)
	const key = "uploads/20261225/ab_cảnh #1 (?).mp4"
	bucket.objects["/media/"+key] = "0123456789"
	for _, tc := range []struct {
		offset int64
		want   string
	}{{0, "0123456789"}, {4, "456789"}, {9, "9"}} {
		stream, err := service.Open(context.Background(), key, tc.offset)
		if err != nil {
			t.Fatalf("offset %d: %v", tc.offset, err)
		}
		data, err := io.ReadAll(stream.Body)
		stream.Body.Close()
		if err != nil || string(data) != tc.want || stream.Size != 10 || !stream.Modified.Equal(written) || stream.Version != `"84d89877"` {
			t.Errorf("offset %d: got %q of %d bytes, %v; want %q of 10", tc.offset, data, stream.Size, err, tc.want)
		}
	}
	if len(bucket.refused) > 0 {
		t.Fatalf("signatures refused: %v", bucket.refused)
	}
}

// A platform fetches a file at the address the storage has today, not at the one it had when the file was uploaded.
func TestAddress(t *testing.T) {
	_, service := newFakeBucket(t)
	const key = "uploads/20261225/ab_cảnh #1 (?).mp4"
	address := service.Address(key)
	if u, err := url.Parse(address); err != nil || u.Scheme != "https" || u.Host != "cdn.example.com" || u.Path != "/"+key || u.RawQuery != "" || u.Fragment != "" {
		t.Fatalf("%s: %+v, %v", address, u, err)
	}
	upload, err := service.GeneratePresignedPutURL("video.mp4", 900)
	if err != nil || upload.PublicURL != service.Address(upload.StorageKey) {
		t.Fatalf("%+v, %v", upload, err)
	}
}

// A signed address allows reading only: used for a write it is refused.
func TestSignedReadAddressCannotWrite(t *testing.T) {
	bucket, service := newFakeBucket(t)
	address, err := service.presign(http.MethodGet, "uploads/a.mp4", time.Now().UTC(), 900)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, address, strings.NewReader("x"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || len(bucket.refused) != 1 {
		t.Fatalf("status %d, refused %v", resp.StatusCode, bucket.refused)
	}
}

func TestOpenRefusesWhatIsNotThePart(t *testing.T) {
	write := func(status int, contentRange, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Last-Modified", written.Format(http.TimeFormat))
			w.Header().Set("ETag", `"1"`)
			if contentRange != "" {
				w.Header().Set("Content-Range", contentRange)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, tc := range map[string]struct {
		offset int64
		answer http.HandlerFunc
	}{
		"range ignored":  {4, write(200, "", "0123456789")},
		"other offset":   {4, write(206, "bytes 0-9/10", "0123456789")},
		"not to the end": {4, write(206, "bytes 4-7/10", "4567")},
		"size not told":  {4, write(206, "bytes 4-9/*", "456789")},
		"range not told": {4, write(206, "", "456789")},
		"whole file without size": {0, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Last-Modified", written.Format(http.TimeFormat))
			w.Header().Set("ETag", `"1"`)
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "0123456789")
		}},
		"beyond the end": {10, nil},
		"empty file":     {0, write(416, "bytes */0", "")},
		"no such object": {0, write(404, "", "<Code>NoSuchKey</Code><Key>uploads/secret-name.mp4</Key>")},
		"forbidden":      {0, write(403, "", "<Code>AccessDenied</Code><AWSAccessKeyId>test-access</AWSAccessKeyId>")},
		"redirect": {0, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example/x", http.StatusFound)
		}},
		"storage out of order": {0, write(503, "", "SlowDown")},
		"version not told": {0, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Last-Modified", written.Format(http.TimeFormat))
			_, _ = io.WriteString(w, "0123456789")
		}},
		"time not told": {0, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `"1"`)
			_, _ = io.WriteString(w, "0123456789")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			bucket, service := newFakeBucket(t)
			bucket.objects["/media/uploads/secret-name.mp4"] = "0123456789"
			bucket.answer = tc.answer
			stream, err := service.Open(context.Background(), "uploads/secret-name.mp4", tc.offset)
			if err == nil {
				stream.Body.Close()
				t.Fatal("no error")
			}
			assertNoAddress(t, err)
			if missing := errors.Is(err, domain.ErrMediaNotFound); missing != (name == "no such object") {
				t.Errorf("missing %t: %v", missing, err)
			}
		})
	}
}

func TestStat(t *testing.T) {
	bucket, service := newFakeBucket(t)
	bucket.objects["/media/uploads/secret-name.mp4"] = "0123456789"
	info, err := service.Stat(t.Context(), "uploads/secret-name.mp4")
	if err != nil || info != (domain.MediaInfo{Size: 10, Modified: written, Version: `"84d89877"`}) {
		t.Fatalf("%+v, %v", info, err)
	}
	if _, err := service.Stat(t.Context(), "uploads/none.mp4"); !errors.Is(err, domain.ErrMediaNotFound) {
		t.Fatalf("got %v", err)
	}
	for _, tc := range []struct {
		encoding, length string
		size             int64
	}{{"gzip", "10", 10}, {"br", "", -1}} { // every encoding counts; a storage may leave the length out for such a file
		bucket.answer = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", tc.encoding)
			w.Header().Set("ETag", `"1"`)
			w.Header().Set("Last-Modified", written.Format(http.TimeFormat))
			if tc.length != "" {
				w.Header().Set("Content-Length", tc.length)
			}
		}
		if info, err := service.Stat(t.Context(), "uploads/secret-name.mp4"); err != nil || info != (domain.MediaInfo{Size: tc.size, Modified: written, Version: `"1"`, Encoded: true}) {
			t.Errorf("stored as %s, length %q: %+v, %v", tc.encoding, tc.length, info, err)
		}
	}
	for name, answer := range map[string]http.HandlerFunc{
		"forbidden":    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"out of order": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"nothing told": func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Length", "10") },
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example/x", http.StatusFound)
		},
		"time not legible": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `"1"`)
			w.Header().Set("Last-Modified", "now")
		},
	} {
		bucket.answer = answer
		if info, err := service.Stat(t.Context(), "uploads/secret-name.mp4"); err == nil || errors.Is(err, domain.ErrMediaNotFound) {
			t.Errorf("%s: %+v, %v", name, info, err)
		} else {
			assertNoAddress(t, err)
		}
	}
	if len(bucket.refused) > 0 {
		t.Fatalf("signatures refused: %v", bucket.refused)
	}
}

// assertNoAddress fails when an error tells more than the operation, the host and the status.
func assertNoAddress(t *testing.T, err error) {
	t.Helper()
	for _, secret := range []string{"secret-name", "X-Amz", "test-access", "Code>", "elsewhere"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error holds %q: %v", secret, err)
		}
	}
}

func TestOpenKeepsToTheAnnouncedSize(t *testing.T) {
	bucket, service := newFakeBucket(t)
	bucket.answer = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 4-9/10")
		w.Header().Set("Last-Modified", written.Format(http.TimeFormat))
		w.Header().Set("ETag", `"1"`)
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush() // chunked: nothing else limits the body
		_, _ = io.WriteString(w, "456789 and more")
	}
	stream, err := service.Open(context.Background(), "uploads/a.mp4", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if data, err := io.ReadAll(stream.Body); err != nil || string(data) != "456789" {
		t.Fatalf("got %q, %v", data, err)
	}
}

func TestOpenReportsACutBody(t *testing.T) {
	bucket, service := newFakeBucket(t)
	bucket.answer = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.Header().Set("Last-Modified", written.Format(http.TimeFormat))
		w.Header().Set("ETag", `"1"`)
		_, _ = io.WriteString(w, "0123")
	}
	stream, err := service.Open(context.Background(), "uploads/secret-name.mp4", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	data, err := io.ReadAll(stream.Body)
	if err == nil || !bytes.Equal(data, []byte("0123")) {
		t.Fatalf("got %q, %v", data, err)
	}
	assertNoAddress(t, err)
}

// The storage has announced ten bytes and sends fewer, without breaking a rule of HTTP.
func TestOpenReportsAShortBody(t *testing.T) {
	for name, length := range map[string]string{"unknown length": "", "another length": "3"} {
		t.Run(name, func(t *testing.T) {
			bucket, service := newFakeBucket(t)
			bucket.answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", "bytes 4-9/10")
				w.Header().Set("Last-Modified", written.Format(http.TimeFormat))
				w.Header().Set("ETag", `"1"`)
				if length != "" {
					w.Header().Set("Content-Length", length)
				}
				w.WriteHeader(http.StatusPartialContent)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, "456")
			}
			stream, err := service.Open(t.Context(), "uploads/a.mp4", 4)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Body.Close()
			if data, err := io.ReadAll(stream.Body); !errors.Is(err, io.ErrUnexpectedEOF) || string(data) != "456" {
				t.Fatalf("got %q, %v", data, err)
			}
		})
	}
}

// net/http quotes an answer that it cannot read, and the answer may repeat the signed address.
func TestErrorsNeverQuoteTheAnswer(t *testing.T) {
	plainly := func(answer func(address string) string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = buf.WriteString(answer(r.URL.RequestURI()))
			_ = buf.Flush()
		}
	}
	for name, answer := range map[string]http.HandlerFunc{
		"redirect that cannot be read": func(w http.ResponseWriter, r *http.Request) { // a proxy that has decoded the path
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Location", "http://127.0.0.1:1"+r.URL.Path+"?"+r.URL.RawQuery)
			w.WriteHeader(http.StatusMovedPermanently)
		},
		"no status":            plainly(func(address string) string { return "error for " + address + "\r\n\r\n" }),
		"header without colon": plainly(func(address string) string { return "HTTP/1.1 200 OK\r\nrefused " + address + "\r\n\r\n" }),
		"only the signature": plainly(func(address string) string {
			_, signature, _ := strings.Cut(address, "X-Amz-Signature=")
			return "HTTP/1.1 200 OK\r\nrefused " + signature + "\r\n\r\n"
		}),
		"only the name": plainly(func(address string) string {
			address, _, _ = strings.Cut(address, "?")
			return "HTTP/1.1 200 OK\r\nrefused " + address + "\r\n\r\n"
		}),
	} {
		t.Run(name, func(t *testing.T) {
			bucket, service := newFakeBucket(t)
			var signature string
			bucket.answer = func(w http.ResponseWriter, r *http.Request) {
				signature = r.URL.Query().Get("X-Amz-Signature")
				answer(w, r)
			}
			const object = "uploads/20261225/ab_secret-name_100%.mp4"
			for call, ask := range map[string]func() error{
				"Open": func() error { _, err := service.Open(t.Context(), object, 0); return err },
				"Stat": func() error { _, err := service.Stat(t.Context(), object); return err },
				"Upload": func() error {
					_, _, err := service.Upload(t.Context(), "secret-name_100%.mp4", "video/mp4", strings.NewReader("0123"), 4)
					return err
				},
			} {
				err := ask()
				if err == nil || signature == "" {
					t.Fatalf("%s: %v", call, err)
				}
				assertNoAddress(t, err)
				if strings.Contains(err.Error(), signature) || !strings.Contains(err.Error(), "127.0.0.1") {
					t.Errorf("%s: %v", call, err)
				}
			}
			if len(bucket.refused) > 0 {
				t.Fatalf("signatures refused: %v", bucket.refused)
			}
		})
	}
}

// A storage that takes the connection and does not answer ends the reading, also without a deadline of the caller.
func TestStorageHasToAnswer(t *testing.T) {
	if wait := readClient.Transport.(*http.Transport).ResponseHeaderTimeout; wait != 30*time.Second {
		t.Fatalf("waits %s for an answer", wait)
	}
}

// A storage that offers HTTP/2 is read over HTTP/1.1, where every read has a connection of its own.
func TestReadsDoNotShareAConnection(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) }))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	transport := readClient.Transport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	resp, err := (&http.Client{Transport: transport}).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); string(body) != "HTTP/1.1" {
		t.Fatalf("read over %s", body)
	}
}

// Somebody in between could read the signed address and exchange the file.
func TestStorageHasToProveWhoItIs(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a request got through") }))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	_, err := NewS3Service(server.URL, "https://cdn.example.com", "auto", "media", "test-access", "test-secret").Open(t.Context(), "uploads/secret-name.mp4", 0)
	var untrusted *tls.CertificateVerificationError
	if !errors.As(err, &untrusted) {
		t.Fatalf("got %v", err)
	}
	assertNoAddress(t, err)
}

func TestOpenEndsWithItsContext(t *testing.T) {
	bucket, service := newFakeBucket(t)
	release := make(chan struct{})
	defer close(release)
	bucket.answer = func(http.ResponseWriter, *http.Request) { <-release }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := service.Open(ctx, "uploads/secret-name.mp4", 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	assertNoAddress(t, err)
}

func TestOpenWithoutAStorage(t *testing.T) {
	for name, service := range map[string]*S3Service{"nil": nil, "not configured": NewS3Service("", "", "", "", "", "")} {
		if _, err := service.Open(context.Background(), "uploads/a.mp4", 0); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	gone := NewS3Service("http://127.0.0.1:1", "https://cdn.example.com", "auto", "media", "test-access", "test-secret")
	_, err := gone.Open(context.Background(), "uploads/secret-name.mp4", 0)
	var address *url.Error
	if err == nil || errors.As(err, &address) {
		t.Fatalf("got %v", err)
	}
	assertNoAddress(t, err)
	if want := fmt.Sprintf("%v", err); !strings.Contains(want, "127.0.0.1:1") {
		t.Errorf("the host helps the operator: %v", err)
	}
}
