package upload

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

func tempFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rec.tmp")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLocal(t *testing.T) {
	root := t.TempDir()
	up, err := New(nil, Defaults{LocalRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	src := tempFile(t, "hello")
	loc, err := up.Upload(context.Background(), src, "rooms/demo/a.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if loc != filepath.Join(root, "rooms", "demo", "a.mp4") {
		t.Fatalf("location %s", loc)
	}
	if b, _ := os.ReadFile(loc); string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("source not moved")
	}
	for _, bad := range []string{"../x.mp4", "a/../../x.mp4", ""} {
		if _, err := up.Upload(context.Background(), tempFile(t, "x"), bad); err == nil {
			t.Errorf("key %q accepted", bad)
		}
	}
	// ".." inside a name is fine.
	if _, err := up.Upload(context.Background(), tempFile(t, "x"), "a..b.mp4"); err != nil {
		t.Fatal(err)
	}
}

func TestS3(t *testing.T) {
	faker := gofakes3.New(s3mem.New(), gofakes3.WithAutoBucket(true))
	ts := httptest.NewServer(faker.Server())
	defer ts.Close()

	// The request names only the bucket; the worker's defaults fill in the rest.
	up, err := New(&protocol.S3Upload{Bucket: "recordings"}, Defaults{S3: &protocol.S3Upload{
		Endpoint: ts.URL, AccessKey: "AK", Secret: "SK", Region: "us-east-1", ForcePathStyle: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	src := tempFile(t, "segment data")
	loc, err := up.Upload(context.Background(), src, "/hls/demo/seg_00001.ts")
	if err != nil {
		t.Fatal(err)
	}
	if loc != "s3://recordings/hls/demo/seg_00001.ts" {
		t.Fatalf("location %s", loc)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("local copy kept")
	}

	cl, _ := minio.New(ts.Listener.Addr().String(), &minio.Options{Creds: credentials.NewStaticV4("AK", "SK", ""), BucketLookup: minio.BucketLookupPath, Region: "us-east-1"})
	obj, err := cl.GetObject(context.Background(), "recordings", "hls/demo/seg_00001.ts", minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(obj)
	if err != nil || string(b) != "segment data" {
		t.Fatalf("object: %q %v", b, err)
	}
	st, _ := obj.Stat()
	if st.ContentType != "video/mp2t" {
		t.Fatalf("content type %q", st.ContentType)
	}
}

func TestMergeKeepsRequestCredentials(t *testing.T) {
	m := merge(&protocol.S3Upload{Bucket: "b", AccessKey: "mine", Secret: "s"}, &protocol.S3Upload{AccessKey: "default", Secret: "d", Endpoint: "e"})
	if m.AccessKey != "mine" || m.Endpoint != "e" {
		t.Fatalf("%+v", m)
	}
}
