package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/mr-karan/filemonk/internal/metrics"
)

const (
	// s3BackendLabel is the value used for the "backend" metric label.
	s3BackendLabel = "s3"

	// maxSingleObjectSize is the ceiling S3 puts on a single PutObject and on a
	// single CopyObject. The server accepts files up to 10 GiB, so both limits
	// are reachable from an ordinary upload and both need a multipart path.
	maxSingleObjectSize = 5 << 30

	// defaultPartSize also doubles as the threshold for switching to multipart:
	// below it a single request beats the three round trips multipart costs.
	// 16 MiB keeps a 10 GiB file at 640 parts while staying small enough that
	// re-sending a failed part is cheap.
	defaultPartSize = 16 << 20

	// maxParts is the number of parts S3 allows in one multipart upload.
	maxParts = 10000

	// partConcurrency is how many parts of one object are in flight at once.
	// Four saturates a typical link without letting a single large upload
	// monopolise the connection pool that every other request shares.
	partConcurrency = 4

	// maxPresignExpiry is the ceiling SigV4 puts on X-Amz-Expires. Signing a
	// longer lifetime succeeds; S3 then rejects the URL when someone clicks it,
	// so the misconfiguration shows up as a broken download rather than as a
	// startup error.
	maxPresignExpiry = 7 * 24 * time.Hour

	// bucketCheckTimeout bounds the startup reachability probe.
	bucketCheckTimeout = 15 * time.Second

	// abortTimeout bounds the cleanup of a multipart upload that failed.
	abortTimeout = 30 * time.Second
)

// S3Backend implements Backend and MultipartBackend using an S3-compatible object store.
type S3Backend struct {
	client        *s3.Client
	presignClient *s3.PresignClient
	bucket        string
	presignExpiry time.Duration

	// downloadedBytes is resolved once because WithLabelValues takes a lock and
	// hashes the label set, and the download counter is touched on every Read
	// of every object.
	downloadedBytes *metrics.Counter
	uploadedBytes   *metrics.Counter
}

// S3Config holds the options needed to connect to an S3-compatible bucket.
type S3Config struct {
	Endpoint string
	// PublicEndpoint is where a *browser* reaches the store, when that differs
	// from where this process does.
	//
	// It differs whenever the store is a container on a private network: the
	// server talks to http://minio:9000, which is a name only Docker can
	// resolve, and a presigned URL built against it is useless the moment it
	// leaves the process. SigV4 signs the Host header, so the URL cannot simply
	// be rewritten afterwards — it has to be signed against the host the
	// browser will actually send. Hence a second client.
	PublicEndpoint  string
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	ForcePathStyle  bool
	DisableSSL      bool
	PresignExpiry   time.Duration

	// skipBucketCheck omits the startup HeadBucket. Unexported so only this
	// package can set it: presigning is local computation and worth testing
	// without a live store, but a running server must never skip the check that
	// tells it whether its bucket is reachable at all.
	skipBucketCheck bool
}

