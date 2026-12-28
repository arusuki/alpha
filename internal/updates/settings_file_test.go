package updates

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/credentials"
	"project-alpha/internal/updater"
)

const (
	proxyFixture  = "http://proxy-login:proxy%40password@localhost:7890"
	secretFixture = "example-webhook-secret-is-long-enough"
)

func TestRegistryCredentialsPersistOnlyAsBoundCiphertext(t *testing.T) {
	m := manager(t, "registry")
	configure(t, m, func(c *Config) {
		c.Proxy = proxyFixture
		c.WebhookSecret = secretFixture
	})
	if err := m.ApplyGitHubToken("shared-token"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(m.store.settings.Path())
	if err != nil {
		t.Fatal(err)
	}
	var file updater.SettingsFile
	if err := json.Unmarshal(raw, &file); err != nil || file.Format != 2 {
		t.Fatal("invalid settings", err)
	}
	for _, value := range []string{file.GitHubTokenCiphertext, file.WebhookSecretCiphertext, file.ProxyCiphertext} {
		if !strings.HasPrefix(value, credentials.Prefix) {
			t.Fatal("missing encrypted field")
		}
	}
	for _, value := range []string{secretFixture, "proxy-login", "proxy%40password", "localhost:7890", "shared-token", `"http_proxy":`, `"webhook_secret":`, `"github_token":`} {
		if bytes.Contains(raw, []byte(value)) {
			t.Fatal("plaintext credential persisted")
		}
	}
	display := m.Settings().(map[string]any)["config"].(Config)
	if !display.HasSecret || display.WebhookSecret != "" || display.GitHubToken != "" || strings.Contains(display.Proxy, "proxy-login") || strings.Contains(display.Proxy, "password") {
		t.Fatal("settings exposed credentials")
	}
	if err := m.Save(m.store.state.Revision, display); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(m.store.directory, m.store.role, m.store.id)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	c := restarted.store.state.Config
	if c.Proxy != proxyFixture || c.WebhookSecret != secretFixture || c.GitHubToken != "shared-token" {
		t.Fatal("credentials changed after masked save or restart")
	}
	if status, err := webhook(restarted, "{}", "ping", secretFixture); status != 200 || err != nil {
		t.Fatal(status, err)
	}
	for _, tc := range []struct{ role, id string }{{"registry", "different"}, {"worker", m.store.id}} {
		if _, err := New(m.store.directory, tc.role, tc.id); err == nil || !strings.Contains(err.Error(), "decrypt") {
			t.Fatal("credential accepted by another identity", err)
		}
	}
	configure(t, restarted, func(c *Config) {
		c.GitHubToken = ""
		c.Proxy = "https://other:replacement@localhost:7890"
		c.WebhookSecret = secretFixture + "2"
	})
	if restarted.store.settings.Sealed.ProxyCiphertext == file.ProxyCiphertext || restarted.store.settings.Sealed.WebhookSecretCiphertext == file.WebhookSecretCiphertext {
		t.Fatal("credentials did not rotate")
	}
	configure(t, restarted, func(c *Config) {
		c.GitHubToken = ""
		c.ClearSecret = true
		c.Proxy = ""
	})
	if restarted.store.settings.Sealed.ProxyCiphertext != "" || restarted.store.settings.Sealed.WebhookSecretCiphertext != "" || restarted.GitHubToken() != "shared-token" {
		t.Fatal("selective credential clear failed")
	}
	file.WebhookSecretCiphertext, file.ProxyCiphertext = file.ProxyCiphertext, file.WebhookSecretCiphertext
	if err := updater.WriteJSON(m.store.settings.Path(), file); err != nil {
		t.Fatal(err)
	}
	if _, err := New(m.store.directory, m.store.role, m.store.id); err == nil || !strings.Contains(err.Error(), "decrypt") {
		t.Fatal("accepted swapped ciphertexts", err)
	}
}

func TestSettingsRejectOldFormatAndPlaintextWithoutRewriting(t *testing.T) {
	for _, name := range []string{"old-format", "webhook_secret", "github_token", "http_proxy"} {
		t.Run(name, func(t *testing.T) {
			m := manager(t, "registry")
			config := map[string]any{"command": "/alpha-updater", "repo": "arusuki/alpha"}
			format := updater.SettingsFormat
			if name == "old-format" {
				format = 1
			} else {
				config[name] = "private-value"
			}
			raw, err := json.Marshal(map[string]any{"format": format, "revision": 1, "config": config})
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(m.store.settings.Path(), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = New(m.store.directory, m.store.role, m.store.id)
			if err == nil || !strings.Contains(err.Error(), "new data directory") || strings.Contains(err.Error(), "private-value") {
				t.Fatal("invalid settings accepted or leaked", err)
			}
			if after, err := os.ReadFile(m.store.settings.Path()); err != nil || !bytes.Equal(after, raw) {
				t.Fatal("invalid settings overwritten", err)
			}
		})
	}
}

func TestProxyAndWebhookCannotReplaceMissingOrDamagedKey(t *testing.T) {
	for _, field := range []string{"proxy", "webhook"} {
		for _, damage := range []string{"missing", "corrupt", "permissions"} {
			t.Run(field+"/"+damage, func(t *testing.T) {
				m := manager(t, "registry")
				configure(t, m, func(c *Config) {
					if field == "proxy" {
						c.Proxy = proxyFixture
					} else {
						c.WebhookSecret = secretFixture
					}
				})
				path := filepath.Join(m.store.directory, updater.CredentialsKeyFile)
				before, err := os.ReadFile(m.store.settings.Path())
				if err != nil {
					t.Fatal(err)
				}
				switch damage {
				case "missing":
					err = os.Remove(path)
				case "corrupt":
					err = os.WriteFile(path, make([]byte, 32), 0o600)
				case "permissions":
					err = os.Chmod(path, 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := New(m.store.directory, m.store.role, m.store.id); err == nil {
					t.Fatal("loaded with unavailable key")
				}
				original := m.store.state.Config
				clear := original
				clear.ClearSecret = true
				clear.Proxy = ""
				rotate := original
				rotate.WebhookSecret = secretFixture + "2"
				rotate.Proxy = "http://other:password@localhost:7890"
				for _, c := range []Config{clear, rotate, original} {
					if err := m.Save(m.store.state.Revision, c); err == nil {
						t.Fatal("changed settings without the original key")
					}
				}
				if err := m.ApplyGitHubToken("new-token"); err == nil {
					t.Fatal("new token replaced existing key")
				}
				after, err := os.ReadFile(m.store.settings.Path())
				if err != nil || !bytes.Equal(before, after) || m.store.state.Config != original {
					t.Fatal("modified stored or in-memory settings", err)
				}
				if _, err := os.Stat(path); damage == "missing" && !os.IsNotExist(err) {
					t.Fatal("recreated missing key")
				}
			})
		}
	}
}
