package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devctx.local/devctx/internal/auth"
	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
)

func TestLegacyExecConfigPinsItsProfileAcrossInheritedCanonicalSettings(t *testing.T) {
	aliceRoot, bobRoot := filepath.Join(t.TempDir(), "alice"), filepath.Join(t.TempDir(), "bob")
	aliceConfig := auth.DefaultConfig("https://alice.identity.example.test")
	bobConfig := auth.DefaultConfig("http://127.0.0.1:8081/realms/devctl")
	aliceJSON, _ := json.Marshal(aliceConfig)
	bobJSON, _ := json.Marshal(bobConfig)
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("profile initialization unexpectedly contacted a service")
	}))
	defer server.Close()
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	aliceCA, bobCA := filepath.Join(t.TempDir(), "alice-public-ca.pem"), filepath.Join(t.TempDir(), "bob-public-ca.pem")
	for _, path := range []string{aliceCA, bobCA} {
		if err := os.WriteFile(path, certificate, 0600); err != nil {
			t.Fatal(err)
		}
	}
	canonical := map[string]string{"CONFIG_DIR": aliceRoot, "OIDC_CONFIG": string(aliceJSON), "ISSUER": aliceConfig.Issuer, "DEV_HTTP": "0", "DEV_TOKEN_FILE": "0", "API_CA_FILE": aliceCA}
	legacy := map[string]string{"CONFIG_DIR": bobRoot, "OIDC_CONFIG": string(bobJSON), "ISSUER": bobConfig.Issuer, "DEV_HTTP": "1", "DEV_TOKEN_FILE": "1", "API_CA_FILE": bobCA}
	for key, value := range canonical {
		t.Setenv("DEVCTX_"+key, value)
	}
	for key, value := range legacy {
		t.Setenv("DEVCTL_"+key, value)
	}
	t.Setenv("KUBERNETES_EXEC_INFO", `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","spec":{"interactive":false}}`)
	originalArgs := os.Args
	t.Cleanup(func() { os.Args = originalArgs })
	for _, name := range []string{"devctl", "devctx"} {
		t.Run(name, func(t *testing.T) {
			os.Args = append([]string{filepath.Join(t.TempDir(), name)}, originalArgs[1:]...)
			client := &Client{HTTP: &http.Client{}, Out: io.Discard, Err: io.Discard}
			root := newCommand(client)
			var credential *cobra.Command
			for _, command := range root.Commands() {
				if command.Name() == "credential" {
					credential = command
					break
				}
			}
			if credential == nil {
				t.Fatal("credential command unavailable")
			}
			credential.RunE = func(*cobra.Command, []string) error { return nil }
			root.SetArgs([]string{"--api", "https://gateway.example.test", "credential"})
			if err := root.Execute(); err != nil {
				t.Fatal("credential configuration failed", err)
			}
			want := canonical
			if name == "devctl" {
				want = legacy
			}
			if filepath.Dir(client.Login.Dir) != want["CONFIG_DIR"] || client.Login.Config.Issuer != want["ISSUER"] || client.APICAFile != want["API_CA_FILE"] || client.Login.DevFile != (want["DEV_TOKEN_FILE"] == "1") || client.Login.DevHTTP != (want["DEV_HTTP"] == "1") {
				t.Fatal("exec configuration used an inherited different profile")
			}
			vars, err := client.executionEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range vars {
				if expected, ok := want[strings.TrimPrefix(v.Name, "DEVCTX_")]; ok && v.Value != expected {
					t.Fatal("detached/generated environment lost the selected profile", v.Name)
				}
			}
			if os.Getenv("DEVCTX_CONFIG_DIR") != aliceRoot || os.Getenv("DEVCTL_CONFIG_DIR") != bobRoot {
				t.Fatal("per-command selection mutated the process environment")
			}
		})
	}
}