// NewS3Backend creates a new S3Backend and validates the connection by checking
// that the bucket exists and is accessible.
func NewS3Backend(ctx context.Context, cfg S3Config) (*S3Backend, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("s3 bucket is required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.PresignExpiry == 0 {
		cfg.PresignExpiry = time.Hour
	}

	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithHTTPClient(newS3HTTPClient()),

		// Nothing above this layer retries a storage call, so this is the only
		// place a transient 5xx or a 503 SlowDown gets a second chance. The
		// SDK's default of three attempts is thin for an object store under
		// load; the backoff cap keeps a retry storm from turning a slow bucket
		// into slow requests for everyone waiting on a connection.
		awsconfig.WithRetryer(func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 5
				o.MaxBackoff = 5 * time.Second
			})
		}),

		// The SDK computes a CRC32 on every upload by default and validates one
		// on every download. Three separate things go wrong with that here:
		//
		//  1. Presigned PUT URLs come back with a signed x-amz-checksum-crc32
		//     header. A browser uploading to that URL does not send the header,
		//     so the signature never matches and direct uploads fail outright.
		//  2. Over plain HTTP the SDK cannot use a streaming trailer, and a
		//     non-seekable body — which is what every upload arriving from an
		//     HTTP request is — is rejected before it leaves the process.
		//  3. Over HTTPS it switches the body to aws-chunked with a trailing
		//     checksum, which several S3-compatible stores do not implement.
		//
		// WhenRequired leaves the checksum on for the operations that genuinely
		// need one and off everywhere else. The upload handlers hash every byte
		// themselves and store the digest on the file row.
		//
		// Note that nothing currently re-reads an object to compare it against
		// that digest — the reconciler only checks existence. The stored
		// checksum is a record of what was received, not a periodic integrity
		// check, and this comment used to claim otherwise.
		awsconfig.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
		awsconfig.WithResponseChecksumValidation(aws.ResponseChecksumValidationWhenRequired),
	}

	// Static credentials when configured, otherwise the default chain, which is
	// how this runs in production: environment, IRSA, or instance profile.
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	var s3Opts []func(*s3.Options)
	if endpoint := normalizeEndpoint(cfg.Endpoint, cfg.DisableSSL); endpoint != "" {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(endpoint)
		})
	}
	if cfg.ForcePathStyle {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.UsePathStyle = true
		})
	}

	client := s3.NewFromConfig(awsCfg, s3Opts...)

	// Presigning uses the public endpoint when one is configured, so the
	// signature covers the host the browser will send.
	presignSource := client
	if public := normalizeEndpoint(cfg.PublicEndpoint, cfg.DisableSSL); public != "" {
		publicOpts := append([]func(*s3.Options){}, s3Opts...)
		publicOpts = append(publicOpts, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(public)
		})
		presignSource = s3.NewFromConfig(awsCfg, publicOpts...)
	}

	b := &S3Backend{
		client:          client,
		presignClient:   s3.NewPresignClient(presignSource),
		bucket:          cfg.Bucket,
		presignExpiry:   cfg.PresignExpiry,
		downloadedBytes: metrics.StorageBytesTransferred.WithLabelValues(s3BackendLabel, "download"),
		uploadedBytes:   metrics.StorageBytesTransferred.WithLabelValues(s3BackendLabel, "upload"),
	}

	if !cfg.skipBucketCheck {
		if err := b.checkBucket(ctx); err != nil {
			return nil, err
		}
	}

	return b, nil
}

// checkBucket confirms the bucket is reachable before the server starts
// serving. The constructor has always claimed to do this and never did, which
// meant a wrong bucket name or a credential without access first surfaced as a
// failed upload from a user, long after the deploy that caused it.
//
// A reachable endpoint is not enough. In particular, accepting any 403 here
// let a reverse proxy error page, an invalid credential, and a bucket policy
// that denies this application all look like a healthy backend. HeadBucket is
// the least destructive capability check S3 provides, so startup requires it
// to succeed and reports the store's actual error otherwise.
func (b *S3Backend) checkBucket(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, bucketCheckTimeout)
	defer cancel()

	_, err := b.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(b.bucket)})
	if err == nil {
		return nil
	}
	return fmt.Errorf("S3 bucket %q is not usable: %w", b.bucket, err)
}

// newS3HTTPClient builds the transport every S3 call shares.
//
// Go's default transport keeps two idle connections per host. Every request to
// a bucket goes to the same host, so beyond two concurrent transfers each one
// pays a fresh TCP and TLS handshake — the single biggest source of latency in
// a naive S3 client.
//
// HTTP/2 is deliberately off. S3 itself speaks HTTP/1.1, and where an
// S3-compatible front end does negotiate h2 (R2 sits behind Cloudflare)
// multiplexing multi-gigabyte bodies onto one connection reintroduces the
// head-of-line blocking that the connection pool exists to avoid.
func newS3HTTPClient() *http.Client {
	return &http.Client{
		// No Client.Timeout on purpose: it applies to the whole exchange
		// including the body, and would abort a legitimately slow transfer of a
		// large object. The bounds below all cover a stalled peer instead.
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          256,
			MaxIdleConnsPerHost:   256,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,

			// Bounds how long a request may wait for the server to say
			// anything, without capping how long the body may take.
			ResponseHeaderTimeout: 30 * time.Second,

			// 64 KiB buffers cut the syscall count roughly eightfold against
			// the 4 KiB default on the large sequential transfers that dominate
			// this workload.
			WriteBufferSize: 64 << 10,
			ReadBufferSize:  64 << 10,
		},
	}
}

