import { ImapFlow } from 'imapflow';
import type { SearchObject, FetchMessageObject, MessageStructureObject } from 'imapflow';
import { simpleParser } from 'mailparser';
import type { AddressObject, ParsedMail } from 'mailparser';
import nodemailer from 'nodemailer';
import MailComposer from 'nodemailer/lib/mail-composer/index.js';
import crypto from 'node:crypto';
import type { Config } from './config.js';
import { htmlToText, stripPadding } from './html.js';

export class MailError extends Error { authFailed = false; }
export interface Outgoing { to: string[]; cc?: string[]; bcc?: string[]; subject: string; text: string; inReplyTo?: string; references?: string[] }
export interface Query { text?: string; from?: string; to?: string; subject?: string; since?: string; before?: string; unread?: boolean; flagged?: boolean }

const IDLE_CLOSE = 120_000, MAX_SOURCE = 40 * 1024 * 1024;
const tls = (e: { insecureTest?: boolean }) => e.insecureTest ? { rejectUnauthorized: false } : { minVersion: 'TLSv1.2' as const };

export class Mail {
  private client?: ImapFlow;
  private connecting?: Promise<ImapFlow>;
  private timer?: NodeJS.Timeout;
  private busy = 0;

  constructor(private cfg: Config) {}

  private async connect(): Promise<ImapFlow> {
    if (this.client?.usable) return this.client;
    return this.connecting ??= (async () => {
      const c = new ImapFlow({
        host: this.cfg.imap.host, port: this.cfg.imap.port, secure: this.cfg.imap.secure,
        auth: { user: this.cfg.imapUser, pass: this.cfg.appPassword }, logger: false, tls: tls(this.cfg.imap),
        connectionTimeout: 15_000, greetingTimeout: 10_000, socketTimeout: 60_000,
      });
      c.on('error', (e: Error) => console.warn('imap:', e.message));
      c.on('close', () => { if (this.client === c) this.client = undefined; });
      try { await c.connect(); } catch (e: any) {
        c.close();
        const err = new MailError(e?.authenticationFailed
          ? 'iCloud rejected the sign-in. The app-specific password is wrong or revoked; run icloud-mcp-setup on the server again.'
          : `Could not connect to iCloud Mail: ${e?.message}`);
        err.authFailed = !!e?.authenticationFailed;
        err.cause = e;
        throw err;
      }
      return this.client = c;
    })().finally(() => { this.connecting = undefined; });
  }

  private async use<T>(fn: (c: ImapFlow) => Promise<T>): Promise<T> {
    clearTimeout(this.timer);
    this.busy++;
    try { return await fn(await this.connect()); }
    finally {
      if (--this.busy === 0) {
        this.timer = setTimeout(() => { this.client?.logout().catch(() => {}); }, IDLE_CLOSE);
        this.timer.unref();
      }
    }
  }

  private inFolder<T>(folder: string, readOnly: boolean, fn: (c: ImapFlow, uidValidity: string) => Promise<T>): Promise<T> {
    return this.use(async c => {
      let lock;
      try { lock = await c.getMailboxLock(folder, { readOnly }); }
      catch (e: any) { throw new MailError(`Could not open folder "${folder}": ${e?.responseText ?? e?.message}`); }
      try { return await fn(c, String((c.mailbox as any).uidValidity)); } finally { lock.release(); }
    });
  }

  /** Message ids carry UIDVALIDITY, so a stale id can never hit a different message. */
  private uids(ids: string[], validity: string): string {
    return ids.map(id => {
      const [v, u] = id.split('-');
      if (v !== validity) throw new MailError(`Id ${id} is stale or belongs to another folder. Search again.`);
      return u;
    }).join(',');
  }

  private async special(c: ImapFlow, use: string, names: string[]): Promise<string> {
    const list = await c.list();
    const hit = list.find(m => m.specialUse === use) ?? list.find(m => names.includes(m.path));
    if (!hit) throw new MailError(`Folder ${names[0]} was not found`);
    return hit.path;
  }

  folders() {
    return this.use(async c => (await c.list({ statusQuery: { messages: true, unseen: true } }))
      .map(m => ({ folder: m.path, role: m.specialUse, total: m.status?.messages, unread: m.status?.unseen })));
  }

