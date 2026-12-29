package main

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

// Remote devices receive the dedicated public trust anchor alongside the
// bearer, over the same private channel. Never learn it from a Relay or DNS.
func pairingCA(dir devicekey.Dir) (string, error) {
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

func keys(args []string, out io.Writer) error {
	if os.Getenv("GATEWAY_KEYS") != "" {
		return errors.New("use GATEWAY_KEY_DIR without static GATEWAY_KEYS")
	}
	dir := devicekey.Dir(os.Getenv("GATEWAY_KEY_DIR"))
	switch {
	case len(args) == 1 && args[0] == "list":
		devices, err := dir.List()
		if err != nil {
			return err
		}
		for _, d := range devices {
			if _, err := fmt.Fprintf(out, "%s\t%s\t%s\n", d.ID(), d.CreatedAt.Format(time.RFC3339), d.Label); err != nil {
				return err
			}
		}
		return nil
	case len(args) == 2 && (args[0] == "issue" || args[0] == "issue-local"):
		var suffix string
		if args[0] == "issue" {
			ca, err := pairingCA(dir)
			if err != nil {
				return err
			}
			suffix = "." + ca
		}
		token, err := dir.Issue(args[1])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, token+suffix)
		return err
	case len(args) == 2 && args[0] == "revoke":
		return dir.Revoke(args[1])
	default:
		return errors.New("usage: turngate-host keys list | issue LABEL | issue-local LABEL | revoke ID")
	}
}
