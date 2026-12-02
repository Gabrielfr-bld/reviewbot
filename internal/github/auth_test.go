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
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestVerifySignature(t *testing.T) {
	secret := []byte("s3cret")
	payload := []byte(`{"action":"opened"}`)
	valid := Sign(secret, payload)

	tests := []struct {
		name    string
		secret  []byte
		payload []byte
		header  string
		wantErr bool
	}{
		{"valid", secret, payload, valid, false},
		{"tampered payload", secret, []byte(`{"action":"closed"}`), valid, true},
		{"wrong secret", []byte("other"), payload, valid, true},
		{"missing prefix", secret, payload, strings.TrimPrefix(valid, "sha256="), true},
		{"sha1 header", secret, payload, "sha1=abc", true},
		{"not hex", secret, payload, "sha256=zzzz", true},
		{"empty header", secret, payload, "", true},
		{"no secret configured", nil, payload, valid, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := VerifySignature(tt.secret, tt.payload, tt.header)
			if (err != nil) != tt.wantErr {
				t.Errorf("VerifySignature() err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestParsePullRequestEvent(t *testing.T) {
	payload := `{"action":"synchronize","number":12,
		"pull_request":{"title":"T","body":"B","draft":false,"state":"open","head":{"sha":"h1"},"base":{"sha":"b1"}},
		"repository":{"full_name":"octo/app"},"installation":{"id":42}}`
	ev, err := ParsePullRequestEvent([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	owner, repo := ev.Repo()
	if owner != "octo" || repo != "app" || ev.Installation.ID != 42 || ev.PullRequest.Head.SHA != "h1" || !ev.ShouldReview() {
		t.Errorf("event = %+v", ev)
	}

	for action, want := range map[string]bool{"opened": true, "reopened": true, "ready_for_review": true, "closed": false, "labeled": false, "edited": false} {
		ev.Action = action
		if ev.ShouldReview() != want {
			t.Errorf("ShouldReview(%s) = %v", action, !want)
		}
	}
	ev.Action, ev.PullRequest.Draft = "opened", true
	if ev.ShouldReview() {
		t.Error("drafts should not be reviewed")
	}
	if _, err := ParsePullRequestEvent([]byte(`{"action":"opened"}`)); err == nil {
		t.Error("want error for incomplete payload")
	}
}

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestParsePrivateKey(t *testing.T) {
	k := testKey(t)
	pkcs1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	pkcs8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for name, data := range map[string][]byte{"pkcs1": pkcs1, "pkcs8": pkcs8} {
		got, err := ParsePrivateKey(data)
		if err != nil || !got.Equal(k) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := ParsePrivateKey([]byte("not pem")); err == nil {
		t.Error("want error for garbage")
	}
}

func TestAppJWT(t *testing.T) {
	k := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	tok, err := AppJWT(123, k, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt has %d parts", len(parts))
	}
	enc := base64.RawURLEncoding
	var header, claims map[string]any
	h, _ := enc.DecodeString(parts[0])
	c, _ := enc.DecodeString(parts[1])
	_ = json.Unmarshal(h, &header)
	_ = json.Unmarshal(c, &claims)
	if header["alg"] != "RS256" || claims["iss"] != "123" ||
		claims["iat"] != float64(now.Unix()-60) || claims["exp"] != float64(now.Add(9*time.Minute).Unix()) {
		t.Errorf("header = %v claims = %v", header, claims)
	}
	sig, _ := enc.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Errorf("signature does not verify: %v", err)
	}
}

func TestInstallationTokensCache(t *testing.T) {
	k := testKey(t)
	var calls atomic.Int32
	now := time.Unix(1_800_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/42/access_tokens" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			t.Errorf("missing app jwt: %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": fmt.Sprintf("ghs_%d", n), "expires_at": now.Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	it := &InstallationTokens{AppID: 1, Key: k, BaseURL: srv.URL, Now: func() time.Time { return now }}
	src := it.For(42)
	for range 3 {
		tok, err := src.Token(context.Background())
		if err != nil || tok != "ghs_1" {
			t.Fatalf("token = %q, %v", tok, err)
		}
	}
	// Within five minutes of expiry the token is refreshed.
	now = now.Add(56 * time.Minute)
	if tok, _ := src.Token(context.Background()); tok != "ghs_2" || calls.Load() != 2 {
		t.Errorf("token = %q after %d calls, want a refresh", tok, calls.Load())
	}
}

func TestInstallationTokensError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
	}))
	defer srv.Close()
	it := &InstallationTokens{AppID: 1, Key: testKey(t), BaseURL: srv.URL}
	_, err := it.For(1).Token(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 401 || !strings.Contains(err.Error(), "Bad credentials") {
		t.Errorf("err = %v", err)
	}
}
