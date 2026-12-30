package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/lxc/incus/v7/internal/server/storage/s3util"
	"github.com/lxc/incus/v7/internal/server/sys"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/archive"
	"github.com/lxc/incus/v7/shared/logger"
	localtls "github.com/lxc/incus/v7/shared/tls"
)

// TarReader rewinds backup file handle r and returns new tar reader and process cleanup function.
// A non-negative maxSize bounds the decompressed data.
func TarReader(r io.ReadSeeker, sysOS *sys.OS, outputPath string, maxSize int64) (*tar.Reader, context.CancelFunc, error) {
	_, err := r.Seek(0, io.SeekStart)
	if err != nil {
		return nil, nil, err
	}

	_, _, unpacker, err := archive.DetectCompressionFile(r)
	if err != nil {
		return nil, nil, err
	}

	if unpacker == nil {
		return nil, nil, errors.New("Unsupported backup compression")
	}

	tr, cancelFunc, err := archive.CompressedTarReader(context.Background(), r, unpacker, outputPath, maxSize)
	if err != nil {
		return nil, nil, err
	}

	return tr, cancelFunc, nil
}

// uploadResponseLimit bounds what is read back from an upload target.
const uploadResponseLimit = 1024 * 1024

// uploadIdleTimeout bounds how long an upload target may stall a transfer.
const uploadIdleTimeout = time.Minute

// uploadTransport caps the size of every response from the upload target.
type uploadTransport struct {
	*http.Transport
}

// RoundTrip performs the request and bounds the response body.
func (t *uploadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.Transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	resp.Body = struct {
		io.Reader
		io.Closer
	}{localUtil.MaxBytesReader(resp.Body, uploadResponseLimit), resp.Body}

	return resp, nil
}

// uploadConn requires progress on the connection within the idle timeout.
type uploadConn struct {
	net.Conn
}

// Read reads from the connection with a deadline.
func (c *uploadConn) Read(p []byte) (int, error) {
	err := c.SetReadDeadline(time.Now().Add(uploadIdleTimeout))
	if err != nil {
		return 0, err
	}

	return c.Conn.Read(p)
}

// Write writes to the connection with a deadline per chunk, so large parts need progress rather than a minimum rate.
func (c *uploadConn) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		err := c.SetWriteDeadline(time.Now().Add(uploadIdleTimeout))
		if err != nil {
			return written, err
		}

		n, err := c.Conn.Write(p[written:min(len(p), written+64*1024)])
		written += n
		if err != nil {
			return written, err
		}
	}

	return written, nil
}

// Upload handles backup uploads.
func Upload(reader *io.PipeReader, req *api.BackupTarget) error {
	// We want to close the reader as soon as something bad occurs, ensuring that we don't hang on a
	// pipe that's unable to consume anything.
	defer logger.WarnOnError(reader.Close, "Failed to close reader")

	if req.Protocol != "s3" {
		return fmt.Errorf("Unsupported backup target protocol %q", req.Protocol)
	}

	// Set up an S3 client.
	uri, err := url.Parse(req.URL)
	if err != nil {
		return err
	}

	// Get a basic TLS client.
	tlsConfig := localtls.InitTLSConfig()

	// Setup the transport, the target is chosen by the client.
	ts := &uploadTransport{Transport: &http.Transport{
		MaxIdleConns:        10,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
		DisableCompression:  true,
		TLSClientConfig:     tlsConfig,
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			conn, err := localtls.RFC3493Dialer(ctx, network, addr)
			if err != nil {
				return nil, err
			}

			return &uploadConn{Conn: conn}, nil
		},
	}}

	// Non-AWS stores can't have their region guessed from the URL.
	region := req.Region
	if region == "" {
		region = s3util.RegionFromURL(uri)
	}

	cfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(req.AccessKey, req.SecretKey, ""),
		HTTPClient:  &http.Client{Transport: ts},
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(fmt.Sprintf("%s://%s", uri.Scheme, uri.Host))
		o.UsePathStyle = true

		// Some stores alter Accept-Encoding which then breaks the signature.
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			_, _ = stack.Finalize.Remove("DisableAcceptEncodingGzip")

			return nil
		})
	})

	return uploadMultipart(context.Background(), client, req.BucketName, req.Path, reader)
}

