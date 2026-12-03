package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"devctx.local/devctx/internal/auth"
	envconfig "devctx.local/devctx/internal/config"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gofrs/flock"
	"github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type loginStore struct {
	Dir, Account string
	Config       auth.Config
	DevFile      bool
	DevHTTP      bool
}

// The credential-store service is a persistence identifier, not product copy.
// Keeping it stable lets existing refresh tokens and logout work across names.
const loginKeyringService = "devctl"

func loginAccount(api string, c auth.Config, root string) string {
	h := sha256.Sum256([]byte(api + "\x00" + c.Issuer + "\x00" + c.ClientID + "\x00" + root))
	return hex.EncodeToString(h[:16])
}

// Reuse a matching legacy default profile in place. Its absolute root is part
// of the keyring account hash, and its auth lock must still serialize refreshes
// with existing clients. New installations use the canonical devctx directory.
func defaultLoginRoot(configHome, api string, c auth.Config, allowFile bool) (string, error) {
	canonical, err := filepath.Abs(filepath.Join(configHome, "devctx"))
	if err != nil {
		return "", err
	}
	legacy := ""
	for _, name := range []string{"devctx", "devctl"} {
		root, err := filepath.Abs(filepath.Join(configHome, name))
		if err != nil {
			return "", err
		}
		account := loginAccount(api, c, root)
		dir := filepath.Join(root, account)
		_, err = os.Lstat(dir)
		if err == nil {
			present, err := profileHasLogin(dir, account, allowFile)
			if err != nil {
				return "", err
			}
			if present {
				return root, nil
			}
			if name == "devctl" {
				legacy = root
			}
			continue
		}
		if !os.IsNotExist(err) {
			return "", errors.New("existing login profile is unavailable; check its permissions")
		}
	}
	// An empty canonical setup directory must not shadow the older profile's
	// gateway/lock state even when its credential store is temporarily locked.
	if legacy != "" {
		return legacy, nil
	}
	return canonical, nil
}

func profileHasLogin(dir, account string, allowFile bool) (bool, error) {
	if raw, err := keyring.Get(loginKeyringService, account); err == nil && raw != "" {
		return true, nil
	}
	if !allowFile {
		return false, nil
	}
	info, err := os.Lstat(filepath.Join(dir, "tokens.json"))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("existing login credential file is unavailable")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return false, errors.New("development token file must be a regular private file (0600)")
	}
	return true, nil
}

func newLoginStore(api string, c auth.Config) (*loginStore, error) {
	return newLoginStoreWithEnvironment(api, c, envconfig.Getenv)
}

