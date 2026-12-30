import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';

export interface Endpoint { host: string; port: number; secure: boolean; insecureTest?: boolean }
export interface Config {
  publicUrl: string;
  port: number;
  email: string;
  displayName?: string;
  imapUser: string;
  smtpUser: string;
  appPassword: string;
  loginHash: string;
  allowWrite: boolean;
  imap: Endpoint;
  smtp: Endpoint;
}

export const DEFAULTS = {
  port: 8791,
  imap: { host: 'imap.mail.me.com', port: 993, secure: true },
  smtp: { host: 'smtp.mail.me.com', port: 587, secure: false },
};

export function configPath(): string {
  if (process.env.ICLOUD_MCP_CONFIG) return process.env.ICLOUD_MCP_CONFIG;
  if (process.env.CREDENTIALS_DIRECTORY) return path.join(process.env.CREDENTIALS_DIRECTORY, 'config');
  return '/etc/icloud-mcp/config.json';
}

export function loadConfig(): Config {
  return JSON.parse(fs.readFileSync(configPath(), 'utf8')) as Config;
}

const N = 2 ** 15, R = 8, P = 1, MAXMEM = 64 * 1024 * 1024;

export function hashPassword(pw: string): string {
  const salt = crypto.randomBytes(16);
  const key = crypto.scryptSync(pw.normalize('NFKC'), salt, 32, { N, r: R, p: P, maxmem: MAXMEM });
  return `${salt.toString('base64url')}.${key.toString('base64url')}`;
}

export function verifyPassword(pw: string, stored: string): Promise<boolean> {
  const [salt, key] = stored.split('.').map(s => Buffer.from(s, 'base64url'));
  return new Promise((resolve, reject) =>
    crypto.scrypt(pw.normalize('NFKC'), salt, 32, { N, r: R, p: P, maxmem: MAXMEM }, (err, out) =>
      err ? reject(err) : resolve(crypto.timingSafeEqual(out, key))));
}
