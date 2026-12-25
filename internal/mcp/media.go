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

	"github.com/TruongHoang2004/PostPilot/internal/mediatype"
)

// maxUploadBytes matches the API limit on POST /api/v1/media/upload.
const maxUploadBytes = 512 << 20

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
	head := make([]byte, mediatype.HeadSize)
	n, _ := io.ReadFull(f, head)
	return mediatype.CheckContent(head[:n], mimeType)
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
	mimeType, ok := mediatype.FromName(real)
	if !ok {
		return "", fmt.Errorf("refused: unsupported file type %q (allowed: %s)", filepath.Ext(real), mediatype.Accepted)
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

// requestUploadTool issues a single-use ticket; the client then sends the file itself with curl.
func requestUploadTool() Tool {
	return Tool{
		Name:  "request_upload",
		Write: true,
		Description: "Get a single-use ticket to upload one local image or video to PostPilot. Requires a shell on the machine that has the file. " +
			"Replace FILE_PATH in the returned command and run it; its JSON output has the public_url to put in media_urls of create_post, " +
			"update_post or bulk_create, and the media_asset_id for comment attachments. The ticket expires after 10 minutes and is spent as " +
			"soon as the upload starts: if the upload fails for any reason, call request_upload again for a new ticket. " +
			"Accepted: " + mediatype.Accepted + ", max 99000000 bytes. Uploading does not publish anything.",
		method: http.MethodPost, path: "/api/v1/media/upload-tickets", body: []string{"file_name", "file_size_bytes"},
		props: map[string]any{
			"file_name":       str("File name with its extension, e.g. promo.mp4."),
			"file_size_bytes": integer("Exact file size in bytes, read from disk. The upload is refused if it differs."),
		},
		required: []string{"file_name", "file_size_bytes"},
	}
}
