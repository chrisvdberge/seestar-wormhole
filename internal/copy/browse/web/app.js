// Names use textContent; URLs use encodeURIComponent.
const $ = (id) => document.getElementById(id);
const statusLine = $('status');
const table = $('list');
const rows = table.tBodies[0];
const crumbs = $('crumbs');
const viewer = $('viewer');
const viewed = viewer.querySelector('img');
const viewedText = $('vtext');
const viewNote = $('vnote');

const filters = $('filters');
const typeBoxes = $('types');
const fromBox = $('from');
const toBox = $('to');
const nameBox = $('q');
const allBox = $('all');
const selBar = $('selbar');
const selCount = $('selcount');
const getSel = $('getsel');

const textLimit = 1 << 20; // the bytes of a .txt shown
const maxSelected = 5000; // the server's MaxZipFiles
const fitsLimit = 10 * 2880; // ten FITS header blocks

let generation = 0;
let loading = null;
let viewing = null; // the AbortController of the text being read

// The folder shown: its path and a row for each entry, in listing order,
// each {e, tr, box}, where box is a file's checkbox.
let shown = { path: '', rows: [] };
// The share paths of the files selected. Only files shown can be
// selected: a filter that hides one deselects it, and leaving the folder
// clears them all.
const selected = new Set();
let lastBox = null; // the checkbox last clicked, the start of a Shift range
// The type filter's kinds turned on; none on shows every type. It is kept
// from folder to folder, as the other filters are.
const typesOn = new Set();

// File kinds for the type filter, in the order shown; a name is the first
// that matches. Seestar's previews end in _thn.jpg.
const kinds = [
  ['fits', 'FITS', /\.(fits?|fts)$/i],
  ['thumb', 'Previews (_thn)', /_thn\.jpe?g$/i],
  ['jpg', 'JPEG', /\.jpe?g$/i],
  ['video', 'Video', /\.(mp4|mov|avi|mkv)$/i],
  ['text', 'Text', /\.(txt|log|json|csv|xml)$/i],
  ['other', 'Other', /$/],
];
const kindOf = (name) => kinds.find(([, , re]) => re.test(name))[0];

// URLs are relative, so the page works wherever it is served: at / by
// seestar-wormhole-cli browse, and at /browse/ in the app.
const pageURL = (p) => (p ? '?path=' + encodeURIComponent(p) : './');
const fileURL = (p, save) => 'file?path=' + encodeURIComponent(p) + (save ? '&download=1' : '');
const baseName = (p) => p.slice(p.lastIndexOf('/') + 1);
const plainClick = (ev) => ev.button === 0 && !ev.ctrlKey && !ev.metaKey && !ev.shiftKey && !ev.altKey;
const count = (n, word) => n + ' ' + word + (n === 1 ? '' : 's');
// withHint ends a message as a sentence and adds how to retry.
const withHint = (msg, hint) => msg.replace(/[^.!?]$/, '$&.') + ' ' + hint;
// In the app, the page has no address bar to reload from.
const listHint = document.documentElement.classList.contains('in-app')
  ? 'Select Share or a parent folder above to retry.'
  : 'Select Share or a parent folder above, or reload this page to retry.';
const viewHint = 'Close this preview and reopen the file to retry.';

function el(tag, text, cls) {
  const e = document.createElement(tag);
  if (text !== undefined) e.textContent = text;
  if (cls) e.className = cls;
  return e;
}

function humanSize(n) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let v = n;
  let i = 0;
  while (v >= 1000 && i < units.length - 1) {
    v /= 1000;
    i++;
  }
  return (i ? v.toFixed(1) : String(v)) + ' ' + units[i];
}

function folderLink(p, text) {
  const a = el('a', text);
  a.href = pageURL(p);
  a.addEventListener('click', (ev) => {
    if (!plainClick(ev)) return;
    ev.preventDefault();
    history.pushState(null, '', pageURL(p));
    load(p, true);
  });
  return a;
}

function showCrumbs(p) {
  crumbs.replaceChildren(folderLink('', 'Share'));
  if (p) {
    const parts = p.split('/');
    parts.forEach((part, i) => crumbs.append(' / ', folderLink(parts.slice(0, i + 1).join('/'), part)));
  }
  crumbs.lastChild.setAttribute('aria-current', 'page');
}

// fitsCards splits the start of a FITS file, one character per byte, into
// its 80-character header cards up to and including END, dropping blank ones.
// end tells whether END was found.
function fitsCards(text) {
  const cards = [];
  for (let i = 0; i + 80 <= text.length; i += 80) {
    const card = text.slice(i, i + 80).trimEnd();
    if (card) cards.push(card);
    if (card === 'END') return { cards, end: true };
  }
  return { cards, end: false };
}

