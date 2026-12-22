import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { outline } from './dom.js';
import { fmtDuration, relUntil, safeURL, tier } from '../js/ui.js';
import { renderMarkdownDOM } from '../js/utils.js';

test('safeURL keeps https links and http links to this computer only', () => {
  for (const url of ['https://t3.example/thread/1', 'http://localhost:3773/t/1', 'http://127.0.0.1:3773/', 'http://[::1]:3773/']) {
    assert.equal(safeURL(url), url);
  }
  for (const url of ['http://t3.example/', 'http://localhost.evil.example/', 'javascript:alert(1)', 'javascript://localhost/%0aalert(1)',
    'data:text/html,x', 'file:///etc/passwd', '/relative', 'nonsense', '', null, undefined]) {
    assert.equal(safeURL(url), '', String(url));
  }
});

test('durations and tiers read well', () => {
  assert.deepEqual([400, 45_000, 60_000, 59 * 60_000, 90 * 60_000, 120 * 60_000].map(fmtDuration), ['0s', '45s', '1m', '59m', '1h 30m', '2h']);
  assert.equal(fmtDuration(Number.NaN), '');
  assert.deepEqual([tier(0), tier(3), tier(null)], ['E0', 'E3', '–']);
  const now = Date.parse('2026-01-01T00:00:00Z');
  const until = (iso) => relUntil(iso, now);
  assert.deepEqual(['2025-12-31T23:59:00Z', '2026-01-01T00:00:30Z', '2026-01-01T00:05:00Z', '2026-01-01T02:00:00Z', '2026-01-01T02:10:00Z', 'soon', ''].map(until),
    ['now', 'in <1m', 'in 5m', 'in 2h', 'in 2h 10m', 'soon', '']);
});

test('renderMarkdownDOM renders blocks and inline marks', () => {
  const md = ['# Title with `code`', '', 'Some **bold** text', '- one', '* two', '```go', 'x := "**not bold**"', '```', 'end'].join('\n');
  assert.equal(outline(renderMarkdownDOM(md)), [
    'h3("Title with ", code("code"))',
    'p("Some ", strong("bold"), " text")',
    'ul(li("one"), li("two"))',
    `pre(code(${JSON.stringify('x := "**not bold**"')}))`,
    'p("end")',
  ].join(', '));
  assert.equal(outline(renderMarkdownDOM('  ')), 'p("(empty)")');
});

test('renderMarkdownDOM never turns task text into elements', () => {
  assert.equal(outline(renderMarkdownDOM('<img src=x onerror=alert(1)>')), 'p("<img src=x onerror=alert(1)>")');
  assert.equal(outline(renderMarkdownDOM('```\n<script>')), 'pre(code("<script>"))');
});
