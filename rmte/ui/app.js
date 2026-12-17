// RMTE v0.8.0 — Web Viewer with Split Workbench, Fullscreen Mode, SVG Icons, Light Mode & Mobile UI
let ws, aesKey, rawAesKeyBytes = null, myUsername = '';
let activeEditorTab = null, activeTerminalTab = 'term-0', activeContext = 'terminal';
let terminalPanelCollapsed = false, terminalPanelMaximized = false, terminalPanelHidden = false;
let mobileActivePane = 'terminal';
const myViewerId = 'v-web-' + Math.random().toString(16).slice(2,10);
let terminals = {}, editorTabs = {};
let fileManagerOpen = false, currentFilePath = './';
let webPreviewOpen = false, previewPort = 8080, previewPath = '', previewMobileMode = false, previewMaximized = false;
// Mobile UI state
let stickyCtrl = 0; // 0 = off, 1 = once, 2 = locked
let stickyAlt = 0;  // 0 = off, 1 = once, 2 = locked
let overflowMenuOpen = false;
let activePeerCount = 0;

// Auto-reconnect state
let isConnected = false, manualDisconnect = false, hasCompletedAuth = false, hostConnected = false, pendingReconnectBadge = false;
let connectGen = 0, terminalDisconnectError = null;
let reconnectAttempt = 0, reconnectTimer = null, reconnectCountdown = null;
const RECONNECT_BASE = 2000, RECONNECT_MAX = 30000;
let waitingForFileData = false, pendingFileBytes = null, pendingSaveSnapshot = null, pendingEditorPath = null;
let pendingDownload = false, pendingDownloadName = null, pendingOpenView = null, pendingSizeConfirmed = false, pendingReadHash = null;
let uploadQueue = [], uploadActive = false, activeUploadEntry = null, fileOpBusy = false;
let pendingNewTabRequests = 0;
let fileOpTimer = null, fileOpKind = null, fileOpLabel = '';
const FILE_OP_TIMEOUT_MS = 30000;
const MAX_FILE_OP_TIMEOUT_MS = 180000;
const LARGE_TEXT_WARN_BYTES = 2 * 1024 * 1024;
const LARGE_MEDIA_WARN_BYTES = 15 * 1024 * 1024;
let pingTimer = null;
const MAX_LOG_DOM_ITEMS = 500;
const MAX_CTL_SEEN_STREAMS = 128;
const DIR_REQ_TIMEOUT_MS = 15000;
let activeDirRequest = null, dirRequestSeq = 0, dirLoadingTimer = null;
const DATA_CH = 255;

