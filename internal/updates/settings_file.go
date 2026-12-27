package updates

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"project-alpha/internal/credentials"
	"project-alpha/internal/updater"
)

const (
	settingsFormat     = 2
	credentialsKeyFile = "update-credentials.key"
)

// The on-disk config only accepts non-secret fields. Config is the API model.
type storedConfig struct {
	Command    string `json:"command"`
	Repo       string `json:"repo"`
	Prerelease bool   `json:"prerelease"`
	Automatic  bool   `json:"automatic"`
}

type settingsFile struct {
	state
	encryptedCredentials
	Format int          `json:"format"`
	Config storedConfig `json:"config"`
}

type encryptedCredentials struct {
	GitHubTokenCiphertext   string `json:"github_token_ciphertext,omitempty"`
	WebhookSecretCiphertext string `json:"webhook_secret_ciphertext,omitempty"`
	ProxyCiphertext         string `json:"http_proxy_ciphertext,omitempty"`
}

type credentialField struct {
	name          string
	plain, sealed *string
}

func (e *encryptedCredentials) fields(c *Config) []credentialField {
	return []credentialField{
		{"github-token", &c.GitHubToken, &e.GitHubTokenCiphertext},
		{"webhook-secret", &c.WebhookSecret, &e.WebhookSecretCiphertext},
		{"http-proxy", &c.Proxy, &e.ProxyCiphertext},
	}
}

func (m *stateStore) load() error {
	raw, err := os.ReadFile(m.filename())
	if os.IsNotExist(err) {
		m.state = state{Revision: 1, Config: Config{Command: filepath.Join(filepath.Dir(m.executable), "alpha-updater"), Repo: "arusuki/alpha"}}
		return m.state.Config.validate(m.role)
	}
	if err != nil {
		return err
	}
	var file settingsFile
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if !json.Valid(raw) || d.Decode(&file) != nil || file.Format != settingsFormat || file.Revision < 1 {
		return fmt.Errorf("unsupported update settings format; use a new data directory")
	}
	c := file.Config
	config := Config{Command: c.Command, Repo: c.Repo, Prerelease: c.Prerelease, Automatic: c.Automatic}
	m.sealed = file.encryptedCredentials
	if err := m.decryptCredentials(&config); err != nil {
		return err
	}
	if err := config.validate(m.role); err != nil {
		return err
	}
	m.state = file.state
	m.state.Config = config
	return nil
}

func (m *stateStore) purpose(name string) string {
	return "updates." + name + "/" + m.role + "/" + m.id
}

func (m *stateStore) decryptCredentials(c *Config) error {
	for _, field := range m.sealed.fields(c) {
		if *field.sealed == "" {
			*field.plain = ""
			continue
		}
		value, err := credentials.Decrypt(m.directory, credentialsKeyFile, m.purpose(field.name), *field.sealed)
		if err != nil {
			return fmt.Errorf("decrypt update %s: %w", field.name, err)
		}
		*field.plain = value
	}
	return nil
}

func (m *stateStore) verifyCredentials() error {
	c := m.state.Config
	if err := m.decryptCredentials(&c); err != nil {
		return err
	}
	if c != m.state.Config {
		return fmt.Errorf("update credentials do not match stored ciphertext")
	}
	return nil
}

func (m *stateStore) commit(s state) error {
	// Even a clear or rotation must verify the original key first.
	if err := m.verifyCredentials(); err != nil {
		return err
	}
	c := s.Config
	file := settingsFile{state: s, Format: settingsFormat, Config: storedConfig{c.Command, c.Repo, c.Prerelease, c.Automatic}, encryptedCredentials: m.sealed}
	requireKey := m.sealed != (encryptedCredentials{})
	previous := m.sealed.fields(&m.state.Config)
	for i, field := range file.fields(&c) {
		if *field.plain == *previous[i].plain {
			continue
		}
		if *field.plain == "" {
			*field.sealed = ""
			continue
		}
		encoded, err := credentials.Encrypt(m.directory, credentialsKeyFile, m.purpose(field.name), *field.plain, requireKey)
		if err != nil {
			return fmt.Errorf("encrypt update %s: %w", field.name, err)
		}
		*field.sealed = encoded
		requireKey = true
	}
	if err := updater.WriteJSON(m.filename(), file); err != nil {
		return err
	}
	m.sealed = file.encryptedCredentials
	m.state = s
	return nil
}
