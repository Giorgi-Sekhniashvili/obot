package anonym

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/obot-platform/obot/logger"
)

var log = logger.Package()

// Client calls the anonymization API to redact PII from text.
type Client struct {
	baseURL   string
	appName   string
	secretKey string

	mu          sync.Mutex
	cachedToken string
	tokenExpiry time.Time

	httpClient *http.Client
}

// New returns a Client. baseURL should not have a trailing slash.
func New(baseURL, appName, secretKey string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		appName:    appName,
		secretKey:  secretKey,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

// Anonymize sends text to the anonymization API and returns the anonymized version.
func (c *Client) Anonymize(ctx context.Context, text string) (string, error) {
	const maxPreview = 120
	preview := text
	if len(preview) > maxPreview {
		preview = preview[:maxPreview] + "..."
	}
	log.Infof("anonym: anonymizing text (len=%d): %s", len(text), preview)

	token, err := c.accessToken(ctx)
	if err != nil {
		return "", fmt.Errorf("anonym: get token: %w", err)
	}

	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return "", fmt.Errorf("anonym: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/anonymizations/", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("anonym: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		log.Errorf("anonym: request failed: %v", err)
		return "", fmt.Errorf("anonym: do request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		log.Errorf("anonym: unexpected status %d from anonymization API", resp.StatusCode)
		return "", fmt.Errorf("anonym: unexpected status %d", resp.StatusCode)
	}

	var result struct {
		AnonymizedContent string `json:"anonymized_content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("anonym: decode response: %w", err)
	}

	resultPreview := result.AnonymizedContent
	if len(resultPreview) > maxPreview {
		resultPreview = resultPreview[:maxPreview] + "..."
	}
	log.Infof("anonym: anonymized result (len=%d): %s", len(result.AnonymizedContent), resultPreview)
	return result.AnonymizedContent, nil
}

// accessToken returns a valid bearer token, re-fetching from the API when the cached one is expired.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Use cached token if it has more than 30 seconds left.
	if c.cachedToken != "" && time.Until(c.tokenExpiry) > 30*time.Second {
		log.Infof("anonym: using cached token (expires in %s)", time.Until(c.tokenExpiry).Round(time.Second))
		return c.cachedToken, nil
	}

	log.Infof("anonym: fetching new access token from %s/api/token/ (appName=%s)", c.baseURL, c.appName)

	body, err := json.Marshal(map[string]string{
		"name":     c.appName,
		"password": c.secretKey,
	})
	if err != nil {
		return "", fmt.Errorf("marshal token request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/token/", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("do token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Errorf("anonym: token endpoint returned status %d", resp.StatusCode)
		return "", fmt.Errorf("token endpoint returned status %d", resp.StatusCode)
	}

	var tokenResp struct {
		Access string `json:"access"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", fmt.Errorf("decode token response: %w", err)
	}
	if tokenResp.Access == "" {
		return "", fmt.Errorf("token response missing 'access' field")
	}

	expiry, err := jwtExpiry(tokenResp.Access)
	if err != nil {
		// Fall back to a short TTL so we still work even if decoding fails.
		expiry = time.Now().Add(5 * time.Minute)
		log.Warnf("anonym: could not decode token expiry (%v), using 5m TTL", err)
	}

	log.Infof("anonym: obtained new access token, expires at %s", expiry.Format(time.RFC3339))
	c.cachedToken = tokenResp.Access
	c.tokenExpiry = expiry
	return c.cachedToken, nil
}

// jwtExpiry decodes the JWT payload (without verifying the signature) and
// returns the time represented by the "exp" claim.
func jwtExpiry(token string) (time.Time, error) {
	parts := strings.SplitN(token, ".", 3)
	if len(parts) != 3 {
		return time.Time{}, fmt.Errorf("invalid JWT format")
	}

	// JWT payload is base64url-encoded with optional padding.
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("decode JWT payload: %w", err)
	}

	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, fmt.Errorf("unmarshal JWT claims: %w", err)
	}
	if claims.Exp == 0 {
		return time.Time{}, fmt.Errorf("JWT has no exp claim")
	}

	return time.Unix(claims.Exp, 0), nil
}
