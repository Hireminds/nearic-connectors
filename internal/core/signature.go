package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"time"
)

func SignRequest(ctx context.Context, endpoint, contentType string, body []byte, key ed25519.PrivateKey, keyID, token string) (*http.Request, error) {
	return SignRequestWithMethod(ctx, http.MethodPost, endpoint, contentType, body, key, keyID, token)
}

func SignRequestWithMethod(ctx context.Context, method, endpoint, contentType string, body []byte, key ed25519.PrivateKey, keyID, token string) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(body)
	contentDigest := "sha-256=:" + base64.StdEncoding.EncodeToString(digest[:]) + ":"
	auth := "Bearer " + token
	now := time.Now().Unix()
	params := fmt.Sprintf(`("@method" "@target-uri" "content-digest" "content-type" "authorization");created=%d;expires=%d;nonce="%s";keyid="%s";tag="nearic-context-v1"`,
		now, now+60, base64.RawURLEncoding.EncodeToString(nonce[:]), keyID)
	base := fmt.Sprintf("\"@method\": %s\n\"@target-uri\": %s\n\"content-digest\": %s\n\"content-type\": %s\n\"authorization\": %s\n\"@signature-params\": %s",
		method, request.URL.String(), contentDigest, contentType, auth, params)
	request.Header.Set("Authorization", auth)
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Content-Digest", contentDigest)
	request.Header.Set("Signature-Input", "sig1="+params)
	request.Header.Set("Signature", "sig1=:"+base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(base)))+":")
	return request, nil
}
