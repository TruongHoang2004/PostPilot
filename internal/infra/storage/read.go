package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// readClient reads objects. It has no limit for the whole transfer, because a large file is read as fast as a platform
// takes it: the caller's context has one.
var readClient = &http.Client{
	Transport: func() http.RoundTripper {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = 30 * time.Second
		t.DisableCompression = true // offsets count the stored bytes
		t.Protocols = new(http.Protocols)
		t.Protocols.SetHTTP1(true) // over HTTP/2 a connection that has died silently would take every new read too
		t.TLSClientConfig = nil    // the copy would go on offering HTTP/2 to the storage
		return t
	}(),
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Open reads an object from the given offset to its end. The caller closes the body. The address is signed for this one
// object and is a secret: errors hold only the host and the status.
func (s *S3Service) Open(ctx context.Context, storageKey string, offset int64) (*domain.MediaStream, error) {
	if offset < 0 {
		return nil, errors.New("storage read: negative offset")
	}
	resp, err := s.ask(ctx, http.MethodGet, storageKey, fmt.Sprintf("bytes=%d-", offset))
	if err != nil {
		return nil, err
	}
	info := domain.MediaInfo{}
	if info.Size, err = objectSize(resp, offset); err == nil {
		err = describe(resp, &info)
	}
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	return &domain.MediaStream{MediaInfo: info, Body: &wholeBody{resp.Body, info.Size - offset}}, nil
}

// wholeBody ends after the announced bytes. A body that ends earlier is an error: a platform would get a cut file.
type wholeBody struct {
	io.ReadCloser
	left int64
}

func (b *wholeBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	if err == io.EOF && b.left > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// Stat asks about an object without reading it. An answer without a length is enough: a storage may leave it out for an
// object with a Content-Encoding, and whoever writes a file again chooses that.
func (s *S3Service) Stat(ctx context.Context, storageKey string) (domain.MediaInfo, error) {
	resp, err := s.ask(ctx, http.MethodHead, storageKey, "")
	if err != nil {
		return domain.MediaInfo{}, err
	}
	resp.Body.Close()
	info := domain.MediaInfo{Size: resp.ContentLength}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return domain.MediaInfo{}, domain.ErrMediaNotFound
	case resp.StatusCode != http.StatusOK:
		return domain.MediaInfo{}, fmt.Errorf("storage read: status %d", resp.StatusCode)
	}
	err = describe(resp, &info)
	return info, err
}

// Address implements domain.MediaSource.
func (s *S3Service) Address(storageKey string) string {
	return s.PublicBaseURL + "/" + escapeObjectPath(storageKey)
}

// ask sends one signed request. The caller closes the body.
func (s *S3Service) ask(ctx context.Context, method, storageKey, span string) (*http.Response, error) {
	if !s.Configured() {
		return nil, errors.New("object storage is not configured")
	}
	if storageKey == "" {
		return nil, errors.New("storage read: no object")
	}
	address, err := s.presign(method, storageKey, time.Now().UTC(), 900)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, address, nil)
	if err != nil {
		return nil, errors.New("storage read: invalid address")
	}
	if span != "" {
		req.Header.Set("Range", span)
	}
	resp, err := readClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("storage read failed: %w", withoutAddress(req, err))
	}
	return resp, nil
}

// describe reads when the object was written and which version it is. Every S3 storage says both; without them nobody
// could tell that a file has been exchanged.
func describe(resp *http.Response, info *domain.MediaInfo) error {
	written, err := http.ParseTime(resp.Header.Get("Last-Modified"))
	info.Modified, info.Version, info.Encoded = written.UTC(), resp.Header.Get("ETag"), resp.Header.Get("Content-Encoding") != ""
	if err != nil || info.Version == "" {
		return errors.New("storage read: the storage did not say which version of the file it has")
	}
	return nil
}

// objectSize is the size of the whole object as the storage reports it. An answer that does not begin at the offset is
// refused: its bytes would end up in the wrong place.
func objectSize(resp *http.Response, offset int64) (int64, error) {
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		// "bytes 5-9/10"
		span, total, _ := strings.Cut(strings.TrimPrefix(resp.Header.Get("Content-Range"), "bytes "), "/")
		first, last, _ := strings.Cut(span, "-")
		from, errFrom := strconv.ParseInt(first, 10, 64)
		to, errTo := strconv.ParseInt(last, 10, 64)
		size, errSize := strconv.ParseInt(total, 10, 64)
		if errors.Join(errFrom, errTo, errSize) != nil || from != offset || to != size-1 {
			return 0, errors.New("storage read: the storage answered with another part of the file")
		}
		return size, nil
	case resp.StatusCode == http.StatusOK && offset == 0 && resp.ContentLength > 0:
		return resp.ContentLength, nil
	case resp.StatusCode == http.StatusOK:
		return 0, errors.New("storage read: the storage did not say which part of the file it sends")
	case resp.StatusCode == http.StatusNotFound:
		return 0, domain.ErrMediaNotFound
	}
	return 0, fmt.Errorf("storage read: status %d", resp.StatusCode)
}