// normalizeEndpoint turns a configured endpoint into the absolute URL the SDK
// needs. A bare host such as "s3.amazonaws.com" parses as a path with no
// scheme and no host, and endpoint resolution fails on it. This is also the
// only place disable_ssl has ever had an effect: the field was read from the
// config and then dropped on the floor.
func normalizeEndpoint(endpoint string, disableSSL bool) string {
	if endpoint == "" {
		return ""
	}
	if strings.Contains(endpoint, "://") {
		return endpoint
	}
	if disableSSL {
		return "http://" + endpoint
	}
	return "https://" + endpoint
}

// Put uploads an object to S3, switching to a multipart upload for anything
// larger than a single request can carry.
func (b *S3Backend) Put(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error {
	start := time.Now()
	written, err := b.put(ctx, key, reader, size, contentType)
	observeS3Op("put", start, err)
	if err == nil {
		b.uploadedBytes.AddInt64(written)
	}
	return err
}

func (b *S3Backend) put(ctx context.Context, key string, reader io.Reader, size int64, contentType string) (int64, error) {
	contentType = orOctetStream(contentType)

	// A negative size means the caller does not know the length, which rules
	// out a single request: ContentLength has to be declared or the SDK falls
	// back to chunked encoding that several S3-compatible stores reject.
	if size >= 0 && size <= defaultPartSize {
		if err := b.putSingle(ctx, key, reader, size, contentType); err != nil {
			return 0, err
		}
		return size, nil
	}
	return b.putMultipart(ctx, key, reader, size, contentType)
}

func (b *S3Backend) putSingle(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error {
	// Same rewind requirement as uploadPart: signing hashes the payload, and a
	// stream that cannot seek fails rather than degrading. Every caller here
	// passes a TeeReader or an HTTP body.
	seekable, err := seekableBody(reader, size)
	if err != nil {
		return fmt.Errorf("failed to buffer object %q: %w", key, err)
	}

	_, err = b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(b.bucket),
		Key:           aws.String(key),
		Body:          seekable,
		ContentType:   aws.String(contentType),
		ContentLength: aws.Int64(size),
	})
	if err != nil {
		return fmt.Errorf("failed to put S3 object %q: %w", key, err)
	}
	return nil
}

// putMultipart uploads a body too large for one request, cleaning up after
// itself on any failure.
func (b *S3Backend) putMultipart(ctx context.Context, key string, reader io.Reader, size int64, contentType string) (int64, error) {
	uploadID, err := b.createMultipart(ctx, key, contentType)
	if err != nil {
		return 0, err
	}

	completed := false
	defer func() {
		if !completed {
			b.abortQuietly(ctx, key, uploadID)
		}
	}()

	parts, written, err := b.uploadParts(ctx, key, uploadID, reader, size)
	if err != nil {
		return 0, err
	}

	// A body of unknown length that turned out to be empty. Multipart has no
	// way to express a zero-part upload, so the object goes up in one request
	// instead and the deferred abort clears the upload that was started for it.
	if len(parts) == 0 {
		return 0, b.putSingle(ctx, key, bytes.NewReader(nil), 0, contentType)
	}

	// A short read against a declared size would otherwise be completed as a
	// truncated object that every later check believes is whole.
	if size >= 0 && written != size {
		return 0, fmt.Errorf("size mismatch uploading %q: declared %d, read %d", key, size, written)
	}

	if err := b.completeMultipart(ctx, key, uploadID, parts); err != nil {
		return 0, err
	}
	completed = true

	return written, nil
}

// uploadParts sends the body as parts, concurrently when the reader supports
// random access and sequentially when it does not.
//
// The split is not arbitrary. The large uploads that matter here are TUS
// sessions finalising from a file already assembled on local disk: the whole
// body is available, so parts can be read from four offsets at once with no
// buffering whatsoever. A body arriving from an HTTP request has neither
// property — it reads forwards only, and its pace is set by the client sending
// it — so it goes up one part at a time through a single reused buffer.
func (b *S3Backend) uploadParts(ctx context.Context, key, uploadID string, reader io.Reader, size int64) ([]CompletedPart, int64, error) {
	partSize := partSizeFor(size)

	if ra, base, ok := randomAccess(reader, size); ok {
		count := int((size + partSize - 1) / partSize)
		parts, err := runParts(ctx, count, func(ctx context.Context, index int) (string, error) {
			offset := int64(index) * partSize
			length := min(partSize, size-offset)
			return b.uploadPart(ctx, key, uploadID, int32(index+1),
				io.NewSectionReader(ra, base+offset, length), length)
		})
		if err != nil {
			return nil, 0, err
		}
		return parts, size, nil
	}

	return b.uploadPartsSequentially(ctx, key, uploadID, reader, partSize)
}

