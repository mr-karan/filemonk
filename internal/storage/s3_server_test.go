package storage

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

// multipartContent fills two parts and leaves a third one short.
var multipartContent = sync.OnceValue(func() []byte {
	content := make([]byte, 2*defaultPartSize+1<<20+3)
	_, _ = rand.Read(content)
	return content
})

// stream hides the random access of a bytes.Reader. The server stores uploads
// from a stream.
func stream(content []byte) io.Reader {
	return io.MultiReader(bytes.NewReader(content))
}

// s3ServerURL is the server from docker-compose.yml.
func s3ServerURL(t *testing.T) string {
	t.Helper()
	endpoint := os.Getenv("TEST_S3_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_S3_ENDPOINT is not set, so CI would not test the S3 backend")
		}
		t.Skip("set TEST_S3_ENDPOINT to test the S3 backend against a real server")
	}
	// Go reuses the result of a passing test until a file that the test looked
	// at changes. This file sets the version of the server.
	if _, err := os.Stat("../../docker-compose.yml"); err != nil {
		t.Fatal(err)
	}
	return endpoint
}

func s3ServerBackend(t *testing.T, endpoint string) *S3Backend {
	t.Helper()
	backend, err := NewS3Backend(t.Context(), S3Config{
		Endpoint: endpoint, Region: "us-east-1", Bucket: "filemonk",
		AccessKeyID: "filemonk", SecretAccessKey: "devpassword", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

// s3BackendBehind reaches the real server through handle, which passes a
// request on by calling server. The Host header stays, because it is signed.
func s3BackendBehind(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, server http.Handler)) *S3Backend {
	t.Helper()
	target, err := url.Parse(s3ServerURL(t))
	if err != nil {
		t.Fatal(err)
	}
	server := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle(w, r, server)
	}))
	t.Cleanup(proxy.Close)
	return s3ServerBackend(t, proxy.URL)
}

func newS3TestKey(t *testing.T, backend *S3Backend) string {
	t.Helper()
	key := NewObjectKey(uuid.New())
	t.Cleanup(func() {
		if err := backend.Delete(context.Background(), key); err != nil {
			t.Errorf("remove the test object: %v", err)
		}
	})
	return key
}

func unfinishedUploads(t *testing.T, backend *S3Backend, key string) int {
	t.Helper()
	uploads, err := backend.client.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{
		Bucket: aws.String(backend.bucket), Prefix: aws.String(key),
	})
	if err != nil {
		t.Fatal(err)
	}
	return len(uploads.Uploads)
}

func requireS3Object(t *testing.T, backend *S3Backend, key string, want []byte) {
	t.Helper()
	object, err := backend.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(object)
	if err := errors.Join(err, object.Close()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the stored object has %d bytes that differ from the %d bytes sent", len(got), len(want))
	}
	if n := unfinishedUploads(t, backend, key); n != 0 {
		t.Errorf("%d unfinished uploads remain beside the object", n)
	}
}

func requireNoS3Object(t *testing.T, backend *S3Backend, key string) {
	t.Helper()
	if exists, err := backend.Exists(t.Context(), key); err != nil || exists {
		t.Errorf("object exists = %v, %v, want none", exists, err)
	}
	if n := unfinishedUploads(t, backend, key); n != 0 {
		t.Errorf("%d unfinished uploads remain, and their parts use space that nothing frees", n)
	}
}

// multipartETag is the checksum S3 defines for an object sent in parts.
func multipartETag(content []byte, partSize int) string {
	var sums []byte
	parts := 0
	for ; len(content) > 0; parts++ {
		part := content[:min(partSize, len(content))]
		sum := md5.Sum(part)
		sums = append(sums, sum[:]...)
		content = content[len(part):]
	}
	return fmt.Sprintf(`"%x-%d"`, md5.Sum(sums), parts)
}

func TestS3MultipartUpload(t *testing.T) {
	backend := s3ServerBackend(t, s3ServerURL(t))
	content := multipartContent()
	size := int64(len(content))

	// Put reads from the current position of a file.
	file := bytes.NewReader(append([]byte("already read"), content...))
	if _, err := file.Seek(-size, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body io.Reader
	}{
		{"a file", file},
		{"a stream", stream(content)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := newS3TestKey(t, backend)
			if err := backend.Put(t.Context(), key, tc.body, size, "video/mp4"); err != nil {
				t.Fatal(err)
			}
			requireS3Object(t, backend, key, content)

			head, err := backend.client.HeadObject(t.Context(), &s3.HeadObjectInput{
				Bucket: aws.String(backend.bucket), Key: aws.String(key),
			})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := aws.ToString(head.ETag), multipartETag(content, defaultPartSize); got != want {
				t.Errorf("ETag = %s, want %s", got, want)
			}
			if got := aws.ToString(head.ContentType); got != "video/mp4" {
				t.Errorf("content type = %q, want video/mp4", got)
			}
		})
	}
}

