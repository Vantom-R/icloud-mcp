package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/scrypt"
	"golang.org/x/text/unicode/norm"
)

const defaultConfigPath = "/etc/icloud-mcp/config.json"

type endpoint struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Secure       bool   `json:"secure"` // TLS from the first byte; otherwise STARTTLS is required
	InsecureTest bool   `json:"insecureTest,omitempty"`
}

type config struct {
	PublicURL   string   `json:"publicUrl"`
	Port        int      `json:"port"`
	Email       string   `json:"email"`
	DisplayName string   `json:"displayName,omitempty"`
	IMAPUser    string   `json:"imapUser"`
	SMTPUser    string   `json:"smtpUser"`
	AppPassword string   `json:"appPassword"`
	LoginHash   string   `json:"loginHash"`
	AllowWrite  bool     `json:"allowWrite"`
	IMAP        endpoint `json:"imap"`
	SMTP        endpoint `json:"smtp"`
}

func defaultConfig() config {
	return config{
		Port: 8791,
		IMAP: endpoint{Host: "imap.mail.me.com", Port: 993, Secure: true},
		SMTP: endpoint{Host: "smtp.mail.me.com", Port: 587},
	}
}

func configPath() string {
	if p := os.Getenv("ICLOUD_MCP_CONFIG"); p != "" {
		return p
	}
	if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
		return filepath.Join(d, "config")
	}
	return defaultConfigPath
}

func loadConfig(path string) (config, error) {
	cfg := defaultConfig()
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	return cfg, json.Unmarshal(b, &cfg)
}

// writeFileAtomic never leaves a half-written secret behind.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func deriveKey(password string, salt []byte) ([]byte, error) {
	return scrypt.Key([]byte(norm.NFKC.String(password)), salt, 1<<15, 8, 1, 32)
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	rand.Read(salt)
	key, err := deriveKey(password, salt)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(salt) + "." + base64.RawURLEncoding.EncodeToString(key), nil
}

func verifyPassword(password, stored string) bool {
	s, k, ok := strings.Cut(stored, ".")
	salt, err1 := base64.RawURLEncoding.DecodeString(s)
	want, err2 := base64.RawURLEncoding.DecodeString(k)
	if !ok || err1 != nil || err2 != nil || len(want) != 32 {
		return false
	}
	got, err := deriveKey(password, salt)
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}
