package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	awstypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type S3Store struct {
	client *s3.Client
	bucket string
}

type putTransport struct {
	s3.HTTPClient
	attempted bool
	connected atomic.Bool
}

func (t *putTransport) Do(req *http.Request) (*http.Response, error) {
	t.attempted = true
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { t.connected.Store(true) },
	}
	return t.HTTPClient.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
}

func (t *putTransport) rejectedBeforeSend(err error) bool {
	var dial *net.OpError
	return !t.attempted || !t.connected.Load() && errors.As(err, &dial) && dial.Op == "dial"
}

func NewS3Store(client *s3.Client, bucket string) *S3Store {
	return &S3Store{client: client, bucket: bucket}
}

const restoreMetadataKey = "kindle-author-restore"

func (s *S3Store) Get(ctx context.Context, key string) (Object, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var nfe *awstypes.NotFound
		var nsk *awstypes.NoSuchKey
		if errors.As(err, &nfe) || errors.As(err, &nsk) {
			return Object{}, ErrObjectNotFound
		}
		return Object{}, fmt.Errorf("s3 get %s: %w", key, err)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return Object{}, fmt.Errorf("s3 read body %s: %w", key, err)
	}
	etag := ""
	if out.ETag != nil {
		etag = *out.ETag
	}
	return Object{RestoreID: out.Metadata[restoreMetadataKey], Body: body, ETag: etag, VersionID: aws.ToString(out.VersionId)}, nil
}

func (s *S3Store) Put(ctx context.Context, key string, body []byte, opts PutOptions) error {
	if opts.IfMatch == "" && opts.IfNoneMatch != "*" {
		return fmt.Errorf("s3 put %s: missing ETag: %w", key, ErrWriteRejected)
	}
	input := &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(body),
	}
	if opts.RestoreID != "" {
		input.Metadata = map[string]string{restoreMetadataKey: opts.RestoreID}
	}
	if opts.IfMatch != "" {
		input.IfMatch = aws.String(opts.IfMatch)
	}
	if opts.IfNoneMatch == "*" {
		input.IfNoneMatch = aws.String("*")
	}
	transport := &putTransport{}
	if _, err := s.client.PutObject(ctx, input, func(options *s3.Options) {
		options.Retryer = aws.NopRetryer{}
		transport.HTTPClient = options.HTTPClient
		options.HTTPClient = transport
	}); err != nil {
		if transport.rejectedBeforeSend(err) {
			return fmt.Errorf("s3 put %s: %w: %w", key, ErrWriteRejected, err)
		}
		var apiErr smithy.APIError
		var responseErr *smithyhttp.ResponseError
		if (errors.As(err, &apiErr) && apiErr.ErrorCode() == "PreconditionFailed") ||
			(errors.As(err, &responseErr) && (responseErr.HTTPStatusCode() == 409 || responseErr.HTTPStatusCode() == 412)) {
			return ErrPreconditionFailed
		}
		if responseErr != nil && responseErr.HTTPStatusCode() >= 400 && responseErr.HTTPStatusCode() < 500 && apiErr != nil {
			switch apiErr.ErrorCode() {
			case "AccessDenied", "InvalidAccessKeyId", "InvalidArgument", "InvalidRequest", "NoSuchBucket",
				"BadDigest", "SignatureDoesNotMatch", "ExpiredToken", "InvalidToken", "TokenRefreshRequired":
				return fmt.Errorf("s3 put %s: %w: %w", key, ErrWriteRejected, err)
			}
		}
		return fmt.Errorf("s3 put %s: %w", key, err)
	}
	return nil
}
