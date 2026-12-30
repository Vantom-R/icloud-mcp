import test from 'node:test';
import assert from 'node:assert/strict';
import { htmlToText, stripPadding } from '../dist/html.js';

test('keeps text, entities and link addresses, drops styles', () => {
  const out = htmlToText('<style>x{}</style><h1>عنوان</h1><p>A &amp; B <a href="https://example.com/a">open</a></p><ul><li>one<li>two</ul>');
  assert.equal(out, 'عنوان\n\nA & B open (https://example.com/a)\n\n- one\n- two');
});
test('removes invisible padding but keeps a single ZWNJ', () => {
  assert.equal(stripPadding('a' + '\u034f\u200c '.repeat(50) + 'b').replace(/\s+/g, ' '), 'a b');
  assert.equal(stripPadding('می\u200cخواهم'), 'می\u200cخواهم');
});
test('hostile nesting stays fast', () => {
  const t = Date.now();
  assert.match(htmlToText('<div>'.repeat(200_000) + 'end'), /end$/);
  assert.ok(Date.now() - t < 2000);
});
