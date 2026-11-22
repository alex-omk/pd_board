package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// signer turns small structs into tamper-proof cookie values:
// base64url(JSON) "." base64url(HMAC-SHA256). Each purpose (session, OIDC
// login flow) gets its own key, so one kind of cookie can't pass as another.
type signer struct{ key []byte }

func newSigner(secret []byte, purpose string) signer {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("pdboard/" + purpose))
	return signer{key: m.Sum(nil)}
}

var errBadCookie = errors.New("invalid cookie")

func (s signer) mac(payload string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

func (s signer) encode(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.mac(payload)), nil
}

func (s signer) decode(value string, v any) error {
	payload, sig, ok := strings.Cut(value, ".")
	if !ok {
		return errBadCookie
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(payload)) {
		return errBadCookie
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return errBadCookie
	}
	if json.Unmarshal(b, v) != nil {
		return errBadCookie
	}
	return nil
}

// session is what the session cookie carries. It is signed, not encrypted:
// nothing secret goes in here.
type session struct {
	Name    string `json:"n"`           // display name
	Subject string `json:"s"`           // what the logs call the user (username, email)
	ID      string `json:"u"`           // stable user ID within the method: profile key
	Method  string `json:"m"`           // methodLocal, methodOIDC or methodPD
	Expires int64  `json:"e"`           // unix seconds
	Key     string `json:"k,omitempty"` // local: fingerprint of the credentials
	SID     string `json:"i,omitempty"` // pagerduty: key of the in-memory token
}

func (s session) expired(now time.Time) bool { return now.Unix() >= s.Expires }

// oidcFlow is kept in a short-lived cookie between the redirect to the
// provider and the callback.
type oidcFlow struct {
	State    string `json:"st"`
	Nonce    string `json:"no"`
	Verifier string `json:"pv"` // PKCE code verifier
	Next     string `json:"nx"`
	Expires  int64  `json:"e"`
}