func (b *S3Backend) uploadPartsSequentially(ctx context.Context, key, uploadID string, reader io.Reader, partSize int64) ([]CompletedPart, int64, error) {
	buf := make([]byte, partSize)

	var (
		parts   []CompletedPart
		written int64
	)
	for partNumber := int32(1); ; partNumber++ {
		n, err := io.ReadFull(reader, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, 0, fmt.Errorf("failed to read part %d of %q: %w", partNumber, key, err)
		}
		if n == 0 {
			return parts, written, nil
		}
		if int(partNumber) > maxParts {
			return nil, 0, fmt.Errorf("object %q exceeds the %d part limit", key, maxParts)
		}

		// bytes.Reader rather than the caller's stream: the SDK can only retry
		// a request whose body it can rewind, so handing it a bare io.Reader
		// silently turns off every retry configured above.
		etag, err := b.uploadPart(ctx, key, uploadID, partNumber, bytes.NewReader(buf[:n]), int64(n))
		if err != nil {
			return nil, 0, err
		}

		parts = append(parts, CompletedPart{PartNumber: partNumber, ETag: etag})
		written += int64(n)

		if int64(n) < partSize {
			return parts, written, nil
		}
	}
}

// randomAccess reports whether parts can be read straight out of reader at an
// offset, and from where.
//
// The current position matters: Put's contract says nothing about the reader
// starting at zero, and reading a part from offset 0 of a file the caller had
// already advanced would upload the wrong bytes without erroring.
func randomAccess(reader io.Reader, size int64) (io.ReaderAt, int64, bool) {
	if size <= 0 {
		return nil, 0, false
	}
	readerAt, ok := reader.(io.ReaderAt)
	if !ok {
		return nil, 0, false
	}
	seeker, ok := reader.(io.Seeker)
	if !ok {
		return nil, 0, false
	}
	base, err := seeker.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, 0, false
	}
	return readerAt, base, true
}

// runParts executes count part operations with a bounded number in flight and
// returns the completed parts in order.
func runParts(ctx context.Context, count int, do func(ctx context.Context, index int) (string, error)) ([]CompletedPart, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	parts := make([]CompletedPart, count)
	sem := make(chan struct{}, partConcurrency)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
			// The upload is going to be aborted, so there is nothing to be
			// gained from paying for the parts still on the wire.
			cancel()
		}
	}
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstErr != nil
	}

	for i := range count {
		if failed() {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			etag, err := do(ctx, i)
			if err != nil {
				fail(err)
				return
			}
			parts[i] = CompletedPart{PartNumber: int32(i + 1), ETag: etag}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	return parts, nil
}

// partSizeFor picks a part size that keeps an object of the given length under
// S3's 10,000 part ceiling. A length of zero or less means the caller does not
// know it, in which case the default is used and the ceiling is enforced as the
// parts stream past.
func partSizeFor(size int64) int64 {
	partSize := int64(defaultPartSize)
	if size <= 0 {
		return partSize
	}
	for (size+partSize-1)/partSize > maxParts {
		partSize *= 2
	}
	return partSize
}

// Get downloads an object from S3 and returns a streaming ReadCloser.
func (b *S3Backend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	start := time.Now()
	resp, err := b.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
	})
	observeS3Op("get", start, err)
	if err != nil {
		return nil, fmt.Errorf("failed to get S3 object %q: %w", key, err)
	}
	return &countingReadCloser{ReadCloser: resp.Body, counter: b.downloadedBytes}, nil
}

// GetRange returns part of an object, so a client seeking within a large file
// does not pull everything before it.
func (b *S3Backend) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	start := time.Now()

	spec := fmt.Sprintf("bytes=%d-", offset)
	if length > 0 {
		spec = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	}

	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
		Range:  aws.String(spec),
	})
	observeS3Op("get_range", start, err)
	if err != nil {
		if isS3NotFound(err) {
			return nil, fmt.Errorf("object %q not found: %w", key, err)
		}
		return nil, fmt.Errorf("failed to get object range %q: %w", key, err)
	}

	return &countingReadCloser{ReadCloser: out.Body, counter: b.downloadedBytes}, nil
}