  search(folder: string, q: Query, limit: number, offset: number) {
    return this.inFolder(folder, true, async (c, validity) => {
      const s: SearchObject = {};
      if (q.text) s.text = q.text;
      if (q.from) s.from = q.from;
      if (q.to) s.to = q.to;
      if (q.subject) s.subject = q.subject;
      if (q.since) s.since = new Date(q.since);
      if (q.before) s.before = new Date(q.before);
      if (q.unread !== undefined) s.seen = !q.unread;
      if (q.flagged !== undefined) s.flagged = q.flagged;
      if (!Object.keys(s).length) s.all = true;
      const found = await c.search(s, { uid: true });
      if (!found) throw new MailError('iCloud refused the search. Try simpler filters.');
      const page = found.sort((a, b) => b - a).slice(offset, offset + limit);
      const rows: FetchMessageObject[] = page.length
        ? await c.fetchAll(page.join(','), { envelope: true, flags: true, bodyStructure: true, internalDate: true }, { uid: true }) : [];
      rows.sort((a, b) => b.uid - a.uid);
      return {
        total: found.length, next_offset: offset + page.length < found.length ? offset + page.length : undefined,
        messages: rows.map(m => ({
          id: `${validity}-${m.uid}`,
          date: iso(m.envelope?.date ?? m.internalDate),
          from: m.envelope?.from?.map(fmt), to: m.envelope?.to?.map(fmt), subject: m.envelope?.subject ?? '',
          unread: !m.flags?.has('\\Seen'), flagged: m.flags?.has('\\Flagged') ?? false, attachments: hasAttachment(m.bodyStructure),
        })),
      };
    });
  }

  private parsed(folder: string, id: string): Promise<ParsedMail> {
    return this.inFolder(folder, true, async (c, validity) => {
      const uid = this.uids([id], validity);
      const info = await c.fetchOne(uid, { size: true }, { uid: true });
      if (!info) throw new MailError('The message is no longer in this folder.');
      if ((info.size ?? 0) > MAX_SOURCE) throw new MailError('The message is larger than the 40 MB limit.');
      const m = await c.fetchOne(uid, { source: true }, { uid: true });
      if (!m || !m.source) throw new MailError('The message could not be downloaded.');
      return simpleParser(m.source);
    });
  }

  async read(folder: string, id: string, start: number, max: number) {
    const m = await this.parsed(folder, id);
    const text = m.text?.trim() ? stripPadding(m.text) : m.html ? htmlToText(m.html) : '';
    return {
      id, folder, date: iso(m.date), from: addr(m.from), reply_to: addr(m.replyTo), to: addr(m.to), cc: addr(m.cc), subject: m.subject ?? '',
      attachments: m.attachments.map((a, i) => ({ index: i, name: a.filename, type: a.contentType, bytes: a.size, inline: a.related || undefined })),
      body: text.slice(start, start + max), body_length: text.length, next_start: start + max < text.length ? start + max : undefined,
    };
  }

  async attachment(folder: string, id: string, index: number) {
    const a = (await this.parsed(folder, id)).attachments[index];
    if (!a) throw new MailError('There is no attachment with that index.');
    return a;
  }

  private compose(o: Outgoing) {
    const domain = this.cfg.email.split('@')[1];
    return {
      from: this.cfg.displayName ? { name: this.cfg.displayName, address: this.cfg.email } : this.cfg.email,
      ...o, messageId: `<${crypto.randomUUID()}@${domain}>`, date: new Date(), disableFileAccess: true, disableUrlAccess: true,
    };
  }

  private build(o: ReturnType<Mail['compose']>, keepBcc: boolean): Promise<Buffer> {
    const node = new MailComposer(o as any).compile();
    (node as any).keepBcc = keepBcc;
    return node.build() as Promise<Buffer>;
  }

  async draft(o: Outgoing) {
    const raw = await this.build(this.compose(o), true);
    return this.use(async c => {
      const box = await this.special(c, '\\Drafts', ['Drafts']);
      const r = await c.append(box, raw, ['\\Draft', '\\Seen']);
      if (!r) throw new MailError('The draft could not be saved.');
      return { saved_in: box };
    });
  }

