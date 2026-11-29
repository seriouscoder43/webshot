// Package credentialfile reads and publishes short-lived S3 credentials.
package credentialfile

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const Path = "/s3-credentials/credentials.json"

type Credentials struct {
	Version         int       `json:"Version"`
	AccessKeyID     string    `json:"AccessKeyId"`
	SecretAccessKey string    `json:"SecretAccessKey"`
	SessionToken    string    `json:"SessionToken,omitempty"`
	Expiration      time.Time `json:"Expiration"`
}

func (c Credentials) validate() error {
	if c.Version != 1 || strings.TrimSpace(c.AccessKeyID) == "" ||
		strings.TrimSpace(c.SecretAccessKey) == "" || c.Expiration.IsZero() {
		return errors.New("S3 credential file requires version 1, keys, and expiration")
	}
	if !time.Now().Before(c.Expiration) {
		return errors.New("S3 credentials expired")
	}
	return nil
}

func Read(path string) (Credentials, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Credentials{}, fmt.Errorf("read S3 credential file: %w", err)
	}

	var c Credentials
	// Decoder errors can contain excerpts from the credential file.
	if err := json.Unmarshal(data, &c); err != nil {
		return Credentials{}, errors.New("invalid S3 credential JSON")
	}
	if err := c.validate(); err != nil {
		return Credentials{}, err
	}
	return c, nil
}

// Write replaces the file in one rename after validating and writing the
// complete grant to a private file in the same directory.
func (c Credentials) Write(path string) error {
	if err := c.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return errors.New("could not encode S3 credentials")
	}

	draft, err := os.CreateTemp(filepath.Dir(path), ".credentials-*")
	if err != nil {
		return err
	}
	defer os.Remove(draft.Name())

	_, err = draft.Write(data)
	if err = errors.Join(err, draft.Close()); err != nil {
		return err
	}
	return os.Rename(draft.Name(), path)
}