func TestS3MultipartCopy(t *testing.T) {
	backend := s3ServerBackend(t, s3ServerURL(t))
	content := multipartContent()
	source, key := newS3TestKey(t, backend), newS3TestKey(t, backend)
	if err := backend.Put(t.Context(), source, bytes.NewReader(content), int64(len(content)), ""); err != nil {
		t.Fatal(err)
	}
	// Copy uses parts only above 5 GiB.
	if err := backend.copyMultipart(t.Context(), copySourceFor(backend.bucket, source), key, int64(len(content)), ""); err != nil {
		t.Fatal(err)
	}
	requireS3Object(t, backend, key, content)
}

func isPart2(r *http.Request) bool { return r.URL.Query().Get("partNumber") == "2" }

func isCompletion(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Query().Has("uploadId")
}

func TestS3MultipartUploadRetriesAfterOneFailure(t *testing.T) {
	refused := func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	// The server has done the work, but the client cannot know.
	replyLost := func(_ http.ResponseWriter, r *http.Request, server http.Handler) {
		server.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	}
	content := multipartContent()
	for _, tc := range []struct {
		name  string
		fails func(*http.Request) bool
		fault func(http.ResponseWriter, *http.Request, http.Handler)
	}{
		{"a refused part", isPart2, refused},
		{"a stored part whose reply is lost", isPart2, replyLost},
		{"a completion whose reply is lost", isCompletion, replyLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			backend := s3BackendBehind(t, func(w http.ResponseWriter, r *http.Request, server http.Handler) {
				if tc.fails(r) && calls.Add(1) == 1 {
					tc.fault(w, r, server)
					return
				}
				server.ServeHTTP(w, r)
			})
			key := newS3TestKey(t, backend)
			if err := backend.Put(t.Context(), key, stream(content), int64(len(content)), ""); err != nil {
				t.Fatal(err)
			}
			if got := calls.Load(); got != 2 {
				t.Errorf("the failed request was sent %d times, want 2", got)
			}
			requireS3Object(t, backend, key, content)
		})
	}
}

func TestS3UploadOfADisconnectedClientLeavesNothing(t *testing.T) {
	backend := s3ServerBackend(t, s3ServerURL(t))
	content := multipartContent()
	// net/http ends the body of a disconnected client with the error that
	// io.ReadFull returns for a short last part.
	body := io.MultiReader(stream(content[:defaultPartSize+1]), iotest.ErrReader(io.ErrUnexpectedEOF))
	key := newS3TestKey(t, backend)
	if err := backend.Put(t.Context(), key, body, int64(len(content)), ""); err == nil {
		t.Error("Put reported success")
	}
	requireNoS3Object(t, backend, key)
}

func TestS3StoppedMultipartTransferLeavesNothing(t *testing.T) {
	direct := s3ServerBackend(t, s3ServerURL(t))
	content := multipartContent()
	size := int64(len(content))
	source := newS3TestKey(t, direct)
	if err := direct.Put(t.Context(), source, bytes.NewReader(content), size, ""); err != nil {
		t.Fatal(err)
	}
	upload := func(ctx context.Context, backend *S3Backend, key string) error {
		return backend.Put(ctx, key, stream(content), size, "")
	}
	duplicate := func(ctx context.Context, backend *S3Backend, key string) error {
		return backend.copyMultipart(ctx, copySourceFor(backend.bucket, source), key, size, "")
	}

	for _, tc := range []struct {
		name      string
		transfer  func(context.Context, *S3Backend, string) error
		others    int // parts stored before part 2 fails
		cancelled bool
	}{
		{"a refused part of an upload", upload, 1, false},
		{"a cancelled upload", upload, 1, true},
		{"a refused part of a copy", duplicate, 2, false},
		{"a cancelled copy", duplicate, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stored sync.WaitGroup
			stored.Add(tc.others)
			reached, refuse := make(chan struct{}), make(chan struct{})
			backend := s3BackendBehind(t, func(w http.ResponseWriter, r *http.Request, server http.Handler) {
				if !isPart2(r) {
					server.ServeHTTP(w, r)
					if r.URL.Query().Has("partNumber") {
						stored.Done()
					}
					return
				}
				// The server notices a client that leaves only after it has read the body.
				_, _ = io.Copy(io.Discard, r.Body)
				stored.Wait()
				close(reached)
				select {
				case <-refuse:
					w.WriteHeader(http.StatusForbidden)
				case <-r.Context().Done():
				}
			})
			key := newS3TestKey(t, direct)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.transfer(ctx, backend, key) }()

			select {
			case <-reached:
			case err := <-done:
				t.Fatalf("the transfer ended before part 2 failed: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("the transfer never reached part 2")
			}
			if n := unfinishedUploads(t, direct, key); n != 1 {
				t.Fatalf("the server lists %d unfinished uploads during the transfer, want 1", n)
			}
			if tc.cancelled {
				cancel()
			} else {
				close(refuse)
			}
			if err := <-done; err == nil {
				t.Error("the transfer reported success")
			}
			requireNoS3Object(t, direct, key)
		})
	}
}