// Delete removes an object from S3. A key that is not there is not an error,
// matching the local backend: callers delete on cleanup paths that can run
// twice, and the second run must not report a failure.
func (b *S3Backend) Delete(ctx context.Context, key string) error {
	start := time.Now()
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
	})
	if isS3NotFound(err) {
		err = nil
	}
	observeS3Op("delete", start, err)
	if err != nil {
		return fmt.Errorf("failed to delete S3 object %q: %w", key, err)
	}
	return nil
}

// PresignedURLsExpire reports true: S3 signs the expiry into the URL and
// refuses it afterwards.
func (b *S3Backend) PresignedURLsExpire() bool { return true }

// GetPresignedURL generates a presigned GET URL for the given key.
func (b *S3Backend) GetPresignedURL(ctx context.Context, key, downloadName string, expiry time.Duration) (string, error) {
	start := time.Now()
	in := &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
	}
	// Signed in, because the browser is sent straight here and this is the
	// only place left to say it. Storage keys are opaque, so without this a
	// download either opens in a tab or saves as a UUID.
	if downloadName != "" {
		in.ResponseContentDisposition = aws.String(AttachmentDisposition(downloadName))
	}
	req, err := b.presignClient.PresignGetObject(ctx, in, s3.WithPresignExpires(b.clampExpiry(expiry)))
	observeS3Op("presign_get", start, err)
	if err != nil {
		return "", fmt.Errorf("failed to presign S3 GET for %q: %w", key, err)
	}
	return req.URL, nil
}

func (b *S3Backend) clampExpiry(expiry time.Duration) time.Duration {
	if expiry <= 0 {
		expiry = b.presignExpiry
	}
	return min(expiry, maxPresignExpiry)
}

// Exists checks whether an object exists in the bucket.
func (b *S3Backend) Exists(ctx context.Context, key string) (bool, error) {
	start := time.Now()
	_, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
	})
	if isS3NotFound(err) {
		observeS3Op("exists", start, nil)
		return false, nil
	}
	observeS3Op("exists", start, err)
	if err != nil {
		return false, fmt.Errorf("failed to head S3 object %q: %w", key, err)
	}
	return true, nil
}

// Copy server-side copies an object within the same bucket.
func (b *S3Backend) Copy(ctx context.Context, srcKey, dstKey string) error {
	start := time.Now()
	err := b.copy(ctx, srcKey, dstKey)
	observeS3Op("copy", start, err)
	return err
}

func (b *S3Backend) copy(ctx context.Context, srcKey, dstKey string) error {
	head, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(srcKey),
	})
	if err != nil {
		return fmt.Errorf("failed to head S3 object %q for copy: %w", srcKey, err)
	}
	size := aws.ToInt64(head.ContentLength)
	source := copySourceFor(b.bucket, srcKey)

	// CopyObject tops out at 5 GiB while the server accepts files up to 10, so
	// the larger half of that range has to be copied range by range. Either way
	// no bytes travel through this process.
	if size > maxSingleObjectSize {
		return b.copyMultipart(ctx, source, dstKey, size, orOctetStream(aws.ToString(head.ContentType)))
	}

	if _, err := b.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(b.bucket),
		CopySource: aws.String(source),
		Key:        aws.String(dstKey),
	}); err != nil {
		return fmt.Errorf("failed to copy S3 object from %q to %q: %w", srcKey, dstKey, err)
	}
	return nil
}

func (b *S3Backend) copyMultipart(ctx context.Context, source, dstKey string, size int64, contentType string) error {
	uploadID, err := b.createMultipart(ctx, dstKey, contentType)
	if err != nil {
		return err
	}

	completed := false
	defer func() {
		if !completed {
			b.abortQuietly(ctx, dstKey, uploadID)
		}
	}()

	partSize := partSizeFor(size)
	count := int((size + partSize - 1) / partSize)

	parts, err := runParts(ctx, count, func(ctx context.Context, index int) (string, error) {
		first := int64(index) * partSize
		last := min(first+partSize, size) - 1

		resp, err := b.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
			Bucket:          aws.String(b.bucket),
			Key:             aws.String(dstKey),
			UploadId:        aws.String(uploadID),
			PartNumber:      aws.Int32(int32(index + 1)),
			CopySource:      aws.String(source),
			CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", first, last)),
		})
		if err != nil {
			return "", fmt.Errorf("failed to copy part %d to %q: %w", index+1, dstKey, err)
		}
		if resp.CopyPartResult == nil {
			return "", fmt.Errorf("copy of part %d to %q returned no result", index+1, dstKey)
		}
		return aws.ToString(resp.CopyPartResult.ETag), nil
	})
	if err != nil {
		return err
	}

	if err := b.completeMultipart(ctx, dstKey, uploadID, parts); err != nil {
		return err
	}
	completed = true

	return nil
}

