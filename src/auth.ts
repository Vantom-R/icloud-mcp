import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import type { Request, Response } from 'express';
import type { OAuthServerProvider, AuthorizationParams } from '@modelcontextprotocol/sdk/server/auth/provider.js';
import type { OAuthClientInformationFull, OAuthTokenRevocationRequest, OAuthTokens } from '@modelcontextprotocol/sdk/shared/auth.js';
import type { AuthInfo } from '@modelcontextprotocol/sdk/server/auth/types.js';
import { InvalidClientMetadataError, InvalidGrantError, InvalidTargetError, InvalidTokenError } from '@modelcontextprotocol/sdk/server/auth/errors.js';
import { verifyPassword } from './config.js';

export const SCOPE = 'mail';
/** Only the hosted Claude apps may receive an authorization code. */
const ALLOWED_REDIRECTS = new Set(['https://claude.ai/api/mcp/auth_callback', 'https://claude.com/api/mcp/auth_callback']);
const ACCESS_TTL = 3600, REFRESH_TTL = 90 * 86400, CODE_TTL = 300, LOGIN_TTL = 600, REFRESH_GRACE = 60;
const MAX_CLIENTS = 200;

interface TokenRec { kind: 'access' | 'refresh'; clientId: string; exp: number; gen: string }
interface State { clients: Record<string, OAuthClientInformationFull>; tokens: Record<string, TokenRec> }
interface Pending { clientId: string; params: AuthorizationParams; exp: number }

