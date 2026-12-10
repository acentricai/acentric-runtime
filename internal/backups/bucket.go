package backups

// A bucket the server's backups are copied to, at S3 or at a store that speaks its API (R2,
// MinIO, Backblaze B2, Google Cloud Storage's XML API, and the like): what survives losing the
// server, its disk and everything on it.
//
// What the bucket is reached with is AWS's own: credentials from the environment
// (AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY), a profile, a web identity (IRSA, EKS Pod
// Identity), a container's role, or an EC2 instance's role, found as AWS's tools find them. A
// store that is not S3 is reached at AWS_ENDPOINT_URL_S3 (or AWS_ENDPOINT_URL), by path.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// Place is where in a bucket: s3://<bucket>/<prefix>.
type Place struct {
	// URL is as it is said: s3://bucket/prefix.
	URL    string
	Bucket string
	// Prefix is what each name starts with in it: empty, or ending in a slash.
	Prefix string
	// Endpoint is where a store that is not S3 is reached: "" for S3.
	Endpoint string
	// Region is the region it is in, when one was given: S3 says so otherwise.
	Region string
}

// Credentials is an access key a bucket is reached with, in place of what AWS's tools would find.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
}

// Object is an object in the bucket.
type Object struct {
	Name  string
	Bytes int64
}

var (
	bucketURL  = regexp.MustCompile(`^s3://([^/]+)(?:/(.*))?$`)
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

// PlaceOf is s3://bucket/some/prefix as a place in a bucket, or false when it is not one. The
// prefix is a folder of the bucket: it ends in a slash. env is where the endpoint and the
// region are read: AWS_ENDPOINT_URL_S3 or AWS_ENDPOINT_URL, and AWS_REGION or AWS_DEFAULT_REGION.
func PlaceOf(url string, env func(string) string) (Place, bool) {
	m := bucketURL.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil || !bucketName.MatchString(m[1]) {
		return Place{}, false
	}
	path := strings.Trim(m[2], "/")
	if env == nil {
		env = func(string) string { return "" }
	}
	first := func(names ...string) string {
		for _, name := range names {
			if v := strings.TrimSpace(env(name)); v != "" {
				return v
			}
		}
		return ""
	}
	p := Place{
		URL:      "s3://" + m[1],
		Bucket:   m[1],
		Endpoint: first("AWS_ENDPOINT_URL_S3", "AWS_ENDPOINT_URL"),
		Region:   first("AWS_REGION", "AWS_DEFAULT_REGION"),
	}
	if path != "" {
		p.URL += "/" + path
		p.Prefix = path + "/"
	}
	return p, true
}

// Bucket is a place in a bucket, reached.
type Bucket struct {
	place  Place
	client *s3.Client
}

// URL is where in the bucket it is: s3://bucket/prefix.
func (b *Bucket) URL() string { return b.place.URL }

// OpenBucket is the bucket at place, reached with creds, or with AWS's own credentials when
// creds is nil.
func OpenBucket(ctx context.Context, place Place, creds *Credentials) (*Bucket, error) {
	opts := []func(*config.LoadOptions) error{}
	if creds != nil {
		opts = append(opts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, "")))
	}
	region := place.Region
	if region == "" && place.Endpoint != "" {
		// A store that is not S3 takes any region: what signs the request needs one.
		region = "auto"
	}
	if region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("AWS's credentials could not be read: %w", err)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if place.Endpoint != "" {
			o.BaseEndpoint = aws.String(place.Endpoint)
			o.UsePathStyle = true
		}
		// Stores that speak S3's API do not all take the checksums S3 itself does.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	return &Bucket{place: place, client: client}, nil
}

// ProbeList verifies read/list permission on the bucket with a single 1-key request.
func (b *Bucket) ProbeList(ctx context.Context) error {
	_, err := b.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  aws.String(b.place.Bucket),
		Prefix:  aws.String(b.place.Prefix),
		MaxKeys: aws.Int32(1),
	})
	return said(err)
}

// List is what is in the bucket's folder, by name in it.
func (b *Bucket) List(ctx context.Context) ([]Object, error) {
	var out []Object
	pages := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(b.place.Bucket),
		Prefix: aws.String(b.place.Prefix),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, said(err)
		}
		for _, o := range page.Contents {
			name := strings.TrimPrefix(aws.ToString(o.Key), b.place.Prefix)
			if name == "" || strings.Contains(name, "/") {
				continue
			}
			out = append(out, Object{Name: name, Bytes: aws.ToInt64(o.Size)})
		}
	}
	return out, nil
}

// Put copies the file at path to the bucket, as name.
func (b *Bucket) Put(ctx context.Context, path, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = manager.NewUploader(b.client).Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(b.place.Bucket),
		Key:    aws.String(b.place.Prefix + name),
		Body:   f,
	})
	return said(err)
}

// Get reads name from the bucket.
func (b *Bucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(b.place.Bucket),
		Key:    aws.String(b.place.Prefix + name),
	})
	if err != nil {
		return nil, said(err)
	}
	return out.Body, nil
}

// Remove removes name from the bucket.
func (b *Bucket) Remove(ctx context.Context, name string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(b.place.Bucket),
		Key:    aws.String(b.place.Prefix + name),
	})
	return said(err)
}

// said is what went wrong reaching the bucket, in a line.
func said(err error) error {
	if err == nil {
		return nil
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		code, message := api.ErrorCode(), api.ErrorMessage()
		switch {
		case code != "" && message != "" && message != code:
			return fmt.Errorf("%s: %s", code, message)
		case code != "":
			return errors.New(code)
		}
	}
	return err
}

// ReadObject reads a backup in a bucket from its URL, s3://bucket/folder/name.tar, reached as
// the server reaches its bucket.
func ReadObject(ctx context.Context, url string, env func(string) string) (io.ReadCloser, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(url), "/")
	cut := strings.LastIndex(trimmed, "/")
	if cut < len("s3://") {
		return nil, fmt.Errorf("%s is no backup in a bucket: s3://bucket/folder/name.tar", url)
	}
	place, ok := PlaceOf(trimmed[:cut], env)
	if !ok {
		return nil, fmt.Errorf("%s is no backup in a bucket: s3://bucket/folder/name.tar", url)
	}
	bucket, err := OpenBucket(ctx, place, nil)
	if err != nil {
		return nil, err
	}
	body, err := bucket.Get(ctx, trimmed[cut+1:])
	if err != nil {
		return nil, fmt.Errorf("%s could not be read: %w", url, err)
	}
	return body, nil
}
