package iam

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"lux.network/crypto/pq/mldsa/mldsa65"

	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/env"
)

const (
	// selfMintTTL keeps cold-start self-minted machine tokens short-lived so
	// ahead's half-life refresh (2.5m) transitions back to /v1/iam/oauth/token
	// as soon as hanzo-cloud's HTTP listener is serving.
	selfMintTTL = 5 * time.Minute

	// selfMintFailoverTimeout bounds the remote HTTP call to IAM when a local
	// MLDSA65 signing key is mounted so a blackholed Service VIP during cold
	// boot fails over to in-process Pure-PQ minting within 5s instead of 30s.
	selfMintFailoverTimeout = 5 * time.Second

	algMLDSA65 = "MLDSA65"
)

type selfMintHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

type selfMintClaims struct {
	Issuer            string   `json:"iss"`
	Subject           string   `json:"sub"`
	Audience          []string `json:"aud"`
	ExpiresAt         int64    `json:"exp"`
	NotBefore         int64    `json:"nbf"`
	IssuedAt          int64    `json:"iat"`
	ID                string   `json:"jti"`
	Scope             string   `json:"scope"`
	Owner             string   `json:"owner"`
	Organization      string   `json:"organization"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
	Type              string   `json:"type"`
	Azp               string   `json:"azp"`
	TokenType         string   `json:"tokenType"`
}

// canSelfMint reports whether this process has a mounted Pure-PQ MLDSA65 IAM
// signing key available for cold-start self-minting. Only hanzo-cloud itself
// mounts IAM_SIGNING_KEYS.
func canSelfMint() bool {
	_, _, err := loadLocalMLDSA65Key()
	return err == nil
}

// SelfMintMachineToken signs a short-lived Pure-PQ MLDSA65 machine JWT
// in-process using the mounted IAM_SIGNING_KEYS key (e.g. cert-hanzo-mldsa65).
//
// This breaks the circular cold-start bootstrap deadlock when hanzo-cloud
// itself must authenticate a Zero Trust fabric session (sql.zt / kv.zt) before
// its own :8000 /v1/iam/oauth/token listener is up. Returns (nil, false) when
// no local MLDSA65 signing key is mounted or clientID is empty.
func SelfMintMachineToken(clientID, resource string) (*oauth2.Token, bool) {
	return selfMintMachineToken(clientID, resource, time.Now)
}

func selfMintMachineToken(clientID, resource string, nowFn func() time.Time) (*oauth2.Token, bool) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, false
	}
	sk, kid, err := loadLocalMLDSA65Key()
	if err != nil {
		return nil, false
	}
	now := nowFn().UTC()
	exp := now.Add(selfMintTTL)

	org := selfMintOrg()
	aud := strings.TrimSpace(resource)
	if aud == "" {
		aud = clientID
	}
	var jtiBuf [16]byte
	if _, err := rand.Read(jtiBuf[:]); err != nil {
		return nil, false
	}

	hdrBytes, err := json.Marshal(selfMintHeader{
		Alg: algMLDSA65,
		Kid: kid,
		Typ: "JWT",
	})
	if err != nil {
		return nil, false
	}
	claimsBytes, err := json.Marshal(selfMintClaims{
		Issuer:            Issuer(),
		Subject:           "admin/" + clientID,
		Audience:          []string{aud},
		ExpiresAt:         exp.Unix(),
		NotBefore:         now.Unix(),
		IssuedAt:          now.Unix(),
		ID:                hex.EncodeToString(jtiBuf[:]),
		Scope:             MachineScope,
		Owner:             org,
		Organization:      org,
		Name:              clientID,
		PreferredUsername: clientID,
		Type:              "program",
		Azp:               clientID,
		TokenType:         "access-token",
	})
	if err != nil {
		return nil, false
	}

	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(hdrBytes) + "." + enc.EncodeToString(claimsBytes)
	sig, err := mldsa65.Sign(sk, []byte(signingInput), nil, false)
	if err != nil {
		return nil, false
	}
	jwtStr := signingInput + "." + enc.EncodeToString(sig)

	tok := (&oauth2.Token{
		AccessToken: jwtStr,
		TokenType:   "Bearer",
		Expiry:      exp,
	}).WithExtra(map[string]any{
		"scope":     MachineScope,
		"self_mint": true,
	})
	return tok, true
}

func selfMintOrg() string {
	if org := strings.TrimSpace(os.Getenv("IAM_ORG")); org != "" {
		return org
	}
	if b := strings.TrimSpace(env.Or("CLOUD_BRAND", brand.Default)); b != "" {
		return b
	}
	return brand.Default
}

func loadLocalMLDSA65Key() (*mldsa65.PrivateKey, string, error) {
	dir := strings.TrimSpace(os.Getenv("IAM_SIGNING_KEYS"))
	if dir == "" {
		return nil, "", errors.New("iam: IAM_SIGNING_KEYS is unset")
	}

	org := selfMintOrg()
	candidates := make([]string, 0, 4)
	if explicit := strings.TrimSpace(os.Getenv("IAM_SELF_MINT_KID")); explicit != "" {
		candidates = append(candidates, explicit)
	}
	candidates = append(candidates, "cert-"+org+"-mldsa65")
	if org != brand.Default {
		candidates = append(candidates, "cert-"+brand.Default+"-mldsa65")
	}

	seen := map[string]bool{}
	tryFile := func(name string) (*mldsa65.PrivateKey, string, bool) {
		if name == "" || seen[name] {
			return nil, "", false
		}
		seen[name] = true
		// Reject any path separator so IAM_SELF_MINT_KID cannot escape dir.
		if filepath.Base(name) != name || strings.Contains(name, "..") {
			return nil, "", false
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, "", false
		}
		sk, err := parseMLDSA65PrivateKey(raw)
		if err != nil {
			return nil, "", false
		}
		return sk, name, true
	}

	for _, name := range candidates {
		if sk, kid, ok := tryFile(name); ok {
			return sk, kid, nil
		}
	}

	// Fallback: scan dir deterministically for any cert-*-mldsa65 file,
	// preferring non-delegation certs.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, "", err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, "cert-") && strings.HasSuffix(n, "-mldsa65") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.Contains(n, "delegation") {
			continue
		}
		if sk, kid, ok := tryFile(n); ok {
			return sk, kid, nil
		}
	}
	for _, n := range names {
		if sk, kid, ok := tryFile(n); ok {
			return sk, kid, nil
		}
	}
	return nil, "", errors.New("iam: no MLDSA65 signing key found in IAM_SIGNING_KEYS")
}

func parseMLDSA65PrivateKey(material []byte) (*mldsa65.PrivateKey, error) {
	trimmed := strings.TrimSpace(string(material))
	if trimmed == "" {
		return nil, errors.New("iam: empty MLDSA65 key material")
	}
	var raw []byte
	if block, _ := pem.Decode([]byte(trimmed)); block != nil {
		if block.Type != "" && !strings.Contains(strings.ToUpper(block.Type), "MLDSA65") {
			return nil, errors.New("iam: unexpected PEM block type for MLDSA65 key")
		}
		raw = block.Bytes
	} else if dec, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		raw = dec
	} else if dec, err := base64.RawURLEncoding.DecodeString(trimmed); err == nil {
		raw = dec
	} else {
		return nil, errors.New("iam: MLDSA65 key is neither PEM nor base64")
	}
	sk := new(mldsa65.PrivateKey)
	if err := sk.UnmarshalBinary(raw); err != nil {
		return nil, err
	}
	return sk, nil
}
