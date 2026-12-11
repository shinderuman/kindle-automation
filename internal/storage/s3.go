package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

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

func NewS3Store(client *s3.Client, bucket string) *S3Store {
	return &S3Store{client: client, bucket: bucket}
}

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
	return Object{Body: body, ETag: etag, VersionID: aws.ToString(out.VersionId)}, nil
}

func (s *S3Store) Put(ctx context.Context, key string, body []byte, opts PutOptions) error {
	if opts.IfMatch == "" && opts.IfNoneMatch != "*" {
		return fmt.Errorf("s3 put %s: missing ETag", key)
	}
	input := &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(body),
	}
	if opts.IfMatch != "" {
		input.IfMatch = aws.String(opts.IfMatch)
	}
	if opts.IfNoneMatch == "*" {
		input.IfNoneMatch = aws.String("*")
	}
	if _, err := s.client.PutObject(ctx, input, func(options *s3.Options) { options.Retryer = aws.NopRetryer{} }); err != nil {
		var apiErr smithy.APIError
		var responseErr *smithyhttp.ResponseError
		if (errors.As(err, &apiErr) && apiErr.ErrorCode() == "PreconditionFailed") ||
			(errors.As(err, &responseErr) && (responseErr.HTTPStatusCode() == 409 || responseErr.HTTPStatusCode() == 412)) {
			return ErrPreconditionFailed
		}
		return fmt.Errorf("s3 put %s: %w", key, err)
	}
	return nil
}
