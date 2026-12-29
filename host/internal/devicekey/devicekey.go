// Package devicekey keeps one verifier per paired device. Only the issuing
// process sees the generated bearer token. The directory is local to Host.
package devicekey

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type Dir string

type Device struct {
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"createdAt"`
	Digest    string    `json:"sha256"`
}

// ID is a public reference for revocation, never part of the bearer token.
func (d Device) ID() string { return d.Digest[:16] }

const prefix = "sk-turngate-"

var (
	labelPattern = regexp.MustCompile(`^[\pL\pN][\pL\pN ._()-]{0,63}$`)
	idPattern    = regexp.MustCompile(`^[0-9a-f]{16}$`)
	hexPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errDirectory = errors.New("GATEWAY_KEY_DIR must be an absolute private directory")
	errRecord    = errors.New("device key record unavailable or invalid")
)

func ValidateLabel(label string) error {
	if !labelPattern.MatchString(label) || strings.HasSuffix(label, " ") || strings.HasPrefix(label, prefix) {
		return errors.New("use a device label of 1–64 characters starting with a letter or number")
	}
	return nil
}

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Managed identifies the bearer, never a pairing string with an attached CA.
func Managed(token string) bool {
	value, ok := strings.CutPrefix(token, prefix)
	return ok && hexPattern.MatchString(value)
}

// Reserved also covers the full user-facing pairing credential.
func Reserved(value string) bool { return strings.HasPrefix(value, prefix) }

func (dir Dir) check() error {
	info, err := os.Lstat(string(dir))
	if !filepath.IsAbs(string(dir)) || err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errDirectory
	}
	return nil
}

func (dir Dir) read(id string) (Device, error) {
	if !idPattern.MatchString(id) {
		return Device{}, errRecord
	}
	path := filepath.Join(string(dir), id+".json")
	info, err := os.Lstat(path)
	if err != nil {
		return Device{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1024 {
		return Device{}, errRecord
	}
	var d Device
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &d) != nil || ValidateLabel(d.Label) != nil || d.CreatedAt.IsZero() ||
		!hexPattern.MatchString(d.Digest) || d.ID() != id {
		return Device{}, errRecord
	}
	return d, nil
}

// Check reads one record on every request, including on reused connections.
// Removing a record takes effect without reloading Host or its other keys.
func (dir Dir) Check(token string) (bool, error) {
	if !Managed(token) {
		return false, nil
	}
	if err := dir.check(); err != nil {
		return false, err
	}
	sum := digest(token)
	d, err := dir.read(sum[:16])
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errRecord
	}
	return subtle.ConstantTimeCompare([]byte(sum), []byte(d.Digest)) == 1, nil
}

func (dir Dir) List() ([]Device, error) {
	if err := dir.check(); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(string(dir))
	if err != nil {
		return nil, errDirectory
	}
	var devices []Device
	for _, f := range files {
		id, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok {
			continue
		}
		d, err := dir.read(id)
		if err != nil {
			return nil, errRecord
		}
		devices = append(devices, d)
	}
	return devices, nil
}

func (dir Dir) Issue(label string) (string, error) {
	if err := ValidateLabel(label); err != nil {
		return "", err
	}
	if err := dir.check(); err != nil {
		return "", err
	}
	var secret [32]byte
	rand.Read(secret[:])
	token := prefix + hex.EncodeToString(secret[:])
	d := Device{Label: label, CreatedAt: time.Now().UTC().Truncate(time.Second), Digest: digest(token)}
	// Publish only a complete record and never replace an existing device.
	f, err := os.CreateTemp(string(dir), ".issuing-*")
	if err != nil {
		return "", errDirectory
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(d)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return "", errRecord
	}
	path := filepath.Join(string(dir), d.ID()+".json")
	if os.Link(f.Name(), path) != nil {
		return "", errRecord
	}
	if err := dir.sync(); err != nil {
		os.Remove(path)
		return "", err
	}
	return token, nil
}

func (dir Dir) Revoke(id string) error {
	if err := dir.check(); err != nil {
		return err
	}
	if _, err := dir.read(id); err != nil {
		return errRecord
	}
	if os.Remove(filepath.Join(string(dir), id+".json")) != nil {
		return errRecord
	}
	return dir.sync()
}

func (dir Dir) sync() error {
	f, err := os.Open(string(dir))
	if err != nil {
		return errDirectory
	}
	defer f.Close()
	if f.Sync() != nil {
		return errDirectory
	}
	return nil
}
