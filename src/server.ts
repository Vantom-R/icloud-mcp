import express from 'express';
import { rateLimit } from 'express-rate-limit';
import { mcpAuthRouter, getOAuthProtectedResourceMetadataUrl } from '@modelcontextprotocol/sdk/server/auth/router.js';
import { requireBearerAuth } from '@modelcontextprotocol/sdk/server/auth/middleware/bearerAuth.js';
import { StreamableHTTPServerTransport } from '@modelcontextprotocol/sdk/server/streamableHttp.js';
import { loadConfig } from './config.js';
import { SingleUserAuth, SCOPE } from './auth.js';
import { Mail } from './mail.js';
import { buildServer } from './tools.js';

const cfg = loadConfig();
const issuer = new URL(cfg.publicUrl);
const resource = new URL('/mcp', issuer);
const auth = new SingleUserAuth(process.env.STATE_DIRECTORY ?? '/var/lib/icloud-mcp', cfg.loginHash, resource.href);
const mail = new Mail(cfg);

const app = express();
app.disable('x-powered-by');
app.set('trust proxy', 'loopback');
app.get('/health', (_q, r) => { r.type('text').send('ok'); });

const limit = (windowMs: number, max: number, global = false) => rateLimit({
  windowMs, max, standardHeaders: true, legacyHeaders: false, message: 'Too many attempts. Please wait and try again. | محاولات كثيرة، يرجى الانتظار ثم المحاولة مجددًا.',
  skipSuccessfulRequests: false, ...(global ? { keyGenerator: () => 'all' } : {}),
});
app.post('/login', limit(15 * 60_000, 8), limit(60 * 60_000, 40, true), express.urlencoded({ extended: false, limit: '8kb' }),
  (q, r, next) => { auth.login(q, r).catch(next); });

app.use(mcpAuthRouter({
  provider: auth, issuerUrl: issuer, resourceServerUrl: resource, scopesSupported: [SCOPE], resourceName: 'iCloud Mail',
  // 0 = the client secret never expires; the default would break the connector after 30 days.
  clientRegistrationOptions: { clientSecretExpirySeconds: 0 },
}));

app.all('/mcp', requireBearerAuth({ verifier: auth, requiredScopes: [SCOPE], expectedResource: resource, resourceMetadataUrl: getOAuthProtectedResourceMetadataUrl(resource) } as any),
  express.json({ limit: '1mb' }), async (req, res) => {
    if (req.method !== 'POST') { res.status(405).set('Allow', 'POST').end(); return; }
    const server = buildServer(mail, cfg.allowWrite);
    const transport = new StreamableHTTPServerTransport({ sessionIdGenerator: undefined, enableJsonResponse: true });
    res.on('close', () => { void transport.close(); void server.close(); });
    await server.connect(transport);
    await transport.handleRequest(req, res, req.body);
  });

app.use((err: any, _q: express.Request, res: express.Response, _n: express.NextFunction) => {
  console.error('http:', err?.message);
  if (!res.headersSent) res.status(err?.status ?? 500).json({ error: 'error' });
});

const http = app.listen(cfg.port, '127.0.0.1', () => console.log(`listening on 127.0.0.1:${cfg.port}, write=${cfg.allowWrite}`));
for (const s of ['SIGTERM', 'SIGINT'] as const) process.on(s, () => { http.close(() => process.exit(0)); setTimeout(() => process.exit(0), 3000).unref(); });
