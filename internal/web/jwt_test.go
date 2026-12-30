package web

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A token round-trips: issue → parse with the same key returns the claims.
func TestJWTRoundTrip(t *testing.T) {
	key := jwtKey("host", "s3cret")
	c := tokenClaims{Login: "host", CSRF: "csrf", JTI: "j1", Issued: 1000, Expires: 2000}
	tok, err := jwtIssue(key, c)
	if err != nil || tok == "" {
		t.Fatalf("issue: %v", err)
	}
	got, err := jwtParse(key, tok, time.Unix(1500, 0))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got != c {
		t.Fatalf("claims changed: %+v want %+v", got, c)
	}
}

// Forgery fails: a foreign key, a tampered signature and a client-chosen
// algorithm are all rejected with the same opaque error.
func TestJWTForgeryRejected(t *testing.T) {
	key := jwtKey("host", "s3cret")
	c := tokenClaims{Login: "host", CSRF: "csrf", JTI: "j1", Issued: 1000, Expires: 2000}
	tok, err := jwtIssue(key, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jwtParse(jwtKey("host", "other"), tok, time.Unix(1500, 0)); err != errToken {
		t.Fatalf("foreign key accepted: %v", err)
	}
	b := []byte(tok)
	b[len(b)-2] ^= 1
	if _, err := jwtParse(key, string(b), time.Unix(1500, 0)); err != errToken {
		t.Fatalf("tampered signature accepted: %v", err)
	}
	// alg: none with an empty signature.
	evil, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	body, _ := json.Marshal(c)
	forged := base64.RawURLEncoding.EncodeToString(evil) + "." +
		base64.RawURLEncoding.EncodeToString(body) + "."
	if _, err := jwtParse(key, forged, time.Unix(1500, 0)); err != errToken {
		t.Fatalf("alg none accepted: %v", err)
	}
	// HS384 claimed in the header.
	evil, _ = json.Marshal(map[string]string{"alg": "HS384", "typ": "JWT"})
	forged = base64.RawURLEncoding.EncodeToString(evil) + "." +
		base64.RawURLEncoding.EncodeToString(body) + "." + strings.Split(tok, ".")[2]
	if _, err := jwtParse(key, forged, time.Unix(1500, 0)); err != errToken {
		t.Fatalf("foreign alg accepted: %v", err)
	}
}

// An expired token is rejected; a live one before expiry parses at the same
// instant.
func TestJWTExpiry(t *testing.T) {
	key := jwtKey("host", "s3cret")
	c := tokenClaims{Login: "host", CSRF: "csrf", JTI: "j1", Issued: 1000, Expires: 2000}
	tok, _ := jwtIssue(key, c)
	if _, err := jwtParse(key, tok, time.Unix(2000, 0)); err != errToken {
		t.Fatalf("expired token accepted: %v", err)
	}
	if _, err := jwtParse(key, tok, time.Unix(1999, 0)); err != nil {
		t.Fatalf("live token rejected: %v", err)
	}
	// A token without a lifetime never counts as valid.
	c.Expires = 0
	tok, _ = jwtIssue(key, c)
	if _, err := jwtParse(key, tok, time.Unix(1500, 0)); err != errToken {
		t.Fatalf("endless token accepted: %v", err)
	}
}
