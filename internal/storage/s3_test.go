package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestPartSizeFor(t *testing.T) {
	const gib = int64(1) << 30

	tests := []struct {
		name string
		size int64
		want int64
	}{
		{"unknown length falls back to the default", -1, defaultPartSize},
		{"zero length falls back to the default", 0, defaultPartSize},
		{"small object uses the default", 100 << 20, defaultPartSize},
		{"the 10 GiB server limit still fits in default parts", 10 * gib, defaultPartSize},
		// 10,000 x 16 MiB is 156.25 GiB, so just past it the size has to grow.
		{"beyond the part ceiling the size doubles", 200 * gib, 2 * defaultPartSize},
		{"and keeps doubling", 1000 * gib, 8 * defaultPartSize},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := partSizeFor(tc.size); got != tc.want {
				t.Fatalf("partSizeFor(%d) = %d, want %d", tc.size, got, tc.want)
			}
		})
	}
}

// A part size that leaves an object needing more than 10,000 parts is rejected
// by S3 at completion time, which is the worst possible moment to find out.
func TestPartSizeForStaysUnderTheCeiling(t *testing.T) {
	sizes := []int64{
		1,
		defaultPartSize + 1,
		10 << 30,
		5 << 40, // 5 TiB, the largest object S3 will store
	}

	for _, size := range sizes {
		partSize := partSizeFor(size)
		if partSize < 5<<20 {
			t.Fatalf("partSizeFor(%d) = %d, below the 5 MiB minimum S3 accepts", size, partSize)
		}
		if parts := (size + partSize - 1) / partSize; parts > maxParts {
			t.Fatalf("partSizeFor(%d) = %d needs %d parts, over the %d limit", size, partSize, parts, maxParts)
		}
	}
}

func TestNormalizeEndpoint(t *testing.T) {
	tests := []struct {
		name       string
		endpoint   string
		disableSSL bool
		want       string
	}{
		{"empty stays empty so the region resolves it", "", false, ""},
		{"empty stays empty even with ssl disabled", "", true, ""},
		{"a bare host gets https", "minio.internal:9000", false, "https://minio.internal:9000"},
		{"a bare host gets http when ssl is disabled", "minio.internal:9000", true, "http://minio.internal:9000"},
		{"an explicit scheme is left alone", "https://s3.example.com", false, "https://s3.example.com"},
		{"an explicit scheme wins over disable_ssl", "https://s3.example.com", true, "https://s3.example.com"},
		{"an explicit http scheme is left alone", "http://localhost:9000", false, "http://localhost:9000"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeEndpoint(tc.endpoint, tc.disableSSL); got != tc.want {
				t.Fatalf("normalizeEndpoint(%q, %v) = %q, want %q", tc.endpoint, tc.disableSSL, got, tc.want)
			}
		})
	}
}

func TestCopySourceFor(t *testing.T) {
	tests := []struct {
		name string
		key  string
		want string
	}{
		{
			name: "ordinary key is unchanged apart from the prefix",
			key:  "proj/folder/id/report.pdf",
			want: "/bucket/proj/folder/id/report.pdf",
		},
		{
			// Storage keys end in the user's filename, and spaces are ordinary.
			name: "spaces are escaped",
			key:  "proj/id/quarterly report.pdf",
			want: "/bucket/proj/id/quarterly%20report.pdf",
		},
		{
			// Unescaped, "?" and "#" truncate the source key.
			name: "query and fragment markers are escaped",
			key:  "proj/id/what#now?.txt",
			want: "/bucket/proj/id/what%23now%3F.txt",
		},
		{
			// url.PathEscape leaves "+" alone; S3 reads it as a space.
			name: "plus is escaped by hand",
			key:  "proj/id/a+b.txt",
			want: "/bucket/proj/id/a%2Bb.txt",
		},
		{
			name: "separators survive",
			key:  "a/b/c",
			want: "/bucket/a/b/c",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := copySourceFor("bucket", tc.key); got != tc.want {
				t.Fatalf("copySourceFor(bucket, %q) = %q, want %q", tc.key, got, tc.want)
			}
		})
	}
}