async function showText(e, kind, signal) {
  const limit = kind === 'fits' ? fitsLimit : textLimit;
  viewNote.textContent = 'Loading…';
  try {
    // The range is asked for whatever size the listing gave, which may be
    // out of date. An empty file is answered 200 with no body.
    const res = await fetch(fileURL(e.path), { headers: { Range: 'bytes=0-' + (limit - 1) }, signal });
    if (res.status !== 200 && res.status !== 206) {
      throw new Error((await res.text()).trim() || 'HTTP ' + res.status);
    }
    const all = new Uint8Array(await res.arrayBuffer());
    const bytes = all.subarray(0, limit);
    const total = Number((res.headers.get('Content-Range') || '').split('/')[1]) || all.length;
    if (kind === 'fits') {
      // latin1 decodes one byte to one character, so cards stay 80 bytes.
      const { cards, end } = fitsCards(new TextDecoder('latin1').decode(bytes));
      viewedText.textContent = cards.join('\n');
      viewNote.textContent = end ? '' : 'No END card in the first ' + bytes.length + ' bytes; showing what was read.';
    } else {
      const more = total > limit;
      // stream leaves out a character cut in two at the limit.
      viewedText.textContent = new TextDecoder().decode(bytes, { stream: more });
      viewNote.textContent = more ? 'First 1 MiB shown; save to see all.' : '';
    }
  } catch (err) {
    if (signal.aborted) return;
    viewNote.textContent = withHint('Could not read this file: ' + err.message, viewHint);
  }
}

// showImage shows a .jpg, with a note while it loads or if it fails. The
// listeners go with signal, so a closed or replaced viewer ignores them.
function showImage(e, name, signal) {
  viewNote.textContent = 'Loading image…';
  viewed.alt = 'Image preview of ' + name;
  viewed.addEventListener('load', () => { viewNote.textContent = ''; }, { signal });
  viewed.addEventListener('error', () => {
    viewed.hidden = true;
    viewNote.textContent = withHint('Could not load this image', viewHint);
  }, { signal });
  viewed.src = fileURL(e.path);
}

function view(e, name) {
  if (viewing) viewing.abort();
  viewing = new AbortController();
  $('vname').textContent = name;
  $('vsave').href = fileURL(e.path, true);
  viewed.hidden = e.view !== 'image';
  viewedText.hidden = e.view === 'image';
  viewedText.textContent = '';
  viewNote.textContent = '';
  if (e.view === 'image') showImage(e, name, viewing.signal);
  else showText(e, e.view, viewing.signal);
  viewer.showModal();
}

function row(e) {
  const name = baseName(e.path);
  const file = e.type === 'file';
  const pick = el('td', undefined, 'pick');
  let box = null;
  if (file) {
    box = el('input');
    box.type = 'checkbox';
    box.setAttribute('aria-label', 'Select ' + name);
    box.addEventListener('click', (ev) => choose(box, e.path, ev.shiftKey));
    pick.append(box);
  }
  const thumb = el('td', undefined, 'thumb');
  if (e.thumb) {
    const img = el('img');
    img.alt = '';
    img.loading = 'lazy';
    img.decoding = 'async';
    img.addEventListener('error', () => { img.hidden = true; });
    img.src = fileURL(e.thumb);
    thumb.append(img);
  }
  const nameCell = el('td', undefined, 'name');
  if (!file) {
    nameCell.append(folderLink(e.path, name + '/'));
  } else if (e.view) {
    const a = el('a', name);
    a.href = fileURL(e.path);
    a.addEventListener('click', (ev) => {
      if (!plainClick(ev)) return;
      ev.preventDefault();
      view(e, name);
    });
    nameCell.append(a);
    // The preview opens the viewer too, for the mouse only: the name is
    // the keyboard's way in.
    const img = thumb.firstChild;
    if (img) {
      img.className = 'open';
      img.addEventListener('click', () => view(e, name));
    }
  } else {
    nameCell.textContent = name;
  }
  const size = el('td', file ? humanSize(e.size) : '', 'num');
  if (file) size.title = e.size + ' bytes';
  const modified = el('td', new Date(e.mtime).toLocaleString());
  modified.title = e.mtime;
  const status = el('td', undefined, 'st');
  if (e.status) status.append(el('span', e.status, 'badge ' + e.status.replace(' ', '-')));
  const save = el('td');
  if (file) {
    const a = el('a', 'Save');
    a.href = fileURL(e.path, true);
    a.download = '';
    a.setAttribute('aria-label', 'Save ' + name);
    save.append(a);
  }
  const tr = el('tr');
  tr.append(pick, thumb, nameCell, size, modified, status, save);
  return { e, tr, box };
}

