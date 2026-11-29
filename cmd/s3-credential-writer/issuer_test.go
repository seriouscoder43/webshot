package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/storage/credentialfile"
	"go.yaml.in/yaml/v3"
)

func TestYandexConfigurationPublishesRotatingCredentials(t *testing.T) {
	const (
		account = "aje01234567890123456"
		bucket  = "archive-bucket"
	)
	data, err := os.ReadFile("../../deploy/values/yandex.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.NewReplacer(
		"REPLACE_YANDEX_SA_ID", account,
		"REPLACE_BUCKET", bucket,
	).Replace(string(data)))
	var example struct {
		S3Credentials struct {
			Writer struct {
				Config issuerConfig `yaml:"config"`
			} `yaml:"writer"`
		} `yaml:"s3Credentials"`
	}
	if err := yaml.Unmarshal(data, &example); err != nil {
		t.Fatal(err)
	}
	settings := example.S3Credentials.Writer.Config
	if err := settings.validate(); err != nil {
		t.Fatal(err)
	}

	expiry := time.Now().UTC().Add(time.Hour)
	subjects := make(chan string, 4)
	var grants atomic.Int32
	handler := http.NewServeMux()
	handler.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("audience") != account ||
			r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:token-exchange" {
			t.Error("wrong token exchange parameters")
		}
		subjects <- r.Form.Get("subject_token")
		if err := json.MarshalWrite(w, map[string]any{
			"access_token": "iam-token",
			"expires_in":   3600,
		}); err != nil {
			t.Error(err)
		}
	})
	handler.HandleFunc("POST /keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer iam-token" {
			t.Error("missing IAM bearer token")
		}
		var body map[string]string
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Error(err)
		}
		var policy struct {
			Statement []struct {
				Action   []string
				Resource string
			}
		}
		if err := json.Unmarshal([]byte(body["policy"]), &policy); err != nil {
			t.Error(err)
		}
		if body["subjectId"] != account || body["duration"] != "3600s" ||
			body["sessionName"] == "" || len(policy.Statement) != 1 ||
			policy.Statement[0].Resource != "arn:aws:s3:::"+bucket+"/*" ||
			strings.Join(policy.Statement[0].Action, ",") != "s3:PutObject,s3:DeleteObject" {
			t.Error("wrong scope for ephemeral credentials")
		}

		var key string
		switch grants.Add(1) {
		case 1:
			key = "first"
		case 2:
			key = "second"
		default:
			http.Error(w, "sensitive response", http.StatusServiceUnavailable)
			return
		}
		if err := json.MarshalWrite(w, map[string]string{
			"accessKeyId":  key,
			"secret":       "s3-secret",
			"sessionToken": key + "-session",
			"expiresAt":    expiry.Format(time.RFC3339Nano),
		}); err != nil {
			t.Error(err)
		}
	})
	endpoint := httptest.NewTLSServer(handler)
	defer endpoint.Close()
	settings.TokenExchange.URL = endpoint.URL + "/token"
	settings.Mint.URL = endpoint.URL + "/keys"

	dir := t.TempDir()
	identity := filepath.Join(dir, "token")
	output := filepath.Join(dir, "credentials.json")
	for _, revision := range []string{"first", "second"} {
		if err := os.WriteFile(identity, []byte(revision+"-identity"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := settings.refresh(t.Context(), endpoint.Client(), identity, output)
		if err != nil || !got.Equal(expiry) {
			t.Fatalf("refresh expiry = %v, %v", got, err)
		}
		if <-subjects != revision+"-identity" {
			t.Fatal("refresh did not read the projected token again")
		}
		current, err := credentialfile.Read(output)
		if err != nil || current.AccessKeyID != revision || current.SessionToken != revision+"-session" ||
			!current.Expiration.Equal(expiry) {
			t.Fatal("unexpected published credentials")
		}
		info, err := os.Stat(output)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("credential file must have mode 0600")
		}
	}

	if _, err := settings.refresh(t.Context(), endpoint.Client(), identity, output); err == nil ||
		!strings.Contains(err.Error(), "HTTP 503") ||
		strings.Contains(err.Error(), "sensitive response") {
		t.Fatalf("expected a sanitized issuer error, got %v", err)
	}
	current, err := credentialfile.Read(output)
	if err != nil || current.AccessKeyID != "second" {
		t.Fatal("failed renewal replaced the valid credential file")
	}
}

func TestRenewalDelay(t *testing.T) {
	now := time.Now()
	if got := renewalDelay(now.Add(time.Hour), now); got != 55*time.Minute {
		t.Fatalf("one-hour renewal delay = %v", got)
	}
	if got := renewalDelay(now.Add(3*time.Minute), now); got != 90*time.Second {
		t.Fatalf("short grant renewal delay = %v", got)
	}
}
