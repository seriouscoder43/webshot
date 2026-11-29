package testsupport

import (
	"encoding/json/v2"
	"os"
	"time"

	"github.com/seriouscoder43/webshot/internal/storage/credentialfile"
)

func WriteS3Credentials(path, keyID, secret, token string, expires time.Time) error {
	data, err := json.Marshal(credentialfile.Credentials{
		Version:         1,
		AccessKeyID:     keyID,
		SecretAccessKey: secret,
		SessionToken:    token,
		Expiration:      expires.UTC(),
	})
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0600)
}
