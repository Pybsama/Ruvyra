// Package upload moves finished egress outputs to their destination: a
// directory on the worker (/out by default) or an S3-compatible bucket
// (Architecture §9).
package upload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Defaults apply when a request doesn't say where to upload.
type Defaults struct {
	// LocalRoot is the output directory for requests without s3.
	LocalRoot string
	// S3 fills empty fields of a request's s3 block (credentials, endpoint,
	// region), so requests can name only the bucket.
	S3 *protocol.S3Upload
}

// Uploader stores one file under a relative key.
type Uploader interface {
	// Upload copies localPath to key and returns its location (a path or s3:// URL).
	Upload(ctx context.Context, localPath, key string) (string, error)
}

// New returns the uploader for an output's s3 block (nil = local).
func New(s3 *protocol.S3Upload, d Defaults) (Uploader, error) {
	if s3 == nil {
		root := d.LocalRoot
		if root == "" {
			root = "/out"
		}
		return &Local{Root: root}, nil
	}
	return NewS3(merge(s3, d.S3))
}

func merge(req, def *protocol.S3Upload) *protocol.S3Upload {
	out := *req
	if def == nil {
		return &out
	}
	if out.AccessKey == "" && out.Secret == "" {
		out.AccessKey, out.Secret = def.AccessKey, def.Secret
	}
	if out.Endpoint == "" {
		out.Endpoint = def.Endpoint
		out.ForcePathStyle = out.ForcePathStyle || def.ForcePathStyle
	}
	if out.Region == "" {
		out.Region = def.Region
	}
	if out.Bucket == "" {
		out.Bucket = def.Bucket
	}
	return &out
}

// Local writes into a directory.
type Local struct{ Root string }

// Upload moves (or copies across filesystems) the file under Root.
func (l *Local) Upload(_ context.Context, localPath, key string) (string, error) {
	dst, err := l.target(key)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(localPath, dst); err == nil {
		return dst, nil
	}
	if err := copyFile(localPath, dst); err != nil {
		return "", err
	}
	_ = os.Remove(localPath)
	return dst, nil
}

func (l *Local) target(key string) (string, error) {
	for _, seg := range strings.Split(filepath.ToSlash(key), "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid output key %q", key)
		}
	}
	clean := path.Clean("/" + filepath.ToSlash(key))
	if clean == "/" {
		return "", fmt.Errorf("invalid output key %q", key)
	}
	return filepath.Join(l.Root, filepath.FromSlash(strings.TrimPrefix(clean, "/"))), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// S3 uploads to a bucket (multipart for large files).
type S3 struct {
	client *minio.Client
	bucket string
}

// NewS3 creates an S3 uploader. Endpoint may be host[:port] or a URL;
// http:// endpoints connect without TLS. Without an endpoint, AWS S3 is used.
func NewS3(c *protocol.S3Upload) (*S3, error) {
	if c.Bucket == "" {
		return nil, errors.New("s3 bucket is required")
	}
	endpoint, secure := "s3.amazonaws.com", true
	if c.Endpoint != "" {
		endpoint = c.Endpoint
		if u, err := url.Parse(c.Endpoint); err == nil && u.Host != "" {
			endpoint, secure = u.Host, u.Scheme != "http"
		}
	} else if c.Region != "" {
		endpoint = "s3." + c.Region + ".amazonaws.com"
	}
	opts := &minio.Options{Secure: secure, Region: c.Region}
	if c.AccessKey != "" || c.Secret != "" {
		opts.Creds = credentials.NewStaticV4(c.AccessKey, c.Secret, "")
	} else {
		opts.Creds = credentials.NewEnvAWS()
	}
	if c.ForcePathStyle {
		opts.BucketLookup = minio.BucketLookupPath
	}
	cl, err := minio.New(endpoint, opts)
	if err != nil {
		return nil, err
	}
	return &S3{client: cl, bucket: c.Bucket}, nil
}

// Upload puts the file and removes the local copy.
func (s *S3) Upload(ctx context.Context, localPath, key string) (string, error) {
	key = strings.TrimLeft(filepath.ToSlash(key), "/")
	ct := mime.TypeByExtension(path.Ext(key))
	switch path.Ext(key) {
	case ".m3u8":
		ct = "application/vnd.apple.mpegurl"
	case ".ts":
		ct = "video/mp2t"
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	if _, err := s.client.FPutObject(ctx, s.bucket, key, localPath, minio.PutObjectOptions{ContentType: ct}); err != nil {
		return "", fmt.Errorf("s3 upload %s: %w", key, err)
	}
	_ = os.Remove(localPath)
	return "s3://" + s.bucket + "/" + key, nil
}
