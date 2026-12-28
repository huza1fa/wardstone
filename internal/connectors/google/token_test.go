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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wardstone-project/wardstone/internal/connectors"
)

func serviceAccountKey(t *testing.T, tokenURL string) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := json.Marshal(map[string]string{"type": "service_account", "client_email": "reader@project.example.com", "private_key_id": "key-1",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded})), "token_uri": tokenURL})
	if err != nil {
		t.Fatal(err)
	}
	return contents, key
}

func TestServiceAccountSignsCachesAndRefreshesTokens(t *testing.T) {
	var issued atomic.Int32
	var key *rsa.PrivateKey
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			parts := strings.Split(r.FormValue("assertion"), ".")
			if len(parts) != 3 {
				t.Errorf("assertion has %d parts", len(parts))
				return
			}
			digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
			if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
				t.Errorf("signature: %v", err)
			}
			payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var claims struct {
				Iss, Sub, Scope, Aud string
				Iat, Exp             int64
			}
			if err := json.Unmarshal(payload, &claims); err != nil || claims.Sub != "admin@example.com" || claims.Aud != server.URL+"/token" || claims.Exp-claims.Iat != 3600 {
				t.Errorf("claims = %+v err=%v", claims, err)
			}
			for _, scope := range strings.Fields(claims.Scope) {
				if !strings.HasSuffix(scope, ".readonly") {
					t.Errorf("scope %s can write", scope)
				}
			}
			issued.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"token-` + string(rune('0'+issued.Load())) + `","expires_in":3600,"token_type":"Bearer"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"1","primaryEmail":"` + r.Header.Get("Authorization") + `"}`))
	}))
	defer server.Close()
	var contents []byte
	contents, key = serviceAccountKey(t, server.URL+"/token")
	path := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	account, err := LoadServiceAccount(path, "admin@example.com", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	account.now = func() time.Time { return now }
	client, err := NewHTTPClientWithTokens(server.URL, account, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if user, err := client.GetUser(context.Background(), "jane@example.com"); err != nil || user.PrimaryEmail != "Bearer token-1" {
				t.Errorf("user=%+v err=%v", user, err)
			}
		}()
	}
	group.Wait()
	if issued.Load() != 1 {
		t.Fatalf("issued %d tokens for one lifetime", issued.Load())
	}
	now = now.Add(56 * time.Minute)
	if user, err := client.GetUser(context.Background(), "jane@example.com"); err != nil || user.PrimaryEmail != "Bearer token-2" {
		t.Fatalf("expiring token was reused: %+v err=%v", user, err)
	}
}

func TestServiceAccountErrorsHideCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"unauthorized_client","error_description":"private detail"}`))
	}))
	defer server.Close()
	contents, _ := serviceAccountKey(t, server.URL)
	account, err := newServiceAccount(contents, "admin@example.com", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := account.Token(context.Background()); err == nil || accessFailure(err) != string(connectors.ProbeFailureForStatus(http.StatusUnauthorized)) || strings.Contains(err.Error(), "private") {
		t.Fatalf("err = %v", err)
	}
	for name, invalid := range map[string]string{
		"not json": "{secret", "user credential": `{"type":"authorized_user","client_email":"a@b.example","token_uri":"https://oauth2.googleapis.com/token"}`,
		"plain http": strings.Replace(string(contents), server.URL, "http://tokens.example.com", 1),
		"no key":     `{"type":"service_account","client_email":"a@b.example","token_uri":"https://oauth2.googleapis.com/token","private_key":"secret"}`,
	} {
		if _, err := newServiceAccount([]byte(invalid), "admin@example.com", server.Client()); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}
