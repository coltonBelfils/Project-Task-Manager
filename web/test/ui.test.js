import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { outline } from './dom.js';
import { fmtDuration, relUntil, safeURL, tier } from '../js/ui.js';
import { renderMarkdownDOM } from '../js/markdown.js';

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

const md = (...lines) => outline(renderMarkdownDOM(lines.join('\n')));

test('renderMarkdownDOM joins wrapped lines, and keeps a hard break', () => {
  assert.equal(md('A paragraph that', 'an agent wrapped.', '', 'Another.'), 'p("A paragraph that an agent wrapped."), p("Another.")');
  assert.equal(md('one  ', 'two'), 'p("one", br(), "two")');
});

test('renderMarkdownDOM renders numbered and nested lists', () => {
  assert.equal(md('Steps:', '1. Build it,', '   then', '   wait.', '2. Check:', '   - unit', '     - fast ones', '   - browser', '3) Ship'),
    'p("Steps:"), ol(li("Build it, then wait."), li("Check:", ul(li("unit", ul(li("fast ones"))), li("browser"))), li("Ship"))');
  assert.equal(md('- one', '', '- two', '', 'after'), 'ul(li("one"), li("two")), p("after")');
  assert.equal(md('- run', '  ```', '  - not a list', '  ```'), 'ul(li("run", pre(code("- not a list"))))');
  assert.equal(md('```make``` it', 'so'), 'p("``", code("make"), "`` it so")');
  assert.equal(renderMarkdownDOM('4. four\n5. five').childNodes[0].getAttribute('start'), '4');
  assert.equal(md('It was finished in', '2026. A good year.'), 'p("It was finished in 2026. A good year.")');
});

test('renderMarkdownDOM keeps tables, quotes and indented code readable', () => {
  assert.equal(md('| a | b |', '|---|---|', '| 1 | 2 |'), `pre(${JSON.stringify('| a | b |\n|---|---|\n| 1 | 2 |')})`);
  assert.equal(md('> quoted', '> text', 'not quoted'), 'blockquote(p("quoted text")), p("not quoted")');
  assert.equal(md('Run:', '', '    make', '      test'), `p("Run:"), pre(code(${JSON.stringify('make\n  test')}))`);
  assert.equal(md('a', '', '---', 'b'), 'p("a"), hr(), p("b")');
});

test('renderMarkdownDOM links http and https addresses only', () => {
  const links = (text) => renderMarkdownDOM(text).querySelectorAll('a').map((a) => [a.textContent, a.getAttribute('href')]);
  assert.deepEqual(links('See [the `spec`](https://x.example/a?b=1), http://y.example/z(1). and **https://w.example**.'),
    [['the spec', 'https://x.example/a?b=1'], ['http://y.example/z(1)', 'http://y.example/z(1)'], ['https://w.example', 'https://w.example']]);
  assert.deepEqual(links('(https://x.example/a), "https://x.example/b"'), [['https://x.example/a', 'https://x.example/a'], ['https://x.example/b', 'https://x.example/b']]);
  assert.equal(renderMarkdownDOM('https://x.example').querySelector('a').getAttribute('rel'), 'noopener noreferrer');
  for (const bad of ['[x](javascript:alert(1))', '[x](data:text/html,1)', '[x](/etc/passwd)', '`https://code.example`', '```\nhttps://code.example\n```', 'nohttps://x.example']) {
    assert.deepEqual(links(bad), [], bad);
  }
  assert.equal(md('[x](javascript:1)'), 'p("[x](javascript:1)")');
});

test('renderMarkdownDOM survives hostile text', () => {
  for (const bad of ['>'.repeat(50_000), '['.repeat(50_000), `a ${'**'.repeat(30_000)}`, `a ${'`'.repeat(50_001)}`, Array.from({ length: 400 }, (_, i) => `${' '.repeat(i * 2)}- x`).join('\n')]) {
    const at = Date.now();
    assert.ok(renderMarkdownDOM(bad).textContent.length > 0);
    assert.ok(Date.now() - at < 1000, bad.slice(0, 5));
  }
});
