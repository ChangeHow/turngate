package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"
)

var errStore = errors.New("无法读写 Codex 登录钥匙串，请检查钥匙串或重新登录")

// A staged change to another provider must not copy an expiring refresh
// token. Both profiles refer to one grant until the user replaces it.
func (p *Profile) SelectLegacy(login LegacyLogin) error {
	var id [16]byte
	rand.Read(id[:])
	p.OpenAI, p.Codex, p.Legacy, p.AccountID = "", "", "codex-"+hex.EncodeToString(id[:]), login.AccountID
	if login.Access == "" || !p.accepts(login) {
		return errAnswer
	}
	return nil
}

func (p Profile) StoreLegacy(service string, login LegacyLogin) error {
	if p.Legacy == "" || p.Validate() != nil || !p.accepts(login) {
		return errAnswer
	}
	if err := login.store(service, p.Legacy); err != nil {
		return errors.Join(err, p.DiscardUnused(service))
	}
	return nil
}

func (p Profile) accepts(l LegacyLogin) bool {
	valid := func(s string) bool {
		return ValidateSecret(s) == nil && s != p.GLM && s != p.DeepSeek && s != p.AccountID && !strings.Contains(p.GPTModels, s)
	}
	return p.AccountID == l.AccountID && valid(l.Refresh) && l.Access != l.Refresh && (l.Access == "" || valid(l.Access))
}

func (p Profile) readLegacy(service string) (LegacyLogin, error) {
	if !session.MatchString(p.Legacy) || p.Validate() != nil {
		return LegacyLogin{}, errStore
	}
	raw, err := keyring.Get(service, p.Legacy)
	var l LegacyLogin
	if err != nil || json.Unmarshal([]byte(raw), &l) != nil {
		return LegacyLogin{}, errStore
	}
	if !p.accepts(l) {
		return LegacyLogin{}, errors.New("请检查 Codex 账号及各厂商凭据是否独立")
	}
	return l, nil
}

// CheckLegacy also applies credential isolation before the CLI sends a new
// GLM or DeepSeek key for verification. Only the running Host may refresh.
func (p Profile) CheckLegacy(service string) error {
	if p.Legacy == "" {
		return nil
	}
	_, err := p.readLegacy(service)
	return err
}

func (l LegacyLogin) store(service, slot string) error {
	data, _ := json.Marshal(l)
	err := keyring.Set(service, slot, string(data))
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		// security -i limits each command to 4095 bytes. The access token
		// can be reissued on demand, so only the refresh token is essential.
		l.Access, l.Expires = "", 0
		data, _ = json.Marshal(l)
		err = keyring.Set(service, slot, string(data))
	}
	if err != nil {
		return errStore
	}
	if got, err := keyring.Get(service, slot); err != nil || got != string(data) {
		return errStore
	}
	return nil
}

// Discard a superseded grant only after checking both durable references.
// An ambiguous profile write must never delete the login it may have saved.
func (p Profile) DiscardUnused(service string) error {
	if p.Legacy == "" {
		return nil
	}
	if !session.MatchString(p.Legacy) {
		return errStore
	}
	for _, slot := range []string{Active, Pending} {
		current, err := Read(service, slot)
		if err != nil || current.Legacy == p.Legacy {
			return err
		}
	}
	if err := keyring.Delete(service, p.Legacy); err != nil && !missing(err) {
		return errors.New("无法清理已替换的 Codex 登录记录")
	}
	return nil
}

// One refresh serves all models and quota reads. Canceling a waiter must
// not lose a rotated token.
type LegacySource struct {
	group   singleflight.Group
	mu      sync.Mutex
	service string
	profile Profile
	current LegacyLogin
	dirty   bool
	token   func() (any, error)
}

func (p Profile) OpenLegacy(service string, env func(string) string) (*LegacySource, error) {
	current, err := p.readLegacy(service)
	if err != nil {
		return nil, err
	}
	blocked := map[string]bool{env("RELAY_KEY"): true}
	for _, key := range strings.Split(env("GATEWAY_KEYS"), ",") {
		blocked[key] = true
	}
	s := &LegacySource{service: service, profile: p, current: current}
	allowed := func(l LegacyLogin) bool {
		return s.profile.accepts(l) && !blocked[l.Refresh] && (l.Access == "" || !blocked[l.Access]) && !blocked[l.AccountID]
	}
	if !allowed(current) {
		return nil, errStore
	}
	var refused bool
	s.token = func() (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.profile.Legacy == "" {
			return nil, errExpired
		}
		current := &s.current
		if refused {
			return nil, errExpired
		}
		if current.Access == "" || current.Expires <= time.Now().Add(time.Minute).Unix() {
			ctx := context.WithValue(context.Background(), oauth2.HTTPClient, authClient)
			tok, err := codex.TokenSource(ctx, &oauth2.Token{RefreshToken: current.Refresh}).Token()
			if err != nil {
				var failure *oauth2.RetrieveError
				if errors.As(err, &failure) && (failure.ErrorCode == "invalid_grant" || failure.Response.StatusCode == 401) {
					refused = true
					return nil, errExpired
				}
				return nil, errors.New("Codex 暂时无法续期")
			}
			next, err := legacyTokens(tok, s.profile.AccountID)
			if err != nil || !allowed(next) {
				refused = true
				return nil, errExpired
			}
			*current, s.dirty = next, true
		}
		if err := s.persist(); err != nil {
			return nil, err
		}
		return current.Access, nil
	}
	return s, nil
}

// Caller holds mu. A rotated refresh token may be the only one still valid.
func (s *LegacySource) persist() error {
	if !s.dirty {
		return nil
	}
	if err := s.current.store(s.service, s.profile.Legacy); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// Keep one refresh owner when another vendor changes. Recheck the new
// profile against the latest tokens, including a rotation not yet persisted.
func (s *LegacySource) Rebind(p Profile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.profile.Legacy == "" || p.Legacy != s.profile.Legacy || !p.accepts(s.current) {
		return errStore
	}
	s.profile = p
	return nil
}

// Join an active rotation and prevent late requests from recreating a
// superseded Keychain slot after the CLI has removed it.
func (s *LegacySource) Retire() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.persist(); err != nil {
		return err
	}
	s.profile = Profile{}
	s.current = LegacyLogin{}
	return nil
}

func (s *LegacySource) Token(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-s.group.DoChan("codex", s.token):
		if result.Err != nil {
			return "", result.Err
		}
		return result.Val.(string), nil
	}
}

// Once dispatch has stopped, join even a canceled waiter's rotation. An
// upgrade can abandon the wait, but never cancel a Keychain write.
func (s *LegacySource) Wait(ctx context.Context) error {
	saved := make(chan error, 1)
	go func() {
		s.group.Do("codex", func() (any, error) { return nil, context.Canceled })
		s.mu.Lock()
		defer s.mu.Unlock()
		saved <- s.persist()
	}()
	select {
	case err := <-saved:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
