// s3-credential-fixture supplies expiring files for the local SeaweedFS tests.
package main

import (
	"encoding/json/v2"
	"errors"
	"flag"
	"log/slog"
	"os"
	"time"

	"github.com/seriouscoder43/webshot/internal/storage/credentialfile"
)

func main() {
	once := flag.Bool("once", false, "write the fixture credential file once")
	flag.Parse()

	if err := publish(*once); err != nil {
		slog.Error("could not publish fixture credentials", "error", err)
		os.Exit(1)
	}
}

func publish(once bool) error {
	data, err := os.ReadFile("/fixture-s3/s3.json")
	if err != nil {
		return err
	}
	var settings struct {
		Identities []struct {
			Name        string `json:"name"`
			Credentials []struct {
				AccessKey string `json:"accessKey"`
				SecretKey string `json:"secretKey"`
			} `json:"credentials"`
		} `json:"identities"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return errors.New("invalid SeaweedFS fixture credentials")
	}
	for _, identity := range settings.Identities {
		if identity.Name != "webshot" || len(identity.Credentials) == 0 {
			continue
		}
		key := identity.Credentials[0]
		for {
			c := credentialfile.Credentials{
				Version:         1,
				AccessKeyID:     key.AccessKey,
				SecretAccessKey: key.SecretKey,
				Expiration:      time.Now().UTC().Add(time.Hour),
			}
			if err := c.Write(credentialfile.Path); err != nil || once {
				return err
			}
			time.Sleep(30 * time.Minute)
		}
	}
	return errors.New("SeaweedFS fixture has no Webshot signing keys")
}
