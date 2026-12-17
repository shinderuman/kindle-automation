package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

type s3Doer func(*http.Request) (*http.Response, error)

func (f s3Doer) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestS3ClassifiesDialFailureOnlyBeforeFirstConnection(t *testing.T) {
	for _, connected := range []bool{false, true} {
		dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		client := s3.NewFromConfig(aws.Config{
			Region: "ap-northeast-1", Credentials: aws.AnonymousCredentials{},
			HTTPClient: s3Doer(func(r *http.Request) (*http.Response, error) {
				if connected {
					httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{})
				}
				return nil, dialErr
			}),
		}, func(o *s3.Options) { o.UsePathStyle = true })
		err := NewS3Store(client, "test-bucket").Put(t.Context(), "upcoming", []byte("[]"), PutOptions{IfMatch: `"etag"`})
		if !errors.Is(err, dialErr) || errors.Is(err, ErrWriteRejected) == connected {
			t.Fatalf("connected=%v put error=%v", connected, err)
		}
	}
}

func TestS3UpdateUsesLatestETagAfterConflicts(t *testing.T) {
	gets, puts := 0, 0
	client := s3.NewFromConfig(aws.Config{
		Region: "ap-northeast-1", Credentials: aws.AnonymousCredentials{},
		Retryer: func() aws.Retryer { return aws.NopRetryer{} },
		HTTPClient: s3Doer(func(r *http.Request) (*http.Response, error) {
			response := func(status int, etag, content string) *http.Response {
				return &http.Response{
					StatusCode: status, Header: http.Header{"Etag": {etag}, "Content-Type": {"application/xml"}},
					Body: io.NopCloser(strings.NewReader(content)), Request: r,
				}
			}
			switch r.Method {
			case http.MethodGet:
				gets++
				return response(200, fmt.Sprintf(`"%d"`, gets),
					fmt.Sprintf(`[{"ASIN":"B08VW446VD","CurrentPrice":660,"MaxPrice":660,"Manual":%d}]`, gets)), nil
			case http.MethodPut:
				puts++
				if got := r.Header.Get("If-Match"); got != fmt.Sprintf(`"%d"`, gets) {
					t.Errorf("If-Match = %q, expected current ETag", got)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(body), fmt.Sprintf(`"Manual": %d`, gets)) ||
					!strings.Contains(string(body), `"CurrentPrice": 99`) {
					t.Errorf("PutObject body did not merge current data: %s", body)
				}
				switch puts {
				case 1:
					return response(409, "", "<Error><Code>ConditionalRequestConflict</Code></Error>"), nil
				case 2:
					return response(412, "", "<Error><Code>PreconditionFailed</Code></Error>"), nil
				default:
					return response(200, `"saved"`, ""), nil
				}
			default:
				return nil, fmt.Errorf("unexpected HTTP method %s", r.Method)
			}
		}),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	store := NewBookFileStore(NewS3Store(client, "test-bucket"), "unprocessed_asins.json")
	ok, err := store.UpdateOneBook(context.Background(), "B08VW446VD", func(b book.KindleBook) book.KindleBook {
		b.CurrentPrice = book.NewPrice(99)
		return b
	})
	if !ok || err != nil || gets != 3 || puts != 3 {
		t.Fatalf("applied=%v error=%v get=%d put=%d", ok, err, gets, puts)
	}
}

func TestS3DoesNotRetryConditionalPutWithUnknownOutcome(t *testing.T) {
	puts := 0
	client := s3.NewFromConfig(aws.Config{
		Region: "ap-northeast-1", Credentials: aws.AnonymousCredentials{},
		HTTPClient: s3Doer(func(r *http.Request) (*http.Response, error) {
			puts++
			if puts == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{StatusCode: http.StatusPreconditionFailed, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader("<Error><Code>PreconditionFailed</Code></Error>")), Request: r}, nil
		}),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	store := NewS3Store(client, "test-bucket")
	err := store.Put(t.Context(), "upcoming_asins.json", []byte("[]"), PutOptions{IfMatch: `"observed"`})
	if puts != 1 || !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("writes=%d error=%v", puts, err)
	}
}

func TestS3GetReturnsObjectVersion(t *testing.T) {
	client := s3.NewFromConfig(aws.Config{
		Region: "ap-northeast-1", Credentials: aws.AnonymousCredentials{},
		HTTPClient: s3Doer(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"unchanged"`}, "X-Amz-Version-Id": {"version-2"}},
				Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
		}),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	obj, err := NewS3Store(client, "test-bucket").Get(t.Context(), "upcoming_asins.json")
	if err != nil || obj.VersionID != "version-2" || obj.ETag != `"unchanged"` {
		t.Fatalf("object=%+v error=%v", obj, err)
	}
}

func TestS3ClassifiesDefiniteWriteRejection(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   bool
	}{
		{http.StatusForbidden, "AccessDenied", true},
		{http.StatusServiceUnavailable, "SlowDown", false},
		{http.StatusGatewayTimeout, "RequestTimeout", false},
	} {
		client := s3.NewFromConfig(aws.Config{
			Region: "ap-northeast-1", Credentials: aws.AnonymousCredentials{},
			HTTPClient: s3Doer(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: http.Header{},
					Body: io.NopCloser(strings.NewReader("<Error><Code>" + tc.code + "</Code></Error>")), Request: r}, nil
			}),
		}, func(o *s3.Options) { o.UsePathStyle = true })
		err := NewS3Store(client, "test-bucket").Put(t.Context(), "upcoming", []byte("[]"), PutOptions{IfMatch: `"etag"`})
		if err == nil || errors.Is(err, ErrWriteRejected) != tc.want {
			t.Errorf("%s error=%v", tc.code, err)
		}
	}
}

func TestS3PUTCredentialFailureIsDefiniteRejection(t *testing.T) {
	credentialErr := errors.New("credentials unavailable")
	client := s3.NewFromConfig(aws.Config{
		Region: "ap-northeast-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, credentialErr
		}),
		HTTPClient: s3Doer(func(*http.Request) (*http.Response, error) {
			t.Fatal("PUT reached HTTP transport without credentials")
			return nil, nil
		}),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	err := NewS3Store(client, "test-bucket").Put(t.Context(), "upcoming", []byte("[]"), PutOptions{IfMatch: `"etag"`})
	if !errors.Is(err, credentialErr) || !errors.Is(err, ErrWriteRejected) {
		t.Fatalf("put error=%v", err)
	}
}

func TestS3AuthorRestoreIDRoundTrip(t *testing.T) {
	const id = "restore-test"
	const key = "authors.json"
	var saved string
	client := s3.NewFromConfig(aws.Config{
		Region: "ap-northeast-1", Credentials: aws.AnonymousCredentials{},
		HTTPClient: s3Doer(func(r *http.Request) (*http.Response, error) {
			headers := make(http.Header)
			switch r.Method {
			case http.MethodPut:
				saved = r.Header.Get("X-Amz-Meta-Kindle-Author-Restore")
				if saved != id || r.Header.Get("If-Match") != `"previous"` {
					t.Fatalf("restore ID=%q If-Match=%q", saved, r.Header.Get("If-Match"))
				}
			case http.MethodGet:
				headers.Set("X-Amz-Meta-Kindle-Author-Restore", saved)
			default:
				t.Fatalf("unexpected request %s", r.Method)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
		}),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	store := NewS3Store(client, "test-bucket")
	if err := store.Put(t.Context(), key, []byte("[]"), PutOptions{IfMatch: `"previous"`, RestoreID: id}); err != nil {
		t.Fatal(err)
	}
	obj, err := store.Get(t.Context(), key)
	if err != nil || obj.RestoreID != id || string(obj.Body) != "[]" {
		t.Fatalf("restore=%q body=%s error=%v", obj.RestoreID, obj.Body, err)
	}
}