func TestIsS3NotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil is not a miss", nil, false},
		{"NoSuchKey", &types.NoSuchKey{}, true},
		{"NotFound", &types.NotFound{}, true},
		{"NoSuchUpload", &types.NoSuchUpload{}, true},
		{"wrapped NoSuchKey", fmt.Errorf("get object: %w", &types.NoSuchKey{}), true},
		{"an unrelated failure is not a miss", errors.New("connection reset by peer"), false},
		{
			// The old substring match said "does not exist" for anything whose
			// text happened to contain 404, which reads to the caller as a file
			// that was never there.
			name: "a throttle mentioning 404 bytes is not a miss",
			err:  errors.New("SlowDown: request 404 rate exceeded"),
			want: false,
		},
		{
			name: "a key containing NotFound is not a miss",
			err:  errors.New(`failed to head S3 object "proj/id/NotFound.txt": timeout`),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isS3NotFound(tc.err); got != tc.want {
				t.Fatalf("isS3NotFound(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestAbortMultipartUploadIsIdempotent(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusNoContent)
		case 2:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchUpload</Code><Message>upload does not exist</Message></Error>`)
		case 3:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
		}
	}))
	defer server.Close()

	backend, err := NewS3Backend(context.Background(), S3Config{
		Endpoint:        server.URL,
		Region:          "us-east-1",
		Bucket:          "filemonk",
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		ForcePathStyle:  true,
		PresignExpiry:   time.Hour,
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	ctx := context.Background()
	if err := backend.AbortMultipartUpload(ctx, "projects/demo.bin", "upload-1"); err != nil {
		t.Fatalf("initial abort failed: %v", err)
	}
	if err := backend.AbortMultipartUpload(ctx, "projects/demo.bin", "upload-1"); err != nil {
		t.Fatalf("retry after an already-completed abort failed: %v", err)
	}
	if err := backend.AbortMultipartUpload(ctx, "projects/demo.bin", "upload-1"); err != nil {
		t.Fatalf("retry with a status-only 404 failed: %v", err)
	}

	if err := backend.AbortMultipartUpload(ctx, "projects/demo.bin", "upload-1"); err == nil {
		t.Fatal("the code swallowed a genuine access error")
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("abort requests = %d, want 4", got)
	}
}

func TestS3BucketCheckRejectsForbidden(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
	}))
	defer server.Close()

	_, err := NewS3Backend(context.Background(), S3Config{
		Endpoint:        server.URL,
		Region:          "us-east-1",
		Bucket:          "filemonk",
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		ForcePathStyle:  true,
	})
	if err == nil {
		t.Fatal("accepted a forbidden bucket as usable")
	}
}

func TestClampExpiry(t *testing.T) {
	b := &S3Backend{presignExpiry: 2 * time.Hour}

	if got := b.clampExpiry(0); got != b.presignExpiry {
		t.Fatalf("clampExpiry(0) = %v, want the configured default %v", got, b.presignExpiry)
	}
	if got := b.clampExpiry(-1); got != b.presignExpiry {
		t.Fatalf("clampExpiry(-1) = %v, want the configured default %v", got, b.presignExpiry)
	}
	if got := b.clampExpiry(maxPresignExpiry * 2); got != maxPresignExpiry {
		t.Fatalf("clampExpiry(14d) = %v, want the SigV4 ceiling %v", got, maxPresignExpiry)
	}
	if got := b.clampExpiry(maxPresignExpiry); got != maxPresignExpiry {
		t.Fatalf("clampExpiry(7d) = %v, want %v", got, maxPresignExpiry)
	}
}

// S3Backend must keep satisfying both interfaces: the TUS handler type-asserts
// for MultipartBackend and silently falls back to a non-resumable path if the
// assertion stops holding.
var (
	_ Backend           = (*S3Backend)(nil)
	_ MultipartBackend  = (*S3Backend)(nil)
	_ ExpiringPresigner = (*S3Backend)(nil)
)

// TestPresignedURLsUseThePublicEndpoint covers a URL that was correct for the
// server and useless for the browser it was handed to.
//
// When the store is a container on a private network, the server reaches it at
// http://minio:9000 — a name only that network resolves. Presigning against
// the same endpoint produced download links pointing at a host the browser
// could not look up, so every download from an S3-backed project failed with a
// DNS error rather than anything that named the cause.
//
// SigV4 signs the Host header, so the URL cannot be rewritten after the fact;
// it has to be signed against the host the browser will send. Presigning is
// local computation, so this needs no store to run against.
func TestPresignedURLsUseThePublicEndpoint(t *testing.T) {
	ctx := context.Background()

	backend, err := NewS3Backend(ctx, S3Config{
		Endpoint:        "http://minio:9000",
		PublicEndpoint:  "http://localhost:9000",
		Region:          "us-east-1",
		Bucket:          "filemonk",
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		ForcePathStyle:  true,
		PresignExpiry:   time.Hour,
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	url, err := backend.GetPresignedURL(ctx, "some/object.jpg", "holiday snap.jpg", time.Hour)
	if err != nil {
		t.Fatalf("presign failed: %v", err)
	}

	if !strings.Contains(url, "localhost:9000") {
		t.Errorf("presigned URL = %q\nwant it to address localhost:9000 — a URL "+
			"pointing at the internal hostname cannot be opened by a browser", url)
	}
	if strings.Contains(url, "minio:9000") {
		t.Errorf("presigned URL still names the internal host: %q", url)
	}

	// And with no public endpoint the internal one is used, which is correct
	// when they are the same host.
	plain, err := NewS3Backend(ctx, S3Config{
		Endpoint:        "http://storage.example.com",
		Region:          "us-east-1",
		Bucket:          "filemonk",
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		ForcePathStyle:  true,
		PresignExpiry:   time.Hour,
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	url, err = plain.GetPresignedURL(ctx, "some/object.jpg", "holiday snap.jpg", time.Hour)
	if err != nil {
		t.Fatalf("presign failed: %v", err)
	}
	if !strings.Contains(url, "storage.example.com") {
		t.Errorf("presigned URL = %q, want the configured endpoint", url)
	}
}

// TestPresignedURLCarriesTheFilename covers the one chance there is to say what
// a download is called.
//
// The browser is redirected straight to the object store, so nothing this
// application sets afterwards is seen. Without the disposition inside the
// signature the store answers with none, and the browser displays the file
// instead of saving it — or saves it under the storage key, which is opaque.
// Local storage streams through a handler that sets the header itself, so this
// only ever showed on an S3-backed instance, which is to say in production.
func TestPresignedURLCarriesTheFilename(t *testing.T) {
	ctx := context.Background()

	// Presigning is local computation, so this needs no store to run against.
	backend, err := NewS3Backend(ctx, S3Config{
		Endpoint:        "http://minio:9000",
		PublicEndpoint:  "http://localhost:9000",
		Region:          "us-east-1",
		Bucket:          "filemonk",
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		ForcePathStyle:  true,
		PresignExpiry:   time.Hour,
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	url, err := backend.GetPresignedURL(ctx, "some/object.bin", `quarterly "report".pdf`, time.Hour)
	if err != nil {
		t.Fatalf("presign failed: %v", err)
	}

	if !strings.Contains(url, "response-content-disposition") {
		t.Fatalf("the presigned URL says nothing about how to save the file:\n%s", url)
	}

	// The name survives, and a quote in it does not end the parameter early.
	decoded, err := neturl.QueryUnescape(url)
	if err != nil {
		t.Fatalf("could not decode the URL: %v", err)
	}
	if !strings.Contains(decoded, "attachment") {
		t.Errorf("not marked as an attachment:\n%s", decoded)
	}
	if !strings.Contains(decoded, "report") {
		t.Errorf("the filename did not survive:\n%s", decoded)
	}
}

// TestAttachmentDispositionQuotesSafely covers the header the handlers used to
// build by concatenation.
func TestAttachmentDispositionQuotesSafely(t *testing.T) {
	for _, tc := range []struct{ name, filename, wantContains string }{
		{"plain", "report.pdf", "report.pdf"},
		{"spaces", "my report.pdf", `"my report.pdf"`},
		{"a quote, which used to end the parameter early", `a".txt`, `\"`},
		{"non-ascii is encoded rather than dropped", "रिपोर्ट.pdf", "filename*"},
		{"no name at all", "", "attachment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := AttachmentDisposition(tc.filename)
			if !strings.HasPrefix(got, "attachment") {
				t.Fatalf("AttachmentDisposition(%q) = %q, which is not an attachment", tc.filename, got)
			}
			if !strings.Contains(got, tc.wantContains) {
				t.Errorf("AttachmentDisposition(%q) = %q, want it to contain %q",
					tc.filename, got, tc.wantContains)
			}
		})
	}
}
