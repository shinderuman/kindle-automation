package storage

import (
	"context"
	"errors"
)

type Object struct {
	Body []byte
	ETag string
}

var ErrPreconditionFailed = errors.New("precondition failed")

var ErrObjectNotFound = errors.New("object not found")

var ErrTargetChanged = errors.New("target changed")

type PutOptions struct {
	IfMatch     string
	IfNoneMatch string
}

type ObjectStore interface {
	Get(ctx context.Context, key string) (Object, error)
	Put(ctx context.Context, key string, body []byte, opts PutOptions) error
}
