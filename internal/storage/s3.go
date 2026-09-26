package storage

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"
	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type Secrets struct {
	S3 struct {
		AccessKey    string `json:"access_key_id"`
		SecretKey    string `json:"secret_access_key"`
		SessionToken string `json:"session_token"`
	} `json:"s3_credentials"`
}

type credentialProvider struct {
	mu    sync.RWMutex
	value aws.Credentials
}

func (p *credentialProvider) Retrieve(context.Context) (aws.Credentials, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.value.Expired() {
		return aws.Credentials{}, errors.New("S3 credentials expired")
	}

	return p.value, nil
}

func (p *credentialProvider) set(v aws.Credentials) {
	p.mu.Lock()
	p.value = v
	p.mu.Unlock()
}

type Client struct {
	tracer   trace.Tracer
	api      *s3.Client
	bucket   string
	timeout  time.Duration
	provider *credentialProvider
	sts      *sts.Client
	config   config.Config
}

func New(ctx context.Context, c config.Config, tracer trace.Tracer) (*Client, error) {
	b, err := os.ReadFile(c.SecdistPath)
	if err != nil {
		return nil, fmt.Errorf("read credentials: %w", err)
	}

	var secrets Secrets
	if err = json.Unmarshal(b, &secrets); err != nil {
		return nil, err
	}

	if secrets.S3.AccessKey == "" || secrets.S3.SecretKey == "" {
		return nil, errors.New("S3 credentials are required")
	}

	cfg := aws.Config{
		Region: c.S3Region,
		Credentials: credentials.NewStaticCredentialsProvider(
			secrets.S3.AccessKey,
			secrets.S3.SecretKey,
			secrets.S3.SessionToken,
		),
		HTTPClient: &http.Client{Timeout: time.Duration(c.S3TimeoutMS) * time.Millisecond},
		Retryer: func() aws.Retryer {
			return aws.NopRetryer{}
		},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	client := &Client{
		tracer:  tracer,
		bucket:  c.S3Bucket,
		timeout: time.Duration(c.S3TimeoutMS) * time.Millisecond,
		config:  c,
	}
	if c.S3UseSTS {
		// The signing source is explicitly the configured static key, never the ambient SDK chain.
		stsCfg := cfg
		stsCfg.Credentials = credentials.NewStaticCredentialsProvider(
			secrets.S3.AccessKey,
			secrets.S3.SecretKey,
			"",
		)
		client.sts = sts.NewFromConfig(
			stsCfg,
			func(o *sts.Options) {
				o.BaseEndpoint = aws.String(c.STSEndpoint)
			},
		)
		client.provider = &credentialProvider{}
		if err = client.refresh(ctx); err != nil {
			return nil, err
		}

		cfg.Credentials = client.provider
	}

	client.api = s3.NewFromConfig(
		cfg,
		func(o *s3.Options) {
			o.BaseEndpoint = aws.String(c.S3Endpoint)
			o.UsePathStyle = true
		},
	)

	return client, nil
}

func (c *Client) refresh(ctx context.Context) (err error) {
	ctx, span := c.tracer.Start(ctx, "sts.AssumeRole", trace.WithSpanKind(trace.SpanKindClient))
	defer func() {
		if err != nil {
			slog.ErrorContext(ctx, "STS refresh failed", "error", err)
		}
		telemetry.End(span, err)
	}()
	policy := fmt.Sprintf(
		`{"Version":"2012-10-17","Statement":{"Sid":"access",`+
			`"Effect":"Allow","Principal":"*",`+
			`"Action":["s3:PutObject","s3:DeleteObject","s3:GetObject"],`+
			`"Resource":"arn:aws:s3:::%s/*"}}`,
		c.bucket,
	)
	response, err := c.sts.AssumeRole(
		ctx,
		&sts.AssumeRoleInput{
			RoleArn:         aws.String("ephemeral_s3_credentials"),
			RoleSessionName: aws.String(uuid.New().String()),
			Policy:          &policy,
			DurationSeconds: aws.Int32(int32(c.config.STSDurationSec)),
		},
	)
	if err != nil {
		return err
	}

	v := response.Credentials
	if v == nil || v.AccessKeyId == nil || v.SecretAccessKey == nil ||
		v.SessionToken == nil ||
		v.Expiration == nil {
		return errors.New("STS response lacks credentials")
	}

	c.provider.set(
		aws.Credentials{
			AccessKeyID:     *v.AccessKeyId,
			SecretAccessKey: *v.SecretAccessKey,
			SessionToken:    *v.SessionToken,
			CanExpire:       true,
			Expires:         *v.Expiration,
		},
	)

	return nil
}

func (c *Client) RefreshLoop(ctx context.Context) {
	if c.provider == nil {
		<-ctx.Done()

		return
	}

	for {
		c.provider.mu.RLock()
		expiry := c.provider.value.Expires
		c.provider.mu.RUnlock()
		delay := max(
			time.Second,
			time.Until(expiry)-time.Duration(c.config.STSRefreshMarginSec)*time.Second,
		)
		timer := time.NewTimer(delay)

		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		for {
			if err := c.refresh(ctx); err == nil {
				break
			}

			retry := time.NewTimer(time.Duration(c.config.STSRefreshRetrySec) * time.Second)

			select {
			case <-ctx.Done():
				retry.Stop()
				return
			case <-retry.C:
			}
		}
	}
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
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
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
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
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
