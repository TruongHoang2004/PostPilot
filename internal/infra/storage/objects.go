package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// objectTimeout bounds one small object call (thumbnail PUT, DELETE).
const objectTimeout = 30 * time.Second

// PublicURLFor returns the public URL an object is served at.
func (s *S3Service) PublicURLFor(storageKey string) string {
	return s.PublicBaseURL + "/" + escapeObjectPath(storageKey)
}

// PutObject writes data at a fixed storage key (overwriting it) and returns its public URL.
func (s *S3Service) PutObject(ctx context.Context, storageKey, contentType string, data []byte) (string, error) {
	signed, err := s.presign(http.MethodPut, storageKey, time.Now().UTC(), 900)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, signed, bytes.NewReader(data))
	if err != nil {
		return "", errors.New("invalid storage upload URL")
	}
	req.ContentLength = int64(len(data))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if err := s.doObjectCall(req, http.StatusOK, http.StatusCreated, http.StatusNoContent); err != nil {
		return "", fmt.Errorf("s3 put %s: %w", storageKey, err)
	}
	return s.PublicURLFor(storageKey), nil
}

// DeleteObject removes one object. Deleting an object that is already gone succeeds, so a cleanup that
// stopped half-way can simply run again.
func (s *S3Service) DeleteObject(ctx context.Context, storageKey string) error {
	signed, err := s.presign(http.MethodDelete, storageKey, time.Now().UTC(), 900)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, signed, nil)
	if err != nil {
		return errors.New("invalid storage delete URL")
	}
	if err := s.doObjectCall(req, http.StatusOK, http.StatusNoContent, http.StatusNotFound); err != nil {
		return fmt.Errorf("s3 delete %s: %w", storageKey, err)
	}
	return nil
}

func (s *S3Service) doObjectCall(req *http.Request, okStatuses ...int) error {
	resp, err := (&http.Client{Timeout: objectTimeout}).Do(req)
	if err != nil {
		// *url.Error embeds the presigned URL (credential and signature); keep only the host and cause.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = fmt.Errorf("%s %s: %w", urlErr.Op, req.URL.Host, urlErr.Err)
		}
		return err
	}
	defer resp.Body.Close()
	for _, ok := range okStatuses {
		if resp.StatusCode == ok {
			return nil
		}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
}
