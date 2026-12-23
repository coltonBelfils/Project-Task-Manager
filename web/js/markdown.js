import { el } from './utils.js';

// Renders Markdown with DOM calls only, never innerHTML, so task text cannot add elements of its
// own. It covers what agents write: headings, paragraphs, nested lists, fenced and indented code,
// quotes, links, code and bold. A table shows as typed, in a fixed-width font.
export function renderMarkdownDOM(text) {
  const frag = document.createDocumentFragment();
  if (!text || !text.trim()) frag.append(el('p', { class: 'muted', text: '(empty)' }));
  else frag.append(...blocks(text.replaceAll('\t', '    ').split(/\r?\n/), 0));
  return frag;
}

const MAX_DEPTH = 12; // of lists and quotes inside each other; deeper text shows as typed
const FENCE = /^ *(```+|~~~+)[^`]*$/;
const HEADING = /^(#{1,6}) +/;
const RULE = /^ *(-{3,}|\*{3,}|_{3,}) *$/;
const QUOTE = /^ {0,3}> ?/;
const ITEM = /^( *)(?:[-*+]|(\d{1,9})[.)]) +/;

const blank = (line) => line.trim() === '';
const indentOf = (line) => line.length - line.trimStart().length;
// Only a list that starts at 1 may follow a paragraph's line directly: "in\n2026. A" is no list.
const endsParagraph = (line) => blank(line) || FENCE.test(line) || HEADING.test(line) || RULE.test(line) || QUOTE.test(line)
  || (ITEM.test(line) && ['1', undefined].includes(ITEM.exec(line)[2]));

function blocks(lines, depth) {
  const out = [];
  let i = 0;
  // Takes the next lines for as long as they fit.
  const take = (fits) => {
    const from = i;
    while (i < lines.length && fits(lines[i])) i++;
    return lines.slice(from, i);
  };
  while (i < lines.length) {
    const line = lines[i];
    if (blank(line)) {
      i++;
    } else if (FENCE.test(line)) {
      const [, mark] = FENCE.exec(line);
      const indent = indentOf(line);
      i++;
      const code = take((l) => !l.trimStart().startsWith(mark));
      i++;
      out.push(codeBlock(code, indent));
    } else if (HEADING.test(line)) {
      const level = HEADING.exec(line)[1].length;
      out.push(el(`h${Math.min(level + 2, 6)}`, {}, inline(line.replace(HEADING, ''))));
      i++;
    } else if (RULE.test(line)) {
      out.push(el('hr'));
      i++;
    } else if (QUOTE.test(line) && depth < MAX_DEPTH) {
      const quoted = take((l) => QUOTE.test(l)).map((l) => l.replace(QUOTE, ''));
      out.push(el('blockquote', {}, blocks(quoted, depth + 1)));
    } else if (ITEM.test(line) && depth < MAX_DEPTH) {
      const { list, next } = readList(lines, i, depth);
      out.push(list);
      i = next;
    } else if (line.trimStart().startsWith('|')) {
      out.push(el('pre', { text: take((l) => l.trimStart().startsWith('|')).join('\n') }));
    } else if (indentOf(line) >= 4) {
      const code = take((l) => blank(l) || indentOf(l) >= 4);
      while (blank(code.at(-1))) code.pop();
      out.push(codeBlock(code, 4));
    } else {
      i++;
      out.push(el('p', {}, paragraph([line, ...take((l) => !endsParagraph(l))])));
    }
  }
  return out;
}

const codeBlock = (lines, indent) => el('pre', {}, el('code', {
  text: lines.map((l) => l.slice(Math.min(indent, indentOf(l)))).join('\n'),
}));

// Reads the list that starts at lines[i]. What is indented below an item belongs to it, and so
// does the rest of a wrapped line that is not.
function readList(lines, i, depth) {
  const [, indent, number] = ITEM.exec(lines[i]);
  const ordered = number !== undefined;
  const base = indent.length;
  const list = el(ordered ? 'ol' : 'ul', { start: ordered && Number(number) !== 1 ? Number(number) : null });
  const nextFull = (from) => {
    let n = from;
    while (n < lines.length && blank(lines[n])) n++;
    return n;
  };
  for (;;) {
    const width = ITEM.exec(lines[i])[0].length;
    const own = [lines[i].slice(width)];
    i++;
    while (i < lines.length) {
      const line = lines[i];
      if (blank(line)) {
        const n = nextFull(i);
        if (n === lines.length || indentOf(lines[n]) <= base) break;
        own.push('');
        i = n;
      } else if (indentOf(line) > base) {
        own.push(line.slice(Math.min(width, indentOf(line))));
        i++;
      } else if (!endsParagraph(line) && !ITEM.test(line) && !blank(own.at(-1))) {
        own.push(line);
        i++;
      } else {
        break;
      }
    }
    // An item's first paragraph needs no box of its own.
    const [first, ...rest] = blocks(own, depth + 1);
    list.append(el('li', {}, first?.tagName === 'P' ? [...first.childNodes, ...rest] : [first, ...rest]));

    const n = nextFull(i);
    const more = n < lines.length && ITEM.exec(lines[n]);
    if (!more || more[1].length !== base || (more[2] !== undefined) !== ordered) return { list, next: i };
    i = n;
  }
}

// Joins wrapped lines. Two spaces at the end of a line keep the break.
function paragraph(lines) {
  const out = [];
  let run = [];
  lines.forEach((line, n) => {
    run.push(line.trim());
    if (n < lines.length - 1 && line.endsWith('  ')) {
      out.push(...inline(run.join(' ')), el('br'));
      run = [];
    }
  });
  out.push(...inline(run.join(' ')));
  return out;
}

const INLINE = /`([^`]+)`|\*\*([^*]+)\*\*|\[([^[\]]+)\]\(([^\s()]*(?:\([^\s()]*\)[^\s()]*)*)\)|\bhttps?:\/\/[^\s<>"'`*]+/g;

// links is false inside a link.
function inline(text, links = true) {
  const out = [];
  let last = 0;
  for (const m of text.matchAll(INLINE)) {
    const [all, code, bold, label, target] = m;
    let node;
    let end = m.index + all.length;
    if (code !== undefined) {
      node = el('code', { text: code });
    } else if (bold !== undefined) {
      node = el('strong', {}, inline(bold, links));
    } else if (!links) {
      continue;
    } else if (label !== undefined) {
      node = link(target, inline(label, false));
    } else {
      const url = withoutTrailer(all);
      node = link(url, [url]);
      end = m.index + url.length;
    }
    if (!node) continue;
    if (m.index > last) out.push(text.slice(last, m.index));
    out.push(node);
    last = end;
  }
  if (last < text.length) out.push(text.slice(last));
  return out;
}

// The address without the sentence's own punctuation: "(see https://x.example/a)."
function withoutTrailer(url) {
  let end = url.length;
  while (/[.,;:!?)\]}]/.test(url[end - 1]) && !(url[end - 1] === ')' && url.slice(0, end).includes('('))) end--;
  return url.slice(0, end);
}

// Null unless address is a full http or https one: no javascript:, and nothing on this server.
function link(address, children) {
  if (!/^https?:\/\//i.test(address) || !URL.canParse(address)) return null;
  return el('a', { href: address, target: '_blank', rel: 'noopener noreferrer' }, children);
}