const IMAGE_EXT = new Set(['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'ico', 'bmp', 'avif']);
const PDF_EXT = new Set(['pdf']);
const AUDIO_EXT = new Set(['mp3', 'wav', 'ogg', 'flac', 'aac', 'm4a']);
const VIDEO_EXT = new Set(['mp4', 'mkv', 'avi', 'mov', 'webm', 'wmv']);
const MD_EXT = new Set(['md', 'markdown']);
const HTML_EXT = new Set(['html', 'htm']);
const OPEN_WITH_PREFS_KEY = 'rmte_open_with_prefs';
const BINARY_EXT = new Set([
    'exe', 'dll', 'so', 'dylib', 'bin', 'o', 'a', 'lib', 'iso', 'img',
    'zip', 'tar', 'gz', 'tgz', 'bz2', 'tbz2', 'xz', 'txz', '7z', 'rar', 'zst',
    'pdf', 'doc', 'docx', 'xls', 'xlsx', 'ppt', 'pptx',
    'mp3', 'wav', 'ogg', 'flac', 'aac', 'm4a',
    'mp4', 'mkv', 'avi', 'mov', 'webm', 'wmv',
    'woff', 'woff2', 'ttf', 'otf', 'eot',
    'wasm', 'class', 'pyc', 'pyo', 'db', 'sqlite', 'sqlite3'
]);

const TEXT_EXT = new Set('go,js,ts,jsx,tsx,py,rb,rs,c,cpp,h,hpp,java,kt,cs,php,html,css,scss,less,json,yaml,yml,toml,xml,sql,md,txt,log,csv,ini,cfg,conf,env,sh,bash,bat,ps1,cmd,mod,sum,lock,editorconfig,gitignore,makefile,dockerfile,license'.split(','));
const LANG_MAP = {go:'Go',js:'JavaScript',ts:'TypeScript',py:'Python',rs:'Rust',html:'HTML',css:'CSS',json:'JSON',md:'Markdown',yaml:'YAML',yml:'YAML',sh:'Shell',sql:'SQL',c:'C',cpp:'C++',java:'Java',rb:'Ruby',php:'PHP',xml:'XML',toml:'TOML',svg:'SVG'};

function basename(p){if(!p)return'';return p.replace(/\\/g,'/').split('/').filter(Boolean).pop()||p;}

function normalizeDisplayPath(p){
    if(!p) return '/';
    let s = String(p).replace(/\\/g, '/');
    let prefix = '';
    const driveMatch = s.match(/^([a-zA-Z]:)(\/.*)?$/);
    if(driveMatch){
        prefix = driveMatch[1] + '/';
        s = driveMatch[2] || '';
    } else if(s.startsWith('/')){
        prefix = '/';
    }
    const stack = [];
    for(const part of s.split('/')){
        if(!part || part === '.') continue;
        if(part === '..'){
            if(stack.length > 0 && stack[stack.length - 1] !== '..'){
                stack.pop();
            } else if(!prefix){
                stack.push('..');
            }
        } else {
            stack.push(part);
        }
    }
    if(prefix) return prefix + stack.join('/');
    if(stack.length === 0) return './';
    return stack.join('/');
}

function isFilesystemRoot(p){
    const norm = normalizeDisplayPath(p);
    return norm === '/' || /^[a-zA-Z]:\/$/.test(norm);
}

function normalizeWindowsDriveCase(p){
    return String(p || '').replace(/^([a-zA-Z]:\/)/, m => m.toUpperCase());
}
function isRelativeDirInput(rawPath){
    const s = String(rawPath || '').trim();
    if(!s || s === '.' || s === './') return true;
    const slash = s.replace(/\\/g, '/');
    if(!slash.startsWith('/') && !/^[a-zA-Z]:(\/|$)/.test(slash)) return true;
    return /(^|\/)\.\.?(\/|$)/.test(slash);
}
function getLargeFileThreshold(path, view){
    const ext = getFileExt(path);
    const v = view || getDefaultView(path, isBinaryFile(path));
    if(v === 'text' || v === 'code') return LARGE_TEXT_WARN_BYTES;
    if(v === 'preview' && (MD_EXT.has(ext) || HTML_EXT.has(ext) || ext === 'svg')) return LARGE_TEXT_WARN_BYTES;
    return LARGE_MEDIA_WARN_BYTES;
}
async function confirmLargeFileOpen(byteLen, view, path){
    const size = Number(byteLen || 0);
    if(size <= 0) return true;
    const limit = getLargeFileThreshold(path, view);
    if(size <= limit) return true;
    const isEditorLimit = limit === LARGE_TEXT_WARN_BYTES;
    const msg = isEditorLimit
        ? `This file is large (${fmtSize(size)}). Opening it in the text/preview view may slow down or freeze your browser. Continue?`
        : `This media/binary file is large (${fmtSize(size)}). Loading the full payload in browser memory may slow down your tab. Continue?`;
    return await uiConfirm(msg, { title: 'Large File Warning', okText: 'Open Anyway', danger: false });
}
function getFileExt(p){
    const fn = basename(p);
    const dot = fn.lastIndexOf('.');
    if(dot <= 0) return '';
    return fn.slice(dot + 1).toLowerCase();
}

function isImageFile(path){
    const ext = getFileExt(path);
    return IMAGE_EXT.has(ext);
}

function isBinaryFile(path){
    const ext = getFileExt(path);
    return BINARY_EXT.has(ext);
}

function isTextFile(path){
    const ext = getFileExt(path);
    if(ext === 'svg') return true;
    if(isImageFile(path)) return false;
    if(isBinaryFile(path)) return false;
    return true; // Plaintext, LICENSE, Makefile, Dockerfile, configs, etc.
}

function getImageMime(path){
    const ext = getFileExt(path);
    const mimes = {
        svg: 'image/svg+xml', png: 'image/png', jpg: 'image/jpeg', jpeg: 'image/jpeg',
        gif: 'image/gif', webp: 'image/webp', ico: 'image/x-icon', bmp: 'image/bmp', avif: 'image/avif'
    };
    return mimes[ext] || 'image/png';
}

function getMediaKind(path){
    const ext = getFileExt(path);
    if(IMAGE_EXT.has(ext)) return 'image';
    if(PDF_EXT.has(ext)) return 'pdf';
    if(AUDIO_EXT.has(ext)) return 'audio';
    if(VIDEO_EXT.has(ext)) return 'video';
    if(MD_EXT.has(ext)) return 'markdown';
    if(HTML_EXT.has(ext)) return 'html';
    return null;
}

function getMediaMime(path){
    const ext = getFileExt(path);
    if(IMAGE_EXT.has(ext)) return getImageMime(path);
    const mimes = {
        pdf: 'application/pdf',
        mp3: 'audio/mpeg', wav: 'audio/wav', ogg: 'audio/ogg', flac: 'audio/flac', aac: 'audio/aac', m4a: 'audio/mp4',
        mp4: 'video/mp4', mkv: 'video/x-matroska', avi: 'video/x-msvideo', mov: 'video/quicktime', webm: 'video/webm', wmv: 'video/x-ms-wmv'
    };
    return mimes[ext] || 'application/octet-stream';
}

function isMediaViewTab(et){
    return Boolean(et && et.view === 'preview' && (et.mediaKind === 'image' || et.mediaKind === 'pdf' || et.mediaKind === 'audio' || et.mediaKind === 'video'));
}

function getSavedViewPref(path){
    const ext = getFileExt(path);
    if(!ext) return '';
    try {
        const raw = localStorage.getItem(OPEN_WITH_PREFS_KEY);
        if(!raw) return '';
        const prefs = JSON.parse(raw);
        return typeof prefs[ext] === 'string' ? prefs[ext] : '';
    } catch(e) { return ''; }
}

function saveViewPref(path, view){
    const ext = getFileExt(path);
    if(!ext || !view || view === 'download') return;
    try {
        const raw = localStorage.getItem(OPEN_WITH_PREFS_KEY);
        const prefs = raw ? JSON.parse(raw) : {};
        prefs[ext] = view;
        localStorage.setItem(OPEN_WITH_PREFS_KEY, JSON.stringify(prefs));
    } catch(e) {}
}

function getApplicableViewers(path, forceBinary = false){
    const ext = getFileExt(path);
    if(ext === 'svg'){
        const list = [
            { id: 'preview', label: 'Preview' },
            { id: 'code', label: 'Code' },
            { id: 'download', label: 'Download' }
        ];
        if(forceBinary) list.splice(2, 0, { id: 'binary', label: 'Hex / Binary' });
        return list;
    }
    if(IMAGE_EXT.has(ext)){
        return [
            { id: 'preview', label: 'Preview' },
            { id: 'text', label: 'Open as Text' },
            { id: 'binary', label: 'Hex / Binary' },
            { id: 'download', label: 'Download' }
        ];
    }
    if(MD_EXT.has(ext)){
        const list = [
            { id: 'preview', label: 'Preview' },
            { id: 'code', label: 'Code' },
            { id: 'download', label: 'Download' }
        ];
        if(forceBinary) list.splice(2, 0, { id: 'binary', label: 'Hex / Binary' });
        return list;
    }
    if(HTML_EXT.has(ext)){
        const list = [
            { id: 'preview', label: 'Preview' },
            { id: 'code', label: 'Code' },
            { id: 'download', label: 'Download' }
        ];
        if(forceBinary) list.splice(2, 0, { id: 'binary', label: 'Hex / Binary' });
        return list;
    }
    if(PDF_EXT.has(ext) || AUDIO_EXT.has(ext) || VIDEO_EXT.has(ext)){
        return [
            { id: 'preview', label: 'Preview' },
            { id: 'binary', label: 'Hex / Binary' },
            { id: 'download', label: 'Download' }
        ];
    }
    if(forceBinary || BINARY_EXT.has(ext)){
        return [
            { id: 'binary', label: 'Binary / Hex' },
            { id: 'text', label: 'Open as Text' },
            { id: 'download', label: 'Download' }
        ];
    }
    return [
        { id: 'text', label: 'Text Editor' },
        { id: 'binary', label: 'Hex / Binary' },
        { id: 'download', label: 'Download' }
    ];
}

function getDefaultView(path, forceBinary = false){
    const viewers = getApplicableViewers(path, forceBinary).filter(v => v.id !== 'download');
    const saved = getSavedViewPref(path);
    if(saved && viewers.some(v => v.id === saved)) return saved;
    const ext = getFileExt(path);
    if(IMAGE_EXT.has(ext) || MD_EXT.has(ext) || PDF_EXT.has(ext) || AUDIO_EXT.has(ext) || VIDEO_EXT.has(ext)) return 'preview';
    if(HTML_EXT.has(ext)) return 'code';
    if(forceBinary || BINARY_EXT.has(ext)) return 'binary';
    return 'text';
}

function isSafePreviewUrl(rawUrl){
    const u = String(rawUrl || '').trim();
    if(!u) return false;
    if(u.startsWith('#') || u.startsWith('/') || u.startsWith('./') || u.startsWith('../')) return true;
    const lower = u.toLowerCase();
    return lower.startsWith('http://') || lower.startsWith('https://') || lower.startsWith('mailto:');
}

function formatInlineMarkdown(escaped){
    const codes = [];
    let s = escaped.replace(/`([^`]+)`/g, (_, code) => {
        const idx = codes.length;
        codes.push(`<code>${code}</code>`);
        return `\u0000MD_CODE_${idx}\u0000`;
    });
    s = s.replace(/!\[([^\]]*)\]\(([^)\s]+)\)/g, (_, alt, url) => {
        if(!isSafePreviewUrl(url)) return alt;
        return `<img src="${url}" alt="${alt}">`;
    });
    s = s.replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (_, label, url) => {
        if(!isSafePreviewUrl(url)) return label;
        if(String(url).trim().startsWith('#')) return `<a href="${url}">${label}</a>`;
        return `<a href="${url}" target="_blank" rel="noopener noreferrer">${label}</a>`;
    });
    s = s.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
    s = s.replace(/\*([^*]+)\*/g, '<em>$1</em>');
    s = s.replace(/~~([^~]+)~~/g, '<del>$1</del>');
    return s.replace(/\u0000MD_CODE_(\d+)\u0000/g, (_, i) => codes[Number(i)] || '');
}

function renderMarkdownHtml(mdText){
    const escaped = esc(String(mdText || '')).replace(/\r\n/g, '\n');
    const lines = escaped.split('\n');
    const out = [];
    let inCode = false, codeLines = [], listTag = null, inQuote = false;
    const closeList = () => { if(listTag){ out.push(`</${listTag}>`); listTag = null; } };
    const closeQuote = () => { if(inQuote){ out.push('</blockquote>'); inQuote = false; } };

    for(let i = 0; i < lines.length; i++){
        const line = lines[i];
        const fence = line.match(/^```(.*)$/);
        if(fence){
            closeList(); closeQuote();
            if(!inCode){
                inCode = true;
                codeLines = [];
            } else {
                out.push(`<pre><code>${codeLines.join('\n')}</code></pre>`);
                inCode = false;
            }
            continue;
        }
        if(inCode){ codeLines.push(line); continue; }
        if(/^\s*$/.test(line)){ closeList(); closeQuote(); continue; }
        if(/^\s*([-*_])\s*\1\s*\1[\s\1]*$/.test(line)){
            closeList(); closeQuote();
            out.push('<hr>');
            continue;
        }
        const h = line.match(/^(#{1,6})\s+(.+)$/);
        if(h){
            closeList(); closeQuote();
            const lvl = h[1].length;
            out.push(`<h${lvl}>${formatInlineMarkdown(h[2])}</h${lvl}>`);
            continue;
        }
        const bq = line.match(/^&gt;\s?(.*)$/);
        if(bq){
            closeList();
            if(!inQuote){ out.push('<blockquote>'); inQuote = true; }
            out.push(`<p>${formatInlineMarkdown(bq[1])}</p>`);
            continue;
        }
        closeQuote();
        const ul = line.match(/^\s*[-*+]\s+(.+)$/);
        if(ul){
            if(listTag !== 'ul'){ closeList(); out.push('<ul>'); listTag = 'ul'; }
            out.push(`<li>${formatInlineMarkdown(ul[1])}</li>`);
            continue;
        }
        const ol = line.match(/^\s*\d+\.\s+(.+)$/);
        if(ol){
            if(listTag !== 'ol'){ closeList(); out.push('<ol>'); listTag = 'ol'; }
            out.push(`<li>${formatInlineMarkdown(ol[1])}</li>`);
            continue;
        }
        closeList();
        out.push(`<p>${formatInlineMarkdown(line)}</p>`);
    }
    if(inCode) out.push(`<pre><code>${codeLines.join('\n')}</code></pre>`);
    closeList();
    closeQuote();
    const isLight = typeof document !== 'undefined' && document.documentElement && document.documentElement.getAttribute('data-theme') === 'light';
    const bg = isLight ? '#ffffff' : '#0f131a';
    const fg = isLight ? '#1f2328' : '#e6edf3';
    const muted = isLight ? '#57606a' : '#8b949e';
    const border = isLight ? '#d0d7de' : '#2b323b';
    const codeBg = isLight ? '#f6f8fa' : '#161b22';
    const link = isLight ? '#0969da' : '#58a6ff';
    return `<!doctype html><html><head><meta charset="utf-8"><style>
body{margin:0;padding:24px 28px;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;font-size:14px;line-height:1.65;background:${bg};color:${fg};word-wrap:break-word;}
h1,h2,h3,h4,h5,h6{margin:1.2em 0 .5em;line-height:1.25;border-bottom:1px solid ${border};padding-bottom:.25em;}
h3,h4,h5,h6{border-bottom:none;}
a{color:${link};}
code{font-family:ui-monospace,SFMono-Regular,Consolas,monospace;font-size:90%;background:${codeBg};padding:2px 5px;border-radius:4px;}
pre{background:${codeBg};padding:12px 14px;border-radius:6px;overflow-x:auto;border:1px solid ${border};}
pre code{background:transparent;padding:0;}
blockquote{margin:0 0 1em;padding:0 1em;color:${muted};border-left:3px solid ${border};}
ul,ol{padding-left:1.5em;}
hr{border:none;border-top:1px solid ${border};margin:1.5em 0;}
img{max-width:100%;height:auto;border-radius:6px;}
</style></head><body>${out.join('\n')}</body></html>`;
}

function formatHexPeek(bytes, maxBytes = 512){
    if(!bytes || !bytes.byteLength) return '(empty file)';
    const n = Math.min(bytes.byteLength, maxBytes);
    const lines = [];
    for(let off = 0; off < n; off += 16){
        const hex = [];
        let ascii = '';
        for(let i = 0; i < 16; i++){
            if(off + i < n){
                const b = bytes[off + i];
                hex.push(b.toString(16).padStart(2, '0'));
                ascii += (b >= 32 && b <= 126) ? String.fromCharCode(b) : '.';
            } else {
                hex.push('  ');
            }
        }
        const offHex = off.toString(16).padStart(8, '0');
        lines.push(`${offHex}  ${hex.slice(0, 8).join(' ')}  ${hex.slice(8).join(' ')}  |${ascii}|`);
    }
    if(bytes.byteLength > maxBytes){
        lines.push(`... (${bytes.byteLength - maxBytes} more bytes)`);
    }
    return lines.join('\n');
}

function getCodeMirrorMode(path) {
    const ext = getFileExt(path);
    const map = {
        js: 'javascript', ts: 'javascript', jsx: 'javascript', tsx: 'javascript', json: 'javascript',
        go: 'go', py: 'python',
        html: 'htmlmixed', htm: 'htmlmixed', xml: 'xml', svg: 'xml',
        css: 'css', scss: 'css', less: 'css',
        md: 'markdown', markdown: 'markdown',
        sh: 'shell', bash: 'shell', zsh: 'shell',
        yml: 'yaml', yaml: 'yaml'
    };
    return map[ext] || null;
}

// ═══════════════════════════════════════
// STATUS BAR CONTEXT & CONTROLS
// ═══════════════════════════════════════
const SYNTAX_MODES = [
    { id: 'javascript', name: 'JavaScript / TypeScript' },
    { id: 'json', cmMode: 'javascript', name: 'JSON' },
    { id: 'htmlmixed',  name: 'HTML' },
    { id: 'xml',        name: 'XML / SVG' },
    { id: 'css',        name: 'CSS' },
    { id: 'go',         name: 'Go' },
    { id: 'python',     name: 'Python' },
    { id: 'shell',      name: 'Shell / Bash' },
    { id: 'yaml',       name: 'YAML' },
    { id: 'markdown',   name: 'Markdown' },
    { id: 'null',       name: 'Plain Text' }
];

function setActiveContext(ctx) {
    activeContext = ctx;
    const edCl = document.getElementById('sb-editor-cluster');
    const termCl = document.getElementById('sb-terminal-cluster');
    const medCl = document.getElementById('sb-media-cluster');
    const prevCl = document.getElementById('sb-preview-cluster');

    if (edCl) edCl.style.display = ctx === 'editor' ? 'flex' : 'none';
    if (termCl) termCl.style.display = ctx === 'terminal' ? 'flex' : 'none';
    if (medCl) medCl.style.display = ctx === 'media' ? 'flex' : 'none';
    if (prevCl) prevCl.style.display = ctx === 'preview' ? 'flex' : 'none';

    if (ctx === 'editor') {
        updateStatusBarEditorCluster();
    } else if (ctx === 'terminal') {
        if (activeTerminalTab && activeTerminalTab.startsWith('term-')) {
            const tid = parseInt(activeTerminalTab.slice(5));
            if (terminals[tid] && terminals[tid].term) {
                updateTerminalGeometryStatus(terminals[tid].term.cols, terminals[tid].term.rows);
            }
        }
    } else if (ctx === 'media') {
        if (activeEditorTab && editorTabs[activeEditorTab]) {
            updateMediaStatus(editorTabs[activeEditorTab]);
        }
    } else if (ctx === 'preview') {
        updatePreviewStatus();
    }
}

function updateStatusBarEditorCluster() {
    updateCursorStatus();
    updateStatusBarIndent();
    updateStatusBarWrap();
    updateStatusBarSyntax();
}

function updateCursorStatus() {
    const el = document.getElementById('sb-cursor-pos');
    if (!el) return;
    if (!activeEditorTab || !editorTabs[activeEditorTab]) {
        el.innerText = 'Ln 1, Col 1';
        return;
    }
    const et = editorTabs[activeEditorTab];
    if (et.cm) {
        const pos = et.cm.getCursor();
        el.innerText = `Ln ${pos.line + 1}, Col ${pos.ch + 1}`;
    } else if (et.textarea) {
        const val = et.textarea.value.substring(0, et.textarea.selectionStart || 0);
        const lines = val.split('\n');
        const line = lines.length;
        const col = lines[lines.length - 1].length + 1;
        el.innerText = `Ln ${line}, Col ${col}`;
    }
}

function getIndentLabel(cm) {
    if (!cm) return 'Tabs: 4';
    const isTabs = cm.getOption('indentWithTabs');
    const unit = cm.getOption('indentUnit') || 4;
    return isTabs ? `Tabs: ${unit}` : `Spaces: ${unit}`;
}

function updateStatusBarIndent() {
    const btn = document.getElementById('sb-indent-btn');
    if (!btn) return;
    if (!activeEditorTab || !editorTabs[activeEditorTab] || !editorTabs[activeEditorTab].cm) {
        btn.innerText = 'Tabs: 4';
        return;
    }
    btn.innerText = getIndentLabel(editorTabs[activeEditorTab].cm);
}

function cycleEditorIndent() {
    if (!activeEditorTab || !editorTabs[activeEditorTab]) return;
    const et = editorTabs[activeEditorTab];
    if (!et.cm) return;
    const isTabs = et.cm.getOption('indentWithTabs');
    const unit = et.cm.getOption('indentUnit') || 4;

    // Cycle: Tabs: 4 -> Spaces: 2 -> Spaces: 4 -> Tabs: 4
    if (isTabs) {
        et.cm.setOption('indentWithTabs', false);
        et.cm.setOption('indentUnit', 2);
        et.cm.setOption('tabSize', 2);
    } else if (unit === 2) {
        et.cm.setOption('indentWithTabs', false);
        et.cm.setOption('indentUnit', 4);
        et.cm.setOption('tabSize', 4);
    } else {
        et.cm.setOption('indentWithTabs', true);
        et.cm.setOption('indentUnit', 4);
        et.cm.setOption('tabSize', 4);
    }
    updateStatusBarIndent();
}

function isTabWrapping(tabId) {
    const et = editorTabs[tabId];
    if (!et || !et.cm) return false;
    if (et.wrapOverride !== null && et.wrapOverride !== undefined) {
        return et.wrapOverride;
    }
    return window.innerWidth <= 768;
}

function updateStatusBarWrap() {
    const btn = document.getElementById('sb-wrap-btn');
    if (!btn) return;
    if (!activeEditorTab || !editorTabs[activeEditorTab] || !editorTabs[activeEditorTab].cm) {
        btn.innerText = 'Wrap: Auto';
        btn.classList.remove('active');
        btn.title = 'Word wrapping';
        return;
    }
    const et = editorTabs[activeEditorTab];
    const wrapping = isTabWrapping(activeEditorTab);
    if (et.wrapOverride === null || et.wrapOverride === undefined) {
        btn.innerText = 'Wrap: Auto';
        btn.title = `Word wrapping: Auto (${wrapping ? 'On' : 'Off'} by viewport). Click for forced On.`;
    } else {
        btn.innerText = et.wrapOverride ? 'Wrap: On' : 'Wrap: Off';
        btn.title = `Word wrapping: Forced ${et.wrapOverride ? 'On' : 'Off'}. Click to toggle.`;
    }
    btn.classList.toggle('active', wrapping);
}

function toggleActiveEditorWrap() {
    if (!activeEditorTab || !editorTabs[activeEditorTab]) return;
    const et = editorTabs[activeEditorTab];
    if (!et.cm) return;

    // Strict 3-state cycle: Auto (null) -> Forced On (true) -> Forced Off (false) -> Auto (null)
    if (et.wrapOverride === null || et.wrapOverride === undefined) {
        et.wrapOverride = true;
    } else if (et.wrapOverride === true) {
        et.wrapOverride = false;
    } else {
        et.wrapOverride = null; // Return to Auto
    }

    const effectiveWrap = isTabWrapping(activeEditorTab);
    et.cm.setOption('lineWrapping', effectiveWrap);
    try { et.cm.refresh(); } catch(e){}
    updateStatusBarWrap();
}

function getSyntaxDisplayName(mode, path, syntaxOverride) {
    if (syntaxOverride) {
        const item = SYNTAX_MODES.find(m => m.id === syntaxOverride);
        if (item) return item.name;
    }
    if (typeof mode === 'object' && mode !== null) {
        mode = mode.name || mode.id || mode;
    }
    if (!mode || mode === 'null') return 'Plain Text';
    if (!syntaxOverride && path && (path.endsWith('.json') || getFileExt(path) === 'json')) {
        return 'JSON';
    }
    const item = SYNTAX_MODES.find(m => m.id === mode);
    return item ? item.name : String(mode);
}

function updateStatusBarSyntax() {
    const btn = document.getElementById('sb-syntax-btn');
    if (!btn) return;
    if (!activeEditorTab || !editorTabs[activeEditorTab] || !editorTabs[activeEditorTab].cm) {
        btn.innerText = 'Plain Text';
        return;
    }
    const et = editorTabs[activeEditorTab];
    const currentMode = et.cm.getOption('mode');
    btn.innerText = getSyntaxDisplayName(currentMode, et.path, et.syntaxOverride);
}

function toggleSyntaxPicker(e) {
    if (e) e.stopPropagation();
    const pop = document.getElementById('syntax-picker-popover');
    if (!pop) return;
    if (pop.style.display !== 'none') {
        pop.style.display = 'none';
        return;
    }
    if (!activeEditorTab || !editorTabs[activeEditorTab] || !editorTabs[activeEditorTab].cm) return;

    const et = editorTabs[activeEditorTab];
    let currentMode = et.cm.getOption('mode');
    if (typeof currentMode === 'object' && currentMode !== null) {
        currentMode = currentMode.name || currentMode.id;
    }
    const activeLabel = getSyntaxDisplayName(currentMode, et.path, et.syntaxOverride);
    const list = document.getElementById('syntax-picker-list');
    list.innerHTML = '';
    SYNTAX_MODES.forEach(m => {
        const itemBtn = document.createElement('button');
        const isActive = (m.name === activeLabel);
        itemBtn.className = 'syntax-menu-item' + (isActive ? ' active' : '');
        itemBtn.innerHTML = `<span>${m.name}</span>` + (isActive ? '<span class="syntax-check">✓</span>' : '');
        itemBtn.onclick = (evt) => {
            evt.stopPropagation();
            setEditorSyntaxMode(m.id);
            pop.style.display = 'none';
        };
        list.appendChild(itemBtn);
    });

    pop.style.display = 'flex';
}

function setEditorSyntaxMode(modeId) {
    if (!activeEditorTab || !editorTabs[activeEditorTab]) return;
    const et = editorTabs[activeEditorTab];
    if (!et.cm) return;
    et.syntaxOverride = modeId;
    if (modeId === 'json') {
        et.cm.setOption('mode', 'javascript');
    } else {
        const mode = (modeId === 'null' || !modeId) ? null : modeId;
        et.cm.setOption('mode', mode);
    }
    updateStatusBarSyntax();
}

function updateTerminalGeometryStatus(cols, rows) {
    const el = document.getElementById('sb-term-geometry');
    if (!el) return;
    if (cols && rows) {
        el.innerText = `${cols} × ${rows}`;
    }
}

function fmtSize(bytes) {
    if (!bytes || bytes === 0) return '0 B';
    const k = 1024;
    const sizes = ['B', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.floor(Math.log(bytes) / Math.log(k));
    return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i];
}

function updateMediaStatus(et) {
    const el = document.getElementById('sb-media-info');
    if (!el) return;
    if (!et) { el.innerText = ''; return; }
    if (et.naturalWidth && et.naturalHeight) {
        el.innerText = `${et.naturalWidth} × ${et.naturalHeight} • ${fmtSize(et.sizeBytes || 0)}`;
    } else {
        el.innerText = fmtSize(et.sizeBytes || 0);
    }
}

function updatePreviewStatus() {
    const el = document.getElementById('sb-preview-info');
    if (!el) return;
    el.innerText = `Web: ${previewPort || 8080}`;
}


const _log = {
    out(t,d){console.log(`%c[OUT] %c${t}`,'color:#58a6ff;font-weight:bold','color:#8b949e',d)},
    in(t,d){console.log(`%c[IN]  %c${t}`,'color:#3fb950;font-weight:bold','color:#8b949e',d)},
    err(m,d){console.error(`%c[ERR] %c${m}`,'color:#f85149;font-weight:bold','color:#8b949e',d||'')},
    warn(m,d){console.warn(`%c[WARN] %c${m}`,'color:#d29922;font-weight:bold','color:#8b949e',d||'')},
    info(m,d){console.info(`%c[INFO] %c${m}`,'color:#bc8cff;font-weight:bold','color:#8b949e',d||'')},
};

function getLang(name) { return LANG_MAP[getFileExt(name)] || 'Text'; }

const ICONS = {
    // ── 1. WEB & MODERN FRONTEND ──
    langJs: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#F7DF1E"/><text x="12" y="12" font-family="'JetBrains Mono', 'Segoe UI', sans-serif" font-size="11" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#000000">JS</text>`,
    langTs: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#3178C6"/><text x="12" y="12" font-family="'JetBrains Mono', 'Segoe UI', sans-serif" font-size="11" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#FFFFFF">TS</text>`,
    langReact: `<ellipse cx="12" cy="12" rx="9.5" ry="3.8" fill="none" stroke="#61DAFB" stroke-width="1.6"/><ellipse cx="12" cy="12" rx="9.5" ry="3.8" transform="rotate(60 12 12)" fill="none" stroke="#61DAFB" stroke-width="1.6"/><ellipse cx="12" cy="12" rx="9.5" ry="3.8" transform="rotate(120 12 12)" fill="none" stroke="#61DAFB" stroke-width="1.6"/><circle cx="12" cy="12" r="1.8" fill="#61DAFB"/>`,
    langVue: `<polygon points="12,21 1.5,3 6.5,3 12,12.5 17.5,3 22.5,3" fill="#42B883"/><polygon points="12,14 6.5,4.5 9.5,4.5 12,9 14.5,4.5 17.5,4.5" fill="#35495E"/>`,
    langSvelte: `<path fill="#FF3E00" d="M19.4 6.8a4.8 4.8 0 0 0-7.1-.9l-4.6 3.6a4.8 4.8 0 0 0-.8 6.5l1.3-1a3.1 3.1 0 0 1 .5-4.2l4.6-3.6a3.1 3.1 0 0 1 4.5.6 3.1 3.1 0 0 1-.6 4.2l-4.3 3.4a4.8 4.8 0 0 0-.8 6.5 4.8 4.8 0 0 0 7.1.9l4.6-3.6a4.8 4.8 0 0 0 .8-6.5l-1.3 1a3.1 3.1 0 0 1-.5 4.2l-4.6 3.6a3.1 3.1 0 0 1-4.5-.6 3.1 3.1 0 0 1 .6-4.2l4.3-3.4a4.8 4.8 0 0 0 .8-6.5z"/>`,
    langHtml: `<path fill="#E34F26" d="M3 2l1.6 18.2L12 22.5l7.4-2.3L21 2H3z"/><path fill="#EF652A" d="M12 3.8v16.9l5.8-1.8 1.4-15.1H12z"/><text x="12" y="12.5" font-family="'Segoe UI', sans-serif" font-size="11" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#FFFFFF">5</text>`,
    langCss: `<path fill="#1572B6" d="M3 2l1.6 18.2L12 22.5l7.4-2.3L21 2H3z"/><path fill="#33A9DC" d="M12 3.8v16.9l5.8-1.8 1.4-15.1H12z"/><text x="12" y="12.5" font-family="'Segoe UI', sans-serif" font-size="11" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#FFFFFF">3</text>`,
    langSass: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#CF649A"/><text x="12" y="12" font-family="'Segoe UI', sans-serif" font-size="8" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#FFFFFF">SASS</text>`,

    // ── 2. BACKEND & SYSTEMS LANGUAGES ──
    langGo: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#00ADD8"/><text x="12" y="12" font-family="'JetBrains Mono', 'Segoe UI', sans-serif" font-size="10.5" font-weight="900" letter-spacing="-0.5px" text-anchor="middle" dominant-baseline="central" fill="#FFFFFF">GO</text>`,
    langGoMod: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#00ADD8" fill-opacity="0.15" stroke="#00ADD8" stroke-width="1.6"/><text x="12" y="12" font-family="'JetBrains Mono', monospace" font-size="8" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#00ADD8">MOD</text>`,
    langPy: `<path fill="#3776AB" d="M11.9 2C8.7 2 6.8 2.8 6.8 4.7v2H12v.7H4.5C2.8 7.4 1.5 8.7 1.5 11.2c0 2.3 1.3 3.8 3 3.8h1.8v-1.8c0-1.8 1.5-3.3 3.3-3.3h5.4c1.5 0 2.7-1.2 2.7-2.7V4.7C17.7 2.8 15.1 2 11.9 2zm-1.5 1.5c.5 0 .9.4.9.9s-.4.9-.9.9-.9-.4-.9-.9.4-.9.9-.9z"/><path fill="#FFD43B" d="M12.1 22c3.2 0 5.1-.8 5.1-2.7v-2H12v-.7h7.5c1.7 0 3-1.3 3-3.8 0-2.3-1.3-3.8-3-3.8h-1.8v1.8c0 1.8-1.5 3.3-3.3 3.3H9c-1.5 0-2.7 1.2-2.7 2.7v2.5c0 1.9 2.6 2.7 5.8 2.7zm1.5-1.5c-.5 0-.9-.4-.9-.9s.4-.9.9-.9.9.4.9.9-.4.9-.9.9z"/>`,
    langRs: `<circle cx="12" cy="12" r="9" fill="none" stroke="#DEA584" stroke-width="2.2" stroke-dasharray="2.8 1.4"/><circle cx="12" cy="12" r="6.8" fill="#DEA584" fill-opacity="0.18"/><text x="12" y="12" font-family="'Segoe UI', sans-serif" font-size="10.5" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#DEA584">R</text>`,
    langJava: `<path d="M4 19h14a2 2 0 0 0 2-2V9H4v8a2 2 0 0 0 2 2z" fill="#E76F00" fill-opacity="0.15" stroke="#E76F00" stroke-width="1.8" stroke-linecap="round"/><path d="M20 11h2a2 2 0 0 1 0 4h-2M2 21h18" stroke="#E76F00" stroke-width="1.8" stroke-linecap="round"/><path d="M8 3c0 2-2 3-2 5M13 2c0 2-2 3-2 5M17 3c0 2-2 3-2 5" stroke="#E11D48" stroke-width="1.8" stroke-linecap="round"/>`,
    langKotlin: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#7F52FF"/><polygon points="2,22 22,2 2,2" fill="#E24462"/><polygon points="2,22 12,12 2,2" fill="#22D3EE" opacity="0.35"/><polygon points="22,2 12,12 22,22" fill="#F97316"/>`,
    langC: `<polygon points="12,2 21,7 21,17 12,22 3,17 3,7" fill="#00599C" fill-opacity="0.2" stroke="#00599C" stroke-width="1.6"/><text x="12" y="12" font-family="'Segoe UI', sans-serif" font-size="11" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#00599C">C</text>`,
    langCpp: `<polygon points="12,2 21,7 21,17 12,22 3,17 3,7" fill="#00599C" fill-opacity="0.2" stroke="#00599C" stroke-width="1.6"/><text x="12" y="12" font-family="'JetBrains Mono', sans-serif" font-size="8.5" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#00599C">C++</text>`,
    langCs: `<polygon points="12,2 21,7 21,17 12,22 3,17 3,7" fill="#68217A" fill-opacity="0.2" stroke="#68217A" stroke-width="1.6"/><text x="12" y="12" font-family="'JetBrains Mono', sans-serif" font-size="9" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#A855F7">C#</text>`,
    langPhp: `<ellipse cx="12" cy="12" rx="10" ry="6.5" fill="#777BB4" fill-opacity="0.2" stroke="#777BB4" stroke-width="1.6"/><text x="12" y="12" font-family="'Segoe UI', sans-serif" font-size="8" font-weight="900" letter-spacing="-0.5px" text-anchor="middle" dominant-baseline="central" fill="#777BB4">php</text>`,
    langRuby: `<polygon points="6 3 18 3 22 9 12 21 2 9" fill="#CC342D" fill-opacity="0.15" stroke="#CC342D" stroke-width="1.8" stroke-linejoin="round"/><line x1="2" y1="9" x2="22" y2="9" stroke="#CC342D" stroke-width="1.8"/><line x1="12" y1="21" x2="8" y2="9" stroke="#CC342D" stroke-width="1.8"/><line x1="12" y1="21" x2="16" y2="9" stroke="#CC342D" stroke-width="1.8"/><line x1="6" y1="3" x2="8" y2="9" stroke="#CC342D" stroke-width="1.8"/><line x1="18" y1="3" x2="16" y2="9" stroke="#CC342D" stroke-width="1.8"/>`,
    langSwift: `<path fill="#F05138" d="M21.5 16.5c-2.3 3.5-6.5 5.5-10.7 5.5 3.3-1.6 5.6-4.5 6.2-8.2-3.8 2.5-8.4 2.8-12.7 1 6.5-3.3 11-9.6 11.2-12.8-2 2-4.5 3.5-7.2 4.2 4.8-4 7.2-9 7.2-9s.5 4.8 3.8 9.5c2.6 3.7 6.4 6.8 2.2 9.8z"/>`,
    langDart: `<polygon points="12,2 21,11 15,21 3,9" fill="#0175C2"/><polygon points="12,2 21,11 12,14 3,9" fill="#00E5FF"/><polygon points="12,14 21,11 15,21" fill="#01579B"/>`,
    langLua: `<circle cx="12" cy="12" r="7.5" fill="none" stroke="#51A0D5" stroke-width="2"/><circle cx="15.8" cy="8.2" r="3.2" fill="#51A0D5"/><circle cx="19.2" cy="4.8" r="1.6" fill="#F7DF1E"/>`,

    // ── 3. SHELL & SCRIPTS ──
    langSh: `<rect x="2" y="3" width="20" height="18" rx="3.5" fill="#4EBD32" fill-opacity="0.15" stroke="#4EBD32" stroke-width="1.6"/><polyline points="6 8 10.5 12 6 16" fill="none" stroke="#4EBD32" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/><line x1="13.5" y1="16" x2="18.5" y2="16" stroke="#4EBD32" stroke-width="2" stroke-linecap="round"/>`,
    langPs: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#012456" stroke="#2D7DD2" stroke-width="1.5"/><text x="12" y="12" font-family="'JetBrains Mono', monospace" font-size="8.5" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#58A6FF">PS</text>`,

    // ── 4. DATA, CONFIG & QUERY ──
    langJson: `<text x="12" y="12" font-family="'JetBrains Mono', monospace" font-size="14" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#CBCB41">{ }</text>`,
    langYaml: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#CB171E" fill-opacity="0.18" stroke="#CB171E" stroke-width="1.6"/><text x="12" y="12" font-family="'JetBrains Mono', monospace" font-size="8" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#CB171E">YML</text>`,
    langToml: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#9C4121" fill-opacity="0.18" stroke="#9C4121" stroke-width="1.6"/><text x="12" y="12" font-family="'JetBrains Mono', monospace" font-size="7.5" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#E06C38">TOML</text>`,
    langSql: `<ellipse cx="12" cy="5" rx="8" ry="3" fill="none" stroke="#336791" stroke-width="1.8" stroke-linecap="round"/><path d="M4 5v6c0 1.66 3.58 3 8 3s8-1.34 8-3V5" fill="none" stroke="#336791" stroke-width="1.8" stroke-linecap="round"/><path d="M4 11v6c0 1.66 3.58 3 8 3s8-1.34 8-3v-6" fill="none" stroke="#336791" stroke-width="1.8" stroke-linecap="round"/>`,
    langGraphql: `<polygon points="12,2 20.6,7 20.6,17 12,22 3.4,17 3.4,7" fill="none" stroke="#E10098" stroke-width="1.6"/><polygon points="12,5 18,15.5 6,15.5" fill="none" stroke="#E10098" stroke-width="1.4"/><circle cx="12" cy="2" r="1.8" fill="#E10098"/><circle cx="20.6" cy="7" r="1.8" fill="#E10098"/><circle cx="20.6" cy="17" r="1.8" fill="#E10098"/><circle cx="12" cy="22" r="1.8" fill="#E10098"/><circle cx="3.4" cy="17" r="1.8" fill="#E10098"/><circle cx="3.4" cy="7" r="1.8" fill="#E10098"/>`,

    // ── 5. DEVOPS, BUILD & SECURITY ──
    langDocker: `<path fill="#2496ED" d="M22.5 10.5c-.3-.2-1.3-.3-2.1.2-.5-1.1-1.4-1.8-2.5-1.8-.1 0-.3 0-.4.1-.7-1.4-2.1-2.4-3.8-2.4-.2 0-.4 0-.6.1V4h-9v5.2c-.7.1-1.4.4-2 .8C1.5 10.5.8 11.5.8 12.5c0 3.3 2.5 6 6.5 6 4.9 0 9.2-2.8 10.7-6.9.9.1 2.3-.2 3.1-1.4.6-.9.6-1.5.4-1.7zm-14.7-1H9.6v1.7H7.8V9.5zm2.3 0h1.8v1.7h-1.8V9.5zm-4.6 0h1.8v1.7H5.5V9.5zm4.6-2.2h1.8V9h-1.8V7.3zm-2.3 0H9.6V9H7.8V7.3zm4.6 2.2h1.8v1.7h-1.8V9.5zm2.3 0h1.8v1.7h-1.8V9.5z"/>`,
    langGit: `<circle cx="6" cy="6" r="2.5" fill="none" stroke="#F05032" stroke-width="2" stroke-linecap="round"/><circle cx="6" cy="18" r="2.5" fill="none" stroke="#F05032" stroke-width="2" stroke-linecap="round"/><circle cx="18" cy="9" r="2.5" fill="none" stroke="#F05032" stroke-width="2" stroke-linecap="round"/><path d="M6 8.5v7M8.2 7.2l7.6 1.8" fill="none" stroke="#F05032" stroke-width="2" stroke-linecap="round"/>`,
    langMakefile: `<path d="M14.7 6.3a1 1 0 0 0 0 1.4l1.6 1.6a1 1 0 0 0 1.4 0l3.77-3.77a6 6 0 0 1-7.94 7.94l-6.91 6.91a2.12 2.12 0 0 1-3-3l6.91-6.91a6 6 0 0 1 7.94-7.94l-3.76 3.76z" fill="none" stroke="#E06C75" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/>`,
    langEnv: `<line x1="4" y1="21" x2="4" y2="14" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="4" y1="10" x2="4" y2="3" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="12" y1="21" x2="12" y2="12" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="12" y1="8" x2="12" y2="3" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="20" y1="21" x2="20" y2="16" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="20" y1="12" x2="20" y2="3" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="1" y1="14" x2="7" y2="14" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="9" y1="8" x2="15" y2="8" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/><line x1="17" y1="16" x2="23" y2="16" stroke="#8B949E" stroke-width="1.8" stroke-linecap="round"/>`,
    langLock: `<rect x="4" y="11" width="16" height="10" rx="2" fill="none" stroke="#E5A00D" stroke-width="1.8" stroke-linecap="round"/><circle cx="12" cy="16" r="1.5" fill="#E5A00D"/><path d="M7 11V7a5 5 0 0 1 10 0v4" fill="none" stroke="#E5A00D" stroke-width="1.8" stroke-linecap="round"/>`,

    // ── 6. DOCUMENTATION & MARKUP ──
    langMd: `<rect x="2" y="4" width="20" height="16" rx="2.5" fill="none" stroke="#42A5F5" stroke-width="1.8"/><text x="8.5" y="12" font-family="'Segoe UI', -apple-system, sans-serif" font-size="10" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#42A5F5">M</text><polyline points="15 8.5 15 15.5" stroke="#42A5F5" stroke-width="1.8" stroke-linecap="round"/><polyline points="12.5 13 15 15.5 17.5 13" stroke="#42A5F5" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/>`,
    langPdf: `<path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z" fill="none" stroke="#F43F5E" stroke-width="1.8" stroke-linecap="round"/><polyline points="14 2 14 8 20 8" fill="none" stroke="#F43F5E" stroke-width="1.8" stroke-linecap="round"/><text x="12" y="15" font-family="'JetBrains Mono', sans-serif" font-size="6.8" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#F43F5E">PDF</text>`,
    langText: `<path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z" fill="none" stroke="#94A3B8" stroke-width="1.8" stroke-linecap="round"/><polyline points="14 2 14 8 20 8" fill="none" stroke="#94A3B8" stroke-width="1.8" stroke-linecap="round"/><line x1="8" y1="13" x2="16" y2="13" stroke="#94A3B8" stroke-width="1.8" stroke-linecap="round"/><line x1="8" y1="17" x2="14" y2="17" stroke="#94A3B8" stroke-width="1.8" stroke-linecap="round"/>`,

    // ── 7. MEDIA, FONTS & BINARIES ──
    langImage: `<rect x="3" y="3" width="18" height="18" rx="3" fill="none" stroke="#AB47BC" stroke-width="1.8" stroke-linecap="round"/><circle cx="8.5" cy="8.5" r="1.5" fill="#AB47BC"/><polyline points="21 15 16 10 5 21" fill="none" stroke="#AB47BC" stroke-width="1.8" stroke-linecap="round"/>`,
    langAudio: `<circle cx="5.5" cy="17.5" r="3.5" fill="none" stroke="#E91E63" stroke-width="1.8" stroke-linecap="round"/><circle cx="17.5" cy="14.5" r="3.5" fill="none" stroke="#E91E63" stroke-width="1.8" stroke-linecap="round"/><path d="M9 17.5V4l12-3v13.5" fill="none" stroke="#E91E63" stroke-width="1.8" stroke-linecap="round"/>`,
    langVideo: `<polygon points="23 7 16 12 23 17 23 7" fill="none" stroke="#8B5CF6" stroke-width="1.8" stroke-linecap="round"/><rect x="1" y="5" width="15" height="14" rx="2" fill="none" stroke="#8B5CF6" stroke-width="1.8" stroke-linecap="round"/>`,
    langZip: `<path d="M21 8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z" fill="none" stroke="#FF9800" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/><line x1="12" y1="22" x2="12" y2="12" stroke="#FF9800" stroke-width="1.8" stroke-linecap="round"/><polyline points="3.27 6.96 12 12.01 20.73 6.96" fill="none" stroke="#FF9800" stroke-width="1.8" stroke-linecap="round"/>`,
    langFont: `<rect width="20" height="20" x="2" y="2" rx="3.5" fill="#00BCD4" fill-opacity="0.15" stroke="#00BCD4" stroke-width="1.5"/><text x="12" y="12" font-family="'Times New Roman', serif" font-size="12" font-weight="900" text-anchor="middle" dominant-baseline="central" fill="#00BCD4">A</text>`,
    langBinary: `<rect x="5" y="5" width="14" height="14" rx="2" fill="none" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="9" y1="1" x2="9" y2="5" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="15" y1="1" x2="15" y2="5" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="9" y1="19" x2="9" y2="23" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="15" y1="19" x2="15" y2="23" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="1" y1="9" x2="5" y2="9" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="1" y1="15" x2="5" y2="15" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="19" y1="9" x2="23" y2="9" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/><line x1="19" y1="15" x2="23" y2="15" stroke="#00E5FF" stroke-width="1.8" stroke-linecap="round"/>`,

    // ── COMMON UI ACTIONS & CHROME ──
    folder: `<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>`,
    terminal: `<polyline points="4 17 10 11 4 5" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/><line x1="12" y1="19" x2="20" y2="19" stroke="currentColor" stroke-width="2" stroke-linecap="round"/>`,
    save: `<path d="M19 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11l5 5v11a2 2 0 0 1-2 2z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><polyline points="17 21 17 13 7 13 7 21" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><polyline points="7 3 7 8 15 8" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>`,
    download: `<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><polyline points="7 10 12 15 17 10" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><line x1="12" y1="15" x2="12" y2="3" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>`,
    edit: `<path d="M12 20h9" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><path d="M16.5 3.5a2.121 2.121 0 0 1 3 3L7 19l-4 1 1-4L16.5 3.5z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/>`,
    trash: `<polyline points="3 6 5 6 21 6" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><line x1="10" y1="11" x2="10" y2="17" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><line x1="14" y1="11" x2="14" y2="17" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>`,
    palette: `<circle cx="13.5" cy="6.5" r=".5" fill="currentColor"/><circle cx="17.5" cy="10.5" r=".5" fill="currentColor"/><circle cx="8.5" cy="7.5" r=".5" fill="currentColor"/><circle cx="6.5" cy="12.5" r=".5" fill="currentColor"/><path d="M12 2C6.5 2 2 6.5 2 12s4.5 10 10 10c.926 0 1.648-.746 1.648-1.688 0-.437-.18-.835-.437-1.125-.29-.289-.438-.652-.438-1.125a1.64 1.64 0 0 1 1.668-1.668h1.996c3.051 0 5.563-2.512 5.563-5.563C22 6.5 17.5 2 12 2Z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>`,
    maximize: `<polyline points="15 3 21 3 21 9" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/><polyline points="9 21 3 21 3 15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/><line x1="21" y1="3" x2="14" y2="10" stroke="currentColor" stroke-width="2" stroke-linecap="round"/><line x1="3" y1="21" x2="10" y2="14" stroke="currentColor" stroke-width="2" stroke-linecap="round"/>`,
    minimize: `<polyline points="4 14 10 14 10 20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/><polyline points="20 10 14 10 14 4" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/><line x1="14" y1="10" x2="21" y2="3" stroke="currentColor" stroke-width="2" stroke-linecap="round"/><line x1="3" y1="21" x2="10" y2="14" stroke="currentColor" stroke-width="2" stroke-linecap="round"/>`,
    chevronUp: `<polyline points="18 15 12 9 6 15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/>`,
    minus: `<line x1="5" y1="12" x2="19" y2="12" stroke="currentColor" stroke-width="2" stroke-linecap="round"/>`,
    check: `<polyline points="20 6 9 17 4 12" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"/>`,
    messageSquare: `<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>`,
    cornerDownLeft: `<polyline points="9 10 4 15 9 20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"/><path d="M20 4v7a4 4 0 0 1-4 4H4" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"/>`
};

function svgIcon(name, opts) {
    const inner = ICONS[name];
    if (!inner) return '';
    const size = (opts && opts.size) || 16;
    const cls = (opts && opts.className) ? 'ui-icon ' + opts.className : 'ui-icon';
    const title = (opts && opts.title) ? String(opts.title).replace(/&/g, '&amp;').replace(/"/g, '&quot;') : '';
    const titleAttr = title ? ` title="${title}"` : '';
    const ariaAttr = title ? '' : ' aria-hidden="true"';
    return `<svg width="${size}" height="${size}" viewBox="0 0 24 24" class="${cls}"${titleAttr}${ariaAttr}>${inner}</svg>`;
}

function fileIcon(name, opts) {
    if (!name) return svgIcon('langText', opts);
    const lower = name.toLowerCase();

    // 1. Exact filename matches
    if (lower === 'dockerfile' || lower.startsWith('docker-compose')) return svgIcon('langDocker', opts);
    if (lower === 'makefile' || lower === 'gnumakefile') return svgIcon('langMakefile', opts);
    if (lower === '.gitignore' || lower === '.gitattributes' || lower === '.gitmodules') return svgIcon('langGit', opts);
    if (lower === 'go.mod' || lower === 'go.sum' || lower === 'go.work') return svgIcon('langGoMod', opts);
    if (lower === 'cargo.toml') return svgIcon('langToml', opts);
    if (lower === 'cargo.lock' || lower === 'package-lock.json' || lower === 'yarn.lock' || lower === 'pnpm-lock.yaml') return svgIcon('langLock', opts);
    if (lower === 'gemfile' || lower === 'gemfile.lock') return svgIcon('langRuby', opts);
    if (lower === '.env' || lower.startsWith('.env.')) return svgIcon('langEnv', opts);

    const ext = getFileExt(lower);
    const EXT_MAP = {
        // Web & Frontend
        js: 'langJs', mjs: 'langJs', cjs: 'langJs',
        ts: 'langTs', mts: 'langTs', cts: 'langTs',
        jsx: 'langReact', tsx: 'langReact',
        vue: 'langVue',
        svelte: 'langSvelte',
        html: 'langHtml', htm: 'langHtml',
        css: 'langCss',
        scss: 'langSass', sass: 'langSass', less: 'langSass',

        // Systems & Backend
        go: 'langGo',
        py: 'langPy', pyw: 'langPy', ipynb: 'langPy', pyi: 'langPy',
        rs: 'langRs',
        java: 'langJava', class: 'langJava', jar: 'langJava',
        kt: 'langKotlin', kts: 'langKotlin',
        c: 'langC', h: 'langC',
        cpp: 'langCpp', cc: 'langCpp', cxx: 'langCpp', hpp: 'langCpp',
        cs: 'langCs', csx: 'langCs',
        php: 'langPhp',
        rb: 'langRuby',
        swift: 'langSwift',
        dart: 'langDart',
        lua: 'langLua',

        // Shell
        sh: 'langSh', bash: 'langSh', zsh: 'langSh',
        ps1: 'langPs', psm1: 'langPs',

        // Data & Config
        json: 'langJson', jsonc: 'langJson', json5: 'langJson',
        yaml: 'langYaml', yml: 'langYaml',
        toml: 'langToml',
        sql: 'langSql', db: 'langSql', sqlite: 'langSql',
        graphql: 'langGraphql', gql: 'langGraphql',
        ini: 'langEnv', conf: 'langEnv', cfg: 'langEnv',

        // Build / DevOps
        dockerfile: 'langDocker',
        mk: 'langMakefile',

        // Docs
        md: 'langMd', markdown: 'langMd', mdx: 'langMd',
        pdf: 'langPdf',
        txt: 'langText', log: 'langText',

        // Media
        png: 'langImage', jpg: 'langImage', jpeg: 'langImage', gif: 'langImage',
        webp: 'langImage', svg: 'langImage', ico: 'langImage', bmp: 'langImage', avif: 'langImage',
        mp3: 'langAudio', wav: 'langAudio', ogg: 'langAudio', flac: 'langAudio',
        mp4: 'langVideo', mkv: 'langVideo', mov: 'langVideo', webm: 'langVideo',

        // Archives
        zip: 'langZip', tar: 'langZip', gz: 'langZip', '7z': 'langZip', rar: 'langZip',

        // Fonts
        woff: 'langFont', woff2: 'langFont', ttf: 'langFont', otf: 'langFont',

        // Binaries
        exe: 'langBinary', dll: 'langBinary', so: 'langBinary', dylib: 'langBinary', bin: 'langBinary'
    };

    const iconKey = EXT_MAP[ext];
    if (iconKey) return svgIcon(iconKey, opts);
    return isTextFile(name) ? svgIcon('langText', opts) : svgIcon('langBinary', opts);
}
function esc(s) {
    if (s == null) return '';
    return String(s)
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;');
}

// ===== FILE OPERATION SERIALIZATION =====
// The host keeps a single pending-save slot, so file reads, saves and uploads
// must run one at a time. Uploads queue; reads/saves are rejected while busy.
function fileOpTitle(kind){
    const map = { open: 'Open file', save: 'Save file', download: 'Download file', upload: 'Upload file' };
    return map[kind] || 'File operation';
}
function clearFileOpTimer(){
    if(fileOpTimer){ clearTimeout(fileOpTimer); fileOpTimer = null; }
}
function resetFileOpState(){
    clearFileOpTimer();
    waitingForFileData = false;
    pendingFileBytes = null;
    pendingSaveSnapshot = null;
    pendingEditorPath = null;
    pendingDownload = false;
    pendingDownloadName = null;
    pendingOpenView = null;
    pendingSizeConfirmed = false;
    pendingReadHash = null;
    currentTransferId = 0;
    uploadActive = false;
    activeUploadEntry = null;
    fileOpBusy = false;
    fileOpKind = null;
    fileOpLabel = '';
}
function isMatchingActiveTransfer(msgTransferId){
    const tid = Number(msgTransferId || 0) >>> 0;
    return currentTransferId !== 0 && tid !== 0 && tid === currentTransferId;
}
function timeoutForPayloadBytes(byteLen){
    const scaled = FILE_OP_TIMEOUT_MS + Math.ceil((Number(byteLen) || 0) / (64 * 1024)) * 1000;
    return Math.min(MAX_FILE_OP_TIMEOUT_MS, Math.max(FILE_OP_TIMEOUT_MS, scaled));
}
function armFileOpTimer(kind, label, timeoutMs){
    clearFileOpTimer();
    fileOpKind = kind || 'file';
    fileOpLabel = label ? basename(label) : '';
    const waitMs = Math.min(MAX_FILE_OP_TIMEOUT_MS, Math.max(FILE_OP_TIMEOUT_MS, Number(timeoutMs) || FILE_OP_TIMEOUT_MS));
    fileOpTimer = setTimeout(() => {
        const opName = fileOpTitle(fileOpKind);
        const opTarget = fileOpLabel ? ` (${fileOpLabel})` : '';
        const failedPath = pendingEditorPath;
        const wasSave = fileOpKind === 'save';
        resetFileOpState();
        if(wasSave && failedPath) setEditorStatus(failedPath, 'Save timed out');
        showToast(`${opName} timed out${opTarget}`);
        processUploadQueue();
    }, waitMs);
}
function tryAcquireFileOp(){if(fileOpBusy)return false;fileOpBusy=true;return true;}
function beginFileOp(kind, label){
    if(!ws || ws.readyState !== 1){
        showToast(`${fileOpTitle(kind)} failed: not connected`);
        return false;
    }
    if(!tryAcquireFileOp()){showToast('Another file operation is in progress');return false;}
    armFileOpTimer(kind, label);
    return true;
}
function releaseFileOp(){resetFileOpState();processUploadQueue();}
function finishUpload(){if(!uploadActive)return;releaseFileOp();}
function fileOpDone(){if(uploadActive)return;releaseFileOp();}
function failFileOp(reason){
    const opName = fileOpTitle(fileOpKind);
    const opTarget = fileOpLabel ? ` (${fileOpLabel})` : '';
    const failedPath = pendingEditorPath;
    const wasSave = fileOpKind === 'save';
    releaseFileOp();
    if(wasSave && failedPath) setEditorStatus(failedPath, 'Save failed');
    const detail = reason ? `: ${reason}` : '';
    showToast(`${opName} failed${opTarget}${detail}`);
}
function detectBinaryPrefix(bytes){
    if(!bytes || bytes.byteLength === 0) return { isBinary: false };
    const scanLen = Math.min(bytes.byteLength, 65536);
    let ctrl = 0;
    for(let i = 0; i < scanLen; i++){
        const b = bytes[i];
        if(b === 0) return { isBinary: true, reason: 'NUL byte' };
        if(b < 32 && b !== 9 && b !== 10 && b !== 13 && b !== 12 && b !== 8 && b !== 27){
            ctrl++;
        }
    }
    if(ctrl > 4 && (ctrl / scanLen) > 0.02){
        return { isBinary: true, reason: 'control characters' };
    }
    return { isBinary: false };
}
function detectBinaryPayload(bytes){
    const prefixVerdict = detectBinaryPrefix(bytes);
    if(prefixVerdict.isBinary) return prefixVerdict;
    if(!bytes || bytes.byteLength === 0) return { isBinary: false, text: '' };
    try {
        const text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
        if(text.indexOf('\u0000') !== -1){
            return { isBinary: true, reason: 'NUL byte' };
        }
        return { isBinary: false, text };
    } catch(e) {
        return { isBinary: true, reason: 'invalid UTF-8' };
    }
}
function triggerBytesDownload(bytes, filename){
    const blob = new Blob([bytes], { type: 'application/octet-stream' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = filename || 'download';
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
    return a.download;
}
// ===== SCOPED SESSION STORAGE =====
// Credentials and autoconnect states are stored per session ID to allow multi-host tabs.
// The display name is global and persistent (localStorage) so it is asked only once per browser.
function getSavedUsername(){
    try{return (localStorage.getItem('rmte_username')||sessionStorage.getItem('rmte_username')||'').trim();}catch(e){return '';}
}
function saveUsername(name){
    name=(name||'').trim();
    if(!name)return;
    try{localStorage.setItem('rmte_username',name);}catch(e){sessionStorage.setItem('rmte_username',name);}
}
function saveSessionCredentials(server, sid, password, username, autoconnect){
    if(server) sessionStorage.setItem('rmte_server', server);
    if(username) saveUsername(username);
    if(sid){
        sessionStorage.setItem('rmte_active_session', sid);
        const creds = {
            password: password || '',
            autoconnect: autoconnect === true
        };
        sessionStorage.setItem('rmte_sess_' + sid, JSON.stringify(creds));
    }
}

function getSessionCredentials(sid){
    if(!sid) return null;
    try {
        const raw = sessionStorage.getItem('rmte_sess_' + sid);
        if(!raw) return null;
        return JSON.parse(raw);
    } catch(e) {
        return null;
    }
}

function clearSessionAutoconnect(sid){
    if(!sid) sid = document.getElementById('sessionId').value || sessionStorage.getItem('rmte_active_session');
    if(!sid) return;
    const creds = getSessionCredentials(sid) || {};
    creds.autoconnect = false;
    sessionStorage.setItem('rmte_sess_' + sid, JSON.stringify(creds));
}

// ===== THEME MANAGEMENT =====
function getSavedTheme(){
    try{
        const t = localStorage.getItem('rmte_theme');
        if(t === 'light' || t === 'dark') return t;
    }catch(e){}
    return 'dark';
}

function applyTheme(theme){
    const isLight = theme === 'light';
    document.documentElement.setAttribute('data-theme', isLight ? 'light' : 'dark');
    try{ localStorage.setItem('rmte_theme', isLight ? 'light' : 'dark'); }catch(e){}

    const sunSvg = '<circle cx="12" cy="12" r="5"/><line x1="12" y1="1" x2="12" y2="3"/><line x1="12" y1="21" x2="12" y2="23"/><line x1="4.22" y1="4.22" x2="5.64" y2="5.64"/><line x1="18.36" y1="18.36" x2="19.78" y2="19.78"/><line x1="1" y1="12" x2="3" y2="12"/><line x1="21" y1="12" x2="23" y2="12"/><line x1="4.22" y1="19.78" x2="5.64" y2="18.36"/><line x1="18.36" y1="5.64" x2="19.78" y2="4.22"/>';
    const moonSvg = '<path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/>';

    const btn = document.getElementById('theme-toggle-btn');
    const icon = document.getElementById('theme-toggle-icon');
    if(btn) btn.title = isLight ? 'Switch to Dark Theme' : 'Switch to Light Theme';
    if(icon) icon.innerHTML = isLight ? moonSvg : sunSvg;

    const loginIcon = document.getElementById('login-theme-icon');
    const loginText = document.getElementById('login-theme-text');
    if(loginIcon) loginIcon.innerHTML = isLight ? moonSvg : sunSvg;
    if(loginText) loginText.textContent = isLight ? 'Dark' : 'Light';

    const ovIcon = document.getElementById('overflow-theme-icon');
    const ovText = document.getElementById('overflow-theme-text');
    if(ovIcon) ovIcon.innerHTML = isLight ? moonSvg : sunSvg;
    if(ovText) ovText.textContent = isLight ? 'Theme: Light' : 'Theme: Dark';

    if(typeof editorTabs !== 'undefined'){
        const cmTheme = isLight ? 'default' : 'material-darker';
        for(const id in editorTabs){
            const tab = editorTabs[id];
            if(tab && tab.cm){
                try{ tab.cm.setOption('theme', cmTheme); }catch(e){}
            }
        }
    }
}

function toggleTheme(){
    const current = document.documentElement.getAttribute('data-theme') === 'light' ? 'light' : 'dark';
    applyTheme(current === 'light' ? 'dark' : 'light');
}

// Early theme setup to avoid FOUC
applyTheme(getSavedTheme());

// ===== CONNECTION =====
function detachSocketHandlers(sock){
    if(!sock) return;
    sock.onopen = null;
    sock.onmessage = null;
    sock.onclose = null;
    sock.onerror = null;
}

function clearReconnectTimersOnly(){
    if(reconnectTimer){clearTimeout(reconnectTimer);reconnectTimer=null;}
    if(reconnectCountdown){clearInterval(reconnectCountdown);reconnectCountdown=null;}
}

function clearReconnectTimer(){
    clearReconnectTimersOnly();
    reconnectAttempt=0;
}

async function connect() {
    const server=document.getElementById('server').value, sessionId=document.getElementById('sessionId').value;
    const password=document.getElementById('password').value, uname=document.getElementById('username').value.trim();
    hideError(); clearReconnectTimersOnly();
    if(!sessionId||!password){showError('Session ID and Password required');return;}
    const myGen = ++connectGen;
    const btn=document.getElementById('connect-btn'); btn.innerText='Connecting...'; btn.disabled=true;
    myUsername=uname||('Web-'+Math.random().toString(36).slice(2,6).toUpperCase());
    manualDisconnect=false;
    terminalDisconnectError=null;
    let authErrorShown=false;
    if(ws){
        const oldWs=ws;
        ws=null;
        detachSocketHandlers(oldWs);
        try{oldWs.close();}catch(e){}
    }
    try {
        btn.innerText='Deriving key...';
        const keys=await deriveSessionKeys(password,sessionId);
        if(myGen!==connectGen || manualDisconnect) return;
        const importedKey=await rmteCrypto.importKey(keys.enc);
        if(myGen!==connectGen || manualDisconnect) return;
        aesKey=importedKey;
        rawAesKeyBytes=keys.preview;
        ctl=newCtlState(sessionId);
        btn.innerText='Connecting...';
        const sock=new WebSocket(server); sock.binaryType='arraybuffer';
        ws=sock;
        sock.onopen=()=>{
            if(sock!==ws || myGen!==connectGen)return;
            _log.info('WS connected');
            sendRaw(JSON.stringify({type:'auth',role:'viewer',session_id:sessionId,viewer_id:myViewerId,viewer_name:myUsername,auth_token:keys.authToken,protocol_version:'0.8',client:'web'}));
            startPing();
        };
        sock.onclose=e=>{
            if(sock!==ws || myGen!==connectGen)return;
            _log.warn('WS closed',{code:e.code,reason:e.reason});
            stopPing();
            if(activeUploadEntry && !manualDisconnect && !terminalDisconnectError){
                uploadQueue.unshift(activeUploadEntry);
                activeUploadEntry=null;
            }
            if(fileOpBusy) failFileOp('connection closed');
            const wasConnected=isConnected;
            isConnected=false;
            hostConnected=false;
            const s=document.getElementById('sb-connection');
            if(s){s.innerText='● Disconnected';s.style.color='var(--color-red)';}
            if((!wasConnected && !hasCompletedAuth) || terminalDisconnectError){
                clearReconnectTimersOnly();
                btn.innerText='Establish Connection';
                btn.disabled=false;
                if(terminalDisconnectError){
                    showError(terminalDisconnectError);
                    showToast('Session stopped: ' + terminalDisconnectError);
                    if(s){
                        s.innerText='● Session Ended';
                        s.style.color='var(--color-red)';
                        s.title=terminalDisconnectError;
                    }
                    hasCompletedAuth=false;
                } else if(!manualDisconnect && !authErrorShown){
                    const reason=e.reason||(e.code===1006?'Connection closed before authentication (relay unreachable or host offline).':`Connection closed (code ${e.code}).`);
                    showError(reason);
                }
                return;
            }
            if(!manualDisconnect){
                scheduleReconnect();
            }
        };
        sock.onerror=()=>{
            if(sock!==ws || myGen!==connectGen)return;
            _log.err('WS error');
            if(!isConnected && !hasCompletedAuth){
                const isWss = (server||'').toLowerCase().startsWith('wss://');
                const msg = isWss
                    ? 'Connection failed. If using a self-signed WSS relay, open the server URL in a browser tab first to accept the certificate.'
                    : 'Connection failed. Please verify server address and network.';
                showError(msg);
                authErrorShown=true;
                btn.innerText='Establish Connection';
                btn.disabled=false;
            }
        };
        sock.onmessage=e=>{rxChain=rxChain.then(async()=>{
            if(sock!==ws || myGen!==connectGen)return;
            try{typeof e.data==='string'?await onText(e.data):await onBinary(new Uint8Array(e.data));}catch(err){_log.err('msg handler',err);}
        });};
    } catch(e){
        if(myGen!==connectGen) return;
        _log.err('connect',e);showError(e.message);btn.innerText='Establish Connection';btn.disabled=false;
    }
}

function startPing(){
    stopPing();
    pingTimer=setInterval(()=>{
        if(ws&&ws.readyState===WebSocket.OPEN){
            sendRaw(JSON.stringify({type:'control',action:'ping',t:Date.now()}));
        }
    },5000);
}
function stopPing(){
    if(pingTimer){clearInterval(pingTimer);pingTimer=null;}
}

function scheduleReconnect(){
    clearReconnectTimersOnly();
    reconnectAttempt++;
    const delay=Math.min(RECONNECT_BASE*Math.pow(2,reconnectAttempt-1),RECONNECT_MAX);
    _log.info(`Reconnecting in ${delay/1000}s (attempt ${reconnectAttempt})...`);
    const s=document.getElementById('sb-connection');
    let remaining=Math.ceil(delay/1000);
    if(s){s.innerText=`● Reconnecting in ${remaining}s...`;s.style.color='var(--color-orange)';}
    reconnectCountdown=setInterval(()=>{
        remaining--;
        if(remaining>0&&s)s.innerText=`● Reconnecting in ${remaining}s...`;
    },1000);
    reconnectTimer=setTimeout(()=>{
        clearInterval(reconnectCountdown);reconnectCountdown=null;
        if(!manualDisconnect)connect();
    },delay);
}

function sendRaw(d){if(ws&&ws.readyState===1)ws.send(d);else _log.err('WS not open');}
// ===== CONTROL ENVELOPE =====
// Every viewer<->host control message is sealed so the relay can neither read
// nor forge it. Must match ctl.go:
//   outer {"type":"e2e","target_conn"?,"d":base64(iv||ct)}
//   inner {"s":stream,"n":seq,"e":hostEpoch,"m":message}
//   AAD   "rmte-ctl-v1" | direction | session id
const CTL_AAD_PREFIX='rmte-ctl-v1', CTL_HELLO='ctl_hello', CTL_RESYNC='ctl_resync';
// Plaintext the relay itself sends; it already controls these, so they carry no host authority.
const RELAY_PLAIN_TYPES=new Set(['auth_success','error']);
const RELAY_PLAIN_ACTIONS=new Set(['pong','host_status','session_closed']);
let ctl=null, rxChain=Promise.resolve();
function newCtlState(sessionId){
    const id=Array.from(rmteCrypto.randomBytes(16)).map(b=>b.toString(16).padStart(2,'0')).join('');
    return {sessionId:normalizeSessionId(sessionId), stream:id, seq:0, epoch:null, seen:new Map(), evicted:new Set(), queue:[], tx:Promise.resolve()};
}
function ctlAAD(dir){
    const enc=new TextEncoder(), p=enc.encode(CTL_AAD_PREFIX), sid=enc.encode(ctl.sessionId);
    const a=new Uint8Array(p.length+1+sid.length);a.set(p);a[p.length]=dir;a.set(sid,p.length+1);return a;
}
function bytesToB64(u8){let s='';for(let i=0;i<u8.length;i+=0x8000)s+=String.fromCharCode.apply(null,u8.subarray(i,i+0x8000));return btoa(s);}
function b64ToBytes(b64){return Uint8Array.from(atob(b64),c=>c.charCodeAt(0));}
function sendJson(m){
    _log.out('json:'+m.action,m);
    if(!ctl){_log.err('Control channel not ready');return;}
    // Until the host epoch is known only ctl_hello may go out.
    if(!ctl.epoch&&m.action!==CTL_HELLO){ctl.queue.push(m);return;}
    const c=ctl;
    c.tx=c.tx.then(async()=>{
        if(c!==ctl)return;
        c.seq++;
        const inner={s:c.stream,n:c.seq,m};
        if(c.epoch)inner.e=c.epoch;
        const iv=rmteCrypto.randomBytes(12);
        const ct=await rmteCrypto.encrypt(iv,aesKey,new TextEncoder().encode(JSON.stringify(inner)),ctlAAD(DIR_TO_HOST));
        const d=new Uint8Array(12+ct.byteLength);d.set(iv);d.set(ct,12);
        sendRaw(JSON.stringify({type:'e2e',d:bytesToB64(d)}));
    }).catch(e=>_log.err('seal',e));
}
async function openCtl(outer){
    const raw=b64ToBytes(outer.d||'');
    if(raw.length<13)throw new Error('short envelope');
    const plain=await rmteCrypto.decrypt(raw.slice(0,12),aesKey,raw.slice(12),ctlAAD(DIR_TO_VIEWER));
    const inner=JSON.parse(new TextDecoder().decode(plain));
    if(!inner||typeof inner.s!=='string'||!(inner.n>0)||!inner.m)throw new Error('malformed envelope');
    if(ctl.evicted&&ctl.evicted.has(inner.s))throw new Error('retired control stream');
    const last=ctl.seen.get(inner.s)||0;
    if(inner.n<=last)throw new Error('replayed control message');
    ctl.seen.delete(inner.s);
    ctl.seen.set(inner.s,inner.n);
    while(ctl.seen.size>MAX_CTL_SEEN_STREAMS){
        let victimKey;
        for(const k of ctl.seen.keys()){
            if(k!==ctl.epoch){ victimKey=k; break; }
        }
        if(victimKey===undefined) victimKey=ctl.seen.keys().next().value;
        if(victimKey===undefined)break;
        ctl.seen.delete(victimKey);
        if(ctl.evicted) ctl.evicted.add(victimKey);
    }
    if(ctl.epoch!==inner.s){
        ctl.epoch=inner.s;
        const q=ctl.queue;ctl.queue=[];q.forEach(sendJson);
    }
    return inner.m;
}
// ===== KEY DERIVATION =====
// master = PBKDF2-SHA256(password, salt = "rmte-kdf-v1:" + session id, 600000)
// enc/auth/preview = HKDF-SHA256(master, info). Must match crypto.go.
const KDF_ITERATIONS=600000;
const kdfCache=new Map();
function normalizeSessionId(id){return String(id||'').trim().toLowerCase();}
async function hkdfSha256(master,info){
    const prk=await rmteCrypto.hmacSha256(new Uint8Array(32),master);
    const infoBytes=new TextEncoder().encode(info);
    const t=new Uint8Array(infoBytes.length+1);t.set(infoBytes);t[infoBytes.length]=1;
    return rmteCrypto.hmacSha256(prk,t);
}
async function deriveSessionKeys(password,sessionId){
    sessionId=normalizeSessionId(sessionId);
    const cacheKey=sessionId+'|'+password;
    if(kdfCache.has(cacheKey))return kdfCache.get(cacheKey);
    const enc=new TextEncoder();
    const master=await rmteCrypto.pbkdf2Sha256(enc.encode(password),enc.encode('rmte-kdf-v1:'+sessionId),KDF_ITERATIONS);
    const keys={
        enc:await hkdfSha256(master,'rmte enc v1'),
        authToken:Array.from(await hkdfSha256(master,'rmte auth v1')).map(b=>b.toString(16).padStart(2,'0')).join(''),
        preview:await hkdfSha256(master,'rmte preview v1'),
    };
    kdfCache.set(cacheKey,keys);
    return keys;
}

async function onText(text){
    const msg=JSON.parse(text);
    if(msg.type==='e2e'){
        let inner;
        try{inner=await openCtl(msg);}catch(e){_log.warn('Dropped control envelope: '+e.message);return;}
        if(inner.action===CTL_HELLO||inner.action===CTL_RESYNC)return;
        return onJson(inner);
    }
    if(RELAY_PLAIN_TYPES.has(msg.type)||RELAY_PLAIN_ACTIONS.has(msg.action))return onJson(msg);
    _log.warn('Dropped unauthenticated control message',{action:msg.action});
}
// Binary frame AAD: "rmte-v6" | direction | tab id | transfer id (BE u32).
// Binds the cleartext frame header to the ciphertext so the relay cannot
// redirect, reflect or re-wrap frames. Must match frameAAD in crypto.go.
const DIR_TO_HOST=1, DIR_TO_VIEWER=2;
const AAD_PREFIX=new TextEncoder().encode('rmte-v6');
function frameAAD(dir,tabId,transferId){const a=new Uint8Array(AAD_PREFIX.length+6);a.set(AAD_PREFIX);a[AAD_PREFIX.length]=dir;a[AAD_PREFIX.length+1]=tabId;new DataView(a.buffer).setUint32(AAD_PREFIX.length+2,transferId>>>0,false);return a;}
async function sendBin(tabId,plain){const iv=rmteCrypto.randomBytes(12);const ct=await rmteCrypto.encrypt(iv,aesKey,plain,frameAAD(DIR_TO_HOST,tabId,0));const p=new Uint8Array(1+12+ct.byteLength);p[0]=tabId;p.set(iv,1);p.set(ct,13);sendRaw(p);}
// Data-channel frames add a 4-byte transfer id so concurrent file operations
// from different viewers can be told apart (the relay broadcasts binary frames).
let currentTransferId=0;
function newTransferId(){return (Math.floor(Math.random()*0xFFFFFFFF)>>>0)||1;}
async function sendDataChannel(plain){
    if(!ws || ws.readyState !== 1) throw new Error('WebSocket not connected');
    const id=currentTransferId>>>0;
    const iv=rmteCrypto.randomBytes(12);
    const ct=await rmteCrypto.encrypt(iv,aesKey,plain,frameAAD(DIR_TO_HOST,DATA_CH,id));
    const p=new Uint8Array(1+4+12+ct.byteLength);
    p[0]=DATA_CH;
    new DataView(p.buffer).setUint32(1,id,false);
    p.set(iv,5);p.set(ct,17);
    sendRaw(p);
}

// ===== MESSAGE HANDLERS =====
async function onJson(msg) {
    _log.in(msg.action||msg.type,msg);
    if(msg.type==='auth_success'){
        const wasReconnect = hasCompletedAuth;
        pendingReconnectBadge = wasReconnect;
        isConnected=true; hasCompletedAuth=true;
        hostConnected=(msg.host_connected!==undefined)?Boolean(msg.host_connected):true;
        terminalDisconnectError=null;
        clearReconnectTimer();
        document.getElementById('setup').style.display='none';
        document.getElementById('terminal-container').style.display='flex';
        if(window.innerWidth <= 768){
            closeAllDrawers();
        }
        document.getElementById('sb-session').innerText='Session: '+(document.getElementById('sessionId').value);
        document.getElementById('sb-user').innerText=myUsername;
        const serverVal=document.getElementById('server').value;
        const sidVal=document.getElementById('sessionId').value;
        const passVal=document.getElementById('password').value;
        // Persist only a name the user actually typed (not the random Web-XXXX fallback).
        const typedName=document.getElementById('username').value.trim();
        saveSessionCredentials(serverVal, sidVal, passVal, typedName, true);
        try {
            const curUrl = new URL(window.location.href);
            if (curUrl.searchParams.get('session') !== sidVal) {
                curUrl.searchParams.set('session', sidVal);
                history.replaceState(null, '', curUrl.toString());
            }
        } catch(e) {}
        const s=document.getElementById('sb-connection');
        if(s){
            if(hostConnected){
                s.innerText='● Connected';s.style.color='var(--color-green)';s.title='Connected (latency warning >= 250ms, high >= 400ms)';
            } else {
                s.innerText='● Host Offline';s.style.color='var(--color-orange)';s.title='Connected to relay; waiting for host to reconnect...';
            }
        }
        // Tag pre-existing chat messages so reconnect history merge inserts before new live messages.
        const chatBox=document.getElementById('chat-messages');
        if(chatBox){chatBox.querySelectorAll('.chat-msg').forEach(el=>{el.dataset.preReconnect='1';});}
        // Reset any file-op state left over from a previous connection.
        resetFileOpState();
        if(!wasReconnect){
            restoreLayoutState();
        } else if(fileManagerOpen){
            requestDir(currentFilePath);
        }
        updateWorkbenchCollapseState();
        sendJson({type:'control',action:CTL_HELLO});
        sendJson({type:'control',action:'unfocus',viewer_id:myViewerId,viewer_name:myUsername});
        sendJson({type:'control',action:'get_tabs'});
        sendJson({type:'control',action:'get_events'});
        sendJson({type:'control',action:'get_chat_history'});
        mcpHttpInfo = null;
        sendJson({type:'control',action:'get_mcp_http_info'});
        processUploadQueue();
        setTimeout(initDragAndDrop, 200);
        return;
    }
    if(msg.type==='error'){
        const errMsg=String(msg.message||'Authentication rejected');
        const lower=errMsg.toLowerCase();
        if(!hasCompletedAuth || lower.includes('invalid session') || lower.includes('invalid password') || lower.includes('session not found') || lower.includes('too many failed attempts') || lower.includes('disabled') || lower.includes('expired') || lower.includes('terminated') || lower.includes('banned')){
            terminalDisconnectError=errMsg;
            clearReconnectTimersOnly();
        }
        showError(errMsg);
        const btn=document.getElementById('connect-btn');
        if(btn){btn.innerText='Establish Connection';btn.disabled=false;}
        return;
    }
    if(msg.type!=='control')return;
    switch(msg.action){
        case'pong':{
            if(!hostConnected)break;
            const lat=Math.max(1,Date.now()-(msg.t||Date.now()));
            const s=document.getElementById('sb-connection');
            if(s){
                s.innerText=`● Connected (${lat}ms)`;
                s.style.color=lat<250?'var(--color-green)':(lat<400?'var(--color-orange)':'var(--color-red)');
                s.title=`Connected (latency: ${lat}ms; warning >= 250ms, high >= 400ms)`;
            }
            break;
        }
        case'host_status':{
            const s=document.getElementById('sb-connection');
            if(msg.status==='disconnected'){
                hostConnected=false;
                if(s){
                    s.innerText='● Host Offline';
                    s.style.color='var(--color-orange)';
                    s.title=msg.message||'Host disconnected. Waiting for host to reconnect...';
                }
                showToast(msg.message||'Host disconnected. Waiting for reconnect...');
            } else if(msg.status==='connected'){
                hostConnected=true;
                if(s){
                    s.innerText='● Connected';
                    s.style.color='var(--color-green)';
                    s.title=msg.message||'Host reconnected';
                }
                showToast(msg.message||'Host reconnected');
            }
            break;
        }
        case'session_closed':{
            hostConnected=false;
            manualDisconnect=true;
            isConnected=false;
            clearReconnectTimersOnly();
            stopPing();
            const s=document.getElementById('sb-connection');
            if(s){
                s.innerText='● Session Closed';
                s.style.color='var(--color-red)';
                s.title=msg.message||'Session closed by host';
            }
            showToast(msg.message||'Session closed by host');
            break;
        }
        case'tabs_list':{const t=msg.tabs||[];const titles=msg.titles||{};t.forEach(id=>addTermTabBtn(id,titles[id]||titles[String(id)]));if(t.length>0){const firstTab=t.includes(0)?0:t[0];if(!terminals[firstTab])initTerminal(firstTab);setTimeout(()=>switchToTab('term-'+firstTab),50);}break;}
        case'tab_created':{
            addTermTabBtn(msg.tab_id, msg.title);
            if(!terminals[msg.tab_id]) initTerminal(msg.tab_id);
            let isMine=false;
            if(msg.creator_id){
                isMine=(msg.creator_id===myViewerId);
                if(isMine && pendingNewTabRequests>0) pendingNewTabRequests--;
            } else if(pendingNewTabRequests>0 && msg.title!=='[AI]'){
                isMine=true;
                pendingNewTabRequests--;
            }
            if(isMine || !activeTerminalTab){
                activateTerminalTab('term-' + msg.tab_id);
            } else {
                showToast(`Opened ${msg.title || ('Tab ' + msg.tab_id)}`);
            }
            break;
        }
        case'tab_deleted':removeTermTab(msg.tab_id);break;
        case'sync_data':{const b=Uint8Array.from(atob(msg.data),c=>c.charCodeAt(0));await onBinary(b);}break;
        case'presence':updatePresence(msg.tabs, msg.bot_viewers, msg.viewers);break;
        case'chat_history':{
            const isReconnectReplay = pendingReconnectBadge;
            pendingReconnectBadge = false;
            const cm=document.getElementById('chat-messages');
            if(cm){
                const history = msg.history || [];
                const existing = Array.from(cm.querySelectorAll('.chat-msg'));
                if(history.length === 0 && existing.length === 0){
                    cm.innerHTML=`<div class="chat-empty-state"><div class="chat-empty-icon">${svgIcon('messageSquare', { size: 32 })}</div><div class="chat-empty-title">Session Chat</div><div class="chat-empty-sub">Messages are end-to-end encrypted and shared live with all Web and CLI collaborators.</div></div>`;
                } else if(history.length > 0) {
                    const empty = cm.querySelector('.chat-empty-state');
                    if(empty) empty.remove();
                    if(existing.length === 0){
                        history.forEach(m=>appendChat(m.sender,m.message,m.time,{quiet:!isReconnectReplay,id:m.id,viewerId:m.viewer_id}));
                    } else {
                        const existingIds = new Set();
                        const seenCounts = new Map();
                        existing.forEach(el => {
                            const mid = el.dataset && el.dataset.chatId;
                            if(mid){
                                existingIds.add(mid);
                                return;
                            }
                            let key = el.dataset && el.dataset.chatKey;
                            if(!key){
                                const s = el.querySelector('.chat-msg-sender')?.innerText || '';
                                const t = el.querySelector('.chat-msg-time')?.innerText || '';
                                const b = el.querySelector('.chat-msg-body')?.innerText || '';
                                key = `${t}|${s}|${b}`;
                            }
                            seenCounts.set(key, (seenCounts.get(key) || 0) + 1);
                        });
                        const liveAnchor = existing.find(el => !(el.dataset && el.dataset.preReconnect === '1')) || null;
                        history.forEach(m => {
                            if(m.id){
                                if(existingIds.has(m.id)) return;
                                existingIds.add(m.id);
                                appendChat(m.sender, m.message, m.time, {beforeEl:liveAnchor,quiet:!isReconnectReplay,id:m.id,viewerId:m.viewer_id});
                                return;
                            }
                            const key = `${m.time||''}|${m.sender||''}|${m.message||''}`;
                            const cnt = seenCounts.get(key) || 0;
                            if(cnt > 0){
                                seenCounts.set(key, cnt - 1);
                                return;
                            }
                            appendChat(m.sender, m.message, m.time, {beforeEl:liveAnchor,quiet:!isReconnectReplay,id:m.id,viewerId:m.viewer_id});
                        });
                    }
                }
            }
            break;
        }
        case'chat':appendChat(msg.sender,msg.message,msg.time,{id:msg.id,viewerId:msg.viewer_id});break;
        case'mcp_http_info':{
            mcpHttpInfo = msg;
            renderShareMcpHttp();
            break;
        }
        case'preview_open_result':{
            const w=previewOpenWaiters.get(msg.port);
            if(w){clearTimeout(w.timer);previewOpenWaiters.delete(msg.port);msg.ok?w.resolve():w.reject(new Error(msg.message||'refused by host'));}
        }break;
        case'event_log':appendActivityLog(msg.event);break;
        case'events_history':renderActivityHistory(msg.events);break;
        // File Manager
        case'dir_data':{
            const incomingNorm=normalizeDisplayPath(msg.path||'/');
            if(activeDirRequest){
                if(msg.request_id){
                    if(msg.request_id!==activeDirRequest.requestId){
                        _log.warn('Ignoring stale dir_data by request_id',{incoming:msg.request_id,expected:activeDirRequest.requestId});
                        break;
                    }
                } else if(!isRelativeDirInput(activeDirRequest.requestedPath)){
                    const expected=normalizeWindowsDriveCase(activeDirRequest.normPath);
                    const actual=normalizeWindowsDriveCase(incomingNorm);
                    if(actual!==expected){
                        _log.warn('Ignoring stale dir_data',{incoming:incomingNorm,expected:activeDirRequest.normPath});
                        break;
                    }
                }
                clearDirLoadingState();
            }
            renderFileList(msg.path,msg.files);
            break;
        }
        case'read_file_start':
            if(!isMatchingActiveTransfer(msg.transfer_id)||(fileOpKind!=='open'&&fileOpKind!=='download')){
                _log.warn('Ignoring stale read_file_start',{transferId:msg.transfer_id,currentTransferId,fileOpKind});
                break;
            }
            _log.info('Waiting Tab255',{path:msg.path});
            waitingForFileData=true;
            if(msg.path)pendingEditorPath=msg.path;
            pendingReadHash=msg.hash||null;
            armFileOpTimer(fileOpKind, msg.path || fileOpLabel, Math.max(FILE_OP_TIMEOUT_MS, 90000));
            break;
        case'ready_for_data':
            if(!isMatchingActiveTransfer(msg.transfer_id)||(fileOpKind!=='save'&&fileOpKind!=='upload')){
                _log.warn('Ignoring stale ready_for_data',{transferId:msg.transfer_id,currentTransferId,fileOpKind});
                break;
            }
            _log.info('Host ready, sending data');
            await sendPendingFile();
            break;
        case'file_saved':{
            if(!isMatchingActiveTransfer(msg.transfer_id)||(fileOpKind!=='save'&&fileOpKind!=='upload')){
                _log.warn('Ignoring stale file_saved',{transferId:msg.transfer_id,currentTransferId,fileOpKind});
                break;
            }
            if(uploadActive){
                activeUploadEntry=null;
                showToast(`Uploaded ${basename(msg.path||'')}`);
                requestDir(currentFilePath);
                finishUpload();
                break;
            }
            _log.info('Saved',msg);
            const snap=pendingSaveSnapshot;
            const p=normalizeDisplayPath((snap&&(!msg.path||normalizeDisplayPath(snap.path)===normalizeDisplayPath(msg.path)))?snap.path:(msg.path||pendingEditorPath));
            const savedBytes=typeof msg.size==='number'?msg.size:(snap?snap.bytes:null);
            const id='file:'+p;
            if(editorTabs[id]){
                const savedTab=editorTabs[id];
                if(snap&&normalizeDisplayPath(snap.path)===p){
                    if(savedTab.cm||savedTab.textarea) savedTab.original=snap.text;
                    const encoded=new TextEncoder().encode(snap.text);
                    savedTab.rawBytes=encoded;
                    savedTab.sizeBytes=typeof savedBytes==='number'?savedBytes:encoded.byteLength;
                } else if(typeof savedBytes==='number'){
                    savedTab.sizeBytes=savedBytes;
                }
                savedTab.deletedOnHost=false;
                if(msg.hash) savedTab.baseHash=msg.hash;
                checkDirty(id);
                if(savedTab.view==='binary') renderBinaryPaneForTab(savedTab);
                else if(savedTab.view==='preview') renderPreviewPaneForTab(savedTab);
                renderTabBar(savedTab);
            }
            setEditorStatus(p,'Saved ✓');
            updateExplorerItemSize(p,savedBytes);
            requestDir(currentFilePath);
            fileOpDone();
            break;
        }
        case'file_created':case'dir_created':
            requestDir(currentFilePath);
            if(fileOpKind==='fs') fileOpDone();
            break;
        case'file_renamed':
            if(msg.old_path&&msg.new_path)retargetEditorTabPath(msg.old_path,msg.new_path);
            requestDir(currentFilePath);
            if(fileOpKind==='fs') fileOpDone();
            break;
        case'file_deleted':
            if(msg.path)closeDeletedEditorTabs(msg.path);
            requestDir(currentFilePath);
            if(fileOpKind==='fs') fileOpDone();
            break;
        case'fm_error':{
            _log.err('FM: '+msg.message);
            if(msg.request_id){
                if(activeDirRequest && msg.request_id===activeDirRequest.requestId){
                    clearDirLoadingState(msg.message, true);
                    showToast(msg.message);
                } else {
                    _log.warn('Ignoring stale dir fm_error',{requestId:msg.request_id});
                }
                break;
            }
            if(msg.transfer_id){
                if(fileOpBusy && isMatchingActiveTransfer(msg.transfer_id)){
                    if((msg.code==='CONFLICT' || msg.code==='ENOENT_CONFLICT') && pendingSaveSnapshot && fileOpKind==='save'){
                        const conflictSnap=pendingSaveSnapshot;
                        const isDeleted=msg.code==='ENOENT_CONFLICT';
                        releaseFileOp();
                        setEditorStatus(conflictSnap.path, isDeleted ? 'Deleted on host' : 'Modified on host');
                        if(editorTabs[conflictSnap.id] && isDeleted) editorTabs[conflictSnap.id].deletedOnHost = true;
                        setTimeout(async () => {
                            const promptMsg = isDeleted
                                ? `${basename(conflictSnap.path)} was deleted on the host after you opened it. Recreate the file with your edits?`
                                : `${basename(conflictSnap.path)} was modified externally on the host since you opened it. Overwrite disk changes with your edits?`;
                            const ok = await uiConfirm(promptMsg, {
                                title: isDeleted ? 'File Deleted on Host' : 'Save Conflict',
                                okText: isDeleted ? 'Recreate File' : 'Overwrite Anyway',
                                danger: true
                            });
                            if(ok && editorTabs[conflictSnap.id]){
                                saveEditor(conflictSnap.id, conflictSnap.path, { force: true });
                            }
                        }, 0);
                    } else {
                        failFileOp(msg.message);
                    }
                } else {
                    _log.warn('Ignoring stale transfer fm_error',{transferId:msg.transfer_id,currentTransferId});
                }
                break;
            }
            if(activeDirRequest && fileOpKind !== 'fs'){
                clearDirLoadingState(msg.message, true);
            }
            if(fileOpBusy && fileOpKind==='fs'){
                failFileOp(msg.message);
            } else {
                showToast(msg.message);
            }
            break;
        }
        default:_log.warn('Unhandled: '+msg.action);
    }
}
async function onBinary(raw) {
    const tabId=raw[0];
    let expectedTransferId=0;
    try {
        if(tabId===DATA_CH){
            if(raw.byteLength<17){
                _log.warn('Truncated data-channel frame');
                if(fileOpBusy && (waitingForFileData||fileOpKind==='open'||fileOpKind==='download'))failFileOp('empty data frame');
                return;
            }
            const transferId=new DataView(raw.buffer,raw.byteOffset,raw.byteLength).getUint32(1,false);
            if(currentTransferId===0 || transferId!==currentTransferId){
                _log.warn('Ignoring data-channel frame for another transfer',{transferId,currentTransferId});
                return;
            }
            expectedTransferId=transferId;
            const iv=raw.slice(5,17),ct=raw.slice(17);
            if(ct.length===0){_log.warn('Empty data-channel payload');failFileOp('empty payload');return;}
            const opSnapshot={
                transferId,
                targetPath:pendingEditorPath,
                isDl:pendingDownload,
                dlName:pendingDownloadName||basename(pendingEditorPath)||'download',
                requestedView:pendingOpenView,
                sizePreConfirmed:pendingSizeConfirmed,
                baseHash:pendingReadHash
            };
            const dec=await rmteCrypto.decrypt(iv,aesKey,ct,frameAAD(DIR_TO_VIEWER,DATA_CH,transferId));
            if(currentTransferId!==opSnapshot.transferId || !waitingForFileData){
                _log.warn('Discarding stale decrypted data-channel frame',{transferId:opSnapshot.transferId,currentTransferId,waitingForFileData});
                return;
            }
            waitingForFileData=false;
            const bytes=dec instanceof Uint8Array?dec:new Uint8Array(dec);
            const targetPath=opSnapshot.targetPath;
            const isDl=opSnapshot.isDl;
            const dlName=opSnapshot.dlName;
            const requestedView=opSnapshot.requestedView;
            const sizePreConfirmed=opSnapshot.sizePreConfirmed;
            const baseHash=opSnapshot.baseHash;
            fileOpDone();
            if(isDl){
                const savedName=triggerBytesDownload(bytes,dlName);
                showToast(`Downloaded ${savedName}`);
                return;
            }
            const mediaKind=getMediaKind(targetPath);
            const isSvg=getFileExt(targetPath)==='svg';
            const prefixVerdict=(isBinaryFile(targetPath)||(mediaKind==='image'&&!isSvg))
                ? {isBinary:true}
                : detectBinaryPrefix(bytes);
            const prelimView=requestedView||getDefaultView(targetPath,prefixVerdict.isBinary);
            if(!sizePreConfirmed && !(await confirmLargeFileOpen(bytes.byteLength, prelimView, targetPath))){
                _log.info('Cancelled opening large file',{path:targetPath,bytes:bytes.byteLength,view:prelimView});
                return;
            }
            let text='';
            let verdictIsBinary=prefixVerdict.isBinary;
            if(!verdictIsBinary){
                const verdict=detectBinaryPayload(bytes);
                verdictIsBinary=verdict.isBinary;
                if(!verdict.isBinary) text=verdict.text;
            }
            const targetView=requestedView||getDefaultView(targetPath,verdictIsBinary);
            if((targetView==='text'||targetView==='code')&&verdictIsBinary){
                text=new TextDecoder().decode(bytes);
            } else if(targetView==='preview'&&(mediaKind==='markdown'||mediaKind==='html'||isSvg)&&!text){
                text=new TextDecoder().decode(bytes);
            }
            const isForcedBinaryText = (targetView==='text' || targetView==='code') && verdictIsBinary;
            _log.info('File received',{path:targetPath,bytes:bytes.byteLength,view:targetView});
            openEditorTab(targetPath,text,{
                rawBytes:bytes,
                view:targetView,
                forceBinary:verdictIsBinary,
                forceText:(targetView==='text'||targetView==='code'),
                readOnlyBinary:isForcedBinaryText,
                refreshFromHost:true,
                baseHash
            });
            return;
        }
        const iv=raw.slice(1,13),ct=raw.slice(13);
        if(ct.length===0){_log.warn('Empty ct',{tabId});return;}
        const dec=await rmteCrypto.decrypt(iv,aesKey,ct,frameAAD(DIR_TO_VIEWER,tabId,0));
        if(!terminals[tabId])initTerminal(tabId);
        terminals[tabId].term.write(new Uint8Array(dec));
    }catch(e){
        _log.err('Decrypt fail',{tabId,e:e.message});
        if(tabId===DATA_CH && expectedTransferId && currentTransferId===expectedTransferId){
            failFileOp('decryption failed');
        }
    }
}

// ===== TAB SYSTEM (WORKBENCH ARCHITECTURE) =====
// Separates Editor Tabs (upper pane) from Terminal Tabs (dock panel)
function activeTabId(){ return activeEditorTab || activeTerminalTab; }

function updateTabBarOverflow(el){
    if(!el) return;
    const hasOverflow = (el.scrollWidth || 0) > (el.clientWidth || 0) + 2;
    const notAtEnd = (el.scrollLeft || 0) + (el.clientWidth || 0) < (el.scrollWidth || 0) - 2;
    el.classList.toggle('has-right-overflow', hasOverflow && notAtEnd);
}

function updateWorkbenchCollapseState(){
    const mainArea = document.getElementById('main-area');
    const wbTop = document.getElementById('workbench-top');
    const hasFiles = Object.keys(editorTabs).length > 0;
    const hideTop = !hasFiles && !webPreviewOpen && !terminalPanelHidden && !terminalPanelCollapsed;
    if(mainArea) mainArea.classList.toggle('workbench-no-top', hideTop);
    if(wbTop) wbTop.classList.toggle('editor-collapsed', !hasFiles && webPreviewOpen);
}

function updateEditorEmptyState(){
    const emptyState = document.getElementById('editor-empty-state');
    const hasFiles = Object.keys(editorTabs).length > 0;
    if(emptyState) emptyState.style.display = hasFiles ? 'none' : 'flex';
    updateWorkbenchCollapseState();
    const etEl = document.getElementById('editor-tabs');
    if(etEl){
        etEl.onscroll = () => updateTabBarOverflow(etEl);
        updateTabBarOverflow(etEl);
    }
    setTimeout(refitActive, 50);
}

function switchToTab(id){
    if(id.startsWith('file:')){
        activateEditorTab(id);
    } else if(id.startsWith('term-')){
        activateTerminalTab(id);
    }
}

function activateEditorTab(id){
    activeEditorTab = id;
    document.querySelectorAll('#editor-tabs .tab-btn-container').forEach(b => b.classList.remove('active'));
    const el = document.getElementById('tab-' + CSS.escape(id));
    if(el) el.classList.add('active');

    // Show selected editor container in editor-container-wrap
    document.querySelectorAll('#editor-container-wrap > div').forEach(d => d.style.display = 'none');
    const cont = document.getElementById('content-' + CSS.escape(id));
    if(cont) cont.style.display = cont.dataset.type === 'editor' ? 'flex' : 'block';

    updateEditorEmptyState();

    if(window.innerWidth <= 768){
        setMobileWorkbenchPane('editor');
    }

    if(isMediaViewTab(editorTabs[id])){
        setActiveContext('media');
    } else {
        setActiveContext('editor');
    }

    if(editorTabs[id] && editorTabs[id].cm){
        setTimeout(() => {
            try { editorTabs[id].cm.refresh(); } catch(e){}
        }, 20);
    }
}

function activateTerminalTab(id){
    activeTerminalTab = id;
    document.querySelectorAll('#terminal-tabs .tab-btn-container').forEach(b => b.classList.remove('active'));
    const el = document.getElementById('tab-' + CSS.escape(id));
    if(el) el.classList.add('active');

    // Show selected terminal container in terminal-wrapper
    document.querySelectorAll('#terminal-wrapper > div').forEach(d => d.style.display = 'none');
    const cont = document.getElementById('content-' + CSS.escape(id));
    if(cont) cont.style.display = 'block';

    if(window.innerWidth <= 768){
        setMobileWorkbenchPane('terminal');
    }

    setActiveContext('terminal');

    const tid = parseInt(id.slice(5));
    if(terminals[tid]){
        setTimeout(() => {
            refitTerminal(tid);
            try { terminals[tid].term.focus(); } catch(e){}
        }, 20);
        updateTerminalGeometryStatus(terminals[tid].term.cols, terminals[tid].term.rows);
    }
    sendJson({type: 'control', action: 'set_focus', viewer_id: myViewerId, viewer_name: myUsername, tab_id: tid});
    sendJson({type: 'control', action: 'req_sync', tab_id: tid});
}

function focusEditorPane(){
    if(window.innerWidth <= 768){
        setMobileWorkbenchPane('editor');
    }
    if(activeEditorTab && editorTabs[activeEditorTab]){
        const et = editorTabs[activeEditorTab];
        if(isMediaViewTab(et)) setActiveContext('media');
        else setActiveContext('editor');
        if(et.cm){
            try { et.cm.focus(); } catch(e){}
        } else if(et.textarea){
            try { et.textarea.focus(); } catch(e){}
        }
    }
}

function focusTerminalPane(){
    if(terminalPanelHidden){
        hideTerminalPanel(false);
    }
    if(terminalPanelCollapsed){
        toggleTerminalPanel(false);
    }
    if(window.innerWidth <= 768){
        setMobileWorkbenchPane('terminal');
    }
    setActiveContext('terminal');
    if(activeTerminalTab){
        const tid = parseInt(activeTerminalTab.slice(5));
        if(terminals[tid] && terminals[tid].term){
            try { terminals[tid].term.focus(); } catch(e){}
            updateTerminalGeometryStatus(terminals[tid].term.cols, terminals[tid].term.rows);
        }
    }
}

function refitActive(){
    if(activeTerminalTab && activeTerminalTab.startsWith('term-')){
        const tid = parseInt(activeTerminalTab.slice(5));
        refitTerminal(tid);
    }
    if(activeEditorTab && editorTabs[activeEditorTab] && editorTabs[activeEditorTab].cm){
        try { editorTabs[activeEditorTab].cm.refresh(); } catch(e){}
    }
}

function refitTerminal(tid){
    const t = terminals[tid];
    if(!t) return;
    const panel = document.getElementById('terminal-panel');
    if(!panel || panel.classList.contains('is-collapsed') || panel.classList.contains('is-hidden')) return;
    const wrap = document.getElementById('terminal-wrapper');
    if(!wrap || wrap.clientWidth <= 0 || wrap.clientHeight <= 0) return;
    try {
        const prevCols = t.term.cols;
        const prevRows = t.term.rows;
        t.fitAddon.fit();
        if(t.term.cols !== prevCols || t.term.rows !== prevRows){
            sendJson({type: 'control', action: 'resize', tab_id: tid, cols: t.term.cols, rows: t.term.rows});
        }
        if(activeTerminalTab === 'term-' + tid){
            updateTerminalGeometryStatus(t.term.cols, t.term.rows);
        }
    } catch(e){}
}

// Terminal tabs
function initTerminal(tabId){
    if(terminals[tabId]) return;
    const id = 'term-' + tabId;
    const cont = document.createElement('div');
    cont.id = 'content-' + CSS.escape(id);
    cont.dataset.type = 'terminal';
    cont.style.cssText = 'height:100%;width:100%;display:' + (activeTerminalTab === id ? 'block' : 'none');
    document.getElementById('terminal-wrapper').appendChild(cont);
    const t = new Terminal({
        cursorBlink: true,
        convertEol: true,
        theme: {background: '#0d1117', foreground: '#e6edf3', cursor: '#58a6ff'},
        fontFamily: "'Consolas','Courier New',monospace",
        fontSize: 14
    });
    t.attachCustomKeyEventHandler(e => {
        if(e.type === 'keydown') {
            // Prevent Alt+ArrowUp/Down from sending escape sequences to shell PTY
            if(e.altKey && (e.key === 'ArrowUp' || e.key === 'ArrowDown')) {
                return false;
            }
            if(e.ctrlKey || e.metaKey) {
                const k = e.key.toLowerCase();
                if(k === 'c') {
                    if(t.hasSelection()){
                        const sel = t.getSelection();
                        if(navigator.clipboard && navigator.clipboard.writeText){
                            navigator.clipboard.writeText(sel).catch(()=>{});
                        }
                        return false;
                    } else {
                        sendBin(tabId, new Uint8Array([3]));
                        return false;
                    }
                }
                // Intercept Workbench & IDE shortcuts so xterm skips sending control bytes
                // to PTY (e.g. Ctrl+S sends 0x13 XOFF freezing shell, Ctrl+B sends 0x02).
                // Only intercept Ctrl+F if File Explorer is open (preserves readline forward-char in shell otherwise).
                if(k === '`' || e.key === '~' || k === 'b' || k === 's' || (k === 'f' && fileManagerOpen)) {
                    return false;
                }
            }
        }
        return true;
    });
    const fa = new FitAddon.FitAddon();
    t.loadAddon(fa);
    terminals[tabId] = {term: t, fitAddon: fa};
    t.open(cont);
    const panel = document.getElementById('terminal-panel');
    const wrap = document.getElementById('terminal-wrapper');
    const canFit = panel && !panel.classList.contains('is-collapsed') && !panel.classList.contains('is-hidden') && wrap && wrap.clientWidth > 0 && wrap.clientHeight > 0;
    if(canFit){
        try { fa.fit(); } catch(e){}
    }
    t.onData(d => handleTerminalData(tabId, d));
    try {
        t.onFocus(() => {
            setActiveContext('terminal');
        });
        t.onBlur(() => {
            setStickyModifier('ctrl', 0);
            setStickyModifier('alt', 0);
        });
    } catch(e){}
    if(t.parser && t.parser.registerCsiHandler){
        try {
            t.parser.registerCsiHandler({ prefix: '?', final: 'h' }, params => {
                if(params && params[0] === 1) terminals[tabId].appCursorKeys = true;
                return false;
            });
            t.parser.registerCsiHandler({ prefix: '?', final: 'l' }, params => {
                if(params && params[0] === 1) terminals[tabId].appCursorKeys = false;
                return false;
            });
        } catch(e){}
    }
    addTermTabBtn(tabId);
    if(!activeTerminalTab || !document.querySelector('#terminal-tabs .tab-btn-container.active')){
        activateTerminalTab(id);
    }
}

// ── Mobile Virtual Key Accessory Bar & Sticky Modifiers ──
function getActiveTerminalTabId(){
    if(!activeTerminalTab || !activeTerminalTab.startsWith('term-')) return 0;
    return parseInt(activeTerminalTab.slice(5), 10) || 0;
}

function setStickyModifier(mod, val){
    if(mod === 'ctrl'){
        stickyCtrl = val;
        const btn = document.getElementById('mkey-ctrl');
        if(btn){
            btn.classList.toggle('active', stickyCtrl === 1);
            btn.classList.toggle('locked', stickyCtrl === 2);
        }
    } else if(mod === 'alt'){
        stickyAlt = val;
        const btn = document.getElementById('mkey-alt');
        if(btn){
            btn.classList.toggle('active', stickyAlt === 1);
            btn.classList.toggle('locked', stickyAlt === 2);
        }
    }
}

function toggleVirtualModifier(mod){
    if(mod === 'ctrl'){
        setStickyModifier('ctrl', (stickyCtrl + 1) % 3);
    } else if(mod === 'alt'){
        setStickyModifier('alt', (stickyAlt + 1) % 3);
    }
}

function isAppCursorMode(tabId){
    const t = terminals[tabId]?.term;
    if(!t) return false;
    if(t.modes && typeof t.modes.applicationCursorKeysMode === 'boolean'){
        return t.modes.applicationCursorKeysMode;
    }
    if(t._core && t._core.coreService && t._core.coreService.decPrivateModes){
        return Boolean(t._core.coreService.decPrivateModes.applicationCursorKeys);
    }
    return Boolean(terminals[tabId]?.appCursorKeys);
}

function sendVirtualKey(key){
    const tid = getActiveTerminalTabId();
    const tabEl = document.getElementById('tab-term-' + tid);
    if(tabEl && tabEl.classList.contains('is-ai-tab')) return;
    let bytes = null;
    switch(key){
        case 'esc':
            bytes = new Uint8Array([0x1b]);
            if(stickyCtrl === 1) setStickyModifier('ctrl', 0);
            if(stickyAlt === 1) setStickyModifier('alt', 0);
            break;
        case 'tab':
            bytes = new Uint8Array([0x09]);
            break;
        case 'sigint':
            bytes = new Uint8Array([0x03]);
            break;
        case 'up':
            bytes = new TextEncoder().encode(isAppCursorMode(tid) ? '\x1bOA' : '\x1b[A');
            break;
        case 'down':
            bytes = new TextEncoder().encode(isAppCursorMode(tid) ? '\x1bOB' : '\x1b[B');
            break;
        case 'left':
            bytes = new TextEncoder().encode(isAppCursorMode(tid) ? '\x1bOD' : '\x1b[D');
            break;
        case 'right':
            bytes = new TextEncoder().encode(isAppCursorMode(tid) ? '\x1bOC' : '\x1b[C');
            break;
    }
    if(bytes){
        sendBin(tid, bytes);
    }
    if(terminals[tid] && terminals[tid].term){
        try { terminals[tid].term.focus(); } catch(e){}
    }
}

function toggleVirtualKeyRow(){
    const row = document.getElementById('mobile-terminal-keys');
    if(!row) return;
    row.classList.toggle('is-hidden');
    const isHidden = row.classList.contains('is-hidden');
    const toggleBtn = document.getElementById('mkey-toggle');
    if(toggleBtn){
        toggleBtn.classList.toggle('active', !isHidden);
    }
    setTimeout(refitActive, 50);
}

function handleTerminalData(tabId, data){
    const tabEl = document.getElementById('tab-term-' + tabId);
    if(tabEl && tabEl.classList.contains('is-ai-tab')) return;
    if(stickyCtrl > 0){
        if(data.length === 1){
            const code = data.charCodeAt(0);
            if((code >= 65 && code <= 90) || (code >= 97 && code <= 122) || code === 64 || (code >= 91 && code <= 95)){
                data = String.fromCharCode(code & 0x1f);
            }
        }
        if(stickyCtrl === 1) setStickyModifier('ctrl', 0);
    }
    if(stickyAlt > 0){
        if(data.length === 1 || data.startsWith('\x1b')){
            data = '\x1b' + data;
        }
        if(stickyAlt === 1) setStickyModifier('alt', 0);
    }
    sendBin(tabId, new TextEncoder().encode(data));
}

let draggedTabEl = null;
function enableTabDrag(el){
    el.draggable = true;
    el.addEventListener('dragstart', e => {
        draggedTabEl = el;
        el.classList.add('tab-dragging');
        e.dataTransfer.effectAllowed = 'move';
        e.dataTransfer.setData('text/plain', el.id);
    });
    el.addEventListener('dragend', () => {
        el.classList.remove('tab-dragging');
        draggedTabEl = null;
    });
    el.addEventListener('dragover', e => {
        e.preventDefault();
        e.dataTransfer.dropEffect = 'move';
        if(!draggedTabEl || draggedTabEl === el) return;
        const parent = el.parentNode;
        // Strictly scope drag reordering within the same parent tab container!
        if(!parent || draggedTabEl.parentNode !== parent) return;
        const rect = el.getBoundingClientRect();
        const mid = rect.left + rect.width / 2;
        if(e.clientX < mid){
            parent.insertBefore(draggedTabEl, el);
        } else {
            parent.insertBefore(draggedTabEl, el.nextSibling);
        }
    });
}

function addTermTabBtn(tabId, customTitle){
    const id = 'term-' + tabId;
    const existing = document.getElementById('tab-' + CSS.escape(id));
    if(existing){
        if(customTitle){
            const tText = existing.querySelector('.tab-title-text');
            if(tText) tText.innerText = customTitle;
            if(customTitle === '[AI]'){
                existing.classList.add('is-ai-tab');
            }
        }
        return;
    }
    const c = document.createElement('div');
    c.id = 'tab-' + CSS.escape(id);
    c.className = 'tab-btn-container' + (activeTerminalTab === id ? ' active' : '');
    if(customTitle === '[AI]') c.classList.add('is-ai-tab');
    c.onclick = () => activateTerminalTab(id);
    enableTabDrag(c);
    const icon = document.createElement('span'); icon.className = 'tab-icon'; icon.innerHTML = customTitle === '[AI]' ? '🤖' : svgIcon('terminal', { size: 14 });
    const content = document.createElement('div'); content.className = 'tab-btn-content';
    const displayTitle = customTitle || ('Tab ' + tabId);
    const title = document.createElement('span'); title.className = 'tab-title-text'; title.innerText = displayTitle;
    const sub = document.createElement('span'); sub.id = 'tab-subtext-' + tabId; sub.className = 'tab-subtext';
    content.appendChild(title); content.appendChild(sub);
    const close = document.createElement('button'); close.className = 'tab-close-btn'; close.innerText = '×';
    close.onclick = async e => {
        e.stopPropagation();
        if(await uiConfirm('Delete ' + displayTitle + '?', {okText: 'Delete', danger: true})){
            sendJson({type: 'control', action: 'delete_tab', tab_id: tabId});
        }
    };
    c.appendChild(icon); c.appendChild(content); c.appendChild(close);
    const parentTabs = document.getElementById('terminal-tabs');
    if(parentTabs){
        parentTabs.appendChild(c);
        parentTabs.onscroll = () => updateTabBarOverflow(parentTabs);
        parentTabs.scrollLeft = parentTabs.scrollWidth;
        updateTabBarOverflow(parentTabs);
    }
}

function removeTermTab(tabId){
    const id = 'term-' + tabId;
    const el = document.getElementById('tab-' + CSS.escape(id)); if(el) el.remove();
    const cont = document.getElementById('content-' + CSS.escape(id)); if(cont) cont.remove();
    if(terminals[tabId]){
        try { terminals[tabId].term.dispose(); } catch(e){}
        delete terminals[tabId];
    }
    if(activeTerminalTab === id){
        const k = Object.keys(terminals);
        if(k.length) activateTerminalTab('term-' + k[0]);
        else {
            activeTerminalTab = null;
            if(activeEditorTab && editorTabs[activeEditorTab]){
                setActiveContext(isMediaViewTab(editorTabs[activeEditorTab]) ? 'media' : 'editor');
            } else if(webPreviewOpen){
                setActiveContext('preview');
            } else {
                setActiveContext(null);
            }
        }
    }
}
function requestNewTab(){
    if(ws && ws.readyState === 1) pendingNewTabRequests++;
    sendJson({type: 'control', action: 'request_new_tab', creator_id: myViewerId});
    if(terminalPanelHidden){
        hideTerminalPanel(false);
    }
    if(terminalPanelCollapsed){
        toggleTerminalPanel(false);
    }
    if(window.innerWidth <= 768){
        setMobileWorkbenchPane('terminal');
    }
}

// Editor tabs
function getEditorValue(et){
    if(!et) return '';
    if(et.cm) return et.cm.getValue();
    if(et.textarea) return et.textarea.value;
    return '';
}

function isEditorDirty(et){
    if(!et || (!et.cm && !et.textarea)) return false;
    return getEditorValue(et) !== et.original;
}

function checkDirty(id){
    const et = editorTabs[id]; if(!et || (!et.cm && !et.textarea)) return;
    const isDirty = isEditorDirty(et);
    const tabEl = document.getElementById('tab-' + CSS.escape(id));
    if(tabEl) tabEl.classList.toggle('dirty', isDirty);
    const contEl = document.getElementById('content-' + CSS.escape(id));
    if(contEl) contEl.classList.toggle('is-dirty', isDirty);
}

function ensureBlobUrlForTab(tabState, overrideBytes, overrideMime){
    if(tabState.blobUrl){
        try { URL.revokeObjectURL(tabState.blobUrl); } catch(e){}
        tabState.blobUrl = null;
    }
    const bytes = overrideBytes || tabState.rawBytes;
    if(!bytes) return null;
    const blob = new Blob([bytes], { type: overrideMime || getMediaMime(tabState.path) });
    tabState.blobUrl = URL.createObjectURL(blob);
    return tabState.blobUrl;
}

function getTabBadgeLabel(tabState){
    if(!tabState) return 'Text';
    if(tabState.view === 'binary') return 'Binary';
    if(tabState.view === 'preview'){
        const mk = tabState.mediaKind;
        if(mk === 'pdf') return 'PDF';
        if(mk === 'audio') return 'Audio';
        if(mk === 'video') return 'Video';
        if(mk === 'markdown') return 'Markdown';
        if(mk === 'html') return 'HTML';
        if(mk === 'image') return getFileExt(tabState.path).toUpperCase() || 'Image';
    }
    return getLang(tabState.path);
}

function getTabLiveTextForRender(tabState){
    if(tabState.cm || tabState.textarea) return getEditorValue(tabState);
    if(typeof tabState.original === 'string' && tabState.original.length > 0) return tabState.original;
    if(tabState.rawBytes) return new TextDecoder().decode(tabState.rawBytes);
    return '';
}

function shouldTabBeReadOnlyText(tabState, explicitReadOnly){
    if(!tabState) return Boolean(explicitReadOnly);
    if(tabState.unlockedBinaryEditing) return false;
    if(explicitReadOnly === true) return true;
    return Boolean(tabState.isBinaryData || (isImageFile(tabState.path) && getFileExt(tabState.path) !== 'svg'));
}

function syncEditorReadOnlyBanner(tabState, pane){
    if(!pane || !tabState) return;
    let banner = pane.querySelector('.editor-readonly-banner');
    if(!tabState.readOnly && !tabState.unlockedBinaryEditing){
        if(banner) banner.remove();
        return;
    }
    if(!banner){
        banner = document.createElement('div');
        banner.className = 'editor-readonly-banner';
        pane.insertBefore(banner, pane.firstChild);
    }
    banner.innerHTML = '';
    if(tabState.readOnly){
        const msg = document.createElement('span');
        msg.textContent = 'Opened binary / non-UTF-8 file as text (read-only). Saving may corrupt binary data.';
        const unlockBtn = document.createElement('button');
        unlockBtn.className = 'editor-btn-secondary';
        unlockBtn.textContent = 'Enable Editing';
        unlockBtn.onclick = () => {
            tabState.unlockedBinaryEditing = true;
            tabState.readOnly = false;
            tabState.confirmBinarySave = true;
            if(tabState.cm) tabState.cm.setOption('readOnly', false);
            if(tabState.textarea) tabState.textarea.readOnly = false;
            syncEditorReadOnlyBanner(tabState, pane);
            renderTabBar(tabState);
        };
        banner.appendChild(msg);
        banner.appendChild(unlockBtn);
    } else {
        const msg = document.createElement('span');
        msg.textContent = 'Editing enabled for binary/non-UTF-8 file. Save will ask for confirmation.';
        banner.appendChild(msg);
    }
}

function applyEditorReadOnlyState(tabState, readOnlyBinary){
    if(!tabState) return;
    const ro = Boolean(readOnlyBinary) && !tabState.unlockedBinaryEditing;
    tabState.readOnly = ro;
    tabState.confirmBinarySave = Boolean(ro || tabState.unlockedBinaryEditing);
    if(tabState.cm) tabState.cm.setOption('readOnly', tabState.readOnly);
    if(tabState.textarea) tabState.textarea.readOnly = tabState.readOnly;
    if(tabState.editorPaneEl) syncEditorReadOnlyBanner(tabState, tabState.editorPaneEl);
}

function ensureEditorPaneForTab(tabState, initialText, readOnlyBinary){
    if(tabState.editorPaneEl && (tabState.cm || tabState.textarea)){
        applyEditorReadOnlyState(tabState, readOnlyBinary);
        return;
    }
    const cont = tabState.contEl;
    if(!cont) return;
    if(!tabState.editorPaneEl){
        tabState.editorPaneEl = document.createElement('div');
        tabState.editorPaneEl.className = 'tab-view-pane tab-editor-pane';
        cont.appendChild(tabState.editorPaneEl);
    }
    const pane = tabState.editorPaneEl;
    pane.innerHTML = '';

    const text = typeof initialText === 'string' ? initialText : getTabLiveTextForRender(tabState);
    tabState.original = text;
    tabState.readOnly = Boolean(readOnlyBinary) && !tabState.unlockedBinaryEditing;
    tabState.confirmBinarySave = Boolean(tabState.readOnly || tabState.unlockedBinaryEditing);
    syncEditorReadOnlyBanner(tabState, pane);

    let cmInstance = null, taInstance = null;
    if(typeof CodeMirror !== 'undefined'){
        try {
            cmInstance = CodeMirror(pane, {
                value: text,
                mode: getCodeMirrorMode(tabState.path),
                theme: document.documentElement.getAttribute('data-theme') === 'light' ? 'default' : 'material-darker',
                lineNumbers: true,
                indentUnit: 4,
                tabSize: 4,
                indentWithTabs: true,
                lineWrapping: window.innerWidth <= 768,
                readOnly: tabState.readOnly
            });
            cmInstance.on('change', () => checkDirty(tabState.id));
            const cursorListener = () => {
                if (activeEditorTab === tabState.id) updateCursorStatus();
            };
            cmInstance.on('cursorActivity', cursorListener);
            cmInstance.on('focus', () => {
                setActiveContext('editor');
            });
            tabState.cm = cmInstance;
            tabState.cursorListener = cursorListener;
        } catch(cmErr){
            console.warn('CodeMirror failed to initialize, falling back to textarea:', cmErr);
            cmInstance = null;
        }
    }
    if(!cmInstance){
        taInstance = document.createElement('textarea');
        taInstance.className = 'editor-textarea';
        taInstance.spellcheck = false;
        taInstance.value = text;
        taInstance.readOnly = tabState.readOnly;
        taInstance.addEventListener('keydown', e => {
            if(e.key === 'Tab' && !taInstance.readOnly){
                e.preventDefault();
                const s = taInstance.selectionStart;
                taInstance.value = taInstance.value.substring(0, s) + '\t' + taInstance.value.substring(taInstance.selectionEnd);
                taInstance.selectionStart = taInstance.selectionEnd = s + 1;
            }
        });
        taInstance.addEventListener('input', () => checkDirty(tabState.id));
        taInstance.addEventListener('click', () => {
            if (activeEditorTab === tabState.id) updateCursorStatus();
        });
        taInstance.addEventListener('keyup', () => {
            if (activeEditorTab === tabState.id) updateCursorStatus();
        });
        taInstance.addEventListener('focus', () => {
            setActiveContext('editor');
        });
        pane.appendChild(taInstance);
        tabState.textarea = taInstance;
    }
    // Sync baseline after editor mount so CRLF normalization in CodeMirror/textarea never triggers false dirty state.
    tabState.original = cmInstance ? cmInstance.getValue() : (taInstance ? taInstance.value : text);
    checkDirty(tabState.id);
}

function applyImageZoom(tabState, imgEl){
    if(!imgEl) return;
    if(tabState.zoomMode === 'fit'){
        imgEl.style.width = '';
        imgEl.style.maxWidth = '100%';
        imgEl.style.maxHeight = '100%';
        imgEl.classList.remove('is-zoomed');
    } else {
        const natW = tabState.naturalWidth || imgEl.naturalWidth || 0;
        const pct = tabState.zoomScale || 1;
        imgEl.style.maxWidth = 'none';
        imgEl.style.maxHeight = 'none';
        imgEl.style.width = natW ? Math.round(natW * pct) + 'px' : Math.round(pct * 100) + '%';
        imgEl.classList.add('is-zoomed');
    }
}

function renderPreviewPaneForTab(tabState){
    const cont = tabState.contEl;
    if(!cont) return;
    if(!tabState.previewPaneEl){
        tabState.previewPaneEl = document.createElement('div');
        tabState.previewPaneEl.className = 'tab-view-pane tab-preview-pane';
        cont.appendChild(tabState.previewPaneEl);
    }
    const pane = tabState.previewPaneEl;
    pane.innerHTML = '';
    const mk = tabState.mediaKind;
    const isSvg = getFileExt(tabState.path) === 'svg';

    if(mk === 'image'){
        const bytesForImg = (isSvg && (tabState.cm || tabState.textarea))
            ? new TextEncoder().encode(getEditorValue(tabState))
            : tabState.rawBytes;
        const url = ensureBlobUrlForTab(tabState, bytesForImg, getImageMime(tabState.path));
        const viewport = document.createElement('div');
        viewport.className = 'image-viewport';
        const img = document.createElement('img');
        img.id = 'img-el-' + CSS.escape(tabState.id);
        img.className = 'image-preview-img';
        img.alt = basename(tabState.path);
        img.src = url || '';
        tabState.zoomMode = tabState.zoomMode || 'fit';
        tabState.zoomScale = tabState.zoomScale || 1;
        applyImageZoom(tabState, img);
        img.onclick = () => {
            if(tabState.zoomMode === 'fit'){
                tabState.zoomMode = 'actual';
                tabState.zoomScale = 1;
            } else {
                tabState.zoomMode = 'fit';
            }
            applyImageZoom(tabState, img);
            renderTabBar(tabState);
        };
        img.onload = () => {
            tabState.naturalWidth = img.naturalWidth;
            tabState.naturalHeight = img.naturalHeight;
            applyImageZoom(tabState, img);
            const dimEl = document.getElementById('img-dim-' + CSS.escape(tabState.id));
            if(dimEl && img.naturalWidth){
                dimEl.innerText = `${img.naturalWidth} × ${img.naturalHeight} px`;
            }
            if(activeEditorTab === tabState.id && activeContext === 'media'){
                updateMediaStatus(tabState);
            }
        };
        img.onerror = () => {
            img.style.display = 'none';
            const dimEl = document.getElementById('img-dim-' + CSS.escape(tabState.id));
            if(dimEl) dimEl.innerText = 'Image load failed';
            if(tabState.rawBytes && !viewport.querySelector('.img-error-fallback')){
                const fb = document.createElement('div');
                fb.className = 'img-error-fallback';
                fb.innerHTML = `<span>Image failed to decode (may be plaintext or corrupted).</span>`;
                const fbBtn = document.createElement('button');
                fbBtn.className = 'editor-btn-secondary';
                fbBtn.innerHTML = `${svgIcon('langText', { size: 14 })}<span>Open as Text Anyway</span>`;
                fbBtn.onclick = async () => {
                    const bytesNow = tabState.rawBytes;
                    if(!(await confirmLargeFileOpen(bytesNow ? bytesNow.byteLength : 0, 'text', tabState.path))) return;
                    switchTabView(tabState, 'text', { readOnlyBinary: !isSvg });
                };
                fb.appendChild(fbBtn);
                viewport.appendChild(fb);
            }
            if(activeEditorTab === tabState.id && activeContext === 'media'){
                updateMediaStatus(tabState);
            }
        };
        viewport.appendChild(img);
        pane.appendChild(viewport);
        return;
    }

    if(mk === 'markdown'){
        const srcText = getTabLiveTextForRender(tabState);
        const frame = document.createElement('iframe');
        frame.className = 'sandbox-preview-frame';
        frame.setAttribute('sandbox', 'allow-popups allow-popups-to-escape-sandbox');
        frame.srcdoc = renderMarkdownHtml(srcText);
        pane.appendChild(frame);
        return;
    }

    if(mk === 'html'){
        const srcText = getTabLiveTextForRender(tabState);
        const frame = document.createElement('iframe');
        frame.className = 'sandbox-preview-frame';
        frame.setAttribute('sandbox', tabState.allowHtmlScripts ? 'allow-scripts' : '');
        frame.srcdoc = srcText;
        pane.appendChild(frame);
        return;
    }

    if(mk === 'pdf'){
        const url = ensureBlobUrlForTab(tabState, tabState.rawBytes, 'application/pdf');
        const frame = document.createElement('iframe');
        frame.className = 'pdf-preview-frame';
        frame.src = url || 'about:blank';
        pane.appendChild(frame);
        return;
    }

    if(mk === 'audio' || mk === 'video'){
        const url = ensureBlobUrlForTab(tabState, tabState.rawBytes, getMediaMime(tabState.path));
        const wrap = document.createElement('div');
        wrap.className = 'media-player-card' + (mk === 'video' ? ' is-video' : '');
        if(mk === 'audio'){
            wrap.innerHTML = `<div class="media-player-icon">${fileIcon(tabState.path, { size: 36 })}</div><div class="media-player-title">${esc(basename(tabState.path))}</div><div class="media-player-meta">${fmtSize(tabState.sizeBytes || 0)}</div>`;
        }
        const mediaEl = document.createElement(mk);
        mediaEl.controls = true;
        if(mk === 'video') mediaEl.playsInline = true;
        mediaEl.src = url || '';
        mediaEl.onerror = () => {
            if(wrap.querySelector('.img-error-fallback')) return;
            mediaEl.style.display = 'none';
            const fb = document.createElement('div');
            fb.className = 'img-error-fallback';
            fb.innerHTML = `<span>Format may not be supported for inline ${mk} playback in this browser.</span>`;
            const act = document.createElement('div');
            act.className = 'binary-preview-actions';
            if(tabState.rawBytes){
                const dl = document.createElement('button');
                dl.className = 'editor-btn-secondary';
                dl.innerHTML = `${svgIcon('download', { size: 14 })}<span>Download</span>`;
                dl.onclick = () => downloadTabRawBytes(tabState);
                act.appendChild(dl);
            }
            const hex = document.createElement('button');
            hex.className = 'editor-btn-secondary';
            hex.innerText = 'Hex / Binary';
            hex.onclick = () => switchTabView(tabState, 'binary');
            act.appendChild(hex);
            fb.appendChild(act);
            wrap.appendChild(fb);
        };
        wrap.appendChild(mediaEl);
        pane.appendChild(wrap);
    }
}

async function downloadTabRawBytes(tabState){
    if(!tabState || !tabState.rawBytes) return;
    if(isEditorDirty(tabState)){
        const ok = await uiConfirm('This file has unsaved edits. Download the last saved copy instead? (Save first if you want your latest changes.)', { title: 'Unsaved Changes', okText: 'Download Saved', danger: false });
        if(!ok) return;
    }
    const savedName = triggerBytesDownload(tabState.rawBytes, basename(tabState.path));
    showToast(`Downloaded ${savedName}`);
}

function renderBinaryPaneForTab(tabState){
    const cont = tabState.contEl;
    if(!cont) return;
    if(!tabState.binaryPaneEl){
        tabState.binaryPaneEl = document.createElement('div');
        tabState.binaryPaneEl.className = 'tab-view-pane tab-binary-pane';
        cont.appendChild(tabState.binaryPaneEl);
    }
    const pane = tabState.binaryPaneEl;
    pane.innerHTML = '';
    const bytes = tabState.rawBytes;
    const byteLen = bytes ? bytes.byteLength : (tabState.sizeBytes || 0);

    const bp = document.createElement('div');
    bp.className = 'binary-preview';
    const bpTitle = isBinaryFile(tabState.path) ? 'Binary file — hex peek & download' : 'Binary file — cannot preview';
    bp.innerHTML = `<span class="bp-icon">${fileIcon(tabState.path)}</span><span class="bp-msg">${bpTitle}</span><span class="bp-msg" style="font-size:11px;color:var(--color-ink-3,#8b949e)">${fmtSize(byteLen)} · ${esc(tabState.path)}</span>`;

    const bpActions = document.createElement('div');
    bpActions.className = 'binary-preview-actions';

    if(bytes){
        const dlMainBtn = document.createElement('button');
        dlMainBtn.className = 'editor-btn-secondary';
        dlMainBtn.innerHTML = `${svgIcon('download', { size: 14 })}<span>Download (${fmtSize(byteLen)})</span>`;
        dlMainBtn.onclick = () => downloadTabRawBytes(tabState);
        bpActions.appendChild(dlMainBtn);
    }

    const openAnywayBtn = document.createElement('button');
    openAnywayBtn.className = 'editor-btn-secondary';
    openAnywayBtn.innerHTML = `${svgIcon('langText', { size: 14 })}<span>Open as Text Anyway</span>`;
    openAnywayBtn.title = 'Force open this file in read-only text editor';
    openAnywayBtn.onclick = async () => {
        const bytesNow = tabState.rawBytes;
        const lenNow = bytesNow ? bytesNow.byteLength : byteLen;
        if(!(await confirmLargeFileOpen(lenNow, 'text', tabState.path))) return;
        const needRO = isBinaryFile(tabState.path) || (bytesNow ? detectBinaryPayload(bytesNow).isBinary : true);
        switchTabView(tabState, 'text', { readOnlyBinary: needRO });
    };
    bpActions.appendChild(openAnywayBtn);
    bp.appendChild(bpActions);

    if(bytes && bytes.byteLength > 0){
        const hexPre = document.createElement('pre');
        hexPre.className = 'binary-hex-peek';
        hexPre.innerText = formatHexPeek(bytes, 512);
        bp.appendChild(hexPre);
    }
    pane.appendChild(bp);
}

function renderTabBar(tabState){
    const bar = tabState && tabState.barEl;
    if(!bar) return;
    const isTextView = tabState.view === 'text' || tabState.view === 'code';
    const isMedia = tabState.view === 'preview';
    const mk = tabState.mediaKind;
    const showImgDims = isMedia && mk === 'image';
    const curDims = tabState.naturalWidth ? `${tabState.naturalWidth} × ${tabState.naturalHeight} px` : 'Measuring...';
    const statusElPrev = document.getElementById('estatus-' + CSS.escape(tabState.id));
    const statusPrev = statusElPrev ? statusElPrev.innerText : '';

    bar.innerHTML = '';
    const pathSpan = document.createElement('span');
    pathSpan.className = 'editor-path';
    pathSpan.innerText = tabState.path;
    const langSpan = document.createElement('span');
    langSpan.className = 'editor-lang';
    langSpan.innerText = getTabBadgeLabel(tabState);
    const sizeSpan = document.createElement('span');
    sizeSpan.className = 'editor-size';
    sizeSpan.innerText = fmtSize(tabState.sizeBytes || 0);
    const dimSpan = document.createElement('span');
    dimSpan.className = 'image-dimensions';
    dimSpan.id = 'img-dim-' + CSS.escape(tabState.id);
    dimSpan.style.display = showImgDims ? 'inline' : 'none';
    dimSpan.innerText = curDims;
    const statusSpan = document.createElement('span');
    statusSpan.className = 'editor-status';
    statusSpan.id = 'estatus-' + CSS.escape(tabState.id);
    statusSpan.innerText = statusPrev;

    bar.appendChild(pathSpan);
    bar.appendChild(langSpan);
    bar.appendChild(sizeSpan);
    bar.appendChild(dimSpan);
    bar.appendChild(statusSpan);

    const actions = document.createElement('div');
    actions.className = 'image-bar-actions';

    const switchable = getApplicableViewers(tabState.path, tabState.isBinaryData).filter(v => v.id !== 'download');
    if(switchable.length >= 2){
        const seg = document.createElement('div');
        seg.className = 'view-toggle-group';
        switchable.forEach(v => {
            const btn = document.createElement('button');
            btn.className = 'view-toggle-btn' + (tabState.view === v.id ? ' active' : '');
            btn.innerText = v.id === 'binary' ? 'Hex' : (v.id === 'text' ? 'Text' : v.label);
            btn.title = `Switch view to ${v.label}`;
            btn.onclick = async () => {
                const sz = tabState.sizeBytes || (tabState.rawBytes ? tabState.rawBytes.byteLength : 0);
                if(!(await confirmLargeFileOpen(sz, v.id, tabState.path))) return;
                saveViewPref(tabState.path, v.id);
                const ro = (v.id === 'text' || v.id === 'code') && shouldTabBeReadOnlyText(tabState);
                switchTabView(tabState, v.id, { readOnlyBinary: ro });
            };
            seg.appendChild(btn);
        });
        actions.appendChild(seg);
    }

    if(showImgDims){
        const zoomOutBtn = document.createElement('button');
        zoomOutBtn.className = 'editor-btn-secondary';
        zoomOutBtn.innerText = '−';
        zoomOutBtn.title = 'Zoom out';
        zoomOutBtn.onclick = () => {
            tabState.zoomMode = 'actual';
            tabState.zoomScale = Math.max(0.1, (tabState.zoomScale || 1) / 1.25);
            applyImageZoom(tabState, document.getElementById('img-el-' + CSS.escape(tabState.id)));
            renderTabBar(tabState);
        };
        const zoomResetBtn = document.createElement('button');
        zoomResetBtn.className = 'editor-btn-secondary';
        zoomResetBtn.innerText = tabState.zoomMode === 'fit' ? 'Fit' : Math.round((tabState.zoomScale || 1) * 100) + '%';
        zoomResetBtn.title = 'Toggle Fit / 100%';
        zoomResetBtn.onclick = () => {
            tabState.zoomMode = tabState.zoomMode === 'fit' ? 'actual' : 'fit';
            if(tabState.zoomMode === 'actual') tabState.zoomScale = 1;
            applyImageZoom(tabState, document.getElementById('img-el-' + CSS.escape(tabState.id)));
            renderTabBar(tabState);
        };
        const zoomInBtn = document.createElement('button');
        zoomInBtn.className = 'editor-btn-secondary';
        zoomInBtn.innerText = '+';
        zoomInBtn.title = 'Zoom in';
        zoomInBtn.onclick = () => {
            tabState.zoomMode = 'actual';
            tabState.zoomScale = Math.min(8, (tabState.zoomScale || 1) * 1.25);
            applyImageZoom(tabState, document.getElementById('img-el-' + CSS.escape(tabState.id)));
            renderTabBar(tabState);
        };
        actions.appendChild(zoomOutBtn);
        actions.appendChild(zoomResetBtn);
        actions.appendChild(zoomInBtn);
    }

    if(isMedia && mk === 'html'){
        const scriptBtn = document.createElement('button');
        scriptBtn.className = 'editor-btn-secondary';
        scriptBtn.innerText = tabState.allowHtmlScripts ? 'Scripts: On' : 'Scripts: Off';
        scriptBtn.title = 'Toggle sandbox allow-scripts for HTML preview (origin remains isolated)';
        scriptBtn.onclick = () => {
            tabState.allowHtmlScripts = !tabState.allowHtmlScripts;
            renderPreviewPaneForTab(tabState);
            renderTabBar(tabState);
        };
        actions.appendChild(scriptBtn);
    }

    if(isMedia && mk === 'pdf' && tabState.rawBytes){
        const extLink = document.createElement('button');
        extLink.type = 'button';
        extLink.className = 'editor-btn-secondary';
        extLink.innerText = 'Open Tab';
        extLink.title = 'Open PDF in a new browser tab';
        extLink.onclick = () => {
            const extUrl = URL.createObjectURL(new Blob([tabState.rawBytes], { type: 'application/pdf' }));
            window.open(extUrl, '_blank', 'noopener,noreferrer');
        };
        actions.appendChild(extLink);
    }

    if((!isTextView || tabState.view === 'binary') && tabState.rawBytes){
        const dlBtn = document.createElement('button');
        dlBtn.className = 'editor-btn-secondary';
        dlBtn.innerHTML = `${svgIcon('download', { size: 14 })}<span>Download</span>`;
        dlBtn.title = 'Download file';
        dlBtn.onclick = () => downloadTabRawBytes(tabState);
        actions.appendChild(dlBtn);
    }

    if(isTextView || tabState.cm || tabState.textarea){
        const saveBtn = document.createElement('button');
        saveBtn.className = 'editor-save';
        saveBtn.innerHTML = `${svgIcon('save', { size: 14 })}<span>Save</span>`;
        if(tabState.readOnly){
            saveBtn.disabled = true;
            saveBtn.title = 'Read-only binary view — click Enable Editing to modify';
        }
        saveBtn.onclick = () => saveEditor(tabState.id, tabState.path);
        actions.appendChild(saveBtn);
    }

    bar.appendChild(actions);
}

function switchTabView(tabState, targetView, opts){
    if(!tabState) return;
    const o = opts || {};
    tabState.view = targetView;
    if(tabState.editorPaneEl) tabState.editorPaneEl.style.display = 'none';
    if(tabState.previewPaneEl) tabState.previewPaneEl.style.display = 'none';
    if(tabState.binaryPaneEl) tabState.binaryPaneEl.style.display = 'none';

    if(targetView === 'text' || targetView === 'code'){
        const needRO = shouldTabBeReadOnlyText(tabState, o.readOnlyBinary);
        ensureEditorPaneForTab(tabState, o.initialText, needRO);
        if(tabState.editorPaneEl) tabState.editorPaneEl.style.display = 'flex';
        if(tabState.cm){
            setTimeout(() => { try { tabState.cm.refresh(); } catch(e){} }, 20);
        }
    } else if(targetView === 'preview'){
        renderPreviewPaneForTab(tabState);
        if(tabState.previewPaneEl) tabState.previewPaneEl.style.display = 'flex';
    } else {
        tabState.view = 'binary';
        renderBinaryPaneForTab(tabState);
        if(tabState.binaryPaneEl) tabState.binaryPaneEl.style.display = 'flex';
    }

    renderTabBar(tabState);
    if(activeEditorTab === tabState.id){
        setActiveContext(isMediaViewTab(tabState) ? 'media' : 'editor');
        if(isMediaViewTab(tabState)) updateMediaStatus(tabState);
    }
}

function openEditorTab(path, text, opts = false){
    const o = typeof opts === 'boolean' ? { forceText: opts } : (opts || {});
    const forceText = o.forceText === true;
    const forceBinary = o.forceBinary === true;
    const readOnlyBinary = o.readOnlyBinary === true;
    const rawBytes = o.rawBytes || new TextEncoder().encode(text || '');
    const id = 'file:' + path;
    const mediaKind = getMediaKind(path);
    const ext = getFileExt(path);
    const defaultView = o.view || (forceText ? ((MD_EXT.has(ext) || HTML_EXT.has(ext) || ext === 'svg') ? 'code' : 'text') : (forceBinary ? 'binary' : getDefaultView(path, false)));

    if(editorTabs[id]){
        const existing = editorTabs[id];
        if(o.view && !o.refreshFromHost){
            switchTabView(existing, o.view, { readOnlyBinary: readOnlyBinary ? true : undefined });
            activateEditorTab(id);
            return;
        }
        if(existing.cm || existing.textarea){
            if(isEditorDirty(existing)){
                activateEditorTab(id);
                return;
            }
            if(existing.cm){
                existing.cm.setValue(text);
                setTimeout(() => { try { existing.cm.refresh(); } catch(e){} }, 20);
            } else if(existing.textarea){
                existing.textarea.value = text;
            }
            existing.original = getEditorValue(existing);
            existing.rawBytes = rawBytes;
            existing.sizeBytes = rawBytes.byteLength;
            const becameBinary = !existing.isBinaryData && forceBinary;
            existing.isBinaryData = forceBinary;
            if(!forceBinary || becameBinary) existing.unlockedBinaryEditing = false;
            existing.deletedOnHost = false;
            if(o.baseHash !== undefined) existing.baseHash = o.baseHash;
            checkDirty(id);
            if(o.view && existing.view !== o.view){
                switchTabView(existing, o.view, { readOnlyBinary: readOnlyBinary ? true : undefined });
            } else {
                if(existing.view === 'text' || existing.view === 'code'){
                    applyEditorReadOnlyState(existing, readOnlyBinary);
                } else if(existing.view === 'preview') renderPreviewPaneForTab(existing);
                else if(existing.view === 'binary') renderBinaryPaneForTab(existing);
                renderTabBar(existing);
            }
            activateEditorTab(id);
            return;
        }
        existing.rawBytes = rawBytes;
        existing.sizeBytes = rawBytes.byteLength;
        existing.isBinaryData = forceBinary || existing.isBinaryData;
        existing.deletedOnHost = false;
        if(o.baseHash !== undefined) existing.baseHash = o.baseHash;
        switchTabView(existing, o.view || existing.view || defaultView, { readOnlyBinary: readOnlyBinary ? true : undefined });
        activateEditorTab(id);
        return;
    }

    const byteLen = rawBytes.byteLength;
    const cont = document.createElement('div');
    cont.id = 'content-' + CSS.escape(id);
    cont.dataset.type = 'editor';
    cont.className = 'editor-container';
    cont.style.display = 'none';

    const bar = document.createElement('div');
    bar.className = 'editor-bar';
    cont.appendChild(bar);

    const tabState = {
        id,
        path,
        view: defaultView,
        mediaKind,
        isBinaryData: forceBinary,
        contEl: cont,
        barEl: bar,
        editorPaneEl: null,
        previewPaneEl: null,
        binaryPaneEl: null,
        cm: null,
        textarea: null,
        original: (defaultView === 'text' || defaultView === 'code') ? text : null,
        wrapOverride: null,
        cursorListener: null,
        syntaxOverride: null,
        readOnly: readOnlyBinary,
        confirmBinarySave: readOnlyBinary,
        unlockedBinaryEditing: false,
        baseHash: o.baseHash || null,
        rawBytes,
        sizeBytes: byteLen,
        blobUrl: null,
        naturalWidth: 0,
        naturalHeight: 0,
        zoomMode: 'fit',
        zoomScale: 1,
        allowHtmlScripts: false
    };
    editorTabs[id] = tabState;

    const wrap = document.getElementById('editor-container-wrap') || document.getElementById('terminal-wrapper');
    wrap.appendChild(cont);

    const c = document.createElement('div');
    c.id = 'tab-' + CSS.escape(id);
    c.className = 'tab-btn-container editor-tab';
    c.onclick = () => activateEditorTab(tabState.id);
    enableTabDrag(c);
    const icon = document.createElement('span'); icon.className = 'tab-icon'; icon.innerHTML = fileIcon(path);
    const content = document.createElement('div'); content.className = 'tab-btn-content';
    const title = document.createElement('span'); title.className = 'tab-title-text'; title.innerText = basename(path);
    content.appendChild(title);

    const dirtyDot = document.createElement('span'); dirtyDot.className = 'tab-dirty-dot'; dirtyDot.innerText = '●'; dirtyDot.title = 'Unsaved changes';
    const close = document.createElement('button'); close.className = 'tab-close-btn'; close.innerText = '×';
    close.onclick = e => { e.stopPropagation(); closeEditorTab(tabState.id); };

    c.appendChild(icon); c.appendChild(content); c.appendChild(dirtyDot); c.appendChild(close);
    const parentEditorTabs = document.getElementById('editor-tabs');
    if(parentEditorTabs) parentEditorTabs.appendChild(c);

    switchTabView(tabState, defaultView, { initialText: text, readOnlyBinary });
    activateEditorTab(id);
    if(tabState.cm){
        requestAnimationFrame(() => { try { tabState.cm.refresh(); } catch(e){} });
        setTimeout(() => { try { tabState.cm.refresh(); } catch(e){} }, 30);
        setTimeout(() => { try { tabState.cm.refresh(); } catch(e){} }, 120);
    }
}

function openImageTab(path, blobUrl, sizeBytes, rawBytes){
    if(blobUrl){
        try { URL.revokeObjectURL(blobUrl); } catch(e){}
    }
    return openEditorTab(path, '', { rawBytes, sizeBytes, view: 'preview', forceBinary: getFileExt(path) !== 'svg' });
}

async function closeEditorTab(id, force = false){
    const et = editorTabs[id];
    if(et){
        if(!force && isEditorDirty(et) && !await uiConfirm('File has unsaved changes. Close anyway?', {title: 'Unsaved Changes', okText: 'Close', danger: true})){
            return false;
        }
        if(et.blobUrl){
            try { URL.revokeObjectURL(et.blobUrl); } catch(e){}
        }
        if(et.cm){
            if(et.cursorListener){
                try { et.cm.off('cursorActivity', et.cursorListener); } catch(e){}
            }
            try { et.cm.toTextArea && et.cm.toTextArea(); } catch(e){}
        }
    }
    const el = document.getElementById('tab-' + CSS.escape(id)); if(el) el.remove();
    const cont = document.getElementById('content-' + CSS.escape(id)); if(cont) cont.remove();
    delete editorTabs[id];
    if(activeEditorTab === id){
        const et2 = Object.keys(editorTabs);
        if(et2.length){
            activateEditorTab(et2[et2.length - 1]);
        } else {
            activeEditorTab = null;
            updateEditorEmptyState();
            if(activeTerminalTab){
                setActiveContext('terminal');
            } else if(webPreviewOpen){
                setActiveContext('preview');
            } else {
                setActiveContext(null);
            }
        }
    }
    return true;
}

async function saveEditor(id,path,opts){
    const et=editorTabs[id];if(!et || (!et.cm && !et.textarea))return;
    const forceSave = Boolean(opts && opts.force);
    if(et.readOnly){
        showToast('File is read-only. Click Enable Editing first.');
        return;
    }
    if(et.confirmBinarySave){
        const ok = await uiConfirm('This file was opened as text from binary/non-UTF-8 data. Saving it as UTF-8 text may corrupt the file. Continue?', { title: 'Save Binary File as Text?', okText: 'Save Anyway', danger: true });
        if(!ok) return;
    }
    if(et.deletedOnHost && !forceSave){
        const ok = await uiConfirm(`${basename(path)} was deleted on the host. Save anyway to recreate the file?`, { title: 'File Deleted on Host', okText: 'Recreate File', danger: true });
        if(!ok) return;
    }
    if(!beginFileOp('save', path))return;
    currentTransferId=newTransferId();
    const val=getEditorValue(et);
    pendingFileBytes=new TextEncoder().encode(val);
    pendingSaveSnapshot={id,path,text:val,bytes:pendingFileBytes.byteLength,transferId:currentTransferId,force:forceSave};
    pendingEditorPath=path;
    setEditorStatus(path,'Saving...');
    const payload={type:'control',action:'prepare_save',path,transfer_id:currentTransferId};
    if(!forceSave && et.baseHash) payload.base_hash=et.baseHash;
    if(forceSave) payload.force=true;
    sendJson(payload);
}

function setEditorStatus(path,text){
    const id='file:'+path;
    const el=document.getElementById('estatus-'+CSS.escape(id));
    if(el){el.innerText=text;if(text)setTimeout(()=>{if(el.innerText===text)el.innerText='';},3000);}
}
async function sendPendingFile(){
    if(!pendingFileBytes){
        _log.err('No pending data');
        failFileOp('no data queued');
        return;
    }
    const d=pendingFileBytes;
    pendingFileBytes=null;
    armFileOpTimer(fileOpKind || 'save', fileOpLabel, timeoutForPayloadBytes(d.byteLength));
    try{
        await sendDataChannel(d);
    }catch(e){
        _log.err('Send data channel fail',e);
        failFileOp(e.message||'send failed');
    }
}

// ===== FILE MANAGER =====
function toggleFileManager(force){
    fileManagerOpen=typeof force==='boolean'?force:!fileManagerOpen;
    const fe = document.getElementById('file-explorer');
    const isMobile = window.innerWidth <= 768;
    if(fe){
        fe.classList.toggle('drawer-open', isMobile && fileManagerOpen);
        if(!isMobile){
            fe.style.display = fileManagerOpen ? 'flex' : 'none';
        } else {
            fe.style.display = '';
        }
    }
    const resizer=document.getElementById('fe-resizer');
    if(resizer)resizer.style.display=(!isMobile && fileManagerOpen)?'block':'none';
    const b=document.getElementById('toggle-files-btn');
    if(b)b.classList.toggle('active',fileManagerOpen);
    if(fileManagerOpen){
        requestDir(currentFilePath);
        if(typeof requestAnimationFrame === 'function'){
            requestAnimationFrame(() => updateBreadcrumbOverflow(document.getElementById('fe-breadcrumb')));
        }
    }
    saveLayoutState();
    updateDrawerBackdrop();
    setTimeout(refitActive,100);
}

function updateDrawerBackdrop(){
    const backdrop = document.getElementById('drawer-backdrop');
    if(!backdrop) return;
    const isMobile = window.innerWidth <= 768;
    const fe = document.getElementById('file-explorer');
    const sb = document.getElementById('users-sidebar');
    const feOpen = isMobile && fe && fe.classList.contains('drawer-open');
    const sbOpen = isMobile && sb && sb.classList.contains('drawer-open');
    if(feOpen || sbOpen){
        backdrop.style.display = 'block';
    } else {
        backdrop.style.display = 'none';
    }
}

function closeSidebarDrawer(){
    const sb = document.getElementById('users-sidebar');
    if(sb) sb.classList.remove('drawer-open');
    const ws = document.getElementById('workspace');
    if(ws) ws.classList.add('sidebar-collapsed');
    const collabBtn = document.getElementById('toggle-sidebar-btn');
    const chatBtn = document.getElementById('toggle-chat-btn');
    const actBtn = document.getElementById('toggle-activity-btn');
    if(collabBtn) collabBtn.classList.remove('active');
    if(chatBtn) chatBtn.classList.remove('active');
    if(actBtn) actBtn.classList.remove('active');
    updateDrawerBackdrop();
    setTimeout(refitActive, 50);
}

function closeAllDrawers(){
    const fe = document.getElementById('file-explorer');
    const sb = document.getElementById('users-sidebar');
    if(fe) fe.classList.remove('drawer-open');
    if(sb) sb.classList.remove('drawer-open');
    const backdrop = document.getElementById('drawer-backdrop');
    if(backdrop) backdrop.style.display = 'none';

    if(window.innerWidth <= 768){
        fileManagerOpen = false;
        const b = document.getElementById('toggle-files-btn');
        if(b) b.classList.remove('active');
        closeSidebarDrawer();
    } else {
        if(fe) fe.style.display = fileManagerOpen ? 'flex' : 'none';
        const resizer = document.getElementById('fe-resizer');
        if(resizer) resizer.style.display = fileManagerOpen ? 'block' : 'none';
        const b = document.getElementById('toggle-files-btn');
        if(b) b.classList.toggle('active', fileManagerOpen);
    }
}
function clearDirLoadingState(errMsg, restorePrev){
    if(dirLoadingTimer){ clearTimeout(dirLoadingTimer); dirLoadingTimer=null; }
    const req=activeDirRequest;
    activeDirRequest=null;
    if(restorePrev && req && req.prevPath){
        currentFilePath=req.prevPath;
        renderBreadcrumb(currentFilePath);
    }
    const list=document.getElementById('fe-list');
    if(list) list.classList.remove('fe-loading');
    if(errMsg && list && list.children.length === 0){
        list.innerHTML=`<div class="fe-empty">${esc(errMsg)}</div>`;
    }
}

function requestDir(p){
    const prevPath = currentFilePath || './';
    const rawPath = p || currentFilePath || './';
    const normPath = (rawPath === './' || rawPath === '.') ? rawPath : normalizeDisplayPath(rawPath);
    if(dirLoadingTimer){ clearTimeout(dirLoadingTimer); dirLoadingTimer=null; }
    const seq = ++dirRequestSeq;
    const requestId = 'dir-' + seq + '-' + Math.random().toString(36).slice(2, 6);
    activeDirRequest = { seq, requestId, prevPath, requestedPath: rawPath, normPath };
    const list = document.getElementById('fe-list');
    if(list){
        list.classList.add('fe-loading');
        if(list.children.length === 0){
            list.innerHTML='<div class="fe-empty fe-loading-msg">Loading directory...</div>';
        }
    }
    dirLoadingTimer = setTimeout(() => {
        if(!activeDirRequest || activeDirRequest.seq !== seq) return;
        clearDirLoadingState('Directory listing timed out', true);
        showToast('Directory listing timed out');
    }, DIR_REQ_TIMEOUT_MS);
    sendJson({type:'control',action:'req_dir',path:rawPath,request_id:requestId});
}

function moveEditorTabDomAndKey(oldId, newId, displayPath){
    const et = editorTabs[oldId];
    if(!et || newId === oldId) return;
    const oldPath = et.path;
    delete editorTabs[oldId];
    et.id = newId;
    et.path = displayPath;
    editorTabs[newId] = et;

    const tabEl = document.getElementById('tab-' + CSS.escape(oldId));
    if(tabEl){
        tabEl.id = 'tab-' + CSS.escape(newId);
        const titleEl = tabEl.querySelector('.tab-title-text');
        if(titleEl) titleEl.innerText = basename(displayPath);
        const iconEl = tabEl.querySelector('.tab-icon');
        if(iconEl) iconEl.innerHTML = fileIcon(displayPath);
    }
    const cont = document.getElementById('content-' + CSS.escape(oldId));
    if(cont){
        cont.id = 'content-' + CSS.escape(newId);
        const pathEl = cont.querySelector('.editor-path');
        if(pathEl) pathEl.innerText = displayPath;
        const statusEl = document.getElementById('estatus-' + CSS.escape(oldId));
        if(statusEl) statusEl.id = 'estatus-' + CSS.escape(newId);
        const imgEl = document.getElementById('img-el-' + CSS.escape(oldId));
        if(imgEl){
            imgEl.id = 'img-el-' + CSS.escape(newId);
            imgEl.alt = basename(displayPath);
        }
        const dimEl = document.getElementById('img-dim-' + CSS.escape(oldId));
        if(dimEl) dimEl.id = 'img-dim-' + CSS.escape(newId);
        et.mediaKind = getMediaKind(displayPath);
        if(et.cm && !et.syntaxOverride) et.cm.setOption('mode', getCodeMirrorMode(displayPath));
        const validViews = getApplicableViewers(displayPath, et.isBinaryData).map(v => v.id);
        if(!validViews.includes(et.view) && !isEditorDirty(et)){
            const nextView = getDefaultView(displayPath, et.isBinaryData);
            switchTabView(et, nextView);
        } else {
            renderTabBar(et);
        }
    }
    if(activeEditorTab === oldId) activeEditorTab = newId;
    const curPath = normalizeDisplayPath(oldPath);
    if(pendingEditorPath && normalizeDisplayPath(pendingEditorPath) === curPath) pendingEditorPath = displayPath;
    if(pendingSaveSnapshot && normalizeDisplayPath(pendingSaveSnapshot.path) === curPath) pendingSaveSnapshot.path = displayPath;
    checkDirty(newId);
}

function retargetEditorTabPath(oldPath, newPath){
    const normOld = normalizeDisplayPath(oldPath);
    const normNew = normalizeDisplayPath(newPath);
    if(!normOld || !normNew || normOld === normNew) return;
    for(const oldId of Object.keys(editorTabs)){
        const et = editorTabs[oldId];
        if(!et) continue;
        const curPath = normalizeDisplayPath(et.path);
        if(curPath !== normOld && !curPath.startsWith(normOld + '/')) continue;
        const updatedPath = curPath === normOld ? normNew : (normNew + curPath.slice(normOld.length));
        const newId = 'file:' + updatedPath;
        if(newId === oldId) continue;

        if(editorTabs[newId]){
            const displaced = editorTabs[newId];
            if(!isEditorDirty(displaced)){
                closeEditorTab(newId, true);
            } else {
                const orphanId = 'orphaned:' + Date.now() + ':' + updatedPath;
                displaced.deletedOnHost = true;
                moveEditorTabDomAndKey(newId, orphanId, updatedPath);
                const orphanStatusEl = document.getElementById('estatus-' + CSS.escape(orphanId));
                if(orphanStatusEl) orphanStatusEl.innerText = 'Overwritten (unsaved)';
                showToast(`${basename(updatedPath)} was overwritten by rename — unsaved edits preserved`);
            }
        }
        moveEditorTabDomAndKey(oldId, newId, updatedPath);
    }
}

function closeDeletedEditorTabs(deletedPath){
    const normDeleted = normalizeDisplayPath(deletedPath);
    if(!normDeleted) return;
    for(const id of Object.keys(editorTabs)){
        const et = editorTabs[id];
        if(!et) continue;
        const curPath = normalizeDisplayPath(et.path);
        if(curPath === normDeleted || curPath.startsWith(normDeleted + '/')){
            if(isEditorDirty(et)){
                et.deletedOnHost = true;
                setEditorStatus(et.path, 'Deleted on host');
                showToast(`${basename(et.path)} was deleted on host — unsaved tab kept open`);
            } else {
                closeEditorTab(id, true);
            }
        }
    }
}

function updateExplorerItemSize(filePath, byteLen){
    if(typeof byteLen !== 'number' || byteLen < 0) return;
    const norm = normalizeDisplayPath(filePath);
    const items = document.querySelectorAll('#fe-list .fe-item');
    items.forEach(item => {
        if(item.dataset && item.dataset.path === norm){
            const sizeEl = item.querySelector('.fe-size');
            if(sizeEl) sizeEl.innerText = fmtSize(byteLen);
        }
    });
}

function renderFileList(path,files){
    const normPath = normalizeDisplayPath(path);
    currentFilePath = normPath;
    renderBreadcrumb(normPath);
    hideInlineInput();
    const filterInput=document.getElementById('fe-filter');
    if(filterInput)filterInput.value='';
    const list=document.getElementById('fe-list');list.innerHTML='';
    if(!isFilesystemRoot(normPath)){
        const parentPath = normalizeDisplayPath(normPath.endsWith('/') ? (normPath + '..') : (normPath + '/..'));
        list.appendChild(mkItem(svgIcon('folder', { size: 18 }),'..','',parentPath,true,()=>requestDir(parentPath),{actions:false,isParent:true}));
    }
    if(!files||!files.length){list.appendChild(Object.assign(document.createElement('div'),{className:'fe-empty',innerText:'Empty directory'}));return;}
    files.forEach(f=>{
        const fp=(normPath.endsWith('/')?normPath:normPath+'/')+f.name;
        if(f.is_dir){list.appendChild(mkItem(svgIcon('folder', { size: 18 }),f.name,'',fp,true,()=>requestDir(fp)));}
        else{list.appendChild(mkItem(fileIcon(f.name, { size: 18 }),f.name,fmtSize(f.size),fp,false,()=>{
            _log.info('Open file',{path:fp,mediaKind:getMediaKind(fp),isText:isTextFile(fp)});
            openFileWithView(fp, getDefaultView(fp, isBinaryFile(fp)), f.size);
        },{sizeBytes:f.size}));}
    });
}

function filterFiles(query){
    const q=(query||'').toLowerCase().trim();
    const items=document.querySelectorAll('#fe-list .fe-item');
    items.forEach(it=>{
        const name=it.querySelector('.fe-name')?.innerText||'';
        if(name==='..'){it.style.display='flex';return;}
        it.style.display=(!q||name.toLowerCase().includes(q))?'flex':'none';
    });
}

function downloadFile(path,name,e){
    if(e)e.stopPropagation();
    if(!beginFileOp('download', path))return;
    currentTransferId=newTransferId();
    pendingEditorPath=path;
    pendingDownload=true;
    pendingDownloadName=name||basename(path);
    pendingOpenView=null;
    showToast(`Downloading ${pendingDownloadName}...`);
    sendJson({type:'control',action:'req_read_file',path,transfer_id:currentTransferId});
}

async function openFileWithView(path, view, knownSize){
    if(view==='download'){
        downloadFile(path, basename(path));
        return true;
    }
    const norm = normalizeDisplayPath(path);
    const id = 'file:' + norm;
    if(editorTabs[id]){
        const existing = editorTabs[id];
        const targetView = view || existing.view;
        const sz = typeof knownSize === 'number' ? knownSize : (existing.sizeBytes || (existing.rawBytes ? existing.rawBytes.byteLength : 0));
        if(isEditorDirty(existing)){
            if(view && !(await confirmLargeFileOpen(sz, view, norm))) return false;
            if(view && view !== existing.view){
                switchTabView(existing, view);
            } else {
                showToast('Unsaved changes preserved in open tab');
            }
            activateEditorTab(id);
            return true;
        }
        // Tab is clean: refetch from host so disk updates by collaborators or terminal aren't hidden by stale cache.
        if(!view && !existing.view && !await confirmLargeFileOpen(sz, getDefaultView(norm, isBinaryFile(norm)), norm)) return false;
        view = targetView;
    }
    let preConfirmed = false;
    if(typeof knownSize === 'number' && knownSize > 0){
        const intendedView = view || getDefaultView(norm, isBinaryFile(norm));
        if(!(await confirmLargeFileOpen(knownSize, intendedView, norm))) return false;
        if(knownSize > getLargeFileThreshold(norm, intendedView)) preConfirmed = true;
    }
    if(!beginFileOp('open', norm))return false;
    currentTransferId=newTransferId();
    pendingEditorPath=norm;
    pendingDownload=false;
    pendingDownloadName=null;
    pendingOpenView=view||null;
    pendingSizeConfirmed=preConfirmed;
    sendJson({type:'control',action:'req_read_file',path:norm,transfer_id:currentTransferId});
    return true;
}

function openImageForView(path){
    openFileWithView(path, 'preview');
}

function openFileForEdit(path){
    openFileWithView(path, null);
}

let activeContextMenuEl = null;
let activeContextMenuReturnFocus = null;
let activeContextMenuAnchor = { x: 0, y: 0 };
function clampContextMenuPosition(menu){
    if(!menu) return;
    const vw = window.innerWidth || 1024;
    const vh = window.innerHeight || 768;
    const mw = (menu.offsetWidth || 180);
    const mh = (menu.offsetHeight || 220);
    const left = Math.max(8, Math.min(activeContextMenuAnchor.x, vw - mw - 8));
    const top = Math.max(8, Math.min(activeContextMenuAnchor.y, vh - mh - 8));
    menu.style.left = left + 'px';
    menu.style.top = top + 'px';
}
function closeExplorerContextMenu(restoreFocus = false){
    if(activeContextMenuEl){
        activeContextMenuEl.remove();
        activeContextMenuEl = null;
    }
    const prev = activeContextMenuReturnFocus;
    activeContextMenuReturnFocus = null;
    if(restoreFocus && prev && prev.focus){
        try { prev.focus(); } catch(e){}
    }
}

function findExplorerRowByPath(path){
    const norm = normalizeDisplayPath(path);
    const items = document.querySelectorAll('#fe-list .fe-item');
    for(const it of items){
        if(it.dataset && it.dataset.path === norm) return it;
    }
    return null;
}

function addContextMenuItem(menu, label, onclick, opts){
    const btn = document.createElement('button');
    btn.className = 'fe-ctx-item' + (opts && opts.danger ? ' danger' : '');
    btn.type = 'button';
    btn.innerText = label;
    btn.onclick = e => {
        e.stopPropagation();
        closeExplorerContextMenu();
        onclick();
    };
    menu.appendChild(btn);
    return btn;
}

function openExplorerContextMenu(x, y, meta){
    closeExplorerContextMenu();
    const menu = document.createElement('div');
    menu.id = 'fe-context-menu';
    menu.className = 'fe-context-menu';

    if(meta.isParent){
        addContextMenuItem(menu, 'Open', () => requestDir(meta.path));
    } else if(meta.isDir){
        addContextMenuItem(menu, 'Open', () => requestDir(meta.path));
        addContextMenuItem(menu, 'Rename', () => {
            const row = findExplorerRowByPath(meta.path);
            const nameEl = row && row.querySelector('.fe-name');
            if(row && nameEl) startInlineRename(row, nameEl, meta.path, meta.name);
        });
        addContextMenuItem(menu, 'Delete', () => {
            const row = findExplorerRowByPath(meta.path);
            if(row) startInlineDelete(row, meta.path, meta.name, true);
        }, { danger: true });
        addContextMenuItem(menu, 'Copy Path', () => {
            copyToClip(meta.path);
            showToast('Copied path');
        });
    } else {
        const defView = getDefaultView(meta.path, isBinaryFile(meta.path));
        addContextMenuItem(menu, 'Open', () => openFileWithView(meta.path, defView, meta.sizeBytes));

        // Open With expandable submenu (Download has its own top-level menu item below)
        const viewers = getApplicableViewers(meta.path, isBinaryFile(meta.path)).filter(v => v.id !== 'download');
        const subWrap = document.createElement('div');
        subWrap.className = 'fe-ctx-subwrap';
        const subTrigger = document.createElement('button');
        subTrigger.type = 'button';
        subTrigger.className = 'fe-ctx-item fe-ctx-has-sub';
        subTrigger.innerHTML = `<span>Open With</span><span class="fe-ctx-arrow">▸</span>`;
        const subMenu = document.createElement('div');
        subMenu.className = 'fe-ctx-submenu';
        viewers.forEach(v => {
            const vBtn = document.createElement('button');
            vBtn.type = 'button';
            vBtn.className = 'fe-ctx-item' + (v.id === defView ? ' is-default' : '');
            vBtn.innerHTML = `<span>${esc(v.label)}</span>${v.id === defView ? '<span class="fe-ctx-check">✓</span>' : ''}`;
            vBtn.onclick = async e => {
                e.stopPropagation();
                closeExplorerContextMenu();
                const started = await openFileWithView(meta.path, v.id, meta.sizeBytes);
                if(started && v.id !== 'download') saveViewPref(meta.path, v.id);
            };
            subMenu.appendChild(vBtn);
        });
        subTrigger.onclick = e => {
            e.stopPropagation();
            subWrap.classList.toggle('open');
            clampContextMenuPosition(menu);
        };
        subWrap.appendChild(subTrigger);
        subWrap.appendChild(subMenu);
        menu.appendChild(subWrap);

        addContextMenuItem(menu, 'Download', () => downloadFile(meta.path, meta.name));
        addContextMenuItem(menu, 'Rename', () => {
            const row = findExplorerRowByPath(meta.path);
            const nameEl = row && row.querySelector('.fe-name');
            if(row && nameEl) startInlineRename(row, nameEl, meta.path, meta.name);
        });
        addContextMenuItem(menu, 'Delete', () => {
            const row = findExplorerRowByPath(meta.path);
            if(row) startInlineDelete(row, meta.path, meta.name, false);
        }, { danger: true });
        addContextMenuItem(menu, 'Copy Path', () => {
            copyToClip(meta.path);
            showToast('Copied path');
        });
    }

    activeContextMenuReturnFocus = (typeof document !== 'undefined' && document.activeElement) ? document.activeElement : null;
    activeContextMenuAnchor = { x, y };
    menu.setAttribute('role', 'menu');
    menu.onkeydown = e => {
        const items = Array.from(menu.querySelectorAll('.fe-ctx-item')).filter(el => {
            if(!el.closest) return true;
            const sub = el.closest('.fe-ctx-submenu');
            if(!sub) return true;
            const wrap = sub.parentElement;
            return wrap && wrap.classList.contains('open');
        });
        if(!items.length) return;
        const idx = items.indexOf(document.activeElement);
        if(e.key === 'ArrowDown'){
            e.preventDefault();
            const next = items[(idx + 1) % items.length];
            if(next && next.focus) next.focus();
        } else if(e.key === 'ArrowUp'){
            e.preventDefault();
            const prev = items[(idx <= 0 ? items.length - 1 : idx - 1)];
            if(prev && prev.focus) prev.focus();
        } else if(e.key === 'Escape'){
            e.preventDefault();
            closeExplorerContextMenu(true);
        }
    };
    document.body.appendChild(menu);
    activeContextMenuEl = menu;
    clampContextMenuPosition(menu);
    const firstItem = menu.querySelector('.fe-ctx-item');
    if(firstItem && firstItem.focus){
        try { firstItem.focus(); } catch(e){}
    }
}

if(typeof document !== 'undefined' && document.addEventListener){
    document.addEventListener('click', e => {
        if(activeContextMenuEl && !activeContextMenuEl.contains(e.target)){
            closeExplorerContextMenu(false);
        }
    });
    document.addEventListener('keydown', e => {
        if(e.key === 'Escape' && activeContextMenuEl){
            closeExplorerContextMenu(true);
        }
    });
    document.addEventListener('scroll', e => {
        if(activeContextMenuEl && !activeContextMenuEl.contains(e.target)){
            closeExplorerContextMenu(false);
        }
    }, true);
}
if(typeof window !== 'undefined' && window.addEventListener){
    window.addEventListener('resize', () => {
        if(activeContextMenuEl) closeExplorerContextMenu(false);
    });
}

function mkItem(icon,name,size,fullPath,isDir,onclick,opts){
    const showActions=!(opts&&opts.actions===false);
    const isParent=Boolean(opts&&opts.isParent);
    const sizeBytes=(opts&&typeof opts.sizeBytes==='number')?opts.sizeBytes:undefined;
    const item=document.createElement('div');item.className='fe-item'+(isDir?' is-dir':'');
    item.dataset.path=normalizeDisplayPath(fullPath);
    const iconEl=document.createElement('span');iconEl.className='fe-icon';iconEl.innerHTML=icon;
    const nameEl=document.createElement('span');nameEl.className='fe-name';nameEl.innerText=name;
    const sizeEl=document.createElement('span');sizeEl.className='fe-size';sizeEl.innerText=size;
    item.appendChild(iconEl);item.appendChild(nameEl);item.appendChild(sizeEl);
    if(showActions){
        const aDiv=document.createElement('div');aDiv.className='fe-item-actions';
        // Download action for files
        if(!isDir){
            const dlBtn=document.createElement('button');dlBtn.innerHTML=svgIcon('download', { size: 13 });dlBtn.title='Download';dlBtn.className='fe-download';
            dlBtn.onclick=e=>{e.stopPropagation();downloadFile(fullPath,name,e);};
            aDiv.appendChild(dlBtn);
        }
        // Rename
        const renBtn=document.createElement('button');renBtn.innerHTML=svgIcon('edit', { size: 13 });renBtn.title='Rename';
        renBtn.onclick=e=>{e.stopPropagation();startInlineRename(item,nameEl,fullPath,name);};
        // Delete
        const delBtn=document.createElement('button');delBtn.innerHTML=svgIcon('trash', { size: 13 });delBtn.title='Delete';delBtn.className='fe-delete';
        delBtn.onclick=e=>{e.stopPropagation();startInlineDelete(item,fullPath,name,isDir);};
        // More menu trigger (touch & keyboard accessible)
        const moreBtn=document.createElement('button');moreBtn.innerText='⋯';moreBtn.title='More actions / Open With';moreBtn.className='fe-more-btn';
        moreBtn.setAttribute('aria-label','More actions');
        moreBtn.onclick=e=>{
            e.stopPropagation();
            const r=moreBtn.getBoundingClientRect?moreBtn.getBoundingClientRect():{right:120,bottom:120};
            openExplorerContextMenu(r.right-160, r.bottom+4, {path:fullPath,name,isDir,isParent:false,sizeBytes});
        };
        aDiv.appendChild(renBtn);aDiv.appendChild(delBtn);aDiv.appendChild(moreBtn);
        item.appendChild(aDiv);
    }
    item.tabIndex=0;
    item.onkeydown=e=>{
        if(e.target!==item)return;
        if(e.key==='Enter'||e.key===' '){
            e.preventDefault();
            onclick();
        } else if(e.key==='F10'&&e.shiftKey){
            e.preventDefault();
            const r=item.getBoundingClientRect?item.getBoundingClientRect():{left:120,bottom:120};
            openExplorerContextMenu(r.left+20, r.bottom, {path:fullPath,name,isDir,isParent,sizeBytes});
        }
    };
    item.oncontextmenu=e=>{
        e.preventDefault();
        e.stopPropagation();
        openExplorerContextMenu(e.clientX, e.clientY, {path:fullPath,name,isDir,isParent,sizeBytes});
    };
    item.onclick=onclick;return item;
}

function updateBreadcrumbOverflow(bc){
    if(!bc)return;
    bc.classList.toggle('has-left-overflow', (bc.scrollLeft || 0) > 2);
}

// ===== BREADCRUMB (interactive & editable) =====
function renderBreadcrumb(path){
    const bc=document.getElementById('fe-breadcrumb');if(!bc)return;
    bc.innerHTML='';
    bc.dataset.editing='false';
    const norm=normalizeDisplayPath(path);
    const isWindowsDrive=/^[a-zA-Z]:/.test(norm);
    const segs=norm.split('/').filter(Boolean);
    
    let accum='';
    if(norm.startsWith('/')){
        accum='/';
        const rootSeg=document.createElement('span');
        rootSeg.className='bc-seg'+(segs.length===0?' is-current':'');
        rootSeg.innerText='/';
        rootSeg.title='Jump to /';
        rootSeg.onclick=e=>{e.stopPropagation();requestDir('/');};
        bc.appendChild(rootSeg);
    }
    
    segs.forEach((seg,idx)=>{
        if(idx>0||norm.startsWith('/')){
            const sep=document.createElement('span');
            sep.className='bc-sep';
            sep.innerText='›';
            bc.appendChild(sep);
        }
        if(!accum||accum==='/'){
            accum=(accum==='/'?'/':'')+seg;
        }else{
            accum=accum+'/'+seg;
        }
        if(isWindowsDrive&&idx===0&&!accum.endsWith('/')){
            accum+='/';
        }
        const targetPath=accum;
        const segEl=document.createElement('span');
        const isLast=idx===segs.length-1;
        segEl.className='bc-seg'+(isLast?' is-current':'');
        segEl.innerText=seg;
        segEl.title='Jump to '+targetPath;
        segEl.onclick=e=>{e.stopPropagation();requestDir(targetPath);};
        bc.appendChild(segEl);
    });

    bc.onscroll=()=>updateBreadcrumbOverflow(bc);
    bc.scrollLeft=bc.scrollWidth;
    updateBreadcrumbOverflow(bc);
    requestAnimationFrame(()=>{
        if(bc.dataset.editing==='true')return;
        bc.scrollLeft=bc.scrollWidth;
        updateBreadcrumbOverflow(bc);
    });

    bc.onclick=e=>{if(e.target===bc)editBreadcrumb();};
    bc.ondblclick=()=>{editBreadcrumb();};
}
function editBreadcrumb(){
    const bc=document.getElementById('fe-breadcrumb');if(!bc)return;
    if(bc.dataset.editing==='true')return;
    bc.dataset.editing='true';bc.innerHTML='';
    const inp=document.createElement('input');inp.className='bc-edit-input';inp.value=currentFilePath;
    const hint=document.createElement('span');hint.className='bc-hint';hint.innerHTML=`Enter ${svgIcon('cornerDownLeft', { size: 10 })}`;
    inp.onkeydown=e=>{if(e.key==='Enter'){e.preventDefault();const v=inp.value.trim();if(v)requestDir(v);else renderBreadcrumb(currentFilePath);}if(e.key==='Escape'){renderBreadcrumb(currentFilePath);}};
    inp.onblur=()=>{setTimeout(()=>renderBreadcrumb(currentFilePath),150);};
    bc.appendChild(inp);bc.appendChild(hint);inp.focus();inp.select();
}

// ===== INLINE INPUT (new file/folder) =====
function showInlineInput(type){
    const el=document.getElementById('fe-inline');el.style.display='flex';el.innerHTML='';
    const icon=document.createElement('span');icon.className='inline-icon';icon.innerHTML=type==='dir'?svgIcon('folder', { size: 14 }):svgIcon('langText', { size: 14 });
    const inp=document.createElement('input');inp.placeholder=type==='dir'?'Folder name...':'File name...';
    inp.onkeydown=e=>{
        if(e.key==='Enter'){
            const n=inp.value.trim();
            if(!n)return;
            const p=(currentFilePath.endsWith('/')?currentFilePath:currentFilePath+'/')+n;
            if(!beginFileOp('fs', p))return;
            sendJson({type:'control',action:type==='dir'?'create_dir':'create_file',path:p});
            hideInlineInput();
        }
        if(e.key==='Escape')hideInlineInput();
    };
    el.appendChild(icon);el.appendChild(inp);inp.focus();
}
function hideInlineInput(){const el=document.getElementById('fe-inline');el.style.display='none';el.innerHTML='';}

// ===== INLINE RENAME =====
function startInlineRename(item,nameEl,fullPath,oldName){
    const origText=nameEl.innerText;
    nameEl.style.display='none';
    const inp=document.createElement('input');inp.className='fe-rename-input';inp.value=oldName;
    inp.onkeydown=e=>{
        if(e.key==='Enter'){
            const n=inp.value.trim();
            if(n&&n!==oldName){
                const dir=fullPath.replace(/\\/g,'/').replace(/\/[^/]+$/,'');
                if(beginFileOp('fs', fullPath)){
                    sendJson({type:'control',action:'rename_file',old_path:fullPath,new_path:dir+'/'+n});
                }
            }
            endRename();
        }
        if(e.key==='Escape')endRename();
    };
    inp.onblur=()=>endRename();
    function endRename(){nameEl.style.display='';if(inp.parentNode)inp.remove();}
    item.insertBefore(inp,nameEl.nextSibling);inp.focus();inp.select();
}

// ===== INLINE DELETE =====
function startInlineDelete(item,path,name,isDir){
    // Remove existing actions, show confirm strip
    const acts=item.querySelector('.fe-item-actions');if(acts)acts.style.display='none';
    const c=document.createElement('div');c.className='fe-confirm';
    c.innerHTML=`<span>Delete?</span>`;
    const yes=document.createElement('button');yes.className='fc-yes';yes.innerText='Yes';
    yes.onclick=e=>{
        e.stopPropagation();
        if(!beginFileOp('fs', path))return;
        sendJson({type:'control',action:'delete_file',path});
        c.remove();
        if(acts)acts.style.display='';
    };
    const no=document.createElement('button');no.className='fc-no';no.innerText='No';
    no.onclick=e=>{e.stopPropagation();c.remove();if(acts)acts.style.display='';};
    c.appendChild(yes);c.appendChild(no);
    item.appendChild(c);
}

// ===== TOAST =====
function showToast(msg){
    const el=document.getElementById('fe-toast');el.style.display='flex';
    el.innerHTML=`<span>ℹ ${esc(msg)}</span>`;
    const btn=document.createElement('button');btn.className='toast-close';btn.innerText='×';btn.onclick=()=>{el.style.display='none';};
    el.appendChild(btn);
    setTimeout(()=>{el.style.display='none';},4000);
}

async function handleFileUpload(e){
    const files=Array.from(e.target.files||[]);
    e.target.value='';
    enqueueUploads(files, currentFilePath);
}

function enqueueUploads(files, targetDir){
    const destDir = normalizeDisplayPath(targetDir || currentFilePath);
    for(const f of files||[])uploadQueue.push({ file: f, destDir });
    processUploadQueue();
}

function processUploadQueue(){
    if(uploadActive)return;
    if(!ws || ws.readyState !== 1)return;
    const entry=uploadQueue.shift();
    if(!entry)return;
    if(!tryAcquireFileOp()){uploadQueue.unshift(entry);return;}
    uploadActive=true;
    activeUploadEntry=entry;
    uploadSingleFile(entry);
}

function uploadSingleFile(entry){
    const f = (entry && entry.file) ? entry.file : entry;
    const destDir = normalizeDisplayPath((entry && entry.destDir) || currentFilePath);
    const tid = newTransferId();
    const p=(destDir.endsWith('/')?destDir:destDir+'/')+f.name;
    currentTransferId=tid;
    pendingEditorPath=p;
    armFileOpTimer('upload', f.name);
    const r=new FileReader();
    r.onerror=()=>{
        if(!uploadActive || currentTransferId!==tid) return;
        failFileOp(`failed to read ${f.name}`);
    };
    r.onload=()=>{
        if(!uploadActive || currentTransferId!==tid) return;
        if(!ws || ws.readyState !== 1){
            failFileOp('not connected');
            return;
        }
        armFileOpTimer('upload', f.name);
        pendingFileBytes=new Uint8Array(r.result);
        showToast(`Uploading ${f.name}...`);
        sendJson({type:'control',action:'prepare_upload',path:p,transfer_id:tid});
    };
    r.readAsArrayBuffer(f);
}

function initDragAndDrop(){
    const fe=document.getElementById('file-explorer');
    if(!fe||fe.dataset.dndInit)return;
    fe.dataset.dndInit='true';
    ['dragenter','dragover'].forEach(n=>fe.addEventListener(n,e=>{e.preventDefault();e.stopPropagation();fe.classList.add('drag-active');}));
    ['dragleave','drop'].forEach(n=>fe.addEventListener(n,e=>{e.preventDefault();e.stopPropagation();fe.classList.remove('drag-active');}));
    fe.addEventListener('drop',e=>{
        const files=e.dataTransfer?.files;
        if(files&&files.length){
            enqueueUploads(Array.from(files), currentFilePath);
        }
    });
}

function shellQuotePosix(val){
    return "'" + String(val == null ? '' : val).replace(/'/g, "'\\''") + "'";
}

let mcpHttpInfo = null;

function deriveRelayHttpBase(serverVal){
    try {
        const normalized = String(serverVal || '').replace(/^wss:/i, 'https:').replace(/^ws:/i, 'http:');
        return new URL(normalized).origin;
    } catch (e) {
        return location.origin;
    }
}

function renderShareMcpHttp(){
    const badge = document.getElementById('share-mcp-http-badge');
    const disabledBox = document.getElementById('share-mcp-http-disabled');
    const activeBox = document.getElementById('share-mcp-http-active');
    const warnBox = document.getElementById('share-mcp-http-warning');
    const metaEl = document.getElementById('share-mcp-http-meta');
    if(!badge || !disabledBox || !activeBox) return;

    const info = mcpHttpInfo;
    if(!info || !info.enabled){
        badge.className = 'share-mcp-badge share-mcp-badge-off';
        if(info && info.configured && info.relay_supported === false){
            badge.className = 'share-mcp-badge share-mcp-badge-warn';
            badge.textContent = 'Unsupported';
            disabledBox.innerHTML = 'Host enabled <code>--mcp-http-plaintext</code>, but the connected relay does not support <code>/mcp-plaintext</code>. Upgrade the relay binary to enable Remote MCP HTTP.';
        } else if(info && info.revoked){
            badge.textContent = 'Revoked';
            disabledBox.innerHTML = 'Remote MCP HTTP token has been revoked for this session.';
        } else if(info && info.expired){
            badge.textContent = 'Expired';
            disabledBox.innerHTML = 'Remote MCP HTTP token has expired. Restart host with <code>--mcp-http-plaintext</code> to issue a new token.';
        } else {
            badge.textContent = 'Disabled';
            disabledBox.innerHTML = 'Opt-in endpoint is off for this session. Restart host with <code>--mcp-http-plaintext</code> (read-only default; add <code>--mcp-http-write</code> or <code>--allow-exec</code> as needed) to enable browser-based AI connectors.';
        }
        disabledBox.style.display = 'block';
        activeBox.style.display = 'none';
        return;
    }

    const serverVal = document.getElementById('server').value || (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws-rmte';
    const base = deriveRelayHttpBase(serverVal);
    const perSessionUrl = `${base}/mcp-plaintext/${info.mcp_id}`;
    const staticUrl = `${base}/mcp-plaintext`;
    const bearerHeader = `Authorization: Bearer ${info.token}`;
    const compositeToken = info.composite_token || `rmte_mcp_${info.mcp_id}.${info.token}`;

    const uInp = document.getElementById('share-mcp-http-url');
    const bInp = document.getElementById('share-mcp-http-bearer');
    const sInp = document.getElementById('share-mcp-http-static-url');
    const cInp = document.getElementById('share-mcp-http-composite');
    if(uInp) uInp.value = perSessionUrl;
    if(bInp) bInp.value = bearerHeader;
    if(sInp) sInp.value = staticUrl;
    if(cInp) cInp.value = compositeToken;

    const caps = ['Read-only'];
    if(info.allow_write) caps.push('Write');
    if(info.allow_exec) caps.push('Exec');
    badge.textContent = info.allow_exec ? 'Plaintext + Exec' : (info.allow_write ? 'Plaintext + Write' : 'Plaintext (RO)');
    badge.className = 'share-mcp-badge ' + (info.allow_exec ? 'share-mcp-badge-danger' : 'share-mcp-badge-warn');

    if(warnBox){
        if(info.allow_exec){
            warnBox.className = 'share-mcp-warning danger';
            warnBox.innerHTML = '<strong>Plaintext at relay + Shell Exec active:</strong> combining <code>--mcp-http-plaintext</code> with <code>--allow-exec</code> gives the relay operator (and anyone holding this token) full OS-user shell control outside the file path jail. Use only on a relay you control.';
        } else {
            warnBox.className = 'share-mcp-warning';
            warnBox.innerHTML = '<strong>Plaintext at relay:</strong> the relay can read and modify MCP requests and responses on this channel. Only use with a trusted relay (never on untrusted community relays).';
        }
    }

    if(metaEl){
        const expiryText = info.expires_at ? `Expires: ${new Date(info.expires_at).toLocaleString()}` : 'TTL: session lifetime';
        metaEl.textContent = `Capabilities: ${caps.join(', ')} · Path-jailed to host --dir · ${expiryText}`;
    }

    disabledBox.style.display = 'none';
    activeBox.style.display = 'block';
}

function copyMcpHttpField(inputId, btnId){
    const inp = document.getElementById(inputId);
    if(!inp) return;
    copyToClip(inp.value, document.getElementById(btnId));
}

function toggleShareModal(show){
    const m=document.getElementById('share-modal');
    if(!m)return;
    const isVisible=m.style.display==='flex';
    const nextShow=typeof show==='boolean'?show:!isVisible;
    m.style.display=nextShow?'flex':'none';
    if(nextShow){
        const serverVal=document.getElementById('server').value||(location.protocol==='https:'?'wss://':'ws://')+location.host+'/ws-rmte';
        const sid=document.getElementById('sessionId').value;
        const creds=getSessionCredentials(sid);
        const pass=document.getElementById('password').value||(creds?creds.password:'')||'';
        const url=new URL(window.location.href);
        url.hash='';
        url.searchParams.set('server',serverVal);
        if(sid)url.searchParams.set('session',sid);
        // Password goes in the URL fragment (#pass=...): browsers never send it to the relay.
        if(pass)url.hash=new URLSearchParams({pass}).toString();
        const webLink=url.toString();
        const linkInp=document.getElementById('share-link-input');
        if(linkInp)linkInp.value=webLink;

        const qServer=shellQuotePosix(serverVal);
        const qSid=shellQuotePosix(sid);
        const qPass=shellQuotePosix(pass||'<your-password>');

        const cliCmd=`rmte join --server-relay=${qServer} --id=${qSid} --pass=${qPass}`;
        const cliInp=document.getElementById('share-cli-input');
        if(cliInp)cliInp.value=cliCmd;

        const mcpObj = {
            command: "rmte",
            args: ["mcp", `--server-relay=${serverVal}`, `--id=${sid}`, `--pass=${pass||'<your-password>'}`]
        };
        const mcpInp = document.getElementById('share-mcp-input');
        if(mcpInp) mcpInp.value = JSON.stringify(mcpObj);

        const execCmd = `rmte exec --server-relay=${qServer} --id=${qSid} --pass=${qPass} -- '<command>'`;
        const execInp = document.getElementById('share-exec-input');
        if(execInp) execInp.value = execCmd;

        renderShareMcpHttp();
        if(ws && ws.readyState === WebSocket.OPEN){
            sendJson({type:'control',action:'get_mcp_http_info'});
        }
    }
}

function copyWebLink(){
    const inp=document.getElementById('share-link-input');
    if(!inp)return;
    copyToClip(inp.value,document.getElementById('copy-web-link-btn'));
}

function copyCliCmd(){
    const inp=document.getElementById('share-cli-input');
    if(!inp)return;
    copyToClip(inp.value,document.getElementById('copy-cli-cmd-btn'));
}

function copyMcpConfig(){
    const inp=document.getElementById('share-mcp-input');
    if(!inp)return;
    copyToClip(inp.value,document.getElementById('copy-mcp-btn'));
}

function copyExecCmd(){
    const inp=document.getElementById('share-exec-input');
    if(!inp)return;
    copyToClip(inp.value,document.getElementById('copy-exec-btn'));
}

function copyToClip(text,btn){
    const flash=()=>{
        if(!btn)return;
        const old=btn.innerHTML;
        btn.innerHTML=`${svgIcon('check', { size: 12 })}<span>Copied!</span>`;
        btn.classList.add('copied');
        setTimeout(()=>{btn.innerHTML=old;btn.classList.remove('copied');},2000);
    };
    // Works on HTTP (non-secure) origins where navigator.clipboard is unavailable.
    const legacyCopy=()=>{
        try{
            const ta=document.createElement('textarea');
            ta.value=text;
            ta.setAttribute('readonly','');
            ta.style.cssText='position:fixed;top:-1000px;left:-1000px;opacity:0;';
            document.body.appendChild(ta);
            ta.select();
            ta.setSelectionRange(0,text.length);
            const ok=document.execCommand('copy');
            document.body.removeChild(ta);
            return ok;
        }catch(e){return false;}
    };
    if(navigator.clipboard&&window.isSecureContext){
        navigator.clipboard.writeText(text).then(flash).catch(()=>{if(!legacyCopy())prompt('Copy text:',text);});
    } else if(legacyCopy()){
        flash();
    } else {
        prompt('Copy text:',text);
    }
}

function copyShareableLink(){
    toggleShareModal(true);
}

function toggleHelpModal(){
    const m=document.getElementById('help-modal');
    if(!m)return;
    m.style.display=m.style.display==='none'?'flex':'none';
}

// ===== CONFIRM MODAL =====
let confirmQueue=[], confirmActive=null, confirmReturnFocus=null;
function handleConfirmTrap(e){
    if(!confirmActive || e.key !== 'Tab') return;
    const modal = document.getElementById('confirm-modal');
    if(!modal) return;
    const focusables = [document.getElementById('confirm-cancel'), document.getElementById('confirm-ok')].filter(Boolean);
    if(focusables.length === 0) return;
    const idx = focusables.indexOf(document.activeElement);
    e.preventDefault();
    if(e.shiftKey){
        const prev = idx <= 0 ? focusables[focusables.length - 1] : focusables[idx - 1];
        prev.focus();
    } else {
        const next = idx < 0 || idx >= focusables.length - 1 ? focusables[0] : focusables[idx + 1];
        next.focus();
    }
}
function pumpConfirmQueue(){
    if(confirmActive || confirmQueue.length === 0) return;
    const next = confirmQueue.shift();
    const modal = document.getElementById('confirm-modal');
    if(!modal){
        next.resolve(window.confirm(next.message));
        pumpConfirmQueue();
        return;
    }
    confirmActive = next;
    confirmReturnFocus = document.activeElement || null;
    const opts = next.opts || {};
    document.getElementById('confirm-title').textContent=opts.title||'Confirm';
    document.getElementById('confirm-message').textContent=next.message;
    const ok=document.getElementById('confirm-ok'),cancel=document.getElementById('confirm-cancel');
    ok.textContent=opts.okText||'Confirm';
    cancel.textContent=opts.cancelText||'Cancel';
    ok.classList.toggle('danger',!!opts.danger);
    ok.disabled = true;
    cancel.disabled = true;
    modal.style.display='flex';
    modal.addEventListener('keydown', handleConfirmTrap);
    setTimeout(() => {
        if(confirmActive !== next) return;
        ok.disabled = false;
        cancel.disabled = false;
        const focusTarget = opts.danger ? cancel : ok;
        if(focusTarget && focusTarget.focus) focusTarget.focus();
    }, 80);
}
function uiConfirm(message,opts){
    const modal=document.getElementById('confirm-modal');
    if(!modal)return Promise.resolve(window.confirm(message));
    return new Promise(resolve=>{
        confirmQueue.push({ message, opts: opts||{}, resolve });
        pumpConfirmQueue();
    });
}
function closeConfirm(result){
    if(!confirmActive) return;
    const modal=document.getElementById('confirm-modal');
    if(modal){
        modal.style.display='none';
        modal.removeEventListener('keydown', handleConfirmTrap);
    }
    const prevFocus = confirmReturnFocus;
    confirmReturnFocus = null;
    const cur = confirmActive;
    confirmActive = null;
    if(prevFocus && prevFocus.focus && prevFocus !== document.body){
        try { prevFocus.focus(); } catch(e){}
    }
    if(cur) cur.resolve(result);
    pumpConfirmQueue();
}

// ===== PRESENCE + CHAT =====
function appendPresenceUserItem(list, name, tid, isBot, isSelf){
    const tabLabel = String(tid) === '255' ? 'Lobby' : 'Tab ' + tid;
    const iconHtml = isBot ? '<span class="user-bot-badge" title="AI Agent">🤖</span>' : '<span class="dot"></span>';
    const selfTag = isSelf ? ' <span class="user-self-tag">(You)</span>' : '';
    const item = document.createElement('div');
    item.className = 'user-item' + (isBot ? ' is-bot' : '') + (isSelf ? ' is-self' : '');
    item.innerHTML = `${iconHtml}<span class="user-name">${esc(name)}${selfTag}</span><span class="user-tab-badge">${esc(tabLabel)}</span>`;
    list.appendChild(item);
}

function updatePresence(tabs, botViewers, viewers){
    document.querySelectorAll('.tab-subtext').forEach(el=>el.innerText='');
    Object.keys(tabs||{}).forEach(tid=>{const s=document.getElementById('tab-subtext-'+tid);if(s&&tabs[tid]&&tabs[tid].length)s.innerText=tabs[tid].join(', ');});
    const list=document.getElementById('users-list');list.innerHTML='';
    let peerCount = 0;
    let botCount = 0;
    const selfName = (myUsername || '').trim();
    const bots = new Set(botViewers || []);
    if(Array.isArray(viewers)){
        const peerIds = new Set();
        const botIds = new Set();
        viewers.forEach(v=>{
            const vid = (v&&v.id ? String(v.id) : '').trim();
            const trimmed = (v&&v.name ? String(v.name) : vid).trim();
            const tid = v && v.tab_id !== undefined ? v.tab_id : '255';
            const isBot = Boolean((v && v.is_bot) || bots.has(trimmed));
            const isSelf = Boolean(vid && vid === myViewerId);
            appendPresenceUserItem(list, trimmed, tid, isBot, isSelf);
            if(isBot){
                if(vid) botIds.add(vid);
                else if(trimmed) botCount++;
            } else if(vid){
                if(!isSelf) peerIds.add(vid);
            } else if(trimmed) {
                peerCount++;
            }
        });
        peerCount += peerIds.size;
        botCount += botIds.size;
    } else {
        let skippedSelf = false;
        Object.keys(tabs||{}).forEach(tid=>(tabs[tid]||[]).forEach(name=>{
            const trimmed = (name || '').trim();
            const isBot = bots.has(trimmed);
            let isSelf = false;
            if(!isBot && !skippedSelf && selfName && trimmed === selfName){
                skippedSelf = true;
                isSelf = true;
            }
            appendPresenceUserItem(list, trimmed, tid, isBot, isSelf);
            if(trimmed){
                if(isBot){
                    botCount++;
                } else if(!isSelf){
                    peerCount++;
                }
            }
        }));
    }
    const collabBadge = document.getElementById('collab-badge-top');
    if(collabBadge){
        if(peerCount > 0){
            collabBadge.innerText = peerCount > 99 ? '99+' : peerCount;
            collabBadge.style.display = 'inline-flex';
            collabBadge.title = `${peerCount} active collaborator(s)` + (botCount > 0 ? ` (+${botCount} AI agent)` : '');
        } else {
            collabBadge.style.display = 'none';
            collabBadge.title = botCount > 0 ? `${botCount} AI agent(s) active` : '';
        }
    }
    activePeerCount = peerCount;
    updateOverflowBadge();
}
function saveLayoutState(){
    try {
        const sid = (document.getElementById('sessionId')?.value || sessionStorage.getItem('rmte_active_session') || '').trim();
        if(!sid) return;
        const wsEl = document.getElementById('workspace');
        const state = {
            fileManagerOpen: Boolean(fileManagerOpen),
            sidebarCollapsed: wsEl ? wsEl.classList.contains('sidebar-collapsed') : false,
            currentSidebarTab: currentSidebarTab || 'collab'
        };
        sessionStorage.setItem('rmte_layout_' + sid, JSON.stringify(state));
    } catch(e) {}
}

function restoreLayoutState(){
    try {
        const sid = (document.getElementById('sessionId')?.value || sessionStorage.getItem('rmte_active_session') || '').trim();
        if(!sid) return;
        const raw = sessionStorage.getItem('rmte_layout_' + sid);
        if(!raw) return;
        const state = JSON.parse(raw);
        const isMobile = window.innerWidth <= 768;
        if(!isMobile && typeof state.fileManagerOpen === 'boolean' && state.fileManagerOpen !== fileManagerOpen){
            toggleFileManager(state.fileManagerOpen);
        }
        const wsEl = document.getElementById('workspace');
        if(!isMobile && wsEl){
            if(state.sidebarCollapsed){
                closeSidebarDrawer();
            } else if(state.currentSidebarTab){
                wsEl.classList.remove('sidebar-collapsed');
                switchSidebarTab(state.currentSidebarTab);
            }
        }
    } catch(e) {}
}

function formatChatTime(d){
    const dt = (d && typeof d.getHours === 'function') ? d : new Date();
    return String(dt.getHours()).padStart(2, '0') + ':' + String(dt.getMinutes()).padStart(2, '0');
}
function handleChatKey(e){if(e.key==='Enter')sendChatMessage();}
function sendChatMessage(){
    const i=document.getElementById('chat-input'),t=(i.value||'').trim();
    if(!t)return;
    if(!ws || ws.readyState !== 1 || !isConnected){
        showToast('Not connected — message not sent');
        if(i && i.focus) i.focus();
        return;
    }
    const msgId='cmsg-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,7);
    sendJson({type:'control',action:'chat',id:msgId,viewer_id:myViewerId,sender:myUsername,message:t,time:formatChatTime(new Date())});
    i.value='';
}
function appendChat(sender,msg,time,opts){
    const c=document.getElementById('chat-messages');
    if(!c)return;
    const o = (opts && (opts.tagName || opts.nodeType)) ? { beforeEl: opts } : (opts || {});
    const empty=c.querySelector('.chat-empty-state');
    if(empty)empty.remove();

    const isSelf = Boolean(o.viewerId ? (o.viewerId === myViewerId) : (sender === myUsername));
    const el=document.createElement('div');
    el.className=`chat-msg ${isSelf?'self':'other'}`;
    if(o.id) el.dataset.chatId = String(o.id);
    el.dataset.chatKey = `${time||''}|${sender||''}|${msg||''}`;
    el.innerHTML=`
        <div class="chat-msg-header">
            <span class="chat-msg-sender${isSelf?' self':''}">${esc(sender)}</span>
            <span class="chat-msg-time">${esc(time||'')}</span>
        </div>
        <div class="chat-msg-body">${esc(msg)}</div>
    `;
    if(o.beforeEl){
        c.insertBefore(el, o.beforeEl);
        while(c.children.length > MAX_LOG_DOM_ITEMS){
            const first = c.children[0];
            if(!first || first === el) break;
            first.remove();
        }
    } else {
        c.appendChild(el);
        while(c.children.length > MAX_LOG_DOM_ITEMS){
            const first = c.children[0];
            if(!first) break;
            first.remove();
        }
        c.scrollTop=c.scrollHeight;
    }

    const wsEl=document.getElementById('workspace');
    const isSidebarHidden=wsEl&&wsEl.classList.contains('sidebar-collapsed');
    if(!o.quiet && !isSelf && (currentSidebarTab!=='chat'||isSidebarHidden)){
        unreadChatCount++;
        const badge=document.getElementById('chat-badge');
        if(badge){
            badge.innerText=unreadChatCount>99?'99+':unreadChatCount;
            badge.style.display='inline-block';
        }
        const topBadge=document.getElementById('chat-badge-top');
        if(topBadge){
            topBadge.innerText=unreadChatCount>99?'99+':unreadChatCount;
            topBadge.style.display='inline-flex';
        }
        updateOverflowBadge();
    }
}

// ===== UI =====
let currentSidebarTab = 'collab';
let eventsLog = [];
let unreadActivityCount = 0;
let unreadChatCount = 0;

function switchSidebarTab(tabName){
    currentSidebarTab = tabName;
    ['collab','chat','activity'].forEach(t => {
        const btn = document.getElementById('sb-tab-' + t);
        if(btn) btn.classList.toggle('active', t === tabName);
    });
    const uSec = document.getElementById('users-section');
    const cSec = document.getElementById('chat-section');
    const aSec = document.getElementById('activity-section');
    if(uSec) uSec.style.display = tabName === 'collab' ? 'flex' : 'none';
    if(cSec) cSec.style.display = tabName === 'chat' ? 'flex' : 'none';
    if(aSec) aSec.style.display = tabName === 'activity' ? 'flex' : 'none';
    
    const collabBtn = document.getElementById('toggle-sidebar-btn');
    const chatBtn = document.getElementById('toggle-chat-btn');
    const actBtn = document.getElementById('toggle-activity-btn');
    const isCollapsed = document.getElementById('workspace').classList.contains('sidebar-collapsed');
    if(collabBtn) collabBtn.classList.toggle('active', !isCollapsed && tabName === 'collab');
    if(chatBtn) chatBtn.classList.toggle('active', !isCollapsed && tabName === 'chat');
    if(actBtn) actBtn.classList.toggle('active', !isCollapsed && tabName === 'activity');

    if(tabName === 'activity'){
        unreadActivityCount = 0;
        const b = document.getElementById('activity-badge');
        if(b) b.style.display = 'none';
        const tb = document.getElementById('activity-badge-top');
        if(tb) tb.style.display = 'none';
        const al = document.getElementById('activity-list');
        if(al){
            al.scrollTop = al.scrollHeight;
            requestAnimationFrame(() => { al.scrollTop = al.scrollHeight; });
        }
    }
    if(tabName === 'chat'){
        unreadChatCount = 0;
        const b = document.getElementById('chat-badge');
        if(b) b.style.display = 'none';
        const tb = document.getElementById('chat-badge-top');
        if(tb) tb.style.display = 'none';
        const ci = document.getElementById('chat-input');
        if(ci) setTimeout(() => ci.focus(), 60);
    }
    saveLayoutState();
    updateOverflowBadge();
    updateDrawerBackdrop();
    setTimeout(refitActive, 50);
}

function toggleSidebar(preferredTab){
    const ws = document.getElementById('workspace');
    const sb = document.getElementById('users-sidebar');
    const isMobile = window.innerWidth <= 768;
    if(!preferredTab) preferredTab = 'collab';

    if(isMobile){
        const isOpen = sb && sb.classList.contains('drawer-open');
        if(!isOpen){
            if(sb) sb.classList.add('drawer-open');
            if(ws) ws.classList.remove('sidebar-collapsed');
            switchSidebarTab(preferredTab);
        } else if(currentSidebarTab === preferredTab){
            if(sb) sb.classList.remove('drawer-open');
            if(ws) ws.classList.add('sidebar-collapsed');
            const collabBtn = document.getElementById('toggle-sidebar-btn');
            const chatBtn = document.getElementById('toggle-chat-btn');
            const actBtn = document.getElementById('toggle-activity-btn');
            if(collabBtn) collabBtn.classList.remove('active');
            if(chatBtn) chatBtn.classList.remove('active');
            if(actBtn) actBtn.classList.remove('active');
        } else {
            switchSidebarTab(preferredTab);
        }
    } else {
        const isCollapsed = ws.classList.contains('sidebar-collapsed');
        if(isCollapsed){
            ws.classList.remove('sidebar-collapsed');
            switchSidebarTab(preferredTab);
        } else if(currentSidebarTab === preferredTab){
            ws.classList.add('sidebar-collapsed');
            const collabBtn = document.getElementById('toggle-sidebar-btn');
            const chatBtn = document.getElementById('toggle-chat-btn');
            const actBtn = document.getElementById('toggle-activity-btn');
            if(collabBtn) collabBtn.classList.remove('active');
            if(chatBtn) chatBtn.classList.remove('active');
            if(actBtn) actBtn.classList.remove('active');
        } else {
            switchSidebarTab(preferredTab);
        }
    }
    updateOverflowBadge();
    updateDrawerBackdrop();
    saveLayoutState();
    setTimeout(refitActive, 200);
}

// ── Topbar Overflow Menu for Mobile (<= 640px) ──
function toggleOverflowMenu(force){
    const menu = document.getElementById('topbar-overflow-menu');
    const btn = document.getElementById('topbar-overflow-btn');
    overflowMenuOpen = typeof force === 'boolean' ? force : !overflowMenuOpen;
    if(menu) menu.style.display = overflowMenuOpen ? 'flex' : 'none';
    if(btn) btn.classList.toggle('active', overflowMenuOpen);
    if(overflowMenuOpen) updateOverflowBadge();
}

function handleOverflowAction(action){
    toggleOverflowMenu(false);
    switch(action){
        case 'collab':
            toggleSidebar('collab');
            break;
        case 'activity':
            toggleSidebar('activity');
            break;
        case 'share':
            toggleShareModal(true);
            break;
        case 'help':
            toggleHelpModal();
            break;
        case 'theme':
            toggleTheme();
            break;
        case 'fullscreen':
            toggleAppFullscreen();
            break;
        case 'disconnect':
            disconnectSession();
            break;
    }
}

function updateOverflowBadge(){
    const ovBadge = document.getElementById('overflow-badge-top');
    const collabBadge = document.getElementById('collab-badge-overflow');
    const actBadge = document.getElementById('activity-badge-overflow');

    const collabCount = activePeerCount || 0;
    const actCount = unreadActivityCount || 0;

    if(collabBadge){
        collabBadge.innerText = collabCount > 99 ? '99+' : collabCount;
        collabBadge.style.display = collabCount > 0 ? 'inline-flex' : 'none';
    }
    if(actBadge){
        actBadge.innerText = actCount > 99 ? '99+' : actCount;
        actBadge.style.display = actCount > 0 ? 'inline-flex' : 'none';
    }
    if(ovBadge){
        // Badge on ⋮ only indicates unread notifications
        if(actCount > 0){
            ovBadge.innerText = actCount > 99 ? '99+' : actCount;
            ovBadge.style.display = 'inline-flex';
        } else {
            ovBadge.style.display = 'none';
        }
    }
}

function createActivityItem(evt){
    const it = document.createElement('div');
    it.className = 'activity-item';
    const typeClass = (evt.type || 'INFO').replace(/[^a-zA-Z0-9_]/g, '');
    it.innerHTML = `
        <div class="activity-item-header">
            <span class="activity-type ${esc(typeClass)}">${esc(evt.type || 'EVENT')}</span>
            <span class="activity-time">${esc(evt.time || '')}</span>
        </div>
        <div class="activity-msg">${esc(evt.message || '')}</div>
    `;
    return it;
}

function appendActivityLog(evt){
    if(!evt) return;
    eventsLog.push(evt);
    if(eventsLog.length > MAX_LOG_DOM_ITEMS){
        eventsLog.splice(0, eventsLog.length - MAX_LOG_DOM_ITEMS);
    }
    const list = document.getElementById('activity-list');
    if(list){
        list.appendChild(createActivityItem(evt));
        while(list.children.length > MAX_LOG_DOM_ITEMS){
            const first = list.children[0];
            if(!first) break;
            first.remove();
        }
        list.scrollTop = list.scrollHeight;
    }

    const ws = document.getElementById('workspace');
    const isSidebarHidden = ws && ws.classList.contains('sidebar-collapsed');
    if(currentSidebarTab !== 'activity' || isSidebarHidden){
        unreadActivityCount++;
        const badge = document.getElementById('activity-badge');
        if(badge){
            badge.innerText = unreadActivityCount > 99 ? '99+' : unreadActivityCount;
            badge.style.display = 'inline-block';
        }
        const topBadge = document.getElementById('activity-badge-top');
        if(topBadge){
            topBadge.innerText = unreadActivityCount > 99 ? '99+' : unreadActivityCount;
            topBadge.style.display = 'inline-flex';
        }
        updateOverflowBadge();
    }
}

function renderActivityHistory(events){
    eventsLog = (events || []).slice(-MAX_LOG_DOM_ITEMS);
    const list = document.getElementById('activity-list');
    if(!list) return;
    list.innerHTML = '';
    eventsLog.forEach(evt => list.appendChild(createActivityItem(evt)));
    list.scrollTop = list.scrollHeight;
}

function exportActivityLog(){
    if(!eventsLog.length){
        showToast('No events logged yet');
        return;
    }
    const lines = eventsLog.map(e => `[${e.date || e.time}] [${e.type || 'EVENT'}] [${e.user || 'system'}] ${e.message || ''}`);
    const blob = new Blob([lines.join('\n')], {type: 'text/plain'});
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    const sid = document.getElementById('sessionId').value || 'session';
    a.download = `rmte-${sid}.log`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    showToast('Activity log exported!');
}
async function disconnectSession(){
    const dirtyTabs = Object.values(editorTabs).filter(et => isEditorDirty(et));
    if(isConnected || reconnectTimer || dirtyTabs.length > 0){
        let msg = 'Disconnect from this session?';
        if(dirtyTabs.length > 0){
            const names = dirtyTabs.slice(0, 5).map(t => basename(t.path)).join(', ');
            const extra = dirtyTabs.length > 5 ? ` (+${dirtyTabs.length - 5} more)` : '';
            msg = `Unsaved changes in ${names}${extra} will be lost. Disconnect from this session?`;
        }
        const ok = await uiConfirm(msg, { title: 'Disconnect Session', okText: 'Disconnect', danger: true });
        if(!ok) return;
    }
    manualDisconnect=true;
    hasCompletedAuth=false;
    hostConnected=false;
    terminalDisconnectError=null;
    clearReconnectTimer();
    stopPing();
    const sid=document.getElementById('sessionId').value||sessionStorage.getItem('rmte_active_session');
    if(sid)clearSessionAutoconnect(sid);
    if(ws){
        const oldWs=ws;
        ws=null;
        detachSocketHandlers(oldWs);
        try{oldWs.close();}catch(e){}
    }
    location.reload();
}
function showError(m){const e=document.getElementById('setup-error');e.style.display='block';e.innerText=m;}
function hideError(){document.getElementById('setup-error').style.display='none';}

// ===== JOIN MODAL (first-time display name prompt) =====
function showJoinModal(){
    const m=document.getElementById('join-modal');
    if(!m)return;
    const sid=document.getElementById('sessionId').value;
    const lbl=document.getElementById('join-session-label');
    if(lbl)lbl.innerText=sid;
    const inp=document.getElementById('join-name-input');
    if(inp)inp.value=document.getElementById('username').value||'';
    const err=document.getElementById('join-error');
    if(err)err.style.display='none';
    m.style.display='flex';
    if(inp)setTimeout(()=>inp.focus(),30);
}
function closeJoinModal(){
    const m=document.getElementById('join-modal');
    if(m)m.style.display='none';
}
function submitJoinModal(){
    const inp=document.getElementById('join-name-input');
    const name=(inp?inp.value:'').trim();
    if(!name){
        const err=document.getElementById('join-error');
        if(err){err.innerText='Please enter a display name';err.style.display='block';}
        if(inp)inp.focus();
        return;
    }
    saveUsername(name);
    document.getElementById('username').value=name;
    closeJoinModal();
    connect();
}

// Reads #pass=... from the URL fragment, then wipes the fragment from the
// address bar and browser history so the password never lingers.
function consumeHashPassword(){
    const raw=window.location.hash.slice(1);
    if(!raw)return '';
    const pass=new URLSearchParams(raw).get('pass')||'';
    history.replaceState(null,'',window.location.pathname+window.location.search);
    return pass;
}

// ── App Fullscreen Mode (Desktop & Mobile) ──
function isFullscreenSupported() {
    const doc = document;
    const root = document.documentElement;
    if (doc.fullscreenEnabled !== undefined) {
        return Boolean(doc.fullscreenEnabled);
    }
    if (doc.webkitFullscreenEnabled !== undefined) {
        return Boolean(doc.webkitFullscreenEnabled);
    }
    return Boolean(root.requestFullscreen || root.webkitRequestFullscreen);
}

function toggleAppFullscreen() {
    if (!isFullscreenSupported()) {
        showToast('Fullscreen mode is not supported on this device/browser');
        return;
    }
    if (!document.fullscreenElement && !document.webkitFullscreenElement) {
        const root = document.documentElement;
        const req = root.requestFullscreen || root.webkitRequestFullscreen || root.mozRequestFullScreen || root.msRequestFullscreen;
        if (req) {
            try {
                const p = req.call(root);
                if (p && typeof p.catch === 'function') {
                    p.catch(err => {
                        console.warn('Fullscreen request failed:', err);
                    });
                }
            } catch (err) {
                console.warn('Fullscreen request error:', err);
            }
        }
    } else {
        const exit = document.exitFullscreen || document.webkitExitFullscreen || document.mozCancelFullScreen || document.msExitFullscreen;
        if (exit) {
            try {
                const p = exit.call(document);
                if (p && typeof p.catch === 'function') {
                    p.catch(err => {
                        console.warn('Exit fullscreen failed:', err);
                    });
                }
            } catch (err) {
                console.warn('Exit fullscreen error:', err);
            }
        }
    }
}

function updateFullscreenUI(skipRefit) {
    const supported = isFullscreenSupported();
    const btn = document.getElementById('fullscreen-btn');
    const ovItem = document.getElementById('overflow-fullscreen-item');

    if (!supported) {
        if (btn) btn.style.display = 'none';
        if (ovItem) ovItem.style.display = 'none';
        return;
    }

    const isFs = Boolean(document.fullscreenElement || document.webkitFullscreenElement);
    const icon = document.getElementById('fullscreen-icon');
    const ovIcon = document.getElementById('overflow-fullscreen-icon');
    const ovText = document.getElementById('overflow-fullscreen-text');

    const enterPath = 'M8 3H5a2 2 0 0 0-2 2v3m18 0V5a2 2 0 0 0-2-2h-3m0 18h3a2 2 0 0 0 2-2v-3M3 16v3a2 2 0 0 0 2 2h3';
    const exitPath = 'M8 3v3a2 2 0 0 1-2 2H3m18 0h-3a2 2 0 0 1-2-2V3m0 18v-3a2 2 0 0 1 2-2h3M3 16h3a2 2 0 0 1 2 2v3';

    const pData = isFs ? exitPath : enterPath;
    const title = isFs ? 'Exit Fullscreen' : 'Toggle Fullscreen';

    if (btn) {
        btn.title = title;
        btn.setAttribute('aria-label', title);
        btn.classList.toggle('active', isFs);
    }
    if (icon) {
        const p = icon.querySelector('path');
        if (p) p.setAttribute('d', pData);
    }
    if (ovIcon) {
        const p = ovIcon.querySelector('path');
        if (p) p.setAttribute('d', pData);
    }
    if (ovText) {
        ovText.textContent = isFs ? 'Exit Fullscreen' : 'Fullscreen';
    }

    if (!skipRefit) {
        setTimeout(() => {
            refitActive();
            if (typeof activeEditorTab !== 'undefined' && activeEditorTab && editorTabs[activeEditorTab] && editorTabs[activeEditorTab].cm) {
                try { editorTabs[activeEditorTab].cm.refresh(); } catch(e){}
            }
        }, 150);
    }
}

document.addEventListener('fullscreenchange', () => updateFullscreenUI(false));
document.addEventListener('webkitfullscreenchange', () => updateFullscreenUI(false));

let windowResizeTimer = null;
window.addEventListener('resize', () => {
    if(windowResizeTimer) clearTimeout(windowResizeTimer);
    windowResizeTimer = setTimeout(() => {
        windowResizeTimer = null;
        refitActive();
    }, 100);
});
function isOpenModalPresent(){
    return Array.from(document.querySelectorAll('.modal-overlay')).some(m => {
        if(!m || m.style.display === 'none') return false;
        if(typeof getComputedStyle === 'function') return getComputedStyle(m).display !== 'none';
        return true;
    });
}
function isTerminalElementFocused(){
    const el = document.activeElement;
    return Boolean(el && el.closest && el.closest('.xterm'));
}
function isEditorElementFocused(){
    const el = document.activeElement;
    if(!el) return false;
    return Boolean((el.closest && el.closest('.CodeMirror')) || (el.classList && el.classList.contains('editor-textarea')));
}
function isNonWorkbenchInputFocused(){
    const el = document.activeElement;
    if(!el) return false;
    if(el.closest && (el.closest('.CodeMirror') || el.closest('.xterm'))) return false;
    if(el.classList && (el.classList.contains('editor-textarea') || el.classList.contains('xterm-helper-textarea'))) return false;
    const tag = (el.tagName || '').toLowerCase();
    return tag === 'input' || tag === 'textarea' || tag === 'select' || Boolean(el.isContentEditable);
}

window.addEventListener('DOMContentLoaded',async()=>{
    applyTheme(getSavedTheme());
    // Register global shortcuts, click dismissers, and resizers immediately so config/URL fetches never gate them.
    document.addEventListener('keydown', e => {
        if(e.key === 'Escape'){
            const jm = document.getElementById('join-modal');
            if(jm && jm.style.display !== 'none') closeJoinModal();
            const cf = document.getElementById('confirm-modal');
            if(cf && cf.style.display !== 'none') closeConfirm(false);
            const hm = document.getElementById('help-modal');
            if(hm && hm.style.display !== 'none') toggleHelpModal();
            const sm = document.getElementById('share-modal');
            if(sm && sm.style.display !== 'none') toggleShareModal(false);
            const sp = document.getElementById('syntax-picker-popover');
            if(sp && sp.style.display !== 'none') sp.style.display = 'none';
            return;
        }
        if(isOpenModalPresent() || isNonWorkbenchInputFocused()) return;
        if((e.ctrlKey || e.metaKey) && e.key === 's'){
            e.preventDefault();
            if(activeEditorTab && editorTabs[activeEditorTab]){
                saveEditor(activeEditorTab, editorTabs[activeEditorTab].path);
            }
        }
        if((e.ctrlKey || e.metaKey) && (e.key === '`' || e.key === '~')){
            e.preventDefault();
            toggleTerminalPanel();
        }
        if((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'b' && !isTerminalElementFocused()){
            e.preventDefault();
            toggleFileManager();
        }
        if((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'f' && !isTerminalElementFocused() && !isEditorElementFocused()){
            const fi = document.getElementById('fe-filter');
            if(fi && fileManagerOpen){
                e.preventDefault();
                fi.focus();
                fi.select();
            }
        }
        if(e.altKey && (e.key === 'ArrowUp' || e.key === 'ArrowDown')){
            e.preventDefault();
            if(e.key === 'ArrowUp'){
                focusEditorPane();
            } else {
                focusTerminalPane();
            }
        }
    });

    // URL params take priority (sharable link: ?server=...&session=...)
    const params=new URLSearchParams(window.location.search);
    const paramServer=params.get('server');
    const paramSession=params.get('session');

    // Server
    if(paramServer){
        document.getElementById('server').value=paramServer;
    } else {
        const savedServer=sessionStorage.getItem('rmte_server');
        if(savedServer)document.getElementById('server').value=savedServer;
    }

    // Password from URL fragment (#pass=...). Read once, then removed from the URL.
    const hashPass=consumeHashPassword();

    // Username (global, persistent across sessions)
    const savedUser=getSavedUsername();
    if(savedUser&&!document.getElementById('username').value){
        document.getElementById('username').value=savedUser;
    }

    // Session ID: URL param takes priority, otherwise last active session in this tab
    let targetSession='';
    if(paramSession){
        targetSession=paramSession.trim();
        document.getElementById('sessionId').value=targetSession;
    } else {
        targetSession=(sessionStorage.getItem('rmte_active_session')||'').trim();
        if(targetSession)document.getElementById('sessionId').value=targetSession;
    }

    // A #pass= link overrides any stored password for this session.
    let fromHashLink=false;
    if(hashPass){
        document.getElementById('password').value=hashPass;
        if(targetSession){
            const prev=getSessionCredentials(targetSession)||{};
            saveSessionCredentials(null,targetSession,hashPass,null,prev.autoconnect===true&&prev.password===hashPass);
            fromHashLink=true;
        }
    }

    // Load credentials specifically for targetSession (no cross-session leaks)
    // Only autoconnect if the user explicitly provided a session parameter in the URL (?session=... or #pass=...)
    // Root URL navigation (e.g. localhost:8048/ or my.rmte.biz.id/) always displays the login prompt.
    let shouldAutoconnect=false;
    if(paramSession || hashPass){
        if(targetSession){
            const creds=getSessionCredentials(targetSession);
            if(creds){
                if(creds.password&&!document.getElementById('password').value){
                    document.getElementById('password').value=creds.password;
                }
                if(creds.autoconnect===true){
                    shouldAutoconnect=true;
                }
            }
        }
    } else {
        if(targetSession){
            const creds=getSessionCredentials(targetSession);
            if(creds && creds.password && !document.getElementById('password').value){
                document.getElementById('password').value=creds.password;
            }
        }
    }

    // Dismiss syntax picker on outside click
    document.addEventListener('click', e => {
        const pop = document.getElementById('syntax-picker-popover');
        if (pop && pop.style.display !== 'none') {
            if (!pop.contains(e.target) && e.target.id !== 'sb-syntax-btn') {
                pop.style.display = 'none';
            }
        }
    });

    // Pane click focus context tracking
    const ecWrap = document.getElementById('editor-container-wrap');
    if (ecWrap) {
        ecWrap.addEventListener('click', () => {
            if (activeEditorTab && editorTabs[activeEditorTab]) {
                setActiveContext(isMediaViewTab(editorTabs[activeEditorTab]) ? 'media' : 'editor');
            }
        });
    }
    const twWrap = document.getElementById('terminal-wrapper');
    if (twWrap) {
        twWrap.addEventListener('click', () => {
            if (activeTerminalTab) {
                setActiveContext('terminal');
            }
        });
    }
    const ptBar = document.getElementById('preview-toolbar');
    if (ptBar) {
        ptBar.addEventListener('click', () => {
            if (webPreviewOpen) {
                setActiveContext('preview');
            }
        });
    }

    initFileExplorerResizer();
    initWorkbenchResizer();
    initPreviewResizer();
    setActiveContext('terminal');
    updateFullscreenUI(true);

    // Load relay config with a timeout covering both headers and body: used for the WS URL fallback and version badge.
    let wsPath='/ws-rmte';
    const cfgController = typeof AbortController !== 'undefined' ? new AbortController() : null;
    const cfgTimer = cfgController ? setTimeout(() => cfgController.abort(), 3000) : null;
    try{
        const r=await fetch('config.json',{cache:'no-store',signal:cfgController?cfgController.signal:undefined});
        if(r.ok){
            const c=await r.json();
            if(c.ws_path)wsPath=c.ws_path;
            if(c.version){const b=document.getElementById('brand-version');if(b)b.innerText=c.version.startsWith('v')?c.version:(c.version==='dev'?'dev':'v'+c.version);}
        }
    }catch(e){}
    finally{
        if(cfgTimer) clearTimeout(cfgTimer);
    }

    // Fallback: derive WS URL from the page origin + relay config (ws_path)
    if(!document.getElementById('server').value){
        document.getElementById('server').value=(location.protocol==='https:'?'wss://':'ws://')+location.host+wsPath;
    }

    // Focus password field if server+session already filled but password is empty
    if(document.getElementById('server').value&&document.getElementById('sessionId').value&&!document.getElementById('password').value){
        document.getElementById('password').focus();
    }

    const ready=document.getElementById('server').value&&document.getElementById('sessionId').value&&document.getElementById('password').value;
    if(ready&&fromHashLink){
        // One-click link: join immediately if we know the user's name, otherwise ask once.
        if(document.getElementById('username').value.trim())connect();
        else showJoinModal();
    } else if(ready&&shouldAutoconnect){
        // Only autoconnect if this specific session has autoconnect flag set!
        connect();
    }
});

function initWorkbenchResizer() {
    const resizer = document.getElementById('workbench-resizer');
    const panel = document.getElementById('terminal-panel');
    const mainArea = document.getElementById('main-area');
    const shield = document.getElementById('preview-drag-shield');
    if (!resizer || !panel || !mainArea) return;

    // Load saved height, collapse and hidden state from localStorage
    try {
        const savedHeight = localStorage.getItem('rmte_terminal_height');
        if (savedHeight) {
            const h = parseFloat(savedHeight);
            if (h >= 15 && h <= 80) {
                document.getElementById('workspace').style.setProperty('--terminal-panel-height', h + '%');
            }
        }
        const savedCollapsed = localStorage.getItem('rmte_terminal_collapsed');
        if (savedCollapsed === 'true') {
            toggleTerminalPanel(true, true);
        }
        const savedHidden = localStorage.getItem('rmte_terminal_hidden');
        if (savedHidden === 'true') {
            hideTerminalPanel(true);
        }
    } catch(e) {}

    // Responsive mobile listener
    if (window.innerWidth <= 768) {
        setMobileWorkbenchPane('terminal');
        closeAllDrawers();
    }
    function updateEditorLineWrapping(){
        const isMobile = window.innerWidth <= 768;
        Object.values(editorTabs).forEach(et => {
            if(et && et.cm){
                const shouldWrap = (et.wrapOverride !== null && et.wrapOverride !== undefined) ? et.wrapOverride : isMobile;
                et.cm.setOption('lineWrapping', shouldWrap);
                try { et.cm.refresh(); } catch(e){}
            }
        });
        updateStatusBarWrap();
    }

    const mobileQuery = window.matchMedia('(max-width: 768px)');
    const handleMobileQuery = e => {
        if (!mainArea) return;
        if (e.matches) {
            setMobileWorkbenchPane(mobileActivePane);
            closeAllDrawers();
        } else {
            mainArea.classList.remove('mobile-view-editor', 'mobile-view-terminal');
            closeAllDrawers();
        }
        updateEditorLineWrapping();
        refitActive();
    };
    try {
        mobileQuery.addEventListener('change', handleMobileQuery);
    } catch(err) {
        mobileQuery.addListener(handleMobileQuery);
    }

    let isDragging = false;
    let startY = 0;
    let startHeightPx = 0;
    let rafId = null;
    let lastHeightPct = 35;

    resizer.addEventListener('pointerdown', e => {
        if (panel.classList.contains('is-collapsed') || panel.classList.contains('is-maximized')) return;
        isDragging = true;
        startY = e.clientY;
        startHeightPx = panel.getBoundingClientRect().height;
        try { resizer.setPointerCapture(e.pointerId); } catch(err) {}
        resizer.classList.add('is-dragging');
        document.body.style.cursor = 'row-resize';
        document.body.style.userSelect = 'none';
        if (shield) shield.style.display = 'block';
        e.preventDefault();
    });

    resizer.addEventListener('pointermove', e => {
        if (!isDragging) return;
        const dy = e.clientY - startY;
        const mainRect = mainArea.getBoundingClientRect();
        if (mainRect.height <= 0) return;

        let newHeightPx = startHeightPx - dy;
        const minHeightPx = 80;
        const maxHeightPx = mainRect.height - 120; // preserve at least 120px for editor

        if (newHeightPx < minHeightPx) newHeightPx = minHeightPx;
        if (newHeightPx > maxHeightPx) newHeightPx = maxHeightPx;

        const heightPct = (newHeightPx / mainRect.height) * 100;
        lastHeightPct = Math.round(heightPct * 10) / 10;

        if (!rafId) {
            rafId = requestAnimationFrame(() => {
                document.getElementById('workspace').style.setProperty('--terminal-panel-height', lastHeightPct + '%');
                rafId = null;
            });
        }
    });

    const endDrag = e => {
        if (!isDragging) return;
        isDragging = false;
        try { resizer.releasePointerCapture(e.pointerId); } catch(err) {}
        resizer.classList.remove('is-dragging');
        document.body.style.cursor = '';
        document.body.style.userSelect = '';
        if (shield) shield.style.display = 'none';
        if (rafId) {
            cancelAnimationFrame(rafId);
            rafId = null;
        }

        try {
            localStorage.setItem('rmte_terminal_height', lastHeightPct);
        } catch(err) {}

        // Send exactly 1 resize message on drag finish if cols/rows changed
        refitActive();
    };

    resizer.addEventListener('pointerup', endDrag);
    resizer.addEventListener('pointercancel', endDrag);

    // Double-click resets split to default 35%
    resizer.addEventListener('dblclick', () => {
        document.getElementById('workspace').style.setProperty('--terminal-panel-height', '35%');
        try { localStorage.setItem('rmte_terminal_height', 35); } catch(err) {}
        refitActive();
    });

    // Keyboard navigation (ArrowUp / ArrowDown) when resizer is focused
    resizer.addEventListener('keydown', e => {
        if (e.key === 'ArrowUp' || e.key === 'ArrowDown') {
            e.preventDefault();
            const step = e.shiftKey ? 10 : 5;
            const currentPct = parseFloat(getComputedStyle(document.getElementById('workspace')).getPropertyValue('--terminal-panel-height')) || 35;
            const nextPct = e.key === 'ArrowUp' ? Math.min(80, currentPct + step) : Math.max(15, currentPct - step);
            document.getElementById('workspace').style.setProperty('--terminal-panel-height', nextPct + '%');
            try { localStorage.setItem('rmte_terminal_height', nextPct); } catch(err) {}
            refitActive();
        }
    });
}

function initPreviewResizer() {
    const resizer = document.getElementById('preview-resizer');
    const wbTop = document.getElementById('workbench-top');
    const editorWb = document.getElementById('editor-workbench');
    const previewPanel = document.getElementById('preview-panel');
    const shield = document.getElementById('preview-drag-shield');
    if (!resizer || !wbTop || !editorWb || !previewPanel) return;

    // Load saved split ratio from localStorage
    try {
        const savedRatio = localStorage.getItem('rmte_preview_split_ratio');
        if (savedRatio) {
            const r = parseFloat(savedRatio);
            if (r >= 20 && r <= 80) {
                wbTop.style.setProperty('--preview-split-ratio', r + '%');
                resizer.setAttribute('aria-valuenow', Math.round(r));
            }
        }
    } catch(e) {}

    let isDragging = false;
    let startX = 0;
    let startRatio = 50;
    let rafId = null;
    let lastRatio = 50;

    resizer.addEventListener('pointerdown', e => {
        if (previewMaximized || window.innerWidth <= 768) return;
        isDragging = true;
        startX = e.clientX;
        const wbRect = wbTop.getBoundingClientRect();
        const editorRect = editorWb.getBoundingClientRect();
        if (wbRect.width > 0) {
            startRatio = (editorRect.width / wbRect.width) * 100;
        }
        try { resizer.setPointerCapture(e.pointerId); } catch(err) {}
        resizer.classList.add('is-dragging');
        document.body.style.cursor = 'col-resize';
        document.body.style.userSelect = 'none';
        if (shield) shield.style.display = 'block';
        e.preventDefault();
    });

    resizer.addEventListener('pointermove', e => {
        if (!isDragging) return;
        const dx = e.clientX - startX;
        const wbRect = wbTop.getBoundingClientRect();
        if (wbRect.width <= 0) return;

        const currentWidthPx = (startRatio / 100) * wbRect.width;
        let newWidthPx = currentWidthPx + dx;

        const minWidthPx = 200;
        const maxWidthPx = wbRect.width - 240;

        if (newWidthPx < minWidthPx) newWidthPx = minWidthPx;
        if (newWidthPx > maxWidthPx) newWidthPx = maxWidthPx;

        const ratio = (newWidthPx / wbRect.width) * 100;
        lastRatio = Math.round(ratio * 10) / 10;

        if (!rafId) {
            rafId = requestAnimationFrame(() => {
                wbTop.style.setProperty('--preview-split-ratio', lastRatio + '%');
                rafId = null;
            });
        }
    });

    const endDrag = e => {
        if (!isDragging) return;
        isDragging = false;
        try { resizer.releasePointerCapture(e.pointerId); } catch(err) {}
        resizer.classList.remove('is-dragging');
        document.body.style.cursor = '';
        document.body.style.userSelect = '';
        if (shield) shield.style.display = 'none';
        if (rafId) {
            cancelAnimationFrame(rafId);
            rafId = null;
        }
        resizer.setAttribute('aria-valuenow', Math.round(lastRatio));
        try {
            localStorage.setItem('rmte_preview_split_ratio', lastRatio);
        } catch(err) {}
        setTimeout(refitActive, 50);
    };

    resizer.addEventListener('pointerup', endDrag);
    resizer.addEventListener('pointercancel', endDrag);

    // Double-click resets split to default 50%
    resizer.addEventListener('dblclick', () => {
        wbTop.style.setProperty('--preview-split-ratio', '50%');
        resizer.setAttribute('aria-valuenow', 50);
        try { localStorage.setItem('rmte_preview_split_ratio', 50); } catch(err) {}
        setTimeout(refitActive, 50);
    });

    // Keyboard navigation (ArrowLeft / ArrowRight) when resizer is focused
    resizer.addEventListener('keydown', e => {
        if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
            e.preventDefault();
            const step = e.shiftKey ? 10 : 5;
            const currentRatio = parseFloat(getComputedStyle(wbTop).getPropertyValue('--preview-split-ratio')) || 50;
            const nextRatio = e.key === 'ArrowRight' ? Math.min(80, currentRatio + step) : Math.max(20, currentRatio - step);
            wbTop.style.setProperty('--preview-split-ratio', nextRatio + '%');
            resizer.setAttribute('aria-valuenow', Math.round(nextRatio));
            try { localStorage.setItem('rmte_preview_split_ratio', nextRatio); } catch(err) {}
            setTimeout(refitActive, 50);
        }
    });
}

function setMobileWorkbenchPane(pane) {
    mobileActivePane = pane;
    const mainArea = document.getElementById('main-area');
    if (!mainArea) return;

    if (window.innerWidth <= 768) {
        mainArea.classList.toggle('mobile-view-editor', pane === 'editor');
        mainArea.classList.toggle('mobile-view-terminal', pane === 'terminal');
    } else {
        mainArea.classList.remove('mobile-view-editor', 'mobile-view-terminal');
    }

    const switchEditorBtn = document.getElementById('mobile-switch-editor-btn');
    const switchTermBtn = document.getElementById('mobile-switch-term-btn');
    if (switchEditorBtn) switchEditorBtn.classList.toggle('active', pane === 'editor');
    if (switchTermBtn) switchTermBtn.classList.toggle('active', pane === 'terminal');

    const toggleBtn = document.getElementById('toggle-terminal-btn');
    if (toggleBtn && window.innerWidth <= 768) {
        toggleBtn.classList.toggle('active', pane === 'terminal');
    }

    setTimeout(refitActive, 50);
}

function hideTerminalPanel(hidden) {
    const panel = document.getElementById('terminal-panel');
    const mainArea = document.getElementById('main-area');
    const toggleBtn = document.getElementById('toggle-terminal-btn');
    if (!panel || !mainArea) return;

    if (hidden === undefined) {
        terminalPanelHidden = !terminalPanelHidden;
    } else {
        terminalPanelHidden = !!hidden;
    }

    panel.classList.toggle('is-hidden', terminalPanelHidden);
    mainArea.classList.toggle('terminal-hidden', terminalPanelHidden);
    if (toggleBtn) {
        toggleBtn.classList.toggle('active', !terminalPanelHidden && !terminalPanelCollapsed);
    }

    try {
        localStorage.setItem('rmte_terminal_hidden', terminalPanelHidden ? 'true' : 'false');
    } catch(e) {}

    updateWorkbenchCollapseState();
    setTimeout(refitActive, 50);
}

function toggleTerminalPanel(collapse, silent) {
    const panel = document.getElementById('terminal-panel');
    const toggleBtn = document.getElementById('toggle-terminal-btn');
    const collapseBtn = document.getElementById('term-collapse-btn');
    if (!panel) return;

    // Mobile single pane toggle
    if (window.innerWidth <= 768) {
        setMobileWorkbenchPane(mobileActivePane === 'terminal' ? 'editor' : 'terminal');
        return;
    }

    // Unhide if hidden
    if (terminalPanelHidden) {
        hideTerminalPanel(false);
        if (collapse === true) {
            terminalPanelCollapsed = true;
            panel.classList.add('is-collapsed');
            if (collapseBtn) collapseBtn.innerHTML = svgIcon('chevronUp', { size: 12 });
            if (toggleBtn) toggleBtn.classList.remove('active');
            updateWorkbenchCollapseState();
        }
        return;
    }

    if (collapse === undefined) {
        terminalPanelCollapsed = !terminalPanelCollapsed;
    } else {
        terminalPanelCollapsed = collapse;
    }

    panel.classList.toggle('is-collapsed', terminalPanelCollapsed);
    if (toggleBtn) toggleBtn.classList.toggle('active', !terminalPanelCollapsed);
    if (collapseBtn) collapseBtn.innerHTML = terminalPanelCollapsed ? svgIcon('chevronUp', { size: 12 }) : svgIcon('minus', { size: 12 });
    updateWorkbenchCollapseState();

    try {
        localStorage.setItem('rmte_terminal_collapsed', terminalPanelCollapsed);
    } catch(e) {}

    if (!silent) {
        setTimeout(refitActive, 50);
    }
}

function toggleTerminalMaximize() {
    const panel = document.getElementById('terminal-panel');
    const mainArea = document.getElementById('main-area');
    const maxBtn = document.getElementById('term-maximize-btn');
    if (!panel || !mainArea) return;

    if (!terminalPanelMaximized && previewMaximized) {
        togglePreviewMaximize();
    }

    terminalPanelMaximized = !terminalPanelMaximized;
    panel.classList.toggle('is-maximized', terminalPanelMaximized);
    mainArea.classList.toggle('terminal-maximized', terminalPanelMaximized);
    if (maxBtn) maxBtn.innerHTML = terminalPanelMaximized ? svgIcon('minimize', { size: 12 }) : svgIcon('maximize', { size: 12 });

    setTimeout(refitActive, 50);
}

function initFileExplorerResizer() {
    const resizer = document.getElementById('fe-resizer');
    const fe = document.getElementById('file-explorer');
    const shield = document.getElementById('preview-drag-shield');
    if (!resizer || !fe) return;

    try {
        const saved = localStorage.getItem('rmte_fe_width');
        if (saved) {
            const w = parseInt(saved, 10);
            if (w >= 180 && w <= window.innerWidth * 0.6) {
                fe.style.width = w + 'px';
            }
        }
    } catch(e) {}

    let isDragging = false;
    let startX = 0;
    let startWidth = 0;

    resizer.addEventListener('mousedown', e => {
        isDragging = true;
        startX = e.clientX;
        startWidth = fe.getBoundingClientRect().width;
        resizer.classList.add('is-dragging');
        document.body.style.cursor = 'col-resize';
        document.body.style.userSelect = 'none';
        if (shield) shield.style.display = 'block';
        e.preventDefault();
    });

    window.addEventListener('mousemove', e => {
        if (!isDragging) return;
        const dx = e.clientX - startX;
        let newWidth = startWidth + dx;
        const minW = 180;
        const maxW = Math.max(minW, Math.floor(window.innerWidth * 0.6));
        if (newWidth < minW) newWidth = minW;
        if (newWidth > maxW) newWidth = maxW;
        fe.style.width = newWidth + 'px';
        // Note: Do NOT call refitActive() here to avoid spamming PTY resize messages during drag
    });

    window.addEventListener('mouseup', () => {
        if (isDragging) {
            isDragging = false;
            resizer.classList.remove('is-dragging');
            document.body.style.cursor = '';
            document.body.style.userSelect = '';
            if (shield) shield.style.display = 'none';
            try {
                localStorage.setItem('rmte_fe_width', parseInt(fe.style.width, 10));
            } catch(e) {}
            // Send exactly 1 resize message after drag finishes if cols/rows changed
            refitActive();
        }
    });
}

// ═══════════════════════════════════════
// MINI BROWSER PREVIEW CONTROLLER
// ═══════════════════════════════════════

function toggleWebPreview(force) {
    if (typeof force === 'boolean') {
        webPreviewOpen = force;
    } else {
        if (window.innerWidth <= 768 && webPreviewOpen && mobileActivePane === 'terminal') {
            // Already open in background, user tapped 🌐 to view it
            setMobileWorkbenchPane('editor');
            setTimeout(refitActive, 50);
            return;
        }
        webPreviewOpen = !webPreviewOpen;
    }
    const panel = document.getElementById('preview-panel');
    const btn = document.getElementById('toggle-preview-btn');
    const mainArea = document.getElementById('main-area');
    const wbTop = document.getElementById('workbench-top');
    const maxBtn = document.getElementById('preview-maximize-btn');

    if (!webPreviewOpen) {
        if (previewMaximized) {
            previewMaximized = false;
            if (panel) panel.classList.remove('is-maximized');
            if (mainArea) mainArea.classList.remove('preview-maximized');
            if (wbTop) wbTop.classList.remove('preview-maximized');
            if (maxBtn) {
                maxBtn.innerHTML = svgIcon('maximize', { size: 14 });
                maxBtn.title = 'Maximize / Restore Preview (Full width)';
            }
        }
    } else {
        // Smart adaptive check on opening:
        // If window or workbench width < 1024px (medium / half-screen desktop),
        // auto-maximize preview so it takes full width cleanly instead of cramming both panels!
        const wbWidth = wbTop ? wbTop.getBoundingClientRect().width : window.innerWidth;
        if ((window.innerWidth < 1024 || wbWidth < 960) && window.innerWidth > 768) {
            if (!previewMaximized) {
                togglePreviewMaximize(true);
            }
        }
    }

    if (panel) panel.style.display = webPreviewOpen ? 'flex' : 'none';
    if (btn) btn.classList.toggle('active', webPreviewOpen);
    if (mainArea) mainArea.classList.toggle('preview-active', webPreviewOpen);
    if (wbTop) wbTop.classList.toggle('preview-active', webPreviewOpen);
    updateWorkbenchCollapseState();

    // On mobile, opening preview switches view to workbench-top (preview pane)
    if (window.innerWidth <= 768) {
        if (webPreviewOpen) {
            setMobileWorkbenchPane('editor');
        } else if (Object.keys(editorTabs).length === 0) {
            setMobileWorkbenchPane('terminal');
        }
    }

    if (webPreviewOpen) {
        setActiveContext('preview');
        updatePreviewStatus();
        checkPreviewSecurityNotice();
        const portInput = document.getElementById('preview-port-input');
        if (portInput && !portInput.value) {
            portInput.value = previewPort || 8080;
        }
        const frame = document.getElementById('preview-frame');
        if (frame && (!frame.src || frame.src === 'about:blank')) {
            previewNavigate();
        }
    } else {
        if (activeContext === 'preview') {
            if (activeEditorTab && editorTabs[activeEditorTab]) {
                setActiveContext(isMediaViewTab(editorTabs[activeEditorTab]) ? 'media' : 'editor');
            } else if (activeTerminalTab) {
                setActiveContext('terminal');
            } else {
                setActiveContext(null);
            }
        }
    }
    setTimeout(refitActive, 50);
}

async function getPreviewTicket(sessionId, port) {
    if (!rawAesKeyBytes) return '';
    const expiresAt = Math.floor(Date.now() / 1000) + 60;
    const nonce = Array.from(rmteCrypto.randomBytes(8)).map(b => b.toString(16).padStart(2, '0')).join('');
    const enc = new TextEncoder();
    const subKey = await rmteCrypto.hmacSha256(rawAesKeyBytes, enc.encode("rmte-preview-subauth"));
    const msg = `${sessionId}:${port}:${expiresAt}:${nonce}`;
    const sig = await rmteCrypto.hmacSha256(subKey, enc.encode(msg));
    const sigHex = Array.from(sig).map(b => b.toString(16).padStart(2, '0')).join('');
    return `${expiresAt}:${nonce}:${sigHex}`;
}

// The host forwards only ports opened explicitly; ask it (sealed, logged)
// before loading a preview.
const previewOpenWaiters=new Map();
function ensurePreviewPort(port){
    return new Promise((resolve,reject)=>{
        const prev=previewOpenWaiters.get(port);
        if(prev){clearTimeout(prev.timer);prev.reject(new Error('superseded'));}
        const timer=setTimeout(()=>{previewOpenWaiters.delete(port);reject(new Error('host did not answer'));},8000);
        previewOpenWaiters.set(port,{resolve,reject,timer});
        sendJson({type:'control',action:'preview_open',port,viewer_name:myUsername});
    });
}

async function previewNavigate() {
    const portInput = document.getElementById('preview-port-input');
    const pathInput = document.getElementById('preview-path-input');
    const frame = document.getElementById('preview-frame');
    if (!portInput || !frame) return;

    let port = parseInt(portInput.value) || 8080;
    if (port < 1) port = 1;
    if (port > 65535) port = 65535;
    portInput.value = port;
    previewPort = port;
    updatePreviewStatus();

    let subPath = (pathInput ? pathInput.value.trim() : '');
    if (subPath && !subPath.startsWith('/')) {
        subPath = '/' + subPath;
    }
    previewPath = subPath;

    const sid = document.getElementById('sessionId').value || sessionStorage.getItem('rmte_active_session') || '';
    if (!sid) {
        showToast('No active session for preview');
        return;
    }

    try {
        await ensurePreviewPort(port);
        const ticket = await getPreviewTicket(sid, port);
        let targetUrl = `/p/${encodeURIComponent(sid)}/${port}${subPath ? subPath : '/'}`;
        if (ticket) {
            targetUrl += (targetUrl.includes('?') ? '&' : '?') + 'ticket=' + encodeURIComponent(ticket);
        }
        frame.src = targetUrl;
        _log.info('Preview navigate', { port, subPath, targetUrl });
    } catch (err) {
        _log.err('Failed to authorize preview', err);
        showToast('Preview not allowed: ' + err.message);
    }
}

function previewGoBack() {
    const frame = document.getElementById('preview-frame');
    try {
        if (frame && frame.contentWindow) frame.contentWindow.history.back();
    } catch(e) {}
}

function previewGoForward() {
    const frame = document.getElementById('preview-frame');
    try {
        if (frame && frame.contentWindow) frame.contentWindow.history.forward();
    } catch(e) {}
}

function previewReload() {
    const frame = document.getElementById('preview-frame');
    if (!frame) return;
    try {
        if (frame.contentWindow && frame.contentWindow.location) {
            frame.contentWindow.location.reload();
            return;
        }
    } catch(e) {}
    previewNavigate();
}

async function previewOpenInNewTab() {
    const port = parseInt(document.getElementById('preview-port-input')?.value) || 8080;
    const subPath = document.getElementById('preview-path-input')?.value.trim() || '';
    const sid = document.getElementById('sessionId').value || sessionStorage.getItem('rmte_active_session') || '';
    if (!sid) return;

    try { await ensurePreviewPort(port); } catch (err) { showToast('Preview not allowed: ' + err.message); return; }
    const ticket = await getPreviewTicket(sid, port);
    let targetUrl = `/p/${encodeURIComponent(sid)}/${port}${subPath ? (subPath.startsWith('/') ? subPath : '/' + subPath) : '/'}`;
    if (ticket) {
        targetUrl += (targetUrl.includes('?') ? '&' : '?') + 'ticket=' + encodeURIComponent(ticket);
    }
    window.open(targetUrl, '_blank');
}

function togglePreviewMobile() {
    previewMobileMode = !previewMobileMode;
    const wrap = document.getElementById('preview-viewport-wrap');
    const btn = document.getElementById('preview-mobile-btn');
    if (wrap) wrap.classList.toggle('mobile-view', previewMobileMode);
    if (btn) btn.classList.toggle('active', previewMobileMode);
}

function togglePreviewMaximize(force) {
    const previewPanel = document.getElementById('preview-panel');
    const mainArea = document.getElementById('main-area');
    const wbTop = document.getElementById('workbench-top');
    const maxBtn = document.getElementById('preview-maximize-btn');
    if (!previewPanel || !mainArea) return;

    if (typeof force === 'boolean') {
        previewMaximized = force;
    } else {
        previewMaximized = !previewMaximized;
    }

    if (previewMaximized && terminalPanelMaximized) {
        toggleTerminalMaximize();
    }

    previewPanel.classList.toggle('is-maximized', previewMaximized);
    mainArea.classList.toggle('preview-maximized', previewMaximized);
    if (wbTop) wbTop.classList.toggle('preview-maximized', previewMaximized);

    if (maxBtn) {
        maxBtn.innerHTML = previewMaximized ? svgIcon('minimize', { size: 14 }) : svgIcon('maximize', { size: 14 });
        maxBtn.title = previewMaximized ? 'Restore Preview' : 'Maximize / Restore Preview (Full width)';
    }
    setTimeout(refitActive, 50);
}

function handlePreviewPortKey(e) {
    if (e.key === 'Enter') {
        previewNavigate();
    }
}

function handlePreviewPathKey(e) {
    if (e.key === 'Enter') {
        previewNavigate();
    }
}

function checkPreviewSecurityNotice() {
    const notice = document.getElementById('preview-security-notice');
    if (!notice) return;
    try {
        if (localStorage.getItem('rmte_preview_notice_dismissed') === '1') {
            notice.style.display = 'none';
        } else {
            notice.style.display = 'flex';
        }
    } catch (e) {
        notice.style.display = 'flex';
    }
}

function dismissPreviewSecurityNotice() {
    const notice = document.getElementById('preview-security-notice');
    if (notice) notice.style.display = 'none';
    try {
        localStorage.setItem('rmte_preview_notice_dismissed', '1');
    } catch (e) {}
}

// ── Mobile Global Listeners ──
document.addEventListener('click', e => {
    if(!overflowMenuOpen) return;
    const menu = document.getElementById('topbar-overflow-menu');
    const btn = document.getElementById('topbar-overflow-btn');
    if(menu && !menu.contains(e.target) && btn && !btn.contains(e.target)){
        toggleOverflowMenu(false);
    }
});

function updateMobileViewportOffset(){
    if (!window.visualViewport) return;
    const isMobile = window.innerWidth <= 768;
    const panel = document.getElementById('terminal-panel');
    if (!panel) return;
    if (isMobile) {
        const vv = window.visualViewport;
        const overlap = Math.max(0, Math.round(window.innerHeight - (vv.height + vv.offsetTop)));
        panel.style.paddingBottom = overlap > 0 ? `${overlap}px` : '';
    } else {
        panel.style.paddingBottom = '';
    }
    refitActive();
}

if (window.visualViewport) {
    let vpTimer = null;
    const onVpChange = () => {
        if (window.innerWidth > 768) return;
        if (vpTimer) clearTimeout(vpTimer);
        vpTimer = setTimeout(updateMobileViewportOffset, 50);
    };
    window.visualViewport.addEventListener('resize', onVpChange);
    window.visualViewport.addEventListener('scroll', onVpChange);
}


