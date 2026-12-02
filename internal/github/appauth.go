package github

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
	"net/http"
	"strconv"
	"sync"
	"time"
)

// ParsePrivateKey reads the PEM private key downloaded from the GitHub App
// settings (PKCS#1) or converted to PKCS#8.
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("private key: no PEM block found")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("private key: %w", err)
	}
	rsaKey, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return rsaKey, nil
}

// AppJWT builds the short-lived JWT a GitHub App uses to authenticate as
// itself. It is signed with RS256 using only the standard library: header and
// claims are base64url JSON, the signature is PKCS#1 v1.5 over SHA-256.
//
// iat is set 60 seconds in the past to tolerate clock drift, and exp to the
// 10-minute maximum minus a margin.
func AppJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign app jwt: %w", err)
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

// TokenSource returns a bearer token for API calls.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticToken is a TokenSource for a fixed token (GITHUB_TOKEN in Actions).
type StaticToken string

// Token implements TokenSource.
func (s StaticToken) Token(context.Context) (string, error) { return string(s), nil }

// InstallationTokens exchanges the App JWT for installation access tokens and
// caches each one until shortly before it expires (they last one hour).
type InstallationTokens struct {
	AppID   int64
	Key     *rsa.PrivateKey
	BaseURL string
	HTTP    *http.Client
	Now     func() time.Time

	mu    sync.Mutex
	cache map[int64]cachedToken
}

type cachedToken struct {
	token   string
	expires time.Time
}

// For returns a TokenSource bound to one installation.
func (it *InstallationTokens) For(installationID int64) TokenSource {
	return installationToken{it: it, id: installationID}
}

type installationToken struct {
	it *InstallationTokens
	id int64
}

func (t installationToken) Token(ctx context.Context) (string, error) {
	return t.it.token(ctx, t.id)
}

func (it *InstallationTokens) now() time.Time {
	if it.Now != nil {
		return it.Now()
	}
	return time.Now()
}

func (it *InstallationTokens) token(ctx context.Context, id int64) (string, error) {
	it.mu.Lock()
	defer it.mu.Unlock()
	if c, ok := it.cache[id]; ok && it.now().Before(c.expires.Add(-5*time.Minute)) {
		return c.token, nil
	}

	jwt, err := AppJWT(it.AppID, it.Key, it.now())
	if err != nil {
		return "", err
	}
	c := &Client{BaseURL: it.BaseURL, HTTP: it.HTTP, Auth: StaticToken(jwt)}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", id), "", nil, &out); err != nil {
		return "", fmt.Errorf("create installation token: %w", err)
	}
	if it.cache == nil {
		it.cache = map[int64]cachedToken{}
	}
	it.cache[id] = cachedToken{token: out.Token, expires: out.ExpiresAt}
	return out.Token, nil
}
