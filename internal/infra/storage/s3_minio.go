package storage

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// S3Service signs requests with AWS Signature V4 for uploads and reads,
// compatible with MinIO (local Docker), AWS S3, and Cloudflare R2.
type S3Service struct {
	Provider      string // ProviderS3 or ProviderR2; informational, selects the setting names in Problems()
	extraProblems []string
	Endpoint      string
	PublicBaseURL string
	Region        string
	Bucket        string
	AccessKey     string
	SecretKey     string

	// PutStream limits; zero means the defaults in stream.go.
	StallTimeout   time.Duration
	ConfirmTimeout time.Duration
}

// NewS3Service initializes the S3/MinIO media storage service.
func NewS3Service(endpoint, publicBaseURL, region, bucket, accessKey, secretKey string) *S3Service {
	return &S3Service{
		Endpoint:      strings.TrimRight(endpoint, "/"),
		PublicBaseURL: strings.TrimRight(publicBaseURL, "/"),
		Region:        region,
		Bucket:        bucket,
		AccessKey:     accessKey,
		SecretKey:     secretKey,
	}
}

// PresignedUploadResult contains presigned upload metadata for direct client uploads.
type PresignedUploadResult struct {
	StorageKey string `json:"storage_key"`
	UploadURL  string `json:"upload_url"`
	PublicURL  string `json:"public_url"`
	ExpiresIn  int    `json:"expires_in_seconds"`
}

// GeneratePresignedPutURL creates an AWS SigV4 signed URL for direct file upload.
func (s *S3Service) GeneratePresignedPutURL(fileName string, expiresSeconds int) (*PresignedUploadResult, error) {
	if expiresSeconds <= 0 {
		expiresSeconds = 900 // 15 minutes
	}
	now := time.Now().UTC()
	dateStamp := now.Format("20060102")

	cleanName := path.Base(strings.ReplaceAll(fileName, " ", "_"))
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	storageKey := fmt.Sprintf("uploads/%s/%x_%s", dateStamp, nonce, cleanName)

	uploadURL, err := s.presign(http.MethodPut, storageKey, now, expiresSeconds)
	if err != nil {
		return nil, err
	}
	publicURL := fmt.Sprintf("%s/%s", s.PublicBaseURL, escapeObjectPath(storageKey))

	return &PresignedUploadResult{
		StorageKey: storageKey,
		UploadURL:  uploadURL,
		PublicURL:  publicURL,
		ExpiresIn:  expiresSeconds,
	}, nil
}

// presign returns a SigV4 presigned URL for one method on one object.
func (s *S3Service) presign(method, storageKey string, now time.Time, expiresSeconds int) (string, error) {
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	parsedEndpoint, err := url.Parse(s.Endpoint)
	if err != nil {
		return "", fmt.Errorf("invalid s3 endpoint: %w", err)
	}

	host := parsedEndpoint.Host
	canonicalURI := "/" + escapeObjectPath(s.Bucket) + "/" + escapeObjectPath(storageKey)
	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.Region)
	credential := fmt.Sprintf("%s/%s", s.AccessKey, credentialScope)

	query := url.Values{}
	query.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	query.Set("X-Amz-Credential", credential)
	query.Set("X-Amz-Date", amzDate)
	query.Set("X-Amz-Expires", fmt.Sprintf("%d", expiresSeconds))
	query.Set("X-Amz-SignedHeaders", "host")

	canonicalQueryString := query.Encode()
	canonicalHeaders := fmt.Sprintf("host:%s\n", host)
	signedHeaders := "host"
	payloadHash := "UNSIGNED-PAYLOAD"

	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQueryString,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signingKey := getSignatureKey(s.SecretKey, dateStamp, s.Region, "s3")
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	return fmt.Sprintf("%s%s?%s&X-Amz-Signature=%s", s.Endpoint, canonicalURI, canonicalQueryString, signature), nil
}

// Upload streams a file directly to S3/MinIO via a presigned PUT URL.
func (s *S3Service) Upload(ctx context.Context, fileName, contentType string, data io.Reader, size int64) (string, string, error) {
	presigned, err := s.GeneratePresignedPutURL(fileName, 900)
	if err != nil {
		return "", "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, presigned.UploadURL, io.NopCloser(data))
	if err != nil {
		return "", "", err
	}
	if size > 0 {
		req.ContentLength = size
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	client := &http.Client{Timeout: 600 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("s3 put failed: %w", withoutAddress(req, err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", "", fmt.Errorf("s3 put returned status %d: %s", resp.StatusCode, string(body))
	}

	return presigned.PublicURL, presigned.StorageKey, nil
}

// withoutAddress drops the request URL that net/http puts into its errors: the query holds the credential and the
// signature. The operation, the host and the cause stay, unless the cause quotes an answer that repeats the address.
func withoutAddress(req *http.Request, err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	for _, secret := range []string{"X-Amz-", req.URL.Query().Get("X-Amz-Signature"), path.Base(req.URL.Path), path.Base(req.URL.EscapedPath())} {
		if strings.Contains(urlErr.Err.Error(), secret) {
			return fmt.Errorf("%s %s: the answer could not be read", urlErr.Op, req.URL.Host)
		}
	}
	return fmt.Errorf("%s %s: %w", urlErr.Op, req.URL.Host, urlErr.Err)
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func getSignatureKey(secret, dateStamp, regionName, serviceName string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(regionName))
	kService := hmacSHA256(kRegion, []byte(serviceName))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	return kSigning
}

// S3 signs RFC3986-encoded path segments; object keys in metadata stay unescaped.
func escapeObjectPath(raw string) string {
	segments := strings.Split(raw, "/")
	for i, part := range segments {
		segments[i] = strings.ReplaceAll(url.QueryEscape(part), "+", "%20")
	}
	return strings.Join(segments, "/")
}
