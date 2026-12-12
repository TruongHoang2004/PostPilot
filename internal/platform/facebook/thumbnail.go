package facebook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"syscall"
	"time"
)

const maxCoverBytes = 10 << 20 // Meta caps thumbnails at 10 MB.

// safeAssetClient fetches user-supplied cover URLs from this server, so it refuses non-public addresses
// (loopback, private, link-local) at connect time. That also covers redirects and DNS rebinding.
func safeAssetClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
				return errors.New("cover image host is not a public address")
			}
			return nil
		},
	}
	return &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{DialContext: dialer.DialContext},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || len(via) >= 3 {
				return errors.New("cover image redirect not allowed")
			}
			return nil
		},
	}
}

// WithAssetClient replaces the client used to download cover images (tests).
func (c *Client) WithAssetClient(hc *http.Client) *Client {
	if hc != nil {
		c.assetClient = hc
	}
	return c
}

func (c *Client) fetchCover(ctx context.Context, raw string) ([]byte, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, "", errors.New("cover image must be a public HTTPS URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, "", err
	}
	hc := c.assetClient
	if hc == nil {
		hc = safeAssetClient()
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("cover image download returned HTTP %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "image/") {
		return nil, "", fmt.Errorf("cover image has content type %q, expected an image", ct)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCoverBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxCoverBytes {
		return nil, "", errors.New("cover image is larger than 10 MB")
	}
	name := path.Base(u.Path)
	if name == "." || name == "/" || name == "" {
		name = "cover.jpg"
	}
	return data, name, nil
}

// SetVideoThumbnail downloads coverURL and sets it as the preferred thumbnail of an already published video
// via `POST /{video_id}/thumbnails`. Callers treat a failure as non-fatal: the video itself is already live.
func (c *Client) SetVideoThumbnail(ctx context.Context, token, videoID, coverURL string) StepExecutionLog {
	step := StepExecutionLog{Action: "SET_VIDEO_THUMBNAIL", RequestSummary: fmt.Sprintf("POST /%s/thumbnails cover=%s", videoID, coverURL)}
	data, name, err := c.fetchCover(ctx, coverURL)
	if err != nil {
		step.Error = err
		return step
	}
	_, metrics, err := c.PostMultipartChunk(ctx, videoID+"/thumbnails",
		map[string]string{"access_token": token, "is_preferred": "true"}, "source", name, data)
	step.Metrics, step.Error = metrics, err
	return step
}
