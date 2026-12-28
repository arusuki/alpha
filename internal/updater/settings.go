package updater

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"project-alpha/internal/credentials"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

// The service and the target installer must agree on which settings can be reopened.
type UpdateConfig struct {
	Command          string `json:"command"`
	Proxy            string `json:"http_proxy"`
	Repo             string `json:"repo"`
	Prerelease       bool   `json:"prerelease"`
	Automatic        bool   `json:"automatic"`
	WebhookSecret    string `json:"webhook_secret,omitempty"`
	HasSecret        bool   `json:"has_webhook_secret,omitempty"`
	ClearSecret      bool   `json:"clear_webhook_secret,omitempty"`
	GitHubToken      string `json:"github_token,omitempty"`
	HasGitHubToken   bool   `json:"has_github_token,omitempty"`
	ClearGitHubToken bool   `json:"clear_github_token,omitempty"`
}
type ReleaseNotice struct {
	Delivery   string    `json:"delivery"`
	Repo       string    `json:"repo"`
	Tag        string    `json:"tag"`
	Published  time.Time `json:"published_at"`
	Prerelease bool      `json:"prerelease"`
}
type UpdateState struct {
	DeliveryError string          `json:"delivery_error,omitempty"`
	Revision      int             `json:"revision"`
	Config        UpdateConfig    `json:"-"`
	Release       *ReleaseNotice  `json:"release,omitempty"`
	Forwarded     bool            `json:"forwarded"`
	Outbox        []ReleaseNotice `json:"outbox,omitempty"`
	Seen          []string        `json:"seen,omitempty"`
	Attempted     string          `json:"attempted,omitempty"`
	Error         string          `json:"error,omitempty"`
}

var deliveryPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)

func (r ReleaseNotice) Validate() error {
	if !repoPattern.MatchString(r.Repo) || !deliveryPattern.MatchString(r.Delivery) || r.Published.IsZero() {
		return httpapi.NewError(400, "release 通知字段无效")
	}
	if err := ValidateTag(r.Tag); err != nil {
		return httpapi.NewError(400, err.Error())
	}
	return nil
}

func (c UpdateConfig) Validate(role string) error {
	if !filepath.IsAbs(c.Command) || !repoPattern.MatchString(c.Repo) {
		return httpapi.NewError(400, "更新器必须是绝对路径，仓库必须为 owner/repo")
	}
	if c.Proxy != "" {
		u, e := url.Parse(c.Proxy)
		if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return httpapi.NewError(400, "HTTP 代理必须为 http:// 或 https:// 地址")
		}
	}
	if c.WebhookSecret != "" && (role != "registry" || len(c.WebhookSecret) < 32 || len(c.WebhookSecret) > 256) {
		return httpapi.NewError(400, "只有 registry 可设置 webhook secret，长度须为 32–256 字节")
	}
	if len(c.GitHubToken) > 4096 || strings.IndexFunc(c.GitHubToken, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return httpapi.NewError(400, "GitHub token 必须为不含空白的 ASCII 字符，且不超过 4096 字节")
	}
	return nil
}

const (
	SettingsFormat     = 2
	CredentialsKeyFile = "update-credentials.key"
)

// The on-disk config only accepts non-secret fields.
type storedConfig struct {
	Command    string `json:"command"`
	Repo       string `json:"repo"`
	Prerelease bool   `json:"prerelease"`
	Automatic  bool   `json:"automatic"`
}

type SettingsFile struct {
	UpdateState
	SealedCredentials
	Format int          `json:"format"`
	Config storedConfig `json:"config"`
}

type SealedCredentials struct {
	GitHubTokenCiphertext   string `json:"github_token_ciphertext,omitempty"`
	WebhookSecretCiphertext string `json:"webhook_secret_ciphertext,omitempty"`
	ProxyCiphertext         string `json:"http_proxy_ciphertext,omitempty"`
}

type credentialField struct {
	name          string
	plain, sealed *string
}

func (e *SealedCredentials) fields(c *UpdateConfig) []credentialField {
	return []credentialField{
		{"github-token", &c.GitHubToken, &e.GitHubTokenCiphertext},
		{"webhook-secret", &c.WebhookSecret, &e.WebhookSecretCiphertext},
		{"http-proxy", &c.Proxy, &e.ProxyCiphertext},
	}
}

