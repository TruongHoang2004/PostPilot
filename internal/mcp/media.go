package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// maxUploadBytes matches the API limit on POST /api/v1/media/upload.
const maxUploadBytes = 512 << 20

// uploadMIME lists the file extensions upload_media accepts and the MIME type sent for each.
var uploadMIME = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
}

// MediaRoots holds the directories upload_media may read from. Paths are cleaned, absolute and
// symlink-resolved so a file is checked against where it really lives.
type MediaRoots []string

// NewMediaRoots resolves dirs (typically from POSTPILOT_MCP_MEDIA_DIRS). Every entry must be an
// existing directory.
func NewMediaRoots(dirs []string) (MediaRoots, error) {
	var roots MediaRoots
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			return nil, fmt.Errorf("media dir %q: %w", d, err)
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("media dir %q: %w", d, err)
		}
		info, err := os.Stat(real)
		if err != nil {
			return nil, fmt.Errorf("media dir %q: %w", d, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("media dir %q is not a directory", d)
		}
		roots = append(roots, real)
	}
	return roots, nil
}

// resolve returns the real path of p if it is a regular file inside one of the roots.
// Relative paths are taken relative to the first root.
func (r MediaRoots) resolve(p string) (string, os.FileInfo, error) {
	if len(r) == 0 {
		return "", nil, errors.New("media upload is disabled (set POSTPILOT_MCP_MEDIA_DIRS)")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(r[0], p)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(p))
	if err != nil {
		return "", nil, fmt.Errorf("file not found: %s", p)
	}
	inside := false
	for _, root := range r {
		if rel, err := filepath.Rel(root, real); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			inside = true
			break
		}
	}
	if !inside {
		return "", nil, fmt.Errorf("refused: %s is outside the allowed media directories %v", p, []string(r))
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", nil, fmt.Errorf("file not found: %s", p)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("not a regular file: %s", p)
	}
	return real, info, nil
}

// sniffMatches checks the first bytes of the file against the type its extension claims, so a
// renamed text or key file is not uploaded as an image.
func sniffMatches(path, mimeType string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	detected := http.DetectContentType(head[:n])
	if strings.HasPrefix(mimeType, "image/") {
		if detected != mimeType {
			return fmt.Errorf("refused: file content looks like %s, not %s", detected, mimeType)
		}
		return nil
	}
	// The standard library does not recognise every video container (e.g. QuickTime), so for
	// video only reject content that is clearly text or another known non-video type.
	if strings.HasPrefix(detected, "text/") || strings.HasPrefix(detected, "image/") ||
		detected == "application/pdf" || detected == "application/zip" || detected == "application/x-gzip" {
		return fmt.Errorf("refused: file content looks like %s, not a video", detected)
	}
	return nil
}

func uploadMediaTool(roots MediaRoots) Tool {
	return Tool{
		Name:  "upload_media",
		Write: true,
		Description: "Upload a local image or video file to PostPilot's media storage and get back its public_url, " +
			"to put in media_urls of create_post, update_post or bulk_create. Only files inside the directories " +
			"allowed by the server operator can be read (" + strings.Join(roots, ", ") + "); relative paths are " +
			"resolved against the first one. Accepted: .jpg .jpeg .png .gif .webp .mp4 .m4v .mov .webm, max 512 MiB. " +
			"Uploading does not publish anything.",
		props: map[string]any{
			"file_path": str("Path of the file to upload, absolute or relative to the first allowed media directory."),
			"file_name": str("Optional name to store the file under (defaults to the file's base name)."),
		},
		required: []string{"file_path"},
		handler: func(ctx context.Context, c *Client, args map[string]any) (string, error) {
			return uploadMedia(ctx, c, roots, argString(args["file_path"]), argString(args["file_name"]))
		},
	}
}

func uploadMedia(ctx context.Context, c *Client, roots MediaRoots, filePath, fileName string) (string, error) {
	real, info, err := roots.resolve(filePath)
	if err != nil {
		return "", err
	}
	mimeType, ok := uploadMIME[strings.ToLower(filepath.Ext(real))]
	if !ok {
		return "", fmt.Errorf("refused: unsupported file type %q (allowed: images .jpg .jpeg .png .gif .webp, videos .mp4 .m4v .mov .webm)", filepath.Ext(real))
	}
	if info.Size() == 0 {
		return "", errors.New("refused: file is empty")
	}
	if info.Size() > maxUploadBytes {
		return "", fmt.Errorf("refused: file is %d bytes, the limit is 512 MiB", info.Size())
	}
	if err := sniffMatches(real, mimeType); err != nil {
		return "", err
	}
	if fileName == "" {
		fileName = filepath.Base(real)
	}
	fileName = filepath.Base(fileName) // never send directory parts of the local path

	status, data, err := c.UploadFile(ctx, "/api/v1/media/upload", fileName, mimeType, func() (io.ReadCloser, error) {
		return os.Open(real)
	})
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(data))
	if status >= http.StatusBadRequest {
		return "", fmt.Errorf("PostPilot API returned HTTP %d: %s", status, text)
	}
	var out struct {
		PublicURL string `json:"public_url"`
		MimeType  string `json:"mime_type"`
		FileSize  int64  `json:"file_size"`
		FileName  string `json:"file_name"`
		Asset     struct {
			ID string `json:"id"`
		} `json:"media_asset"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.PublicURL == "" {
		return "", fmt.Errorf("unexpected upload response: %s", text)
	}
	hint := "IMAGE (or ALBUM with several images)"
	if strings.HasPrefix(mimeType, "video/") {
		hint = "VIDEO or REEL"
	}
	res, _ := json.Marshal(map[string]any{
		"public_url":     out.PublicURL,
		"media_asset_id": out.Asset.ID,
		"file_name":      out.FileName,
		"mime_type":      out.MimeType,
		"file_size":      out.FileSize,
		"next":           "Pass public_url in media_urls with media_type " + hint + ".",
	})
	return string(res), nil
}
