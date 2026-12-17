package storage

import (
	"context"
	"errors"
)

type Object struct {
	Body      []byte
	ETag      string
	VersionID string
	RestoreID string
}

func (o Object) revision() string {
	if o.VersionID != "" && o.VersionID != "null" {
		return "version:" + o.VersionID
	}
	return "etag:" + o.ETag
}

var ErrPreconditionFailed = errors.New("precondition failed")

var ErrWriteRejected = errors.New("write rejected")

var ErrObjectNotFound = errors.New("object not found")

var ErrTargetChanged = errors.New("target changed")

type PutOptions struct {
	IfMatch     string
	IfNoneMatch string
	RestoreID   string
}

type ObjectStore interface {
	Get(ctx context.Context, key string) (Object, error)
	Put(ctx context.Context, key string, body []byte, opts PutOptions) error
}
