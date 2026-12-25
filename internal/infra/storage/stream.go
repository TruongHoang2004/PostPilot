package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Default limits on object storage going silent during PutStream.
const (
	DefaultStallTimeout   = 30 * time.Second // no byte accepted while data is waiting to be sent
	DefaultConfirmTimeout = 60 * time.Second // no answer after the last byte
)

var (
	// ErrBodySize means the source had fewer or more bytes than declared.
	ErrBodySize = errors.New("body does not match the declared size")
	// ErrStalled means object storage stopped accepting data or never confirmed the object.
	ErrStalled = errors.New("object storage stopped responding")
)

// SourceError wraps a failure to read the source (the uploading client), as opposed to storage.
type SourceError struct{ Err error }

func (e *SourceError) Error() string { return "read upload: " + e.Err.Error() }
func (e *SourceError) Unwrap() error { return e.Err }

// PutStream sends exactly size bytes from body to the presigned object while they arrive. The object
// is one PUT with a fixed length, so storage discards it unless every byte is received. Errors reading
// body are returned as *SourceError; anything else is a storage failure.
func (s *S3Service) PutStream(ctx context.Context, target *PresignedUploadResult, contentType string, body io.Reader, size int64) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall, confirm := s.StallTimeout, s.ConfirmTimeout
	if stall <= 0 {
		stall = DefaultStallTimeout
	}
	if confirm <= 0 {
		confirm = DefaultConfirmTimeout
	}
	src := &streamSource{r: body, remaining: size, stall: stall, confirm: confirm}
	src.timer = time.AfterFunc(stall, func() { cancel(ErrStalled) })
	defer src.stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.UploadURL, io.NopCloser(src))
	if err != nil {
		return errors.New("invalid storage upload URL")
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	resp, err := (&http.Client{}).Do(req)
	if srcErr := src.failure(); srcErr != nil {
		if err == nil {
			resp.Body.Close()
		}
		return srcErr
	}
	if err != nil {
		if errors.Is(context.Cause(ctx), ErrStalled) {
			return ErrStalled
		}
		return fmt.Errorf("s3 put failed: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("s3 put returned status %d: %s", resp.StatusCode, msg)
	}
	return nil
}

// Delete removes one object. Deleting a missing object succeeds.
func (s *S3Service) Delete(ctx context.Context, storageKey string) error {
	target, err := s.presign(http.MethodDelete, storageKey, time.Now().UTC(), 60)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return errors.New("invalid storage delete URL")
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("s3 delete failed: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if (resp.StatusCode < 200 || resp.StatusCode >= 300) && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("s3 delete returned status %d", resp.StatusCode)
	}
	return nil
}

// withoutURL drops the presigned URL (credential and signature) that net/http puts in its errors.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// streamSource feeds the PUT body. Its timer runs only while storage is holding data, so a slow
// uploader is never mistaken for stalled storage.
type streamSource struct {
	r              io.Reader
	timer          *time.Timer
	stall, confirm time.Duration

	mu        sync.Mutex // the transport may still be reading when Do returns
	remaining int64
	err       error
	stopped   bool
}

func (s *streamSource) Read(p []byte) (int, error) {
	s.mu.Lock()
	remaining, stopped := s.remaining, s.stopped
	s.mu.Unlock()
	if stopped {
		return 0, io.ErrClosedPipe
	}
	if remaining == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	s.timer.Stop()
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := s.r.Read(p)
	remaining -= int64(n)
	switch {
	case remaining == 0:
		// Check for surplus bytes before handing over the last chunk, so an oversized upload never
		// becomes a complete object.
		var extra [1]byte
		if m, eerr := io.ReadFull(s.r, extra[:]); m > 0 {
			return 0, s.fail(ErrBodySize)
		} else if eerr != io.EOF {
			return 0, s.fail(eerr)
		}
		err = nil
	case errors.Is(err, io.EOF):
		return 0, s.fail(ErrBodySize)
	case err != nil:
		return 0, s.fail(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remaining = remaining
	if !s.stopped {
		if remaining == 0 {
			s.timer.Reset(s.confirm)
		} else {
			s.timer.Reset(s.stall)
		}
	}
	return n, err
}

func (s *streamSource) fail(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil && !s.stopped {
		s.err = &SourceError{Err: err}
	}
	return err
}

func (s *streamSource) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *streamSource) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.timer.Stop()
}
