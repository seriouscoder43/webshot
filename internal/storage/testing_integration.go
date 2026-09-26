//go:build integration

package storage

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// DeleteTestBucket is available only to integration tests; callers use unique buckets.
func (c *Client) DeleteTestBucket(ctx context.Context) error {
	pages := s3.NewListObjectsV2Paginator(
		c.api,
		&s3.ListObjectsV2Input{Bucket: &c.bucket},
	)

	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}

		for _, object := range page.Contents {
			if _, err = c.api.DeleteObject(
				ctx,
				&s3.DeleteObjectInput{
					Bucket: &c.bucket,
					Key:    object.Key,
				},
			); err != nil {
				return err
			}
		}
	}

	_, err := c.api.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &c.bucket})

	return err
}
