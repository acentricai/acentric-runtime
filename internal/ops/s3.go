package ops

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// S3Client performs pure-Go AWS Signature Version 4 (AWS4-HMAC-SHA256) requests
// against AWS S3, Cloudflare R2, MinIO, Backblaze B2, and GCS XML endpoints ([SRV-025]).
type S3Client struct {
	HTTPClient *http.Client
	Now        func() time.Time
}

func NewS3Client(httpClient *http.Client) *S3Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Minute}
	}
	return &S3Client{HTTPClient: httpClient, Now: time.Now}
}

// VerifyProbe checks write+delete permission by putting and deleting `.acentric-probe`.
func (c *S3Client) VerifyProbe(ctx context.Context, dest core.BackupDestConfig) error {
	if strings.TrimSpace(dest.S3Bucket) == "" || strings.TrimSpace(dest.S3AccessKeyID) == "" || dest.S3SecretKey.Expose() == "" {
		return errors.New("s3 bucket, accessKeyId, and secretAccessKey are required")
	}
	probeKey := joinS3Key(dest.S3Prefix, ".acentric-probe")
	payload := []byte("ok\n")
	sum := sha256.Sum256(payload)
	if _, err := c.PutObject(ctx, dest, probeKey, payload, hex.EncodeToString(sum[:])); err != nil {
		return fmt.Errorf("s3 probe put failed: %w", err)
	}
	if err := c.DeleteObject(ctx, dest, probeKey); err != nil {
		return fmt.Errorf("s3 probe delete failed: %w", err)
	}
	return nil
}

// PutObject uploads data to bucket/key using AWS4-HMAC-SHA256 signing and returns s3://<bucket>/<key>.
func (c *S3Client) PutObject(ctx context.Context, dest core.BackupDestConfig, key string, data []byte, shaHex string) (string, error) {
	if shaHex == "" {
		sum := sha256.Sum256(data)
		shaHex = hex.EncodeToString(sum[:])
	}
	targetURL, err := buildS3URL(dest, key)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", "application/gzip")
	if err := c.signRequest(req, dest, shaHex); err != nil {
		return "", err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("s3 PUT %s returned %d: %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return "s3://" + dest.S3Bucket + "/" + strings.TrimLeft(key, "/"), nil
}

// DeleteObject removes an object by key or `s3://<bucket>/<key>` URI using SigV4.
func (c *S3Client) DeleteObject(ctx context.Context, dest core.BackupDestConfig, keyOrLocation string) error {
	key := keyOrLocation
	prefix := "s3://" + dest.S3Bucket + "/"
	if strings.HasPrefix(key, prefix) {
		key = strings.TrimPrefix(key, prefix)
	}
	targetURL, err := buildS3URL(dest, key)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, targetURL, nil)
	if err != nil {
		return err
	}
	emptyHash := sha256Hex(nil)
	if err := c.signRequest(req, dest, emptyHash); err != nil {
		return err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("s3 DELETE %s returned %d: %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
}

func (c *S3Client) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *S3Client) signRequest(req *http.Request, dest core.BackupDestConfig, payloadHash string) error {
	region := strings.TrimSpace(dest.S3Region)
	if region == "" {
		region = "us-east-1"
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	canonicalURI := canonicalS3Path(req.URL.EscapedPath())
	canonicalQuery := req.URL.Query().Encode()

	signHeaders := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	headerNames := make([]string, 0, len(signHeaders))
	for k := range signHeaders {
		headerNames = append(headerNames, k)
	}
	sort.Strings(headerNames)

	var canonicalHeaders strings.Builder
	for _, k := range headerNames {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.TrimSpace(signHeaders[k]))
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerNames, ";")

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+dest.S3SecretKey.Expose()), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		dest.S3AccessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
	return nil
}

func buildS3URL(dest core.BackupDestConfig, key string) (string, error) {
	bucket := strings.TrimSpace(dest.S3Bucket)
	if bucket == "" {
		return "", errors.New("s3 bucket is required")
	}
	cleanKey := strings.TrimLeft(key, "/")
	encodedKey := encodeS3Key(cleanKey)
	endpoint := strings.TrimRight(strings.TrimSpace(dest.S3Endpoint), "/")
	if endpoint != "" {
		// Path-style for custom S3-compatible endpoints (MinIO, R2, B2, loopback test servers).
		return endpoint + "/" + url.PathEscape(bucket) + "/" + encodedKey, nil
	}
	region := strings.TrimSpace(dest.S3Region)
	if region == "" {
		region = "us-east-1"
	}
	return fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", bucket, region, encodedKey), nil
}

func joinS3Key(prefix, name string) string {
	p := strings.Trim(prefix, "/")
	if p == "" {
		return strings.TrimLeft(name, "/")
	}
	return p + "/" + strings.TrimLeft(name, "/")
}

func encodeS3Key(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func canonicalS3Path(escaped string) string {
	if escaped == "" {
		return "/"
	}
	if !strings.HasPrefix(escaped, "/") {
		return "/" + escaped
	}
	return escaped
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
