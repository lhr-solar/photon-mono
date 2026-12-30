package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAPIKeyStoreCreateVerifyListRevokeAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api_keys.json")
	store, err := openAPIKeyStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	plain, view, err := store.Create("alice@utexas.edu", "track laptop")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(plain, apiKeyPrefix) || len(plain) != len(apiKeyPrefix)+64 {
		t.Fatalf("unexpected key format: %q", plain)
	}
	if view.Owner != "alice@utexas.edu" || view.Label != "track laptop" || view.RevokedAt != nil {
		t.Fatalf("unexpected view: %+v", view)
	}

	// Plaintext must never be written to disk.
	rawDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read disk: %v", err)
	}
	if strings.Contains(string(rawDisk), plain) {
		t.Fatal("plaintext api key found in api_keys.json")
	}

	// Reopening from disk preserves the hashed key and verifies it.
	reopened, err := openAPIKeyStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, ok := reopened.Verify(plain)
	if !ok || got.ID != view.ID || got.LastUsedAt == nil {
		t.Fatalf("verify = (%+v, %v), want match with LastUsedAt", got, ok)
	}
	if _, ok := reopened.Verify(plain + "x"); ok {
		t.Fatal("modified key should not verify")
	}

	// Non-owner cannot revoke; owner can.
	if err := reopened.Revoke(view.ID, "bob@utexas.edu", false); err != errAPIKeyNotFound {
		t.Fatalf("non-owner revoke err = %v, want errAPIKeyNotFound", err)
	}
	if err := reopened.Revoke(view.ID, "alice@utexas.edu", false); err != nil {
		t.Fatalf("owner revoke: %v", err)
	}
	if _, ok := reopened.Verify(plain); ok {
		t.Fatal("revoked key must not verify")
	}
}

func TestLoadAllowedUsersExplicitEmailsOnly(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "roster.csv")
	if err := os.WriteFile(csvPath, []byte("Name,Seasons,Email\nAlice,2027,Alice@utexas.edu\nNoEmail,2027,\nWildcard,2027,@utexas.edu\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadAllowedUsers("bob@gmail.com, @utexas.edu, bad", csvPath)
	if err != nil {
		t.Fatalf("loadAllowedUsers: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("allowed = %v, want 2 explicit emails", got)
	}
	if _, ok := got["alice@utexas.edu"]; !ok {
		t.Fatalf("missing alice@utexas.edu in %v", got)
	}
	if _, ok := got["bob@gmail.com"]; !ok {
		t.Fatalf("missing bob@gmail.com in %v", got)
	}
}

func TestAPIKeyHTTPRoutesAndWebSocketV2Auth(t *testing.T) {
	h := newTestHub(t)
	store, err := openAPIKeyStore(filepath.Join(t.TempDir(), "api_keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	h.apiKeys = store
	handler := h.handler(false)

	// Unauthenticated POST /api/keys is rejected.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"label":"test"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST /api/keys status = %d, want 401", rec.Code)
	}

	// Authenticated LAN POST /api/keys creates a key.
	req := httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"label":"telemetry-script","owner":"alice@utexas.edu"}`))
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/keys status = %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Key   string `json:"key"`
		ID    string `json:"id"`
		Owner string `json:"owner"`
		Label string `json:"label"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !strings.HasPrefix(created.Key, apiKeyPrefix) || created.Owner != "alice@utexas.edu" {
		t.Fatalf("created = %+v", created)
	}

	// GET /api/keys lists metadata without leaking the plaintext key.
	listReq := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	listReq.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, listReq)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), created.Key) || !strings.Contains(rec.Body.String(), created.ID) {
		t.Fatalf("GET /api/keys = %d %s", rec.Code, rec.Body.String())
	}

	// WebSocket /v2 accepts the API key in hello.token.
	base := serveHub(t, h, false)
	conn := dialHub(t, base, nil)
	sendJSON(t, conn, hello(2, created.Key))
	var ack helloAck
	readInto(t, conn, &ack)
	wantUser := "key:alice@utexas.edu:" + created.ID
	if ack.Type != "hello_ack" || ack.User != wantUser {
		t.Fatalf("hello.token ack = %+v, want user %q", ack, wantUser)
	}
	_ = conn.Close(1000, "")

	// WebSocket /v2 also accepts the API key via Authorization: Bearer header.
	hdr := http.Header{"Authorization": {"Bearer " + created.Key}}
	conn2 := dialHub(t, base, hdr)
	sendJSON(t, conn2, hello(2, ""))
	var ack2 helloAck
	readInto(t, conn2, &ack2)
	if ack2.Type != "hello_ack" || ack2.User != wantUser {
		t.Fatalf("bearer ack = %+v, want user %q", ack2, wantUser)
	}
	_ = conn2.Close(1000, "")

	// Revoking via DELETE /api/keys/{id} immediately blocks further /v2 connections.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/keys/"+created.ID, nil)
	delReq.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, delReq)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/keys/%s status = %d: %s", created.ID, rec.Code, rec.Body.String())
	}
	conn3 := dialHub(t, base, nil)
	sendJSON(t, conn3, hello(2, created.Key))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := conn3.Read(ctx); err == nil {
		t.Fatal("revoked api key should have closed the /v2 connection")
	}
}

func TestAPIKeyCloudflareScopingAndLHRAllowlist(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	v := newAccessVerifier("lhr", "aud-1")
	v.keys = map[string]*rsa.PublicKey{"k1": &priv.PublicKey}
	v.fetched = time.Now()

	h := newTestHub(t)
	h.verifier = v
	h.allowedUsers = map[string]struct{}{"alice@utexas.edu": {}}
	store, err := openAPIKeyStore(filepath.Join(t.TempDir(), "api_keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	h.apiKeys = store
	handler := h.handler(true)

	aliceJWT := signToken(t, priv, "k1", map[string]any{
		"iss":   "https://lhr.cloudflareaccess.com",
		"aud":   []string{"aud-1"},
		"exp":   time.Now().Add(time.Hour).Unix(),
		"email": "alice@utexas.edu",
	})
	outsiderJWT := signToken(t, priv, "k1", map[string]any{
		"iss":   "https://lhr.cloudflareaccess.com",
		"aud":   []string{"aud-1"},
		"exp":   time.Now().Add(time.Hour).Unix(),
		"email": "outsider@utexas.edu",
	})

	// Non-LHR user on same @utexas.edu domain is blocked.
	req := httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"label":"nope"}`))
	req.Header.Set("Cf-Access-Jwt-Assertion", outsiderJWT)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("outsider POST /api/keys status = %d, want 403", rec.Code)
	}

	// LHR user can create a key; owner is forced to their verified email.
	req = httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"label":"my-key","owner":"spoof@utexas.edu"}`))
	req.Header.Set("Cf-Access-Jwt-Assertion", aliceJWT)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("alice POST /api/keys status = %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Key   string `json:"key"`
		Owner string `json:"owner"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Owner != "alice@utexas.edu" {
		t.Fatalf("owner = %q, want alice@utexas.edu (must ignore spoofed owner)", created.Owner)
	}

	// API key also authenticates against the CF /v2 listener via Authorization: Bearer.
	base := serveHub(t, h, true)
	conn := dialHub(t, base, http.Header{"Authorization": {"Bearer " + created.Key}})
	sendJSON(t, conn, hello(2, ""))
	var ack helloAck
	readInto(t, conn, &ack)
	if ack.Type != "hello_ack" || !strings.HasPrefix(ack.User, "key:alice@utexas.edu:") {
		t.Fatalf("cf bearer ack = %+v", ack)
	}
	_ = conn.Close(1000, "")
}