type SettingsStore struct {
	Directory, Role, InstanceID string
	Sealed                      SealedCredentials
}

func (s SettingsStore) Path() string { return filepath.Join(s.Directory, "update-settings.json") }

func (s *SettingsStore) readSettings() (*UpdateState, error) {
	raw, err := os.ReadFile(s.Path())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f SettingsFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !json.Valid(raw) || decoder.Decode(&f) != nil || f.Format != SettingsFormat || f.Revision < 1 {
		return nil, fmt.Errorf("unsupported update settings format; use a new data directory")
	}
	if f.Release != nil && (f.Release.Repo != f.Config.Repo || f.Release.Validate() != nil) {
		return nil, fmt.Errorf("invalid saved update release; use a new data directory")
	}
	for _, notice := range f.Outbox {
		if s.Role != "registry" || notice.Repo != f.Config.Repo || notice.Validate() != nil {
			return nil, fmt.Errorf("invalid update outbox; use a new data directory")
		}
	}
	config := UpdateConfig{Command: f.Config.Command, Repo: f.Config.Repo, Prerelease: f.Config.Prerelease, Automatic: f.Config.Automatic}
	if err := s.decrypt(f.SealedCredentials, &config); err != nil {
		return nil, err
	}
	if err := config.Validate(s.Role); err != nil {
		return nil, err
	}
	s.Sealed = f.SealedCredentials
	f.UpdateState.Config = config
	return &f.UpdateState, nil
}

func (s SettingsStore) purpose(name string) string {
	return "updates." + name + "/" + s.Role + "/" + s.InstanceID
}

func (s SettingsStore) decrypt(sealed SealedCredentials, c *UpdateConfig) error {
	for _, field := range sealed.fields(c) {
		if *field.sealed == "" {
			*field.plain = ""
			continue
		}
		value, err := credentials.Decrypt(s.Directory, CredentialsKeyFile, s.purpose(field.name), *field.sealed)
		if err != nil {
			return fmt.Errorf("decrypt update %s: %w", field.name, err)
		}
		*field.plain = value
	}
	return nil
}

func (s SettingsStore) Verify(config UpdateConfig) error {
	c := config
	if err := s.decrypt(s.Sealed, &c); err != nil {
		return err
	}
	if c != config {
		return fmt.Errorf("update credentials do not match stored ciphertext")
	}
	return nil
}

func (s *SettingsStore) Write(previous UpdateConfig, next UpdateState) error {
	// Even a clear or rotation must verify the original key first.
	if err := s.Verify(previous); err != nil {
		return err
	}
	c := next.Config
	file := SettingsFile{UpdateState: next, Format: SettingsFormat, Config: storedConfig{c.Command, c.Repo, c.Prerelease, c.Automatic}, SealedCredentials: s.Sealed}
	requireKey := s.Sealed != (SealedCredentials{})
	old := s.Sealed.fields(&previous)
	for i, field := range file.fields(&c) {
		if *field.plain == *old[i].plain {
			continue
		}
		if *field.plain == "" {
			*field.sealed = ""
			continue
		}
		encoded, err := credentials.Encrypt(s.Directory, CredentialsKeyFile, s.purpose(field.name), *field.plain, requireKey)
		if err != nil {
			return fmt.Errorf("encrypt update %s: %w", field.name, err)
		}
		*field.sealed = encoded
		requireKey = true
	}
	if err := WriteJSON(s.Path(), file); err != nil {
		return err
	}
	s.Sealed = file.SealedCredentials
	return nil
}

func ServiceDatabase(role string) platform.DatabaseTarget {
	return platform.DatabaseTarget{Role: role, CheckFiles: checkUpdateSettings}
}

func checkUpdateSettings(directory, role, id string) error {
	store := SettingsStore{Directory: directory, Role: role, InstanceID: id}
	if _, err := store.Read(); err != nil {
		return fmt.Errorf("cannot load update configuration; existing data preserved: %w", err)
	}
	return nil
}
