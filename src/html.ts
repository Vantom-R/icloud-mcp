import { Parser } from 'htmlparser2';

const SKIP = new Set(['script', 'style', 'head', 'title', 'template', 'noscript']);
const BLOCK = new Set(['p', 'div', 'tr', 'table', 'ul', 'ol', 'blockquote', 'section', 'article', 'header', 'footer', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'hr', 'pre']);

const MAX_DEPTH = 2000, CHUNK = 4096;

/** Removes the runs of invisible characters newsletters pad previews with; a lone ZWNJ (Persian) survives. */
export const stripPadding = (s: string) => s.replace(/(?:[\u200b-\u200f\u2007\u034f\u00ad\ufeff][ \u00a0]*){3,}/g, ' ');

/** Streaming, so deeply nested mail can't blow the stack. Links keep their address. */
export function htmlToText(html: string): string {
  const out: string[] = [];
  const links: { href: string; at: number }[] = [];
  let skip = 0, depth = 0, tooDeep = false;
  const p = new Parser({
    onopentag(name, attrs) {
      if (++depth > MAX_DEPTH) { tooDeep = true; p.reset(); return; }
      if (SKIP.has(name)) skip++;
      if (skip) return;
      if (name === 'br' || BLOCK.has(name)) out.push('\n');
      else if (name === 'li') out.push('\n- ');
      else if (name === 'td' || name === 'th') out.push(' ');
      else if (name === 'img' && attrs.alt?.trim()) out.push(` [${attrs.alt.trim()}] `);
      else if (name === 'a') links.push({ href: attrs.href ?? '', at: out.length });
    },
    ontext(t) { if (!skip) out.push(t.replace(/\s+/g, ' ')); },
    onclosetag(name) {
      depth--;
      if (SKIP.has(name)) { skip = Math.max(0, skip - 1); return; }
      if (skip) return;
      if (name === 'a') {
        const l = links.pop();
        if (l && /^(https?|mailto):/i.test(l.href) && !out.slice(l.at).join('').includes(l.href)) out.push(` (${l.href})`);
      } else if (BLOCK.has(name)) out.push('\n');
    },
  }, { decodeEntities: true });
  for (let i = 0; i < html.length && !tooDeep; i += CHUNK) p.write(html.slice(i, i + CHUNK));
  if (!tooDeep) p.end();
  // Hostile nesting makes the parser quadratic; fall back to dropping tags.
  return stripPadding(tooDeep ? html.replace(/<[^<>]*>/g, ' ') : out.join('')).replace(/[ \t\u00a0]+/g, ' ').replace(/ ?\n ?/g, '\n').replace(/\n{3,}/g, '\n\n').trim();
}
