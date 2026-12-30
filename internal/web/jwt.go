// Minimal HS256 tokens for the panel cookie: no dependencies, the algorithm
// is fixed at issue and never chosen by the client, signatures are compared
// constant-time and every rejection answers the same opaque error.
package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// jwtAlg is the only accepted algorithm.
const jwtAlg = "HS256"

// errToken marks every rejected token; the panel answers 401 without
// leaking whether the signature, the lifetime or the account failed.
var errToken = errors.New("token rejected")

// tokenClaims are the signed payload of the session cookie: the account, its
// per-login CSRF secret, the logout id and the lifetime.
type tokenClaims struct {
	Login   string `json:"login"`
	CSRF    string `json:"csrf"`
	JTI     string `json:"jti"`
	Issued  int64  `json:"iat"`
	Expires int64  `json:"exp"`
}

// jwtKey derives the signing key of one account's tokens: an HMAC over the
// credentials with a fixed domain key. A password change invalidates every
// token of the account; nothing new is stored in the config.
func jwtKey(login, password string) []byte {
	h := hmac.New(sha256.New, []byte("1936-web-jwt-v1"))
	h.Write([]byte(login))
	h.Write([]byte{0})
	h.Write([]byte(password))
	return h.Sum(nil)
}

// jwtIssue signs the claims and returns the compact token.
func jwtIssue(key []byte, c tokenClaims) (string, error) {
	head, err := json.Marshal(map[string]string{"alg": jwtAlg, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	h, b := enc.EncodeToString(head), enc.EncodeToString(body)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(h))
	mac.Write([]byte{'.'})
	mac.Write([]byte(b))
	return h + "." + b + "." + enc.EncodeToString(mac.Sum(nil)), nil
}

// jwtParse verifies the compact token under one key at the given instant and
// returns the claims. The header must claim exactly HS256, the signature is
// compared constant-time, the lifetime must lie in the future and the claims
// must be whole: a half-crafted token never counts as a session.
func jwtParse(key []byte, token string, now time.Time) (tokenClaims, error) {
	enc := base64.RawURLEncoding
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return tokenClaims{}, errToken
	}
	var head struct {
		Alg string `json:"alg"`
	}
	raw, err := enc.DecodeString(parts[0])
	if err != nil || json.Unmarshal(raw, &head) != nil || head.Alg != jwtAlg {
		return tokenClaims{}, errToken
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return tokenClaims{}, errToken
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(parts[0]))
	mac.Write([]byte{'.'})
	mac.Write([]byte(parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return tokenClaims{}, errToken
	}
	raw, err = enc.DecodeString(parts[1])
	if err != nil {
		return tokenClaims{}, errToken
	}
	var c tokenClaims
	if json.Unmarshal(raw, &c) != nil {
		return tokenClaims{}, errToken
	}
	if c.Expires <= 0 || now.Unix() >= c.Expires ||
		c.Login == "" || c.CSRF == "" || c.JTI == "" {
		return tokenClaims{}, errToken
	}
	return c, nil
}
