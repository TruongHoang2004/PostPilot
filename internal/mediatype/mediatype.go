// Package mediatype defines which media files AI clients may upload and checks their content.
package mediatype

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
)

// HeadSize is how many leading bytes CheckContent looks at.
const HeadSize = 512

// Accepted lists the accepted extensions for messages and tool descriptions.
const Accepted = "images .jpg .jpeg .png .gif .webp, videos .mp4 .m4v .mov .webm"

var byExtension = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
}

// FromName returns the MIME type for an accepted file name; ok is false for any other type.
func FromName(name string) (mimeType string, ok bool) {
	mimeType, ok = byExtension[strings.ToLower(filepath.Ext(name))]
	return mimeType, ok
}

// CheckContent compares the first bytes of a file with the type its extension claims, so a renamed
// text or key file is not uploaded as media.
func CheckContent(head []byte, mimeType string) error {
	detected := http.DetectContentType(head)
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