// copySourceFor builds the x-amz-copy-source value for a key.
//
// The value is a URL path that S3 decodes on arrival, so the key has to be
// escaped going in. Storage keys end in the user's filename, which routinely
// contains spaces and occasionally "#" or "?"; unescaped, those truncate the
// source and the copy either fails or quietly reads a different object. "+" is
// escaped by hand because url.PathEscape leaves it alone and S3 reads a literal
// "+" in this header as a space.
func copySourceFor(bucket, key string) string {
	segments := strings.Split(key, "/")
	for i, segment := range segments {
		segments[i] = strings.ReplaceAll(url.PathEscape(segment), "+", "%2B")
	}
	return "/" + bucket + "/" + strings.Join(segments, "/")
}

// ─── MultipartBackend implementation ─────────────────────────────────────────

// CreateMultipartUpload initiates a multipart upload and returns the upload ID.
func (b *S3Backend) CreateMultipartUpload(ctx context.Context, key string, contentType string) (string, error) {
	start := time.Now()
	uploadID, err := b.createMultipart(ctx, key, contentType)
	observeS3Op("multipart_create", start, err)
	return uploadID, err
}

// UploadPart uploads a single part and returns its ETag.
func (b *S3Backend) UploadPart(ctx context.Context, key string, uploadID string, partNumber int32, reader io.Reader, size int64) (string, error) {
	start := time.Now()
	etag, err := b.uploadPart(ctx, key, uploadID, partNumber, reader, size)
	observeS3Op("multipart_part", start, err)
	if err == nil {
		b.uploadedBytes.AddInt64(size)
	}
	return etag, err
}

// CompleteMultipartUpload finalises a multipart upload.
func (b *S3Backend) CompleteMultipartUpload(ctx context.Context, key string, uploadID string, parts []CompletedPart) error {
	start := time.Now()
	err := b.completeMultipart(ctx, key, uploadID, parts)
	observeS3Op("multipart_complete", start, err)
	return err
}

// AbortMultipartUpload cancels a multipart upload, freeing the stored parts.
func (b *S3Backend) AbortMultipartUpload(ctx context.Context, key string, uploadID string) error {
	start := time.Now()
	err := b.abortMultipart(ctx, key, uploadID)
	observeS3Op("multipart_abort", start, err)
	return err
}

// ─── unmetered multipart primitives ──────────────────────────────────────────
//
// Put and Copy build multipart uploads out of these directly. Going through the
// exported methods would report every internal part as a MultipartBackend call
// and bury the TUS traffic those metrics exist to show.

func (b *S3Backend) createMultipart(ctx context.Context, key, contentType string) (string, error) {
	resp, err := b.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:      aws.String(b.bucket),
		Key:         aws.String(key),
		ContentType: aws.String(orOctetStream(contentType)),
	})
	if err != nil {
		return "", fmt.Errorf("failed to create multipart upload for %q: %w", key, err)
	}
	return aws.ToString(resp.UploadId), nil
}

func (b *S3Backend) uploadPart(ctx context.Context, key, uploadID string, partNumber int32, reader io.Reader, size int64) (string, error) {
	// SigV4 signs a hash of the payload, and computing it means reading the
	// body and then rewinding. A stream that cannot seek — the TeeReader the
	// TUS handler hands over, or an HTTP request body — fails outright with
	// "request stream is not seekable" rather than falling back, and the same
	// rewind is what makes a retry possible.
	//
	// Over HTTPS the SDK can use a streaming signature and avoid this, which
	// is why it only shows up against a plain-HTTP endpoint such as a local
	// MinIO. Buffering here rather than at every call site keeps that detail
	// where it belongs; a part is bounded by the configured chunk size, and
	// the caller has already read it off the wire.
	seekable, err := seekableBody(reader, size)
	if err != nil {
		return "", fmt.Errorf("failed to buffer part %d for %q: %w", partNumber, key, err)
	}

	resp, err := b.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(b.bucket),
		Key:           aws.String(key),
		UploadId:      aws.String(uploadID),
		PartNumber:    aws.Int32(partNumber),
		Body:          seekable,
		ContentLength: aws.Int64(size),
	})
	if err != nil {
		return "", fmt.Errorf("failed to upload part %d for %q: %w", partNumber, key, err)
	}
	return aws.ToString(resp.ETag), nil
}

