package devicekey

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Pair returns the one-time credential and its public revocation ID. Read the
// trust anchor before issuance so a missing CA cannot orphan a device.
func (dir Dir) Pair(label string, local bool) (key, id string, err error) {
	var suffix string
	if !local {
		ca, err := dir.pairingCA()
		if err != nil {
			return "", "", err
		}
		suffix = "." + ca
	}
	token, err := dir.Issue(label)
	if err != nil {
		return "", "", err
	}
	return token + suffix, digest(token)[:16], nil
}

// Remote devices receive the dedicated public trust anchor alongside the
// bearer, over the same private channel. Never learn it from a Relay or DNS.
func (dir Dir) pairingCA() (string, error) {
	invalid := errors.New("install the dedicated Host CA as GATEWAY_KEY_DIR/host-ca.pem before issuing a remote key")
	data, err := os.ReadFile(filepath.Join(string(dir), "host-ca.pem"))
	if err != nil || !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
		return "", invalid
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Bytes) > 4096 || len(bytes.TrimSpace(rest)) != 0 {
		return "", invalid
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	now := time.Now()
	if err != nil || !ca.IsCA || ca.CheckSignatureFrom(ca) != nil || now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) {
		return "", invalid
	}
	return base64.RawURLEncoding.EncodeToString(ca.Raw), nil
}
