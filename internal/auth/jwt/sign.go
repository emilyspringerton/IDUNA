package jwt

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Sign creates an ES256 JWT with the provided claims map.
// It adds the "alg", "typ", and "kid" header fields automatically.
func Sign(k *Keys, claims map[string]any) (string, error) {
	header := map[string]string{
		"alg": "ES256",
		"typ": "JWT",
		"kid": k.KeyID,
	}
	hBytes, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	cBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	hEnc := base64.RawURLEncoding.EncodeToString(hBytes)
	cEnc := base64.RawURLEncoding.EncodeToString(cBytes)
	sigInput := hEnc + "." + cEnc

	digest := sha256.Sum256([]byte(sigInput))
	r, s, err := ecdsa.Sign(rand.Reader, k.Private, digest[:])
	if err != nil {
		return "", err
	}

	// Encode r and s as fixed-size 32-byte big-endian; concatenate for the sig.
	sig := append(padTo32(r), padTo32(s)...)
	sigEnc := base64.RawURLEncoding.EncodeToString(sig)

	return sigInput + "." + sigEnc, nil
}

// TrainingAudience is the "aud" of an AI training token (internal/training): a 48-hour credential that
// may push checkpoints and work the training job queue, and nothing else. Verify refuses it, so every
// existing route -- the admin back office, the IAM, player data, token refresh -- rejects one without
// having to know about it; only VerifyTraining, used by the few training routes, accepts it.
const TrainingAudience = "iduna-training"

// ErrTrainingToken is returned by Verify for a training token.
var ErrTrainingToken = errors.New("jwt: training token is not accepted here")

// Verify parses and verifies an ES256 JWT. Returns the claims map or an error.
// A training token (aud TrainingAudience) is refused; see VerifyTraining.
func Verify(k *Keys, tokenStr string) (map[string]any, error) {
	claims, err := verify(k, tokenStr)
	if err != nil {
		return nil, err
	}
	if HasAudience(claims, TrainingAudience) {
		return nil, ErrTrainingToken
	}
	return claims, nil
}

// VerifyTraining verifies a training token: a valid ES256 JWT whose aud is TrainingAudience. Any other
// token is refused. The caller must still check the token's row (revocation) -- see internal/training.
func VerifyTraining(k *Keys, tokenStr string) (map[string]any, error) {
	claims, err := verify(k, tokenStr)
	if err != nil {
		return nil, err
	}
	if !HasAudience(claims, TrainingAudience) {
		return nil, errors.New("jwt: not a training token")
	}
	return claims, nil
}

// HasAudience reports whether claims' "aud" (a string or a list) contains want.
func HasAudience(claims map[string]any, want string) bool {
	switch a := claims["aud"].(type) {
	case string:
		return a == want
	case []any:
		for _, v := range a {
			if s, _ := v.(string); s == want {
				return true
			}
		}
	case []string:
		for _, s := range a {
			if s == want {
				return true
			}
		}
	}
	return false
}

func verify(k *Keys, tokenStr string) (map[string]any, error) {
	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		return nil, errors.New("jwt: malformed token")
	}

	// Verify header
	hBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("jwt: bad header encoding: %w", err)
	}
	var header map[string]string
	if err := json.Unmarshal(hBytes, &header); err != nil {
		return nil, fmt.Errorf("jwt: bad header json: %w", err)
	}
	if header["alg"] != "ES256" {
		return nil, fmt.Errorf("jwt: unexpected alg %q", header["alg"])
	}

	// Verify signature
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("jwt: bad sig encoding: %w", err)
	}
	if len(sigBytes) != 64 {
		return nil, errors.New("jwt: unexpected sig length")
	}
	r := new(big.Int).SetBytes(sigBytes[:32])
	s := new(big.Int).SetBytes(sigBytes[32:])

	sigInput := parts[0] + "." + parts[1]
	digest := sha256.Sum256([]byte(sigInput))

	if !ecdsa.Verify(&k.Private.PublicKey, digest[:], r, s) {
		return nil, errors.New("jwt: signature verification failed")
	}

	// Decode claims
	cBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("jwt: bad claims encoding: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(cBytes, &claims); err != nil {
		return nil, fmt.Errorf("jwt: bad claims json: %w", err)
	}

	// Check expiry
	if exp, ok := claims["exp"]; ok {
		var expUnix int64
		switch v := exp.(type) {
		case float64:
			expUnix = int64(v)
		case json.Number:
			expUnix, _ = v.Int64()
		}
		if expUnix > 0 && time.Now().Unix() > expUnix {
			return nil, errors.New("jwt: token expired")
		}
	}

	return claims, nil
}