func (b *S3Backend) completeMultipart(ctx context.Context, key, uploadID string, parts []CompletedPart) error {
	s3Parts := make([]types.CompletedPart, len(parts))
	for i, p := range parts {
		s3Parts[i] = types.CompletedPart{
			PartNumber: aws.Int32(p.PartNumber),
			ETag:       aws.String(p.ETag),
		}
	}
	if _, err := b.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(b.bucket),
		Key:             aws.String(key),
		UploadId:        aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: s3Parts},
	}); err != nil {
		return fmt.Errorf("failed to complete multipart upload for %q: %w", key, err)
	}
	return nil
}

func (b *S3Backend) abortMultipart(ctx context.Context, key, uploadID string) error {
	if _, err := b.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(b.bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	}); err != nil {
		// A caller can abort the upload, lose its database transaction, and retry.
		// S3 then reports that the upload no longer exists. Treat that result as
		// success, but return permission, throttling, and transport errors.
		if isS3NotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to abort multipart upload for %q: %w", key, err)
	}
	return nil
}

// abortQuietly discards the parts of an upload that will never be completed.
//
// It runs on a context detached from the caller's, because the usual reason for
// aborting is that the caller's context was cancelled — and an abort issued on
// a cancelled context does nothing, leaving parts that are billed until some
// lifecycle rule notices them. There is nothing useful to do with the error:
// the caller is already returning the failure that got us here.
func (b *S3Backend) abortQuietly(ctx context.Context, key, uploadID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	_ = b.abortMultipart(ctx, key, uploadID)
}

// seekableBody returns a rewindable reader over the next size bytes, passing
// through anything already seekable so a file is not copied for nothing.
func seekableBody(reader io.Reader, size int64) (io.ReadSeeker, error) {
	if rs, ok := reader.(io.ReadSeeker); ok {
		return rs, nil
	}

	buf := make([]byte, size)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return nil, err
	}
	return bytes.NewReader(buf), nil
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// observeS3Op records the outcome of one S3 call.
//
// Recording lives inside the backend rather than in a decorator. A wrapper
// satisfying only Backend would hide the MultipartBackend implementation from
// the type assertion the TUS handler makes — resumable uploads would silently
// fall back to the whole-file path — and it could not see multipart calls or
// count download bytes anyway. There was such a wrapper; it was unused, and it
// was removed rather than left as a trap.
func observeS3Op(op string, start time.Time, err error) {
	metrics.StorageOperationDuration.WithLabelValues(s3BackendLabel, op).Update(time.Since(start).Seconds())
	if err != nil {
		metrics.StorageOperationErrors.WithLabelValues(s3BackendLabel, op).Inc()
	}
}

// countingReadCloser reports how much of an object actually reached the caller.
// Counting on the way out rather than trusting ContentLength is the point: a
// download abandoned halfway still cost what it moved.
type countingReadCloser struct {
	io.ReadCloser
	counter *metrics.Counter
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.counter.Add(n)
	}
	return n, err
}

// isS3NotFound reports whether S3 says an object or multipart upload is not
// there.
//
// This used to substring-match the error text for "404", which matches any
// error mentioning a key, request ID or byte count containing those digits —
// and a false positive here reads as "the object does not exist", which is how
// a transient failure turns into a file the reconciler reports as lost.
func isS3NotFound(err error) bool {
	if err == nil {
		return false
	}

	var noSuchKey *types.NoSuchKey
	var notFound *types.NotFound
	var noSuchUpload *types.NoSuchUpload
	if errors.As(err, &noSuchKey) || errors.As(err, &notFound) || errors.As(err, &noSuchUpload) {
		return true
	}

	// HeadObject has no response body, so the SDK cannot decode a typed error
	// for it and only the status code is available.
	return s3StatusCode(err) == http.StatusNotFound
}

// s3StatusCode returns the HTTP status behind err, or 0 if it did not come from
// a response.
func s3StatusCode(err error) int {
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		return respErr.HTTPStatusCode()
	}
	return 0
}

func orOctetStream(contentType string) string {
	if contentType == "" {
		return "application/octet-stream"
	}
	return contentType
}