func TestLegacyExecEnvironmentRequiresExplicitCompleteCredentialInvocation(t *testing.T) {
	t.Setenv("DEVCTX_CONFIG_DIR", "canonical-profile")
	for _, suffix := range []string{"CONFIG_DIR", "OIDC_CONFIG", "ISSUER", "DEV_HTTP", "DEV_TOKEN_FILE", "API_CA_FILE"} {
		t.Setenv("DEVCTL_"+suffix, "legacy-value")
	}
	valid := `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","spec":{"interactive":false}}`
	for _, tc := range []struct {
		name, command, info string
		explicit            bool
	}{
		{"devctx", "credential", valid, true},
		{"devctl", "credential", valid, false},
		{"devctl", "whoami", valid, true},
		{"devctl", "credential", `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential"}`, true},
		{"devctl", "credential", `{"apiVersion":"client.authentication.k8s.io/v1beta1","kind":"ExecCredential","spec":{"interactive":true}}`, true},
	} {
		t.Setenv("KUBERNETES_EXEC_INFO", tc.info)
		if got := commandEnvironment(tc.name, tc.command, tc.explicit)("DEVCTX_CONFIG_DIR"); got != "canonical-profile" {
			t.Fatal("legacy profile escaped the compatibility guard", tc.name, tc.command)
		}
	}
	t.Setenv("KUBERNETES_EXEC_INFO", valid)
	unsetRenameEnv(t, "DEVCTL_API_CA_FILE")
	if got := commandEnvironment("devctl", "credential", true)("DEVCTX_CONFIG_DIR"); got != "canonical-profile" {
		t.Fatal("an incomplete legacy tuple overrode canonical settings")
	}
}

func unsetRenameEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func isolatedDefaultConfig(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", root)
	t.Setenv("APPDATA", root)
	unsetRenameEnv(t, "DEVCTX_CONFIG_DIR")
	unsetRenameEnv(t, "DEVCTL_CONFIG_DIR")
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRenameReusesExistingDefaultProfileWithoutMovingCredentials(t *testing.T) {
	configHome := isolatedDefaultConfig(t)
	t.Setenv("DEVCTX_DEV_TOKEN_FILE", "1")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent-devctx-rename-test")
	cfg := auth.DefaultConfig("https://identity.example.test")
	api := "https://gateway.example.test"
	legacyRoot := filepath.Join(configHome, "devctl")
	// This is the account format used by the released pre-rename CLI. The
	// credential is provisioned before invoking any new profile-discovery code.
	sum := sha256.Sum256([]byte(api + "\x00" + cfg.Issuer + "\x00" + cfg.ClientID + "\x00" + legacyRoot))
	account := hex.EncodeToString(sum[:16])
	profile := filepath.Join(legacyRoot, account)
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	token := &oauth2.Token{AccessToken: "legacy-access-fixture", RefreshToken: "legacy-refresh-fixture", Expiry: time.Now().Add(time.Hour)}
	raw, _ := json.Marshal(token)
	if err := os.WriteFile(filepath.Join(profile, "tokens.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	canonicalRoot := filepath.Join(configHome, "devctx")
	canonicalProfile := filepath.Join(canonicalRoot, loginAccount(api, cfg, canonicalRoot))
	if err := os.MkdirAll(canonicalProfile, 0700); err != nil {
		t.Fatal(err)
	}
	// setup/help may already have created a canonical hash directory without
	// establishing a login. That directory must not hide the existing token.
	if err := os.WriteFile(filepath.Join(canonicalProfile, "active-kubeconfig"), inactiveConfig, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := newLoginStore(api, cfg)
	if err != nil || store.Dir != profile || store.Account != account {
		t.Fatal("existing profile/account changed", err)
	}
	read, err := store.read()
	if err != nil || read.AccessToken != token.AccessToken || read.RefreshToken != token.RefreshToken {
		t.Fatal("existing credentials were not reused", err)
	}
	client := &Client{URL: api, Login: store}
	vars, err := client.executionEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	foundRoot := false
	for _, v := range vars {
		if strings.HasPrefix(v.Name, "DEVCTL_") {
			t.Fatal("new exec config exported legacy environment names")
		}
		if v.Name == "DEVCTX_CONFIG_DIR" && v.Value == legacyRoot {
			foundRoot = true
		}
	}
	if !foundRoot {
		t.Fatal("new exec configuration lost the existing profile root")
	}
	if _, err := os.Stat(filepath.Join(canonicalProfile, "tokens.json")); !os.IsNotExist(err) {
		t.Fatal("migration copied credentials into the empty canonical profile")
	}
	if err := os.WriteFile(filepath.Join(canonicalProfile, "tokens.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	preferred, err := newLoginStore(api, cfg)
	if err != nil || preferred.Dir != canonicalProfile {
		t.Fatal("an established canonical login must win when both profiles contain credentials", err)
	}
}

func TestRenameNewProfilesAndExplicitLegacyOverrides(t *testing.T) {
	configHome := isolatedDefaultConfig(t)
	cfg := auth.DefaultConfig("https://identity.example.test")
	api := "https://gateway.example.test"
	current, err := newLoginStore(api, cfg)
	if err != nil || filepath.Dir(current.Dir) != filepath.Join(configHome, "devctx") {
		t.Fatal("fresh installation did not use devctx", err)
	}
	legacy := filepath.Join(t.TempDir(), "custom-existing-profile")
	t.Setenv("DEVCTL_CONFIG_DIR", legacy)
	oldOverride, err := newLoginStore(api, cfg)
	if err != nil || filepath.Dir(oldOverride.Dir) != legacy {
		t.Fatal("legacy profile override ignored", err)
	}
	canonical := filepath.Join(t.TempDir(), "explicit-current-profile")
	t.Setenv("DEVCTX_CONFIG_DIR", canonical)
	newOverride, err := newLoginStore(api, cfg)
	if err != nil || filepath.Dir(newOverride.Dir) != canonical || newOverride.Account == oldOverride.Account {
		t.Fatal("canonical explicit profile did not preserve isolation", err)
	}
}

func TestRenameMigratesBoundedShellBlockAndRefusesMixedProfiles(t *testing.T) {
	raw := "# user setup\nexport PRESERVED=yes\n" + legacyShellBlockStart + "\nexport DEVCTL_API='https://old.example.test'\n" + legacyShellBlockEnd + "\n# user footer\n"
	snippet := "export DEVCTX_API='https://current.example.test'\n"
	updated, err := updateShellRC([]byte(raw), snippet)
	if err != nil || !strings.HasPrefix(string(updated), "# user setup\nexport PRESERVED=yes\n") || !strings.HasSuffix(string(updated), "# user footer\n") {
		t.Fatal("shell migration changed unrelated setup", err)
	}
	if strings.Contains(string(updated), legacyShellBlockStart) || strings.Contains(string(updated), "DEVCTL_API") || strings.Count(string(updated), shellBlockStart) != 1 {
		t.Fatal("shell migration left conflicting old exports")
	}
	again, err := updateShellRC(updated, snippet)
	if err != nil || string(again) != string(updated) {
		t.Fatal("shell migration was not idempotent", err)
	}
	for _, broken := range []string{raw + shellBlockStart + "\n" + shellBlockEnd + "\n", legacyShellBlockStart + "\n" + shellBlockEnd + "\n", legacyShellBlockStart + "\n"} {
		if _, err := updateShellRC([]byte(broken), snippet); err == nil {
			t.Fatal("ambiguous or incomplete startup file was overwritten")
		}
	}
}

func TestRenameFishInstallationUpdatesExistingManagedFile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("DEVCTX_CONFIG_DIR", filepath.Join(t.TempDir(), "private-profile"))
	store, err := newLoginStore("https://gateway.example.test", auth.DefaultConfig("https://identity.example.test"))
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(root, "fish", "conf.d", "devctl.fish")
	if err = os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(legacy, []byte("# preserved\n"+legacyShellBlockStart+"\nset -gx DEVCTL_API 'https://old.example.test'\n"+legacyShellBlockEnd+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &Client{URL: "https://gateway.example.test", Login: store}
	path, err := client.installShell(context.Background(), "fish", "")
	if err != nil || path != legacy {
		t.Fatal("fish migration installed a second competing file", err)
	}
	raw, err := os.ReadFile(legacy)
	if err != nil || !strings.Contains(string(raw), shellBlockStart) || strings.Contains(string(raw), "DEVCTL_API") || !strings.HasPrefix(string(raw), "# preserved\n") {
		t.Fatal("fish legacy file was not safely updated", err)
	}
	if _, err = os.Stat(filepath.Join(root, "fish", "conf.d", "devctx.fish")); !os.IsNotExist(err) {
		t.Fatal("duplicate fish startup file created")
	}
}

func TestLegacyKeyringNamespaceSurvivesProductRename(t *testing.T) {
	if os.Getenv("DEVCTX_KEYRING_TEST_HELPER") != "1" {
		command := exec.Command(os.Args[0], "-test.run=^TestLegacyKeyringNamespaceSurvivesProductRename$")
		command.Env = append(os.Environ(), "DEVCTX_KEYRING_TEST_HELPER=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatal("isolated keyring compatibility test failed", err, string(output))
		}
		return
	}
	// Isolate the package's mock provider in this subprocess; other tests keep
	// exercising their real unavailable-keyring/file-fallback behavior.
	keyring.MockInit()
	t.Setenv("DEVCTX_CONFIG_DIR", t.TempDir())
	store, err := newLoginStore("https://gateway.example.test", auth.DefaultConfig("https://identity.example.test"))
	if err != nil {
		t.Fatal(err)
	}
	old := &oauth2.Token{AccessToken: "existing-keyring-fixture", RefreshToken: "existing-refresh-fixture", Expiry: time.Now().Add(time.Hour)}
	raw, _ := json.Marshal(old)
	if err = keyring.Set("devctl", store.Account, string(raw)); err != nil {
		t.Fatal(err)
	}
	read, err := store.read()
	if err != nil || read.RefreshToken != old.RefreshToken {
		t.Fatal("original keyring credential was lost", err)
	}
	read.AccessToken = "rotated-keyring-fixture"
	if err = store.save(read); err != nil {
		t.Fatal(err)
	}
	if _, err = keyring.Get("devctl", store.Account); err != nil {
		t.Fatal("credential left the stable keyring namespace", err)
	}
	if _, err = keyring.Get("devctx", store.Account); err == nil {
		t.Fatal("duplicate independent keyring namespace created")
	}
	if err = store.clear(); err != nil {
		t.Fatal(err)
	}
	if _, err = keyring.Get("devctl", store.Account); err != keyring.ErrNotFound {
		t.Fatal("logout left a legacy credential behind")
	}
	configHome := isolatedDefaultConfig(t)
	cfg := auth.DefaultConfig("https://identity.example.test")
	api := "https://gateway.example.test"
	for _, name := range []string{"devctl", "devctx"} {
		root := filepath.Join(configHome, name)
		account := loginAccount(api, cfg, root)
		if err = os.MkdirAll(filepath.Join(root, account), 0700); err != nil {
			t.Fatal(err)
		}
		if err = keyring.Set("devctl", account, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	preferred, err := newLoginStore(api, cfg)
	if err != nil || filepath.Dir(preferred.Dir) != filepath.Join(configHome, "devctx") {
		t.Fatal("canonical keyring login was not preferred", err)
	}
	if err = preferred.clear(); err != nil {
		t.Fatal(err)
	}
	fallback, err := newLoginStore(api, cfg)
	if err != nil || filepath.Dir(fallback.Dir) != filepath.Join(configHome, "devctl") {
		t.Fatal("legacy keyring login was hidden by an empty canonical profile", err)
	}
}
