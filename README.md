<p align="center"><img src="docs/banner.svg" alt="icloud-mcp. Your mailbox. Your server. Your Claude." width="100%"></p>

# icloud-mcp

Give Claude access to your iCloud Mail, through a small server that only you control.

[![CI](https://github.com/Vantom-R/icloud-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/Vantom-R/icloud-mcp/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-2ea078)](LICENSE)
[![Latest release](https://img.shields.io/github/v/release/Vantom-R/icloud-mcp?color=2ea078)](https://github.com/Vantom-R/icloud-mcp/releases/latest)

> [!IMPORTANT]
> **This is for one person, on their own server.** You install it on a Linux server you control, and it connects one iCloud mailbox: yours. It is not a hosted service, there is no public address to sign up at, and it cannot be shared. Anyone else who wants it installs their own copy.

Apple has no mail API, but iCloud Mail does speak IMAP and SMTP. icloud-mcp puts those behind a remote [MCP](https://modelcontextprotocol.io) server with its own sign-in, so you can add it to Claude as a custom connector and then just ask:

> *What came in today that actually needs me?*
>
> *Find the invoice from last month and tell me the total.*
>
> *Reply to Sara that Thursday works, and save it as a draft.*

## Why this one

- **It works wherever Claude does.** It is a remote server, so the same connector serves the web, desktop and phone apps.
- **One small program.** Written in Go and compiled to a single file. There is nothing else to install: no runtime, no packages, no containers.
- **Nobody in the middle.** Your password and your mail pass through your own server, not a company's or a friend's.
- **Careful with your mail.** Reading never marks a message as read, deleting only moves it to the Trash, and write access is a choice you make during setup.
- **Custom domains work.** So does mail in any language, including old encodings and right-to-left text.
- **Accessible.** Setup is a plain text conversation and the sign-in page is one labelled field, both designed for screen readers.

## What Claude can do

| Tool | What it does | Needs write access |
|---|---|---|
| `list_folders` | Folders with total and unread counts | No |
| `search_emails` | Search by text, sender, recipient, subject, date, unread or flagged | No |
| `read_email` | Headers, plain text and the attachment list | No |
| `get_attachment` | Open image and text attachments | No |
| `create_draft` | Save a draft without sending | Yes |
| `send_email` | Send a new email | Yes |
| `reply_email` | Reply or reply all, in the same thread | Yes |
| `mark_emails` | Read or unread, flagged or not | Yes |
| `move_emails` | Move to another folder | Yes |
| `trash_emails` | Move to the Trash | Yes |

Without write access, the last six are not offered to Claude at all.

## Set it up

You need:

- Your own Linux server, such as a small VPS, with systemd (Intel, AMD or ARM, 64-bit)
- A domain or subdomain pointing at it, with HTTPS
- An iCloud Mail account

**1. Install**

```sh
curl -fsSLO https://github.com/Vantom-R/icloud-mcp/releases/latest/download/install.sh
sudo sh install.sh
```

The script downloads the program for your processor, checks it against its published checksum and adds a systemd service.

**2. Put HTTPS in front**

The server listens on `127.0.0.1:8791` only. Point your web server at it. There is a ready [nginx example](deploy/nginx.conf), and with Caddy this is enough:

```
mail-mcp.example.com {
    reverse_proxy 127.0.0.1:8791
}
```

**3. Create an app-specific password**

At [account.apple.com](https://account.apple.com), open **Sign-In and Security**, then **App-Specific Passwords**. This is separate from your Apple password, and you can revoke it at any time.

**4. Connect the server to your mailbox**

```sh
sudo icloud-mcp setup
```

It asks seven short questions and checks the login with Apple before saving. Passwords stay hidden while you type. You will also choose a *connection password*, which is what you use to approve Claude in the next step.

**5. Add it to Claude**

In Claude, open **Settings**, then **Connectors**, and add a custom connector with your address followed by `/mcp`:

```
https://mail-mcp.example.com/mcp
```

Choose **Connect** and enter your connection password.

**6. Decide what needs your approval**

In the connector's tool permissions, set `send_email`, `reply_email`, `move_emails` and `trash_emails` to ask every time. See below for why.

## Security

An email is text written by a stranger, and Claude will read it. Someone can send you a message that tries to give Claude orders. icloud-mcp marks all email content as untrusted, but no marking is perfect. **Keep approval on for sending.** It is the protection that matters most.

What the server does on its side:

- **Sign-in:** OAuth 2.1 with PKCE. Authorization codes are single-use and go only to Claude's own callback address.
- **Tokens:** stored as hashes. Access tokens last an hour and refresh tokens rotate.
- **Guessing:** 8 attempts per 15 minutes from one address, and 40 an hour in total.
- **Your Apple password:** never asked for. The app-specific password sits in a file only root can read.
- **The process:** runs as a throwaway system user in a systemd sandbox.
- **Logs:** tool names, timings and errors. No message content or passwords.

Whoever has root on the server can reach the mailbox, so install it on a machine you trust. To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Everyday commands

| To do this | Run this |
|---|---|
| Change any setting or password | `sudo icloud-mcp setup` |
| Sign out every connected app | `sudo icloud-mcp setup`, then choose a new connection password |
| Check that it is running | `systemctl status icloud-mcp` |
| Read the log | `journalctl -u icloud-mcp -n 50` |
| Update | Run the two commands from step 1 again |
| See which version you have | `icloud-mcp version` |
| Turn it off | `sudo systemctl disable --now icloud-mcp` |

## Limits

- One person and one mailbox per install. Two people need two installs.
- It cannot send attachments yet, and opens only images and text files, not PDF.
- It answers when Claude asks. It does not push new mail by itself.
- It works with Claude only. Sign-in accepts the hosted Claude apps and refuses other AI apps and MCP clients.

## Development

You need Go. The version is in [`go.mod`](go.mod).

```sh
go build -o icloud-mcp .
sudo sh install.sh ./icloud-mcp
```

To run the tests:

```sh
sudo env "PATH=$PATH" go test ./...
```

They cover the whole path, from sign-in to sent mail, against a real local IMAP server, and never contact Apple. The end-to-end part needs root, `openssl` and `dovecot-imapd` 2.3 (Ubuntu 24.04 has it), and is skipped without them.

| File | Role |
|---|---|
| [`main.go`](main.go) | Commands and the HTTP server |
| [`auth.go`](auth.go) | OAuth and the sign-in page |
| [`limit.go`](limit.go) | Rate limits |
| [`mailbox.go`](mailbox.go) | IMAP and SMTP |
| [`parse.go`](parse.go), [`html.go`](html.go) | Turning raw mail into readable text, and writing new mail |
| [`tools.go`](tools.go), [`tools.json`](tools.json) | The tools Claude sees |
| [`setup.go`](setup.go) | The setup conversation |

## License

[MIT](LICENSE). A [Vantom](https://vantom-r.com) project, built with Claude Code.

Not affiliated with Apple or Anthropic. iCloud is a trademark of Apple Inc. Claude is a trademark of Anthropic.
