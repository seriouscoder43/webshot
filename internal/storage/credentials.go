package storage

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/seriouscoder43/webshot/internal/storage/credentialfile"
)

type fileCredentialsProvider struct {
	path string
}

func (p fileCredentialsProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	if err := ctx.Err(); err != nil {
		return aws.Credentials{}, err
	}

	file, err := credentialfile.Read(p.path)
	if err != nil {
		return aws.Credentials{}, err
	}

	return aws.Credentials{
		AccessKeyID:     file.AccessKeyID,
		SecretAccessKey: file.SecretAccessKey,
		SessionToken:    file.SessionToken,
		CanExpire:       true,
		Expires:         file.Expiration,
	}, nil
}
