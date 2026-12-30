// End-to-end: a real Dovecot IMAP server, a fake SMTP server, and Claude's OAuth flow. Needs root and dovecot-imapd 2.3.
import test, { before, after } from 'node:test';
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { execFileSync, spawn } from 'node:child_process';
import { ImapFlow } from 'imapflow';
import { SMTPServer } from 'smtp-server';
import { hashPassword } from '../dist/config.js';

const root = path.resolve(import.meta.dirname, '..');
const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'icloud-mcp-'));
const at = f => path.join(dir, f);
const PORT = 18791, IMAP = 10993, SMTP = 10465;
const BASE = `http://localhost:${PORT}`, CALLBACK = 'https://claude.ai/api/mcp/auth_callback';
const ME = 'me@icloud.com', PASS = 'correct horse battery', APP = 'app-pass';
const sent = [];
let smtp, server, log = '', accessToken, client, verifier, formId;

const form = (url, body) => fetch(BASE + url, { method: 'POST', redirect: 'manual', headers: { 'content-type': 'application/x-www-form-urlencoded' }, body: new URLSearchParams(body) });
const register = uri => fetch(BASE + '/register', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ redirect_uris: [uri], client_name: 'Claude', token_endpoint_auth_method: 'none' }) });
const authorize = (extra = {}, lang = 'en') => fetch(`${BASE}/authorize?` + new URLSearchParams({
  client_id: client.client_id, redirect_uri: CALLBACK, response_type: 'code', code_challenge_method: 'S256', state: 'S', resource: `${BASE}/mcp`, scope: 'mail',
  code_challenge: crypto.createHash('sha256').update(verifier).digest('base64url'), ...extra,
}), { redirect: 'manual', headers: { 'accept-language': lang } });
const rpc = async (method, params) => (await fetch(BASE + '/mcp', {
  method: 'POST', headers: { authorization: `Bearer ${accessToken}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
  body: JSON.stringify({ jsonrpc: '2.0', id: 1, method, params }),
})).json();
async function call(name, args = {}) {
  const { result } = await rpc('tools/call', { name, arguments: args });
  const raw = result.content[0].text;
  const text = raw.match(/<email-\w+>\n([\s\S]*)\n<\/email-/)?.[1] ?? raw;
  let json; try { json = JSON.parse(text); } catch { /* plain text */ }
  return { error: result.isError ?? false, raw, text, json };
}
const search = async (args = {}) => (await call('search_emails', args)).json;

before(async () => {
  execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-keyout', at('key.pem'), '-out', at('cert.pem'), '-days', '2', '-subj', '/CN=localhost'], { stdio: 'ignore' });
  const uid = +execFileSync('id', ['-u', 'nobody']), gid = +execFileSync('id', ['-g', 'nobody']);
  fs.chmodSync(dir, 0o755); fs.mkdirSync(at('mail')); fs.chownSync(at('mail'), uid, gid); fs.mkdirSync(at('state'));
  fs.writeFileSync(at('dovecot.conf'), `
protocols = imap
listen = 127.0.0.1
base_dir = ${at('run')}
log_path = ${at('dovecot.log')}
ssl = required
ssl_cert = <${at('cert.pem')}
ssl_key = <${at('key.pem')}
mail_location = maildir:${at('mail')}/%u
first_valid_uid = 1
first_valid_gid = 1
passdb {
  driver = static
  args = password=${APP}
}
userdb {
  driver = static
  args = uid=${uid} gid=${gid} home=${at('mail')}/%u
}
service imap-login {
  inet_listener imap {
    port = 0
  }
  inet_listener imaps {
    port = ${IMAP}
  }
}
namespace inbox {
  inbox = yes
${[['Drafts', 'Drafts'], ['Sent Messages', 'Sent'], ['Deleted Messages', 'Trash'], ['Archive', 'Archive']].map(([n, u]) => `  mailbox "${n}" {\n    auto = create\n    special_use = \\${u}\n  }`).join('\n')}
}
`);
  execFileSync('dovecot', ['-c', at('dovecot.conf')], { stdio: 'ignore' }); // a pipe would stay open in the daemon
  const tls = { key: fs.readFileSync(at('key.pem')), cert: fs.readFileSync(at('cert.pem')) };
  smtp = new SMTPServer({
    secure: true, ...tls, onAuth: (a, _s, cb) => a.password === APP ? cb(null, { user: a.username }) : cb(new Error('bad password')),
    onData(stream, session, cb) { let raw = ''; stream.on('data', d => raw += d).on('end', () => { sent.push({ to: session.envelope.rcptTo.map(r => r.address), raw }); cb(); }); },
  });
  await new Promise(r => smtp.listen(SMTP, '127.0.0.1', r));

  const seed = new ImapFlow({ host: '127.0.0.1', port: IMAP, secure: true, auth: { user: ME, pass: APP }, logger: false, tls: { rejectUnauthorized: false } });
  await seed.connect();
  const html = Buffer.concat([Buffer.from('<p>'), Buffer.from([0xD3, 0xE1, 0xC7, 0xE3]), Buffer.from('</p>')]).toString('base64');
  await seed.append('INBOX', ['From: Ali <ali@example.com>', `To: ${ME}, sara@example.org`, `Subject: =?UTF-8?B?${Buffer.from('مرحبا بك').toString('base64')}?=`,
    'Message-ID: <a1@example.com>', 'Date: Mon, 28 Dec 2026 10:00:00 +0000', 'MIME-Version: 1.0', 'Content-Type: multipart/mixed; boundary=B', '',
    '--B', 'Content-Type: text/html; charset=windows-1256', 'Content-Transfer-Encoding: base64', '', html,
    '--B', 'Content-Type: text/plain; name=n.txt', 'Content-Disposition: attachment; filename=n.txt', '', 'hello file', '--B--', ''].join('\r\n'));
  for (let i = 0; i < 4; i++) await seed.append('INBOX', `From: b${i}@example.net\r\nTo: ${ME}\r\nSubject: note ${i}\r\nMessage-ID: <n${i}@example.net>\r\n\r\nbody ${i}\r\n`);
  await seed.logout();

  const local = { host: '127.0.0.1', secure: true, insecureTest: true };
  fs.writeFileSync(at('config.json'), JSON.stringify({ publicUrl: BASE, port: PORT, email: ME, displayName: 'Test', imapUser: ME, smtpUser: ME, appPassword: APP, loginHash: hashPassword(PASS), allowWrite: true, imap: { ...local, port: IMAP }, smtp: { ...local, port: SMTP } }));
  server = spawn(process.execPath, [path.join(root, 'dist/server.js')], { env: { ...process.env, ICLOUD_MCP_CONFIG: at('config.json'), STATE_DIRECTORY: at('state') } });
  for (const s of [server.stdout, server.stderr]) s.on('data', d => log += d);
  for (let i = 0; i < 50 && !log.includes('listening'); i++) await new Promise(r => setTimeout(r, 100));
  verifier = crypto.randomBytes(32).toString('base64url');
});
after(() => {
  server?.kill(); smtp?.close();
  try { execFileSync('doveadm', ['-c', at('dovecot.conf'), 'stop']); } catch { /* already gone */ }
  fs.rmSync(dir, { recursive: true, force: true });
});

test('discovery: 401 points at the metadata', async () => {
  const r = await fetch(BASE + '/mcp', { method: 'POST' });
  assert.equal(r.status, 401);
  assert.match(r.headers.get('www-authenticate'), /resource_metadata="[^"]+\/\.well-known\/oauth-protected-resource\/mcp"/);
  assert.equal((await (await fetch(BASE + '/.well-known/oauth-protected-resource/mcp')).json()).resource, BASE + '/mcp');
  assert.deepEqual((await (await fetch(BASE + '/.well-known/oauth-authorization-server')).json()).code_challenge_methods_supported, ['S256']);
});

test('registration only accepts the Claude callback', async () => {
  assert.equal((await register('https://evil.example/cb')).status, 400);
  assert.equal((await register('http://localhost:3000/cb')).status, 400);
  client = await (await register(CALLBACK)).json();
  assert.ok(client.client_id);
});

test('sign-in page: right target, right language, labelled field', async () => {
  assert.equal((await authorize({ redirect_uri: 'https://evil.example' })).status, 400);
  assert.match((await authorize({ resource: 'https://other.example/' })).headers.get('location'), /error=invalid_target/);
  assert.match(await (await authorize({}, 'ar-SA')).text(), /<html lang="ar" dir="rtl">/);
  const page = await (await authorize()).text();
  assert.match(page, /<html lang="en" dir="ltr">/);
  assert.match(page, /claude\.ai/);
  assert.match(page, /<label for="p">/);
  formId = page.match(/name="id" value="([^"]+)/)[1];
});

test('password, PKCE, single-use codes and refresh', async () => {
  const wrong = await form('/login', { id: formId, password: 'nope' });
  assert.equal(wrong.status, 401);
  assert.match(await wrong.text(), /role="alert"/);
  const back = new URL((await form('/login', { id: formId, password: PASS })).headers.get('location'));
  assert.ok(back.href.startsWith(CALLBACK));
  assert.equal(back.searchParams.get('state'), 'S');
  assert.equal((await form('/login', { id: formId, password: PASS })).status, 400, 'form is single-use');

  const token = b => form('/token', { client_id: client.client_id, ...b });
  const grant = { grant_type: 'authorization_code', code: back.searchParams.get('code'), redirect_uri: CALLBACK };
  assert.equal((await token({ ...grant, code_verifier: 'x'.repeat(43) })).status, 400, 'wrong PKCE verifier');
  const first = await (await token({ ...grant, code_verifier: verifier, resource: BASE + '/mcp' })).json();
  assert.ok(first.access_token);
  assert.equal((await token({ ...grant, code_verifier: verifier })).status, 400, 'code is single-use');
  const next = await (await token({ grant_type: 'refresh_token', refresh_token: first.refresh_token })).json();
  assert.equal((await (await token({ grant_type: 'refresh_token', refresh_token: 'bad' })).json()).error, 'invalid_grant');
  assert.equal((await fetch(BASE + '/mcp', { method: 'POST', headers: { authorization: `Bearer ${next.refresh_token}` } })).status, 401, 'refresh token is not an access token');
  accessToken = next.access_token;
});

test('reading', async () => {
  assert.equal((await rpc('initialize', { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 't', version: '1' } })).result.serverInfo.name, 'icloud-mail');
  assert.equal((await rpc('tools/list', {})).result.tools.length, 10);
  assert.equal((await call('list_folders')).json.find(f => f.folder === 'INBOX').total, 5);
  const page = await search({ limit: 2 });
  assert.equal(page.next_offset, 2);
  assert.equal(page.messages[0].subject, 'note 3');
  assert.equal((await search({ from: 'nobody' })).total, 0);

  const [mail] = (await search({ subject: 'مرحبا' })).messages;
  assert.equal(mail.subject, 'مرحبا بك');
  assert.ok(mail.attachments);
  const read = await call('read_email', { id: mail.id });
  assert.match(read.raw, /third parties/, 'mail is fenced as untrusted');
  assert.equal(read.json.body, 'سلام', 'HTML-only windows-1256 body');
  assert.ok((await search({ subject: 'مرحبا' })).messages[0].unread, 'reading does not mark as read');
  assert.match((await call('get_attachment', { id: mail.id, index: 0 })).text, /hello file/);
  assert.ok((await call('read_email', { id: '999-1' })).error, 'stale id');
  assert.ok((await Promise.all([1, 2, 3, 4].map(() => search()))).every(r => r.total === 5), 'parallel calls');
});

test('writing', async () => {
  const [mail] = (await search({ subject: 'مرحبا' })).messages;
  const reply = (await call('reply_email', { id: mail.id, body: 'وعليكم السلام', reply_all: true })).json;
  assert.ok(reply.sent && reply.copy_in_sent);
  assert.deepEqual(reply.cc, ['sara@example.org']);
  assert.match(sent[0].raw, /In-Reply-To: <a1@example\.com>/i);
  assert.equal((await search({ folder: 'Sent Messages' })).total, 1);

  await call('send_email', { to: ['q@example.com'], bcc: ['h@example.com'], subject: 'hi\r\nX-Evil: 1', body: 'x' });
  assert.equal(sent[1].to.length, 2);
  assert.doesNotMatch(sent[1].raw, /^(bcc|x-evil):/im, 'Bcc stays hidden and headers cannot be injected');

  assert.equal((await call('create_draft', { to: ['q@example.com'], subject: 'd', body: 'x' })).json.saved_in, 'Drafts');
  const [n3, n2] = (await search()).messages;
  assert.equal((await call('mark_emails', { ids: [n3.id], read: true, flagged: true })).json.updated, 1);
  assert.equal((await search({ flagged: true })).messages[0].id, n3.id);
  assert.equal((await call('move_emails', { ids: [n2.id], destination: 'Archive' })).json.moved, 1);
  assert.equal((await call('trash_emails', { ids: [n3.id] })).json.to, 'Deleted Messages');
  assert.ok((await call('move_emails', { ids: [mail.id], destination: 'Nope' })).error);
});

test('secrets: login is rate limited, state and logs hold none', async () => {
  let last;
  for (let i = 0; i < 9; i++) last = await form('/login', { id: 'x', password: 'x' });
  assert.equal(last.status, 429);
  assert.equal(fs.statSync(at('state/oauth.json')).mode & 0o777, 0o600);
  assert.ok(!fs.readFileSync(at('state/oauth.json'), 'utf8').includes(accessToken));
  assert.doesNotMatch(log, new RegExp(`${APP}|${PASS}|سلام|note 3`));
});