func newLoginStoreWithEnvironment(api string, c auth.Config, getenv func(string) string) (*loginStore, error) {
	root := getenv("DEVCTX_CONFIG_DIR")
	if root == "" {
		d, e := os.UserConfigDir()
		if e != nil {
			return nil, e
		}
		root, e = defaultLoginRoot(d, api, c, getenv("DEVCTX_DEV_TOKEN_FILE") == "1")
		if e != nil {
			return nil, e
		}
	}
	root, e := filepath.Abs(root)
	if e != nil {
		return nil, e
	}
	account := loginAccount(api, c, root)
	dir := filepath.Join(root, account)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	info, e := os.Lstat(dir)
	if e != nil || !info.IsDir() || info.Mode()&0077 != 0 {
		return nil, errors.New("devctx config directory must be a private directory (0700)")
	}
	if e = scrubLegacySessionConfigs(dir); e != nil {
		return nil, e
	}
	return &loginStore{Dir: dir, Account: account, Config: c, DevFile: getenv("DEVCTX_DEV_TOKEN_FILE") == "1", DevHTTP: getenv("DEVCTX_DEV_HTTP") == "1"}, nil
}
func (s *loginStore) lock(ctx context.Context) (func(), error) {
	l := flock.New(filepath.Join(s.Dir, "auth.lock"))
	ok, e := l.TryLockContext(ctx, 50*time.Millisecond)
	if e != nil {
		return nil, e
	}
	if !ok {
		return nil, errors.New("cannot lock login credentials")
	}
	return func() { l.Unlock() }, nil
}
func (s *loginStore) read() (*oauth2.Token, error) {
	raw, e := keyring.Get(loginKeyringService, s.Account)
	if e != nil && s.DevFile {
		info, err := os.Lstat(filepath.Join(s.Dir, "tokens.json"))
		if err != nil {
			return nil, errors.New("run devctx login")
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("development token file must be a regular private file (0600)")
		}
		b, err := os.ReadFile(filepath.Join(s.Dir, "tokens.json"))
		if err != nil {
			return nil, err
		}
		raw = string(b)
		e = nil
	}
	if e != nil {
		return nil, errors.New("run devctx login (OS credential store unavailable or no login stored)")
	}
	var t oauth2.Token
	if e = json.Unmarshal([]byte(raw), &t); e != nil {
		return nil, errors.New("stored login invalid; run devctx login")
	}
	return &t, nil
}
func atomicPrivate(path string, raw []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".devctx-*")
	if e != nil {
		return e
	}
	name := f.Name()
	defer os.Remove(name)
	if e = f.Chmod(0600); e != nil {
		f.Close()
		return e
	}
	if _, e = f.Write(raw); e != nil {
		f.Close()
		return e
	}
	if e = f.Sync(); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(name, path)
}
func (s *loginStore) save(t *oauth2.Token) error {
	raw, e := json.Marshal(t)
	if e != nil {
		return e
	}
	if e = keyring.Set(loginKeyringService, s.Account, string(raw)); e == nil {
		os.Remove(filepath.Join(s.Dir, "tokens.json"))
		return nil
	}
	if !s.DevFile {
		return errors.New("OS credential store unavailable; configure one, or explicitly enable DEVCTX_DEV_TOKEN_FILE=1 for development")
	}
	return atomicPrivate(filepath.Join(s.Dir, "tokens.json"), raw)
}
func (s *loginStore) clear() error {
	e := keyring.Delete(loginKeyringService, s.Account)
	fileErr := os.Remove(filepath.Join(s.Dir, "tokens.json"))
	if fileErr != nil && !os.IsNotExist(fileErr) {
		return fileErr
	}
	if e != nil && !errors.Is(e, keyring.ErrNotFound) && !s.DevFile {
		return errors.New("could not clear OS credential store")
	}
	return nil
}
func (s *loginStore) provider(ctx context.Context) (*oidc.Provider, *oauth2.Config, error) {
	p, e := oidc.NewProvider(ctx, s.Config.Issuer)
	if e != nil {
		return nil, nil, errors.New("OIDC discovery failed; check issuer and network")
	}
	endpoint := p.Endpoint()
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	return p, &oauth2.Config{ClientID: s.Config.ClientID, Endpoint: endpoint, RedirectURL: s.Config.Redirect, Scopes: s.Config.Scopes}, nil
}
func (s *loginStore) token(ctx context.Context) (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	unlock, e := s.lock(ctx)
	if e != nil {
		return nil, e
	}
	defer unlock()
	old, e := s.read()
	if e != nil {
		return nil, e
	}
	if old.AccessToken != "" && !old.Expiry.IsZero() && old.Expiry.After(time.Now().Add(30*time.Second)) {
		return old, nil
	}
	if old.RefreshToken == "" {
		return nil, errors.New("login expired; run devctx login")
	}
	_, cfg, e := s.provider(ctx)
	if e != nil {
		return nil, e
	}
	// TokenSource otherwise reuses an access token that is still valid for its
	// shorter default grace period. Force the refresh selected by our 30s window.
	refresh := *old
	refresh.Expiry = time.Unix(1, 0)
	t, e := cfg.TokenSource(ctx, &refresh).Token()
	if e != nil {
		return nil, errors.New("login refresh failed; run devctx login")
	}
	if t.RefreshToken == "" {
		t.RefreshToken = old.RefreshToken
	}
	if e = s.save(t); e != nil {
		return nil, e
	}
	return t, nil
}
func randomString() string {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func (s *loginStore) login(ctx context.Context, out io.Writer) error {
	p, cfg, e := s.provider(ctx)
	if e != nil {
		return e
	}
	u, e := url.Parse(cfg.RedirectURL)
	if e != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "/callback" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("approved redirect must be http://127.0.0.1:PORT/callback")
	}
	listener, e := net.Listen("tcp4", u.Host)
	if e != nil {
		return errors.New("cannot bind approved loopback callback; close other login attempts or configure approved port")
	}
	defer listener.Close()
	state, nonce, verifier := randomString(), randomString(), oauth2.GenerateVerifier()
	type result struct {
		code string
		err  error
	}
	ch := make(chan result, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain")
		q := r.URL.Query()
		if !equal(q.Get("state"), state) {
			http.Error(w, "invalid state", 400)
			return
		}
		if q.Get("error") != "" {
			select {
			case ch <- result{err: errors.New("identity provider declined login")}:
			default:
			}
			http.Error(w, "login declined", 400)
			return
		}
		if q.Get("code") == "" {
			http.Error(w, "missing authorization code", 400)
			return
		}
		select {
		case ch <- result{code: q.Get("code")}:
		default:
		}
		fmt.Fprintln(w, "Login callback received. Return to devctx to see the result.")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(listener)
	defer srv.Close()
	authURL := cfg.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("prompt", "login"))
	fmt.Fprintf(out, "Open this URL to log in:\n%s\n", authURL)
	if envconfig.Getenv("DEVCTX_NO_BROWSER") != "1" {
		program, args := "xdg-open", []string{authURL}
		if runtime.GOOS == "darwin" {
			program = "open"
		}
		if runtime.GOOS == "windows" {
			program = "rundll32"
			args = []string{"url.dll,FileProtocolHandler", authURL}
		}
		cmd := exec.Command(program, args...)
		if e := cmd.Start(); e == nil {
			go cmd.Wait()
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		t, e := cfg.Exchange(ctx, r.code, oauth2.VerifierOption(verifier))
		if e != nil {
			var re *oauth2.RetrieveError
			if errors.As(e, &re) {
				return fmt.Errorf("authorization code exchange failed (HTTP %d, %s)", re.Response.StatusCode, re.ErrorCode)
			}
			return errors.New("authorization code exchange failed: token endpoint unavailable")
		}
		rawID, ok := t.Extra("id_token").(string)
		if !ok {
			return errors.New("provider did not return ID token")
		}
		id, e := p.Verifier(&oidc.Config{ClientID: s.Config.ClientID}).Verify(ctx, rawID)
		if e != nil || !equal(id.Nonce, nonce) {
			return errors.New("ID token validation or nonce failed")
		}
		if t.AccessToken == "" || t.Expiry.IsZero() {
			return errors.New("provider did not return an expiring API access token")
		}
		unlock, e := s.lock(ctx)
		if e != nil {
			return e
		}
		defer unlock()
		return s.save(t)
	}
}
func (s *loginStore) revoke(ctx context.Context, t *oauth2.Token) error {
	if t.RefreshToken == "" {
		return nil
	}
	p, _, e := s.provider(ctx)
	if e != nil {
		return e
	}
	var discovery struct {
		Revocation string `json:"revocation_endpoint"`
	}
	if e = p.Claims(&discovery); e != nil {
		return e
	}
	if discovery.Revocation == "" {
		return errors.New("provider does not advertise refresh-token revocation")
	}
	form := url.Values{"token": {t.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {s.Config.ClientID}}
	req, e := http.NewRequestWithContext(ctx, "POST", discovery.Revocation, strings.NewReader(form.Encode()))
	if e != nil {
		return e
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		return errors.New("provider revocation unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New("provider rejected refresh-token revocation")
	}
	return nil
}