  async send(o: Outgoing) {
    const msg = this.compose(o);
    const t = nodemailer.createTransport({
      host: this.cfg.smtp.host, port: this.cfg.smtp.port, secure: this.cfg.smtp.secure, requireTLS: !this.cfg.smtp.secure && !this.cfg.smtp.insecureTest,
      auth: { user: this.cfg.smtpUser, pass: this.cfg.appPassword }, tls: tls(this.cfg.smtp),
      connectionTimeout: 15_000, greetingTimeout: 10_000, socketTimeout: 60_000,
    });
    let info;
    try { info = await t.sendMail(msg as any); } catch (e: any) { throw new MailError(`The message was not sent: ${e?.message}`); } finally { t.close(); }
    // The message is out: from here a failure must not look like a failed send.
    let saved = true;
    try {
      const raw = await this.build(msg, true);
      const box = await this.use(c => this.special(c, '\\Sent', ['Sent Messages', 'Sent']));
      await this.inFolder(box, false, async c => {
        const dup = await c.search({ header: { 'message-id': msg.messageId } }, { uid: true });
        if (!dup || !dup.length) await c.append(box, raw, ['\\Seen']);
      });
    } catch (e: any) { saved = false; console.warn('sent copy:', e?.message); }
    return { sent: true, accepted: info.accepted, rejected: info.rejected?.length ? info.rejected : undefined, copy_in_sent: saved };
  }

  async replyFields(folder: string, id: string, all: boolean): Promise<Omit<Outgoing, 'text'>> {
    const m = await this.parsed(folder, id);
    const me = new Set([this.cfg.email.toLowerCase(), this.cfg.imapUser.toLowerCase()]);
    const others = (l: string[]) => [...new Set(l.map(a => a.toLowerCase()))].filter(a => !me.has(a));
    const back = plain(m.replyTo).length ? plain(m.replyTo) : plain(m.from);
    const to = others(back).length ? others(back) : back;
    if (!to.length) throw new MailError('The message has no address to reply to.');
    const cc = all ? others([...plain(m.to), ...plain(m.cc)]).filter(a => !to.includes(a)) : [];
    const refs = [m.references ?? []].flat();
    return {
      to, cc: cc.length ? cc : undefined, subject: /^re:/i.test(m.subject ?? '') ? m.subject! : `Re: ${m.subject ?? ''}`,
      inReplyTo: m.messageId, references: m.messageId ? [...refs, m.messageId] : refs,
    };
  }

  flag(folder: string, ids: string[], o: { read?: boolean; flagged?: boolean }) {
    return this.inFolder(folder, false, async (c, v) => {
      const u = this.uids(ids, v);
      const set = async (on: boolean | undefined, f: string) => {
        if (on === undefined) return;
        const ok = on ? await c.messageFlagsAdd(u, [f], { uid: true }) : await c.messageFlagsRemove(u, [f], { uid: true });
        if (!ok) throw new MailError('The flag was not changed.');
      };
      await set(o.read, '\\Seen');
      await set(o.flagged, '\\Flagged');
      return { updated: ids.length };
    });
  }

  move(folder: string, ids: string[], destination: string) {
    return this.inFolder(folder, false, async (c, v) => {
      const r = await c.messageMove(this.uids(ids, v), destination, { uid: true });
      if (!r) throw new MailError(`Could not move to "${destination}".`);
      return { moved: r.uidMap?.size ?? ids.length, from: folder, to: destination };
    });
  }

  async trash(folder: string, ids: string[]) {
    const box = await this.use(c => this.special(c, '\\Trash', ['Deleted Messages', 'Trash']));
    if (box === folder) throw new MailError('These messages are already in the Trash.');
    return this.move(folder, ids, box);
  }

  async check() {
    await this.use(async c => { await c.noop(); });
    await this.client?.logout().catch(() => {});
    const t = nodemailer.createTransport({
      host: this.cfg.smtp.host, port: this.cfg.smtp.port, secure: this.cfg.smtp.secure, requireTLS: !this.cfg.smtp.secure && !this.cfg.smtp.insecureTest,
      auth: { user: this.cfg.smtpUser, pass: this.cfg.appPassword }, tls: tls(this.cfg.smtp), connectionTimeout: 15_000,
    });
    try { await t.verify(); } finally { t.close(); }
  }
}

const iso = (d?: Date | string) => { const x = d ? new Date(d) : undefined; return x && !isNaN(+x) ? x.toISOString() : undefined; };
const fmt = (a: { name?: string; address?: string }) => a.name ? `${a.name} <${a.address ?? ''}>` : a.address ?? '';
const list = (a?: AddressObject | AddressObject[]) => [a ?? []].flat().flatMap(x => x.value).flatMap(v => v.group ?? [v]);
const addr = (a?: AddressObject | AddressObject[]) => { const l = list(a).map(fmt); return l.length ? l : undefined; };
const plain = (a?: AddressObject | AddressObject[]) => list(a).map(v => v.address ?? '').filter(Boolean);
function hasAttachment(s?: MessageStructureObject): boolean {
  return !!s && (s.disposition === 'attachment' || (s.childNodes ?? []).some(hasAttachment));
}
