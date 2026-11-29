package storage

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"
	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const requestTimeout = 3 * time.Second

type Client struct {
	tracer   trace.Tracer
	api      *s3.Client
	bucket   string
	provider fileCredentialsProvider
}

// New builds an S3 client whose signer opens the current credential file for
// every request.
func New(c config.Config, tracer trace.Tracer) *Client {
	provider := fileCredentialsProvider{path: c.S3.CredentialsFile}
	cfg := aws.Config{
		Region:      c.S3.Region,
		Credentials: provider,
		HTTPClient:  &http.Client{Timeout: requestTimeout},
		Retryer: func() aws.Retryer {
			return aws.NopRetryer{}
		},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	return &Client{
		tracer:   tracer,
		bucket:   c.S3.Bucket,
		provider: provider,
		api: s3.NewFromConfig(
			cfg,
			func(o *s3.Options) {
				o.BaseEndpoint = aws.String(c.S3.Endpoint)
				o.UsePathStyle = true
			},
		),
	}
}

// CheckCredentials verifies the current file without sending an S3 request.
func (c *Client) CheckCredentials(ctx context.Context) error {
	_, err := c.provider.Retrieve(ctx)
	return err
}

func (c *Client) Put(
	ctx context.Context,
	id uuid.UUID,
	data []byte,
) (err error) {
	ctx, span := c.tracer.Start(
		ctx,
		"s3.PutObject",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("rpc.system", "aws-api")),
	)
	defer func() {
		telemetry.End(span, err)
	}()

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	_, err = c.api.PutObject(
		ctx,
		&s3.PutObjectInput{
			Bucket:      &c.bucket,
			Key:         aws.String(id.String() + ".wacz"),
			Body:        bytes.NewReader(data),
			ContentType: aws.String("application/wacz"),
		},
	)

	return err
}

func (c *Client) Delete(ctx context.Context, id uuid.UUID) (err error) {
	ctx, span := c.tracer.Start(
		ctx,
		"s3.DeleteObject",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("rpc.system", "aws-api")),
	)
	defer func() {
		telemetry.End(span, err)
	}()

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	_, err = c.api.DeleteObject(
		ctx,
		&s3.DeleteObjectInput{
			Bucket: &c.bucket,
			Key:    aws.String(id.String() + ".wacz"),
		},
	)

	return err
}

// EnsureBucket prepares the bucket and the CORS headers replay needs for
// direct range reads from object storage.
func (c *Client) EnsureBucket(ctx context.Context) error {
	_, err := c.api.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &c.bucket})
	if err != nil {
		var status interface{ HTTPStatusCode() int }
		if !errors.As(err, &status) || status.HTTPStatusCode() != 404 {
			return err
		}

		if _, err = c.api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &c.bucket}); err != nil {
			return err
		}
	}

	_, err = c.api.PutBucketCors(
		ctx,
		&s3.PutBucketCorsInput{
			Bucket: &c.bucket,
			CORSConfiguration: &types.CORSConfiguration{
				CORSRules: []types.CORSRule{
					{
						AllowedOrigins: []string{"*"},
						AllowedMethods: []string{
							"GET",
							"HEAD",
						},
						AllowedHeaders: []string{"*"},
						ExposeHeaders: []string{
							"Accept-Ranges",
							"Content-Length",
							"Content-Range",
							"ETag",
							"Last-Modified",
							"Content-Disposition",
						},
						MaxAgeSeconds: aws.Int32(3600),
					},
				},
			},
		},
	)

	return err
}
