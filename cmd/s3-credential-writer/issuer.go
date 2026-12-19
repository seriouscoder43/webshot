package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/storage/credentialfile"
)

type issuerConfig struct {
	TokenExchange struct {
		URL  string            `yaml:"url"`
		Form map[string]string `yaml:"form"`
	} `yaml:"token_exchange"`
	Mint struct {
		URL              string            `yaml:"url"`
		Body             map[string]string `yaml:"body"`
		SessionNameField string            `yaml:"session_name_field"`
		Fields           struct {
			AccessKeyID     string `yaml:"access_key_id"`
			SecretAccessKey string `yaml:"secret_access_key"`
			SessionToken    string `yaml:"session_token"`
			Expiration      string `yaml:"expiration"`
		} `yaml:"fields"`
	} `yaml:"mint"`
}

func (c issuerConfig) validate() error {
	for name, endpoint := range map[string]string{
		"token_exchange.url": c.TokenExchange.URL,
		"mint.url":           c.Mint.URL,
	} {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" ||
			u.User != nil || u.Fragment != "" {
			return fmt.Errorf("%s must be an HTTPS URL without user info or fragment", name)
		}
	}

	if _, exists := c.TokenExchange.Form["subject_token"]; exists {
		return errors.New("subject_token comes from the projected ServiceAccount token file")
	}
	if _, exists := c.Mint.Body[c.Mint.SessionNameField]; exists && c.Mint.SessionNameField != "" {
		return errors.New("mint.body must omit the generated session name field")
	}
	fields := c.Mint.Fields
	if fields.AccessKeyID == "" || fields.SecretAccessKey == "" || fields.Expiration == "" {
		return errors.New("mint.fields requires access_key_id, secret_access_key, and expiration")
	}
	return nil
}

func (c issuerConfig) refresh(
	ctx context.Context,
	client *http.Client,
	identityPath, outputPath string,
) (time.Time, error) {
	identity, err := os.ReadFile(identityPath)
	if err != nil {
		return time.Time{}, fmt.Errorf("read projected ServiceAccount token: %w", err)
	}
	subject := strings.TrimSpace(string(identity))
	if subject == "" {
		return time.Time{}, errors.New("projected ServiceAccount token is empty")
	}

	form := make(url.Values, len(c.TokenExchange.Form)+1)
	for key, value := range c.TokenExchange.Form {
		form.Set(key, value)
	}
	form.Set("subject_token", subject)
	exchange, err := post(
		ctx, client, c.TokenExchange.URL, "application/x-www-form-urlencoded", []byte(form.Encode()), "",
	)
	if err != nil {
		return time.Time{}, fmt.Errorf("exchange ServiceAccount token: %w", err)
	}
	bearer, _ := exchange["access_token"].(string)
	if strings.TrimSpace(bearer) == "" || strings.ContainsAny(bearer, " \t\r\n") {
		return time.Time{}, errors.New("token exchange returned an invalid access token")
	}

	body := make(map[string]string, len(c.Mint.Body)+1)
	maps.Copy(body, c.Mint.Body)
	if c.Mint.SessionNameField != "" {
		body[c.Mint.SessionNameField] = "webshotd-" + uuid.New().String()
	}
	data, err := json.Marshal(body)
	if err != nil {
		return time.Time{}, errors.New("could not encode the S3 credential request")
	}
	grant, err := post(ctx, client, c.Mint.URL, "application/json", data, bearer)
	if err != nil {
		return time.Time{}, fmt.Errorf("request S3 credentials: %w", err)
	}

	fields := c.Mint.Fields
	key, _ := grant[fields.AccessKeyID].(string)
	secret, _ := grant[fields.SecretAccessKey].(string)
	expires, _ := grant[fields.Expiration].(string)
	expiry, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		return time.Time{}, errors.New("issuer returned an invalid credential expiry")
	}
	var token string
	if fields.SessionToken != "" {
		token, _ = grant[fields.SessionToken].(string)
		if strings.TrimSpace(token) == "" {
			return time.Time{}, errors.New("issuer omitted the configured S3 session token")
		}
	}
	credentials := credentialfile.Credentials{
		Version:         1,
		AccessKeyID:     key,
		SecretAccessKey: secret,
		SessionToken:    token,
		Expiration:      expiry.UTC(),
	}
	if err := credentials.Write(outputPath); err != nil {
		return time.Time{}, fmt.Errorf("publish S3 credentials: %w", err)
	}
	return expiry, nil
}

func post(
	ctx context.Context,
	client *http.Client,
	endpoint, contentType string,
	body []byte,
	bearer string,
) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid issuer request")
	}
	req.Header.Set("Content-Type", contentType)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		// Do not include request data or provider response contents in logs.
		return nil, errors.New("issuer request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("issuer returned HTTP %d", resp.StatusCode)
	}
	const maxResponseBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return nil, errors.New("could not read issuer response")
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil || result == nil {
		return nil, errors.New("issuer returned invalid JSON")
	}
	return result, nil
}