const now = () => Math.floor(Date.now() / 1000);
const sha = (s: string) => crypto.createHash('sha256').update(s).digest('base64url');
const random = () => crypto.randomBytes(32).toString('base64url');
const esc = (s: string) => s.replace(/[&<>"']/g, c => `&#${c.charCodeAt(0)};`);

const TEXT = {
  en: { title: 'Connect iCloud Mail', errorPrefix: 'Error: ', wrong: 'Wrong password. Try again.', label: 'Connection password', submit: 'Allow and connect',
    about: 'The app at {host} is asking for access to your mailbox. If you did not start this, close the page.' },
  ar: { title: 'ربط بريد iCloud', errorPrefix: 'خطأ: ', wrong: 'كلمة المرور غير صحيحة، يرجى المحاولة مجددًا.', label: 'كلمة مرور الربط', submit: 'السماح والربط',
    about: 'يطلب التطبيق على {host} الوصول إلى بريدك. إذا لم تبدأ الربط بنفسك فأغلق الصفحة.' },
};

export class SingleUserAuth implements OAuthServerProvider {
  private state: State = { clients: {}, tokens: {} };
  private logins = new Map<string, Pending>();
  private codes = new Map<string, Pending>();
  private readonly file: string;
  /** Changes when the login password changes, which invalidates every older token. */
  private readonly gen: string;

  constructor(stateDir: string, private loginHash: string, private resource: string) {
    this.file = path.join(stateDir, 'oauth.json');
    this.gen = sha(loginHash).slice(0, 16);
    if (fs.existsSync(this.file)) this.state = JSON.parse(fs.readFileSync(this.file, 'utf8'));
  }

  private save() {
    const t = now();
    for (const [k, v] of Object.entries(this.state.tokens)) if (v.exp < t || v.gen !== this.gen) delete this.state.tokens[k];
    const tmp = this.file + '.tmp';
    fs.writeFileSync(tmp, JSON.stringify(this.state), { mode: 0o600 });
    fs.renameSync(tmp, this.file);
  }

  get clientsStore() {
    return {
      getClient: (id: string) => Object.hasOwn(this.state.clients, id) ? this.state.clients[id] : undefined,
      registerClient: (c: Omit<OAuthClientInformationFull, 'client_id' | 'client_id_issued_at'>) => {
        const client = c as OAuthClientInformationFull;
        if (!client.redirect_uris.length || !client.redirect_uris.every(u => ALLOWED_REDIRECTS.has(String(u))))
          throw new InvalidClientMetadataError('redirect_uri not allowed');
        const ids = Object.keys(this.state.clients);
        if (ids.length >= MAX_CLIENTS) {
          const used = new Set(Object.values(this.state.tokens).map(t => t.clientId));
          const oldest = ids.filter(i => !used.has(i))
            .sort((a, b) => (this.state.clients[a].client_id_issued_at ?? 0) - (this.state.clients[b].client_id_issued_at ?? 0));
          for (const id of oldest.slice(0, 50)) delete this.state.clients[id];
        }
        // Keep only what the flow needs, not arbitrary caller-supplied metadata.
        const kept: OAuthClientInformationFull = {
          client_id: client.client_id, client_id_issued_at: client.client_id_issued_at,
          client_secret: client.client_secret, client_secret_expires_at: client.client_secret_expires_at,
          redirect_uris: client.redirect_uris, token_endpoint_auth_method: client.token_endpoint_auth_method,
          grant_types: ['authorization_code', 'refresh_token'], response_types: ['code'],
          client_name: client.client_name?.slice(0, 80),
        };
        this.state.clients[kept.client_id] = kept;
        this.save();
        return kept;
      },
    };
  }

  async authorize(client: OAuthClientInformationFull, params: AuthorizationParams, res: Response) {
    if (params.resource && params.resource.href.replace(/\/$/, '') !== this.resource) throw new InvalidTargetError('Unknown resource');
    const t = now();
    for (const [k, v] of this.logins) if (v.exp < t) this.logins.delete(k);
    if (this.logins.size > 1000) this.logins.clear();
    const id = random();
    this.logins.set(id, { clientId: client.client_id, params, exp: t + LOGIN_TTL });
    this.page(res, id, params.redirectUri);
  }

  private page(res: Response, id: string, redirectUri: string, failed = false) {
    const lang = res.req.acceptsLanguages('en', 'ar') === 'ar' ? 'ar' : 'en';
    const t = TEXT[lang];
    const host = `<bdi dir="ltr">${esc(new URL(redirectUri).hostname)}</bdi>`;
    res.status(failed ? 401 : 200).set({
      'Content-Security-Policy': "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://claude.ai https://claude.com; frame-ancestors 'none'; base-uri 'none'",
      'X-Frame-Options': 'DENY', 'Referrer-Policy': 'no-referrer', 'Cache-Control': 'no-store', 'X-Content-Type-Options': 'nosniff', Vary: 'Accept-Language',
    }).type('html').send(`<!DOCTYPE html>
<html lang="${lang}" dir="${lang === 'ar' ? 'rtl' : 'ltr'}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>${failed ? t.errorPrefix : ''}${t.title}</title>
<style>body{font:1.1rem/1.7 system-ui,sans-serif;max-width:28rem;margin:3rem auto;padding:0 1rem;background:#fff;color:#111}
label{display:block;font-weight:600}input,button{font:inherit;width:100%;box-sizing:border-box;padding:.7rem;margin:.4rem 0 1rem;border:1px solid #555;border-radius:.4rem}
button{background:#0b57d0;color:#fff;border:0}:focus-visible{outline:3px solid #b35c00;outline-offset:2px}.e{color:#a30000;font-weight:600}
@media(prefers-color-scheme:dark){body{background:#111;color:#eee}input{background:#222;color:#eee}.e{color:#ff9b9b}}</style></head>
<body><main><h1>${t.title}</h1>
<p id="d">${t.about.replace('{host}', host)}</p>
${failed ? `<p class="e" role="alert" id="e">${t.wrong}</p>` : ''}
<form method="post" action="/login"><input type="hidden" name="id" value="${esc(id)}">
<label for="p">${t.label}</label>
<input id="p" name="password" type="password" dir="ltr" autocomplete="current-password" required autofocus aria-describedby="${failed ? 'e' : 'd'}"${failed ? ' aria-invalid="true"' : ''}>
<button type="submit">${t.submit}</button></form></main></body></html>`);
  }

  async login(req: Request, res: Response) {
    const id = String(req.body?.id ?? ''), password = String(req.body?.password ?? '').slice(0, 1024);
    const p = this.logins.get(id);
    if (!p || p.exp < now()) { res.status(400).type('text').send('This page expired. Go back to Claude and start again. | انتهت مهلة الصفحة، يرجى العودة إلى Claude وبدء الربط من جديد.'); return; }
    if (!await verifyPassword(password, this.loginHash)) {
      console.warn('login: wrong password');
      this.page(res, id, p.params.redirectUri, true);
      return;
    }
    // Re-check after the async hash, so one form can yield one code only.
    if (!this.logins.delete(id)) { res.status(400).end(); return; }
    const code = random();
    this.codes.set(sha(code), { ...p, exp: now() + CODE_TTL });
    const url = new URL(p.params.redirectUri);
    url.searchParams.set('code', code);
    if (p.params.state !== undefined) url.searchParams.set('state', p.params.state);
    console.log('login: ok');
    res.set('Cache-Control', 'no-store').redirect(302, url.href);
  }

  private code(client: OAuthClientInformationFull, code: string): Pending {
    const c = this.codes.get(sha(code));
    if (!c || c.exp < now() || c.clientId !== client.client_id) throw new InvalidGrantError('Invalid authorization code');
    return c;
  }

  async challengeForAuthorizationCode(client: OAuthClientInformationFull, code: string) {
    return this.code(client, code).params.codeChallenge;
  }

  async exchangeAuthorizationCode(client: OAuthClientInformationFull, code: string, _v?: string, redirectUri?: string, resource?: URL) {
    const c = this.code(client, code);
    this.codes.delete(sha(code));
    if (redirectUri !== undefined && redirectUri !== c.params.redirectUri) throw new InvalidGrantError('redirect_uri mismatch');
    if (resource && resource.href.replace(/\/$/, '') !== this.resource) throw new InvalidTargetError('Unknown resource');
    return this.issue(client.client_id);
  }

  private issue(clientId: string): OAuthTokens {
    const access = random(), refresh = random(), t = now();
    this.state.tokens[sha(access)] = { kind: 'access', clientId, exp: t + ACCESS_TTL, gen: this.gen };
    this.state.tokens[sha(refresh)] = { kind: 'refresh', clientId, exp: t + REFRESH_TTL, gen: this.gen };
    this.save();
    return { access_token: access, token_type: 'bearer', expires_in: ACCESS_TTL, refresh_token: refresh, scope: SCOPE };
  }

  private lookup(token: string, kind: TokenRec['kind']): TokenRec | undefined {
    const k = sha(token);
    const r = Object.hasOwn(this.state.tokens, k) ? this.state.tokens[k] : undefined;
    return r && r.kind === kind && r.exp >= now() && r.gen === this.gen ? r : undefined;
  }

  async exchangeRefreshToken(client: OAuthClientInformationFull, token: string) {
    const r = this.lookup(token, 'refresh');
    if (!r || r.clientId !== client.client_id) throw new InvalidGrantError('Invalid refresh token');
    // Rotated, with a short grace so a lost response doesn't force a new sign-in.
    r.exp = Math.min(r.exp, now() + REFRESH_GRACE);
    return this.issue(client.client_id);
  }

  async verifyAccessToken(token: string): Promise<AuthInfo> {
    const r = this.lookup(token, 'access');
    if (!r) throw new InvalidTokenError('Invalid or expired token');
    return { token, clientId: r.clientId, scopes: [SCOPE], expiresAt: r.exp, resource: new URL(this.resource) };
  }

  async revokeToken(client: OAuthClientInformationFull, req: OAuthTokenRevocationRequest) {
    const k = sha(req.token);
    if (Object.hasOwn(this.state.tokens, k) && this.state.tokens[k].clientId === client.client_id) {
      delete this.state.tokens[k];
      this.save();
    }
  }
}
