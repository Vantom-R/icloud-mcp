package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/term"
)

var emailShape = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

type prompter struct {
	in  *bufio.Reader
	tty bool
}

// ask prints one plain question per line, which reads well with a screen reader.
func (p prompter) ask(question string, hidden bool) (string, error) {
	fmt.Println(question)
	if hidden && p.tty {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		return strings.TrimSpace(string(b)), err
	}
	s, err := p.in.ReadString('\n')
	return strings.TrimSpace(s), err
}

func keep(v string) string {
	if v == "" {
		return ""
	}
	return " Press Enter to keep " + v + "."
}

func serverURL(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", false
	}
	return "https://" + strings.ToLower(u.Host), true
}

func setup() error {
	testing := os.Getenv("ICLOUD_MCP_TEST") != ""
	path := os.Getenv("ICLOUD_MCP_CONFIG")
	if path == "" {
		path = defaultConfigPath
	}
	if !testing && os.Geteuid() != 0 {
		return errors.New("Run it with sudo: sudo icloud-mcp setup")
	}
	p := prompter{bufio.NewReader(os.Stdin), term.IsTerminal(int(os.Stdin.Fd()))}
	if !testing && !p.tty {
		return errors.New("Run this in an interactive terminal.")
	}
	cfg, err := loadConfig(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	fmt.Println("iCloud Mail setup. Passwords are not shown or spoken while you type or paste them.")
	for {
		a, err := p.ask("1. The https address of this server, for example https://mail-mcp.example.com."+keep(cfg.PublicURL), false)
		if err != nil {
			return err
		}
		if a == "" {
			a = cfg.PublicURL
		}
		if u, ok := serverURL(a); ok {
			cfg.PublicURL = u
			break
		}
		fmt.Println("It must start with https:// and have no path. Try again.")
	}

	for {
		a, err := p.ask("2. Your iCloud email address, then Enter."+keep(cfg.Email), false)
		if err != nil {
			return err
		}
		if a == "" {
			a = cfg.Email
		}
		if !emailShape.MatchString(a) {
			fmt.Println("That is not an email address. Try again.")
			continue
		}
		name, err := p.ask("3. The name people see on your emails, or Enter to skip."+keep(cfg.DisplayName), false)
		if err != nil {
			return err
		}
		if name != "" {
			cfg.DisplayName = name
		}
		pw, err := p.ask("4. Paste the Apple app-specific password (hidden), then Enter:", true)
		if err != nil {
			return err
		}
		if pw == "" {
			fmt.Println("Nothing was entered. Try again.")
			continue
		}
		cfg.Email, cfg.SMTPUser, cfg.AppPassword = a, a, pw
		fmt.Println("Checking with Apple, please wait...")
		local, _, _ := strings.Cut(a, "@")
		for _, user := range []string{a, local} { // iCloud accepts one or the other, depending on the account
			cfg.IMAPUser = user
			if err = newMailbox(cfg).check(); err == nil {
				break
			}
		}
		if err == nil {
			fmt.Println("OK. Apple accepted the login.")
			break
		}
		if errors.Is(err, errAuth) {
			err = errors.New("Apple rejected the email or the app-specific password.")
		}
		fmt.Printf("Apple login failed: %v\nLet us try again.\n", err)
	}

	for {
		a, err := p.ask("5. Choose a connection password, at least 14 characters (hidden). You type it once in the browser when linking Claude:", true)
		if err != nil {
			return err
		}
		if len([]rune(a)) < 14 {
			fmt.Println("Too short. Try again.")
			continue
		}
		b, err := p.ask("6. Type it again (hidden):", true)
		if err != nil {
			return err
		}
		if a != b {
			fmt.Println("They do not match. Try again.")
			continue
		}
		if cfg.LoginHash, err = hashPassword(a); err != nil {
			return err
		}
		break
	}
	a, err := p.ask("7. Allow sending, drafts, marking, moving and trash? Type y for yes, or n for read only:", false)
	if err != nil {
		return err
	}
	cfg.AllowWrite = strings.HasPrefix(strings.ToLower(a), "y")

	b, err := json.MarshalIndent(cfg, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(path, b); err != nil {
		return err
	}
	if !testing {
		if out, err := exec.Command("systemctl", "restart", "icloud-mcp.service").CombinedOutput(); err != nil {
			return fmt.Errorf("settings were saved, but the service did not restart: %s", strings.TrimSpace(string(out)))
		}
	}
	mode := "read only"
	if cfg.AllowWrite {
		mode = "read and write"
	}
	fmt.Printf("Done. Mode: %s. Now add this address in Claude: %s/mcp\n", mode, cfg.PublicURL)
	return nil
}