// filterState is the filters as set: the kinds on, the From and To times
// in milliseconds (null when empty; To takes in its whole minute), and the
// name's text in lower case.
function filterState() {
  const time = (input, end) => {
    const t = input.value ? new Date(input.value).getTime() : NaN;
    return Number.isNaN(t) ? null : t + (end ? 59999 : 0);
  };
  return { types: typesOn, from: time(fromBox), to: time(toBox, true), name: nameBox.value.trim().toLowerCase() };
}

// passes reports whether row r passes filters f. The name and time filters
// apply to folders too; the type filter to files only, so folders stay
// reachable.
function passes(r, f) {
  const name = baseName(r.e.path);
  const t = Date.parse(r.e.mtime);
  if (f.name && !name.toLowerCase().includes(f.name)) return false;
  if (f.from !== null && !(t >= f.from)) return false;
  if (f.to !== null && !(t <= f.to)) return false;
  return r.e.type !== 'file' || f.types.size === 0 || f.types.has(kindOf(name));
}

// showTypes offers a checkbox for each kind in the folder, with its count,
// and for each kind on, even with none here, so no filter is hidden.
function showTypes() {
  const counts = new Map();
  for (const r of shown.rows) {
    if (r.e.type === 'file') {
      const k = kindOf(baseName(r.e.path));
      counts.set(k, (counts.get(k) || 0) + 1);
    }
  }
  const boxes = kinds.filter(([k]) => counts.has(k) || typesOn.has(k)).map(([k, label]) => {
    const box = el('input');
    box.type = 'checkbox';
    box.checked = typesOn.has(k);
    box.addEventListener('change', () => {
      if (box.checked) typesOn.add(k);
      else typesOn.delete(k);
      applyFilters();
    });
    const l = el('label');
    l.append(box, ' ' + label + ' (' + (counts.get(k) || 0) + ')');
    return l;
  });
  typeBoxes.replaceChildren(typeBoxes.firstElementChild, ...boxes);
  typeBoxes.hidden = boxes.length === 0;
}

// applyFilters shows the rows that pass the filters, deselects the files
// hidden, and says how many are shown.
function applyFilters() {
  const f = filterState();
  const n = { dir: 0, file: 0 };
  const seen = { dir: 0, file: 0 };
  for (const r of shown.rows) {
    const ok = passes(r, f);
    r.tr.hidden = !ok;
    n[r.e.type]++;
    if (ok) seen[r.e.type]++;
    else if (r.box && selected.delete(r.e.path)) r.box.checked = false;
  }
  const filtered = f.types.size > 0 || f.from !== null || f.to !== null || f.name !== '';
  $('fclear').disabled = !filtered;
  table.hidden = seen.dir + seen.file === 0;
  $('key').hidden = table.hidden || !table.classList.contains('statuses');
  if (shown.rows.length === 0) {
    statusLine.textContent = 'Empty folder';
  } else if (!filtered) {
    statusLine.textContent = count(n.dir, 'folder') + ', ' + count(n.file, 'file') + '.';
  } else {
    const backwards = f.from !== null && f.to !== null && f.from > f.to ? ' From is after To.' : '';
    const parts = ['dir', 'file'].filter((k) => n[k] > 0).map((k) => seen[k] + ' of ' + count(n[k], k === 'dir' ? 'folder' : 'file'));
    statusLine.textContent = 'Showing ' + parts.join(', ') + ' that match the filters.' + backwards;
  }
  showSelection();
}

// shownFiles are the rows of the files the filters show, in order.
const shownFiles = () => shown.rows.filter((r) => r.box && !r.tr.hidden);

// choose follows a click on a file's checkbox. With Shift, every file
// shown between it and the checkbox clicked before takes its state too.
function choose(box, p, range) {
  const files = shownFiles();
  const to = files.findIndex((r) => r.box === box);
  const from = range && lastBox ? files.findIndex((r) => r.box === lastBox) : -1;
  const span = from < 0 ? [files[to]] : files.slice(Math.min(from, to), Math.max(from, to) + 1);
  for (const r of span) {
    r.box.checked = box.checked;
    if (box.checked) selected.add(r.e.path);
    else selected.delete(r.e.path);
  }
  if (to < 0) {
    if (box.checked) selected.add(p);
    else selected.delete(p);
  }
  lastBox = box;
  showSelection();
}

// showSelection sets Select all and the selection's bar from selected.
function showSelection() {
  const files = shownFiles();
  const on = files.filter((r) => selected.has(r.e.path));
  allBox.disabled = files.length === 0;
  allBox.checked = files.length > 0 && on.length === files.length;
  allBox.indeterminate = on.length > 0 && on.length < files.length;
  selBar.hidden = selected.size === 0;
  const bytes = on.reduce((sum, r) => sum + (r.e.size || 0), 0);
  let text = count(selected.size, 'file') + ' selected, ' + humanSize(bytes) + '.';
  if (selected.size > maxSelected) text += ' Select at most ' + maxSelected + ' to download them together.';
  selCount.textContent = text;
  getSel.disabled = selected.size === 0 || selected.size > maxSelected;
}

