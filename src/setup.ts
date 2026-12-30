import fs from 'node:fs';
import path from 'node:path';
import readline from 'node:readline';
import { Writable } from 'node:stream';
import { execFileSync } from 'node:child_process';
import { DEFAULTS, hashPassword } from './config.js';
import type { Config } from './config.js';
import { Mail } from './mail.js';

const file = process.env.ICLOUD_MCP_CONFIG ?? '/etc/icloud-mcp/config.json';
if (!process.stdin.isTTY && !process.env.ICLOUD_MCP_TEST) { console.error('Run this in an interactive terminal.'); process.exit(1); }

let muted = false;
const rl = readline.createInterface({ input: process.stdin, terminal: !!process.stdin.isTTY,
  output: new Writable({ write(c, _e, cb) { if (!muted) process.stdout.write(c); cb(); } }) });
const lines = rl[Symbol.asyncIterator]();
async function ask(q: string, hidden = false): Promise<string> {
  process.stdout.write(q + '\n');
  muted = hidden;
  const r = await lines.next();
  muted = false;
  if (r.done) process.exit(1);
  return r.value.trim();
}

const old: Partial<Config> = fs.existsSync(file) ? JSON.parse(fs.readFileSync(file, 'utf8')) : {};
console.log('iCloud Mail setup. Passwords are not shown or spoken while you type or paste them.');

const keep = (v?: string) => v ? ` Press Enter to keep ${v}.` : '';
let publicUrl = '';
while (!publicUrl) {
  const a = await ask(`1. The https address of this server, for example https://mail-mcp.example.com.${keep(old.publicUrl)}`) || old.publicUrl || '';
  try {
    const u = new URL(a);
    if (u.protocol === 'https:' && u.pathname === '/' && !u.search && !u.hash) publicUrl = u.origin;
  } catch { /* asked again below */ }
  if (!publicUrl) console.log('It must start with https:// and have no path. Try again.');
}

let cfg: Config;
for (;;) {
  const email = await ask(`2. Your iCloud email address, then Enter.${keep(old.email)}`) || old.email || '';
  if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) { console.log('That is not an email address. Try again.'); continue; }
  const displayName = await ask(`3. The name people see on your emails, or Enter to skip.${keep(old.displayName)}`) || old.displayName;
  const appPassword = await ask('4. Paste the Apple app-specific password (hidden), then Enter:', true);
  if (!appPassword) { console.log('Nothing was entered. Try again.'); continue; }
  const base = { ...DEFAULTS, ...old, publicUrl, email, displayName, appPassword, loginHash: '', allowWrite: false, smtpUser: email };
  console.log('Checking with Apple, please wait...');
  let ok: Config | undefined, last = '';
  for (const imapUser of [email, email.split('@')[0]]) {
    const c = { ...base, imapUser } as Config;
    try { await new Mail(c).check(); ok = c; break; } catch (e: any) { last = e?.authFailed ? 'Apple rejected the email or the app-specific password.' : `connection problem: ${e?.cause?.message ?? e?.message}`; }
  }
  if (ok) { cfg = ok; console.log('OK. Apple accepted the login.'); break; }
  console.log(`Apple login failed: ${last}\nLet us try again.`);
}

for (;;) {
  const p = await ask('5. Choose a connection password, at least 14 characters (hidden). You type it once in the browser when linking Claude:', true);
  if (p.length < 14) { console.log('Too short. Try again.'); continue; }
  if (p !== await ask('6. Type it again (hidden):', true)) { console.log('They do not match. Try again.'); continue; }
  cfg.loginHash = hashPassword(p);
  break;
}
cfg.allowWrite = /^y/i.test(await ask('7. Allow sending, drafts, marking, moving and trash? Type y for yes, or n for read only:'));
rl.close();

fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
const tmp = file + '.tmp';
fs.writeFileSync(tmp, JSON.stringify(cfg, null, 1), { mode: 0o600 });
fs.renameSync(tmp, file);
if (!process.env.ICLOUD_MCP_TEST) execFileSync('systemctl', ['restart', 'icloud-mcp.service'], { stdio: 'inherit' });
console.log(`Done. Mode: ${cfg.allowWrite ? 'read and write' : 'read only'}. Now add this address in Claude: ${cfg.publicUrl}/mcp`);
process.exit(0);