// uploadMaxParts is the highest part number allowed by S3.
const uploadMaxParts = 10000

// uploadBufferSize bounds the memory used by parts being uploaded in parallel.
const uploadBufferSize = 40 * 1024 * 1024

// uploadPartSize returns the size of a part.
// Parts grow by 8MiB every 75 parts so that the largest S3 object (5TiB) fits within the part limit.
func uploadPartSize(part int32) int64 {
	return int64(1+(part-1)/75) * 8 * 1024 * 1024
}

// uploadMultipart sends a stream of unknown size as a multipart upload.
func uploadMultipart(ctx context.Context, client *s3.Client, bucket string, key string, reader io.Reader) error {
	upload, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return err
	}

	parts, err := uploadParts(ctx, client, bucket, key, upload.UploadId, reader)
	if err == nil {
		_, err = client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket:          aws.String(bucket),
			Key:             aws.String(key),
			UploadId:        upload.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
	}

	if err != nil {
		// Don't leave the uploaded parts behind.
		_, abortErr := client.AbortMultipartUpload(context.WithoutCancel(ctx), &s3.AbortMultipartUploadInput{
			Bucket:   aws.String(bucket),
			Key:      aws.String(key),
			UploadId: upload.UploadId,
		})
		if abortErr != nil {
			logger.Warn("Failed to abort backup upload", logger.Ctx{"bucket": bucket, "key": key, "err": abortErr})
		}

		return err
	}

	return nil
}

// uploadParts splits the stream into parts and uploads them.
func uploadParts(ctx context.Context, client *s3.Client, bucket string, key string, uploadID *string, reader io.Reader) ([]types.CompletedPart, error) {
	var mu sync.Mutex
	var parts []types.CompletedPart
	var readErr error

	sem := semaphore.NewWeighted(uploadBufferSize)
	g, ctx := errgroup.WithContext(ctx)

	for part := int32(1); ; part++ {
		size := uploadPartSize(part)

		// Large parts get uploaded one at a time.
		weight := min(size, uploadBufferSize)

		err := sem.Acquire(ctx, weight)
		if err != nil {
			break
		}

		buf := make([]byte, size)

		n, err := io.ReadFull(reader, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			sem.Release(weight)
			readErr = err

			break
		}

		// An upload needs at least one part.
		if n == 0 && part > 1 {
			sem.Release(weight)

			break
		}

		if part > uploadMaxParts {
			sem.Release(weight)
			readErr = errors.New("Backup is too large for an S3 multipart upload")

			break
		}

		g.Go(func() error {
			defer sem.Release(weight)

			res, err := client.UploadPart(ctx, &s3.UploadPartInput{
				Bucket:     aws.String(bucket),
				Key:        aws.String(key),
				UploadId:   uploadID,
				PartNumber: aws.Int32(part),
				Body:       bytes.NewReader(buf[:n]),
			})
			if err != nil {
				return err
			}

			mu.Lock()
			parts = append(parts, types.CompletedPart{ETag: res.ETag, PartNumber: aws.Int32(part)})
			mu.Unlock()

			return nil
		})

		if n < len(buf) {
			break
		}
	}

	// A failed part is what interrupts the read loop, report it first.
	err := g.Wait()
	if err != nil {
		return nil, err
	}

	if readErr != nil {
		return nil, readErr
	}

	slices.SortFunc(parts, func(a types.CompletedPart, b types.CompletedPart) int {
		return int(*a.PartNumber - *b.PartNumber)
	})

	return parts, nil
}
