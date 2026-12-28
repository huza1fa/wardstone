package google

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wardstone-project/wardstone/internal/connectors"
)

// TokenSource supplies a currently valid access token for each request.
type TokenSource interface {
	Token(context.Context) (string, error)
}

type staticToken string

func (t staticToken) Token(context.Context) (string, error) { return string(t), nil }

// Read-only on purpose. Wardstone has no Google write path, so its credential
// must not be able to change the directory either.
var directoryScopes = strings.Join([]string{
	"https://www.googleapis.com/auth/admin.directory.user.readonly",
	"https://www.googleapis.com/auth/admin.directory.group.readonly",
	"https://www.googleapis.com/auth/admin.directory.group.member.readonly",
}, " ")

const (
	maxCredentialsBytes = 64 << 10
	assertionLifetime   = time.Hour
	// Refresh early enough that a token cannot expire during a collection.
	tokenRefreshMargin = 5 * time.Minute
)

// ServiceAccount exchanges a signed assertion for short-lived tokens, using
// domain-wide delegation to act as one administrator with read-only scopes.
type ServiceAccount struct {
	email, keyID, subject, tokenURL string
	key                             *rsa.PrivateKey
	httpClient                      *http.Client
	now                             func() time.Time

	// refresh admits one caller at a time and guards the cached token.
	refresh chan struct{}
	token   string
	expires time.Time
}

// LoadServiceAccount reads a Google service-account JSON key. Errors never
// include file contents.
func LoadServiceAccount(path, subject string, httpClient *http.Client) (*ServiceAccount, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("Google credentials file cannot be opened")
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxCredentialsBytes+1))
	if err != nil || len(contents) > maxCredentialsBytes {
		return nil, errors.New("Google credentials file cannot be read or is too large")
	}
	return newServiceAccount(contents, subject, httpClient)
}

func newServiceAccount(contents []byte, subject string, httpClient *http.Client) (*ServiceAccount, error) {
	var credentials struct {
		Type       string `json:"type"`
		Email      string `json:"client_email"`
		PrivateKey string `json:"private_key"`
		KeyID      string `json:"private_key_id"`
		TokenURL   string `json:"token_uri"`
	}
	if err := json.Unmarshal(contents, &credentials); err != nil {
		return nil, errors.New("Google credentials file is not valid JSON")
	}
	if credentials.Type != "service_account" || credentials.Email == "" || credentials.TokenURL == "" {
		return nil, errors.New("Google credentials file must be a service account key")
	}
	if httpClient == nil || !validAccessEmail(subject) {
		return nil, errors.New("Google administrator subject must be an email address")
	}
	tokenURL, err := connectors.ParseBaseURL("Google token", credentials.TokenURL)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode([]byte(credentials.PrivateKey))
	if block == nil {
		return nil, errors.New("Google credentials file has no usable private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("Google credentials file has no usable private key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("Google credentials file must contain an RSA private key")
	}
	return &ServiceAccount{email: credentials.Email, keyID: credentials.KeyID, subject: subject, tokenURL: tokenURL.String(), key: key,
		httpClient: connectors.NoRedirectClient(httpClient), now: time.Now, refresh: make(chan struct{}, 1)}, nil
}

func (s *ServiceAccount) Token(ctx context.Context) (string, error) {
	select {
	case s.refresh <- struct{}{}:
		defer func() { <-s.refresh }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if s.token != "" && s.now().Before(s.expires.Add(-tokenRefreshMargin)) {
		return s.token, nil
	}
	assertion, err := s.assertion()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", connectors.NewProbeError(connectors.ProbeInvalidResponse)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	requested := s.now()
	response, err := s.httpClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", connectors.NewProbeError(connectors.ProbeUnavailable)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		status := response.StatusCode
		if status == http.StatusBadRequest {
			// Google reports a rejected key or missing delegation as 400.
			status = http.StatusUnauthorized
		}
		return "", connectors.NewProbeError(connectors.ProbeFailureForStatus(status))
	}
	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := decodeAccessResponse(response.Body, &result); err != nil || result.AccessToken == "" || result.ExpiresIn <= 0 {
		return "", connectors.NewProbeError(connectors.ProbeInvalidResponse)
	}
	s.token, s.expires = result.AccessToken, requested.Add(time.Duration(result.ExpiresIn)*time.Second)
	return s.token, nil
}

func (s *ServiceAccount) assertion() (string, error) {
	issued := s.now()
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": s.keyID})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{"iss": s.email, "sub": s.subject, "scope": directoryScopes, "aud": s.tokenURL,
		"iat": issued.Unix(), "exp": issued.Add(assertionLifetime).Unix()})
	if err != nil {
		return "", err
	}
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign Google assertion: %w", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}