function clearSelection() {
  selected.clear();
  lastBox = null;
  for (const r of shown.rows) if (r.box) r.box.checked = false;
  showSelection();
}

// startDownload saves url as a link with download does, which the app's
// window answers with its own dialog.
function startDownload(url) {
  const a = el('a');
  a.href = url;
  a.download = '';
  a.hidden = true;
  document.body.append(a);
  a.click();
  a.remove();
}

// downloadSelected saves the files selected: one as its own Save does,
// several as one zip archive in a browser, or into a folder chosen in the
// app's window. The names are posted first, as they could be too long for
// a link; the server keeps them for one download.
async function downloadSelected() {
  const files = shown.rows.filter((r) => r.box && selected.has(r.e.path));
  if (files.length === 1) {
    startDownload(fileURL(files[0].e.path, true));
    return;
  }
  getSel.disabled = true;
  try {
    const res = await fetch('api/select', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ dir: shown.path, names: files.map((r) => baseName(r.e.path)) }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.message || 'HTTP ' + res.status);
    startDownload('zip?id=' + encodeURIComponent(data.id));
  } catch (err) {
    selCount.textContent = withHint('Could not start the download: ' + err.message, 'Select Download selected to retry.');
  } finally {
    getSel.disabled = selected.size === 0 || selected.size > maxSelected;
  }
}

function render(data) {
  $('endpoint').textContent = data.endpoint;
  table.classList.toggle('statuses', data.statuses);
  const dirs = data.entries.filter((e) => e.type === 'dir');
  const files = data.entries.filter((e) => e.type === 'file');
  shown = { path: data.path, rows: [...dirs.map(row), ...files.map(row)] };
  rows.replaceChildren(...shown.rows.map((r) => r.tr));
  filters.hidden = shown.rows.length === 0;
  showTypes();
  applyFilters();
}

// load shows folder p. focus, for a navigation the user asked for, moves
// focus to the folder's own breadcrumb, since the link they used is gone.
// The app pauses it while the address is unsaved; the view shown stays.
async function load(p, focus) {
  if (window.frameElement?.hasAttribute('data-paused')) return;
  const mine = ++generation;
  if (loading) loading.abort();
  loading = new AbortController();
  showCrumbs(p);
  if (focus) crumbs.lastChild.focus();
  statusLine.textContent = 'Loading…';
  table.hidden = true;
  $('key').hidden = true;
  rows.replaceChildren();
  shown = { path: p, rows: [] };
  clearSelection();
  let data;
  try {
    const res = await fetch('api/list?path=' + encodeURIComponent(p), { signal: loading.signal });
    data = await res.json();
    if (mine !== generation) return;
    if (!res.ok) {
      statusLine.textContent = withHint(data.message, listHint);
      return;
    }
  } catch (err) {
    if (mine !== generation) return;
    statusLine.textContent = withHint('Could not load this folder: ' + err.message, listHint);
    return;
  }
  render(data);
}

const current = () => new URLSearchParams(location.search).get('path') || '';

for (const input of [fromBox, toBox, nameBox]) input.addEventListener('input', applyFilters);
// The form is never sent: Enter in a box only filters.
filters.addEventListener('submit', (ev) => ev.preventDefault());
$('fclear').addEventListener('click', () => {
  typesOn.clear();
  fromBox.value = toBox.value = nameBox.value = '';
  showTypes();
  applyFilters();
});
allBox.addEventListener('change', () => {
  for (const r of shownFiles()) {
    r.box.checked = allBox.checked;
    if (allBox.checked) selected.add(r.e.path);
    else selected.delete(r.e.path);
  }
  lastBox = null;
  showSelection();
});
getSel.addEventListener('click', downloadSelected);
$('clearsel').addEventListener('click', clearSelection);
$('vclose').addEventListener('click', () => viewer.close());
// A click on the backdrop targets the dialog itself, whose content all sits
// in #vbody. Pressing inside and releasing outside, as when selecting text,
// does not count.
let pressedBackdrop = false;
viewer.addEventListener('pointerdown', (ev) => { pressedBackdrop = ev.target === viewer; });
viewer.addEventListener('click', (ev) => {
  if (pressedBackdrop && ev.target === viewer) viewer.close();
});
viewer.addEventListener('close', () => {
  if (viewing) viewing.abort();
  viewed.removeAttribute('src');
  viewed.alt = '';
  viewedText.textContent = '';
});
window.addEventListener('popstate', () => load(current(), true));
load(current());
