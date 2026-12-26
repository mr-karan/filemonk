package storage

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A part size that leaves an object needing more than 10,000 parts is rejected
// by S3 at completion time, which is the worst possible moment to find out.
func TestPartSizeForStaysUnderTheCeiling(t *testing.T) {
	sizes := []int64{
		1,
		16<<20 + 1,
		10 << 30,
		5 << 40, // 5 TiB, the largest object S3 will store
	}

	for _, size := range sizes {
		partSize := partSizeFor(size)
		if partSize < 5<<20 {
			t.Fatalf("partSizeFor(%d) = %d, below the 5 MiB minimum S3 accepts", size, partSize)
		}
		if parts := (size + partSize - 1) / partSize; parts > 10000 {
			t.Fatalf("partSizeFor(%d) = %d needs %d parts, over the 10000 limit", size, partSize, parts)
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
			if got := NormalizeEndpoint(tc.endpoint, tc.disableSSL); got != tc.want {
				t.Fatalf("NormalizeEndpoint(%q, %v) = %q, want %q", tc.endpoint, tc.disableSSL, got, tc.want)
			}
		})
	}
}

func TestS3CopyEscapesTheSourceKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Length", "5")
		case r.Method == http.MethodPut && r.URL.Path == "/bucket/destination":
			want := "/bucket/dir/quarterly%20report%2B%23%3F.pdf"
			if got := r.Header.Get("X-Amz-Copy-Source"); got != want {
				t.Errorf("X-Amz-Copy-Source = %q, want %q", got, want)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"copy"</ETag></CopyObjectResult>`)
		default:
			t.Errorf("unexpected S3 request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	backend, err := NewS3Backend(t.Context(), S3Config{
		Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket",
		AccessKeyID: "test", SecretAccessKey: "test", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Copy(t.Context(), "dir/quarterly report+#?.pdf", "destination"); err != nil {
		t.Fatal(err)
	}
}

func TestS3ExistsDistinguishesMissingObjectsFromAccessFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bucket/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/bucket/NotFound-404.txt":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	backend, err := NewS3Backend(t.Context(), S3Config{
		Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket",
		AccessKeyID: "test", SecretAccessKey: "test", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key             string
		exists, wantErr bool
	}{
		{"present", true, false},
		{"missing", false, false},
		{"NotFound-404.txt", false, true},
	} {
		exists, err := backend.Exists(t.Context(), tc.key)
		if exists != tc.exists || (err != nil) != tc.wantErr {
			t.Errorf("Exists(%q) = %v, %v, want exists=%v and error=%v", tc.key, exists, err, tc.exists, tc.wantErr)
		}
	}
}

func TestS3ListReadsEveryPage(t *testing.T) {
	first, last := NewObjectKey(uuid.New()), NewUploadBlockKey(uuid.New())
	const entry = `<Contents><Key>%s</Key><Size>5</Size><LastModified>2026-01-02T03:04:05.000Z</LastModified></Contents>`
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return
		}
		requests++
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Get("continuation-token") == "" {
			_, _ = fmt.Fprintf(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>more</NextContinuationToken>`+
				entry+entry+`</ListBucketResult>`, first, "backup/notes.txt")
			return
		}
		_, _ = fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated>`+entry+`</ListBucketResult>`, last)
	}))
	defer server.Close()

	backend, err := NewS3Backend(t.Context(), S3Config{
		Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket",
		AccessKeyID: "test", SecretAccessKey: "test", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []Object
	if err := backend.List(t.Context(), func(objects []Object) error {
		got = append(got, objects...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	modified := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	want := []Object{{first, 5, modified}, {last, 5, modified}}
	if !slices.Equal(got, want) || requests != 2 {
		t.Errorf("List made %d requests and returned %v, want 2 and %v", requests, got, want)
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
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	ctx := context.Background()
	if err := backend.abortMultipart(ctx, "projects/demo.bin", "upload-1"); err != nil {
		t.Fatalf("initial abort failed: %v", err)
	}
	if err := backend.abortMultipart(ctx, "projects/demo.bin", "upload-1"); err != nil {
		t.Fatalf("retry after an already-completed abort failed: %v", err)
	}
	if err := backend.abortMultipart(ctx, "projects/demo.bin", "upload-1"); err != nil {
		t.Fatalf("retry with a status-only 404 failed: %v", err)
	}

	if err := backend.abortMultipart(ctx, "projects/demo.bin", "upload-1"); err == nil {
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
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	url, err := backend.GetPresignedURL(ctx, "some/object.jpg", "holiday snap.jpg", time.Hour)
	if err != nil {
		t.Fatalf("presign failed: %v", err)
	}

	if parsed, err := neturl.Parse(url); err != nil || parsed.Host != "localhost:9000" {
		t.Errorf("presigned URL = %q\nwant it to address localhost:9000 — a URL "+
			"pointing at the internal hostname cannot be opened by a browser", url)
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
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	url, err = plain.GetPresignedURL(ctx, "some/object.jpg", "holiday snap.jpg", time.Hour)
	if err != nil {
		t.Fatalf("presign failed: %v", err)
	}
	if parsed, err := neturl.Parse(url); err != nil || parsed.Host != "storage.example.com" {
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
		skipBucketCheck: true,
	})
	if err != nil {
		t.Fatalf("failed to build the backend: %v", err)
	}

	const filename = `quarterly "report".pdf`
	for _, tc := range []struct {
		expiry  time.Duration
		seconds string
	}{
		{time.Hour, "3600"},
		{7 * 24 * time.Hour, "604800"},
		{14 * 24 * time.Hour, "604800"},
	} {
		rawURL, err := backend.GetPresignedURL(ctx, "some/object.bin", filename, tc.expiry)
		if err != nil {
			t.Fatal(err)
		}
		u, err := neturl.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		query := u.Query()
		if got := query.Get("X-Amz-Expires"); got != tc.seconds {
			t.Errorf("expiry %v signed for %q seconds, want %s", tc.expiry, got, tc.seconds)
		}
		header := query.Get("response-content-disposition")
		disposition, params, err := mime.ParseMediaType(header)
		if err != nil || disposition != "attachment" || params["filename"] != filename {
			t.Errorf("signed disposition = %q, want attachment with filename %q", header, filename)
		}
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
