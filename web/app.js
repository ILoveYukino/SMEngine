const $ = (s) => document.querySelector(s);
const $$ = (s) => [...document.querySelectorAll(s)];
let token = localStorage.getItem('sme-token') || 'local-dev-token-change-me';
let tree = [], current = null, createMode = 'workspace', activeTab = 'network', allMemories = [], memoryLoadId = 0, searchTimer;
let selectedWorkspaceId = '', selectedStoryId = '', selectedBranchId = '';
const labels = { workspace: '工作空间', story: '故事', branch: '剧情分支', thread: '剧情线程' };
const icons = { workspace: '◈', story: '▤', branch: '⑂', thread: '◉' };
const viewLabels = { network: '关系网', plot: '剧情线', suspense: '悬念' };
function storyView(m) {
  const d = m.data || {}, explicit = d.story_view || d.board || d.view;
  if (['plot', 'foreshadow', 'secret'].includes(explicit)) return explicit;
  if (m.kind === 'character' || m.kind === 'state' || m.kind === 'relationship') return 'network';
  if (m.kind === 'event' || m.kind === 'plot' || m.kind === 'checkpoint' || m.kind === 'world') return 'plot';
  if (m.kind === 'rule' || m.kind === 'note' || d.foreshadow === true) return 'foreshadow';
  if (m.kind === 'secret' || d.secret === true) return 'secret';
  return 'other';
}
function toast(s) { const t = $('#toast'); t.textContent = s; t.classList.add('show'); setTimeout(() => t.classList.remove('show'), 2400); }
async function api(path, opts = {}) {
  opts.headers = { ...(opts.headers || {}), Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const r = await fetch(path, opts); let d = {}; try { d = await r.json(); } catch {}
  if (!r.ok) throw Error(d.error || `请求失败 (${r.status})`); return d;
}
function esc(s = '') { return String(s).replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c])); }
async function refresh() {
  try {
    const ws = await api('/api/workspaces');
    tree = await Promise.all(ws.map(async w => {
      const stories = await api(`/api/workspaces/${w.id}/stories`);
      const children = await Promise.all(stories.map(async st => {
        const branches = await api(`/api/stories/${st.id}/branches`);
        const branchNodes = await Promise.all(branches.map(async b => {
          const threads = await api(`/api/branches/${b.id}/threads`);
          return { ...b, type: 'branch', children: threads.map(th => ({ ...th, type: 'thread', children: [], branch: b, story: st, workspace: w })) };
        }));
        return { ...st, type: 'story', children: branchNodes, workspace: w };
      }));
      return { ...w, type: 'workspace', children };
    }));
    const threads = allThreads();
    const currentId = current?.id;
    const freshCurrent = currentId ? threads.find(th => th.id === currentId) : null;
    if (current && freshCurrent) current = { ...freshCurrent, session: current.session };
    else if (current) current = null;
    const stories = allStories();
    const selectedStory = stories.find(st => st.id === selectedStoryId) || (current && stories.find(st => st.id === current.story.id)) || stories[0];
    selectedStoryId = selectedStory?.id || '';
    selectedWorkspaceId = selectedStory?.workspace.id || tree[0]?.id || '';
    if (!selectedStory?.children.some(b => b.id === selectedBranchId)) selectedBranchId = selectedStory?.children[0]?.id || '';
    renderTree();
    const preferred = selectedStory?.children.flatMap(b => b.children)[0];
    const firstThread = preferred || threads[0];
    $('#empty').classList.toggle('hidden', Boolean(firstThread));
    $('#workspace').classList.toggle('hidden', !current);
    if (current) await loadMemories(); else if (firstThread) await select(firstThread); else {
      $('#workspace').classList.add('hidden'); $('#empty').classList.remove('hidden'); $('#heading').textContent = '记忆工作台';
      $('#breadcrumbs').textContent = '从故事列表进入线程，或新建一个故事。';
      $('#empty h2').textContent = selectedStory ? '这个故事还没有线程' : '建立你的故事';
      $('#empty p').textContent = selectedStory ? '一个故事可以直接包含多个剧情线程。' : '故事是第一层，每个故事可以包含多个剧情线程。';
      $('#emptyCreate').textContent = selectedStory ? '＋ 创建线程' : '＋ 创建故事';
      $('#emptyCreate').onclick = () => selectedStory ? createThread() : createStory();
    }
  } catch (e) { toast(e.message); }
}
function renderTree() {
  const stories = allStories();
  const story = stories.find(st => st.id === selectedStoryId);
  const threads = story?.children.flatMap(b => b.children) || [];
  const fill = (selector, rows, selected, emptyLabel) => {
    selector.innerHTML = rows.length ? rows.map(x => `<option value="${esc(x.id)}">${esc(x.name)}</option>`).join('') : `<option value="">${emptyLabel}</option>`;
    selector.value = rows.some(x => x.id === selected) ? selected : (rows[0]?.id || '');
    selector.disabled = !rows.length;
  };
  fill($('#storySelect'), stories, selectedStoryId, '暂无故事');
  fill($('#threadSelect'), threads, current?.story.id === story?.id ? current.id : '', '暂无线程');
  selectedStoryId = $('#storySelect').value; selectedWorkspaceId = story?.workspace.id || '';
  $('#pathBar').classList.toggle('hidden', !tree.length);
  $('#pathNewThread').disabled = !story; $('#deleteEntity').disabled = !({story,thread:current}[$('#deleteLevel').value]);
}
function allThreads() { return tree.flatMap(w => w.children.flatMap(st => st.children.flatMap(b => b.children))); }
function allStories() { return tree.flatMap(w => w.children); }
function childType(t) { return { workspace: 'story', story: 'branch', branch: 'thread' }[t]; }
function row(n, depth) {
  const d = document.createElement('div'); d.className = 'tree-row' + (current?.id === n.id ? ' active' : ''); d.style.paddingLeft = (9 + depth * 10) + 'px';
  d.innerHTML = `<span class="icon">${icons[n.type]}</span><span class="label">${esc(n.name)}</span>${n.type !== 'thread' ? `<button class="add" title="新建${labels[childType(n.type)]}" aria-label="新建${labels[childType(n.type)]}">＋</button>` : ''}`;
  d.onclick = () => select(n); const a = d.querySelector('.add'); if (a) a.onclick = e => { e.stopPropagation(); openCreate(childType(n.type), n); }; return d;
}
async function select(n) {
  if (n.type !== 'thread') { current = null; $('#workspace').classList.add('hidden'); $('#empty').classList.remove('hidden'); $('#heading').textContent = n.name; $('#breadcrumbs').textContent = `${labels[n.type]} · 选择线程以查看可访问的记忆`; renderTree(); return; }
  try {
    const sessions = await api(`/api/threads/${n.id}/sessions`); let session = sessions.find(x => !x.ended_at);
    if (!session) session = await api(`/api/threads/${n.id}/sessions`, { method: 'POST', body: JSON.stringify({ name: '管理台会话' }) });
    current = { ...n, session }; selectedWorkspaceId = n.workspace.id; selectedStoryId = n.story.id; selectedBranchId = n.branch.id;
    $('#heading').textContent = n.name; $('#breadcrumbs').textContent = `${n.story.name}  /  ${n.name}`;
    $('#empty').classList.add('hidden'); $('#workspace').classList.remove('hidden'); showTab('network'); renderTree(); await loadMemories();
  } catch (e) { toast(e.message); }
}
async function activateSelectedPath() {
  selectedStoryId = $('#storySelect').value;
  const story = allStories().find(st => st.id === selectedStoryId);
  selectedWorkspaceId = story?.workspace.id || '';
  const thread = story?.children.flatMap(b => b.children).find(t => t.id === $('#threadSelect').value);
  if (thread) { await select(thread); return; }
  current = null; memoryLoadId++; $('#workspace').classList.add('hidden'); $('#empty').classList.remove('hidden');
  $('#heading').textContent = story?.name || '建立你的故事';
  $('#breadcrumbs').textContent = story ? '一个故事可以包含多个独立剧情线程。' : '故事是第一层，每个故事可以包含多个剧情线程。';
  $('#empty h2').textContent = story ? '这个故事还没有线程' : '建立你的故事';
  $('#empty p').textContent = story ? '创建线程后即可记录人物关系、剧情线与悬念。' : '先创建一个故事，再添加剧情线程。';
  $('#emptyCreate').textContent = story ? '＋ 创建线程' : '＋ 创建故事';
  $('#emptyCreate').onclick = () => story ? createThread() : createStory();
  renderTree();
}
async function loadMemories() {
  if (!current) return;
  try {
    const requestId = ++memoryLoadId, sessionId = current.session.id;
    const q = $('#search').value;
    const memories = await api(`/api/memories?session_id=${encodeURIComponent(sessionId)}&q=${encodeURIComponent(q)}`);
    if (requestId !== memoryLoadId || current?.session.id !== sessionId) return;
    allMemories = memories; renderMemoryView();
  } catch (e) { toast(e.message); }
}
function kindName(k) { return ({ world: '世界观', character: '人物', state: '状态', relationship: '关系', event: '事件', plot: '剧情', rule: '规则', note: '笔记', checkpoint: '检查点' })[k] || k; }
function selectedMemories() { return allMemories.filter(m => activeTab === 'suspense' ? ['foreshadow', 'secret'].includes(storyView(m)) : storyView(m) === activeTab); }
function renderMemoryView() {
  const counts = { network: new Set(), plot: 0, suspense: 0 };
  const knownNames = new Set(allMemories.filter(m => m.kind === 'relationship').flatMap(m => { const e = edgeData(m); return e ? [e.from, e.to] : []; }));
  for (const m of allMemories) {
    const view = storyView(m);
    if (view === 'network') {
      if (m.kind === 'character') for (const n of characterNames(m, knownNames)) counts.network.add(n);
      if (m.kind === 'relationship') { const e = edgeData(m); if (e) { counts.network.add(e.from); counts.network.add(e.to); } }
      if (m.kind === 'state' && m.title) counts.network.add(m.title.split(/[的：:]/)[0].trim());
    } else if (view === 'foreshadow' || view === 'secret') counts.suspense++;
    else if (counts[view] !== undefined) counts[view]++;
  }
  $('#networkCount').textContent = counts.network.size; $('#plotCount').textContent = counts.plot;
  $('#suspenseCount').textContent = counts.suspense;
  const network = activeTab === 'network'; $('#peopleTools').classList.toggle('hidden', !network);
  $('#newRelationship').classList.toggle('hidden', !network);
  $('#relationGraph').classList.toggle('hidden', !network);
  $('#plotTimeline').classList.toggle('hidden', activeTab !== 'plot');
  $('#memoryList').classList.toggle('hidden', network || activeTab === 'plot');
  const memories = selectedMemories();
  if (network) renderGraph(allMemories);
  else if (activeTab === 'plot') renderTimeline(memories);
  else renderMemoryList(memories);
}
function renderTimeline(memories) {
  const host = $('#plotTimeline');
  if (!memories.length) { host.innerHTML = `<div class="view-empty"><span>◷</span><h3>剧情线还没有记录</h3><p>事件和剧情进度会按时间整理在这里。</p><button class="primary" data-add-plot>＋ 记录剧情</button></div>`; host.querySelector('[data-add-plot]').onclick = () => openMemory('event', 'plot'); return; }
  const sorted = [...memories].sort((a,b) => new Date(a.created_at) - new Date(b.created_at));
  host.innerHTML = `<div class="timeline-head"><div><span class="eyebrow">STORY TIMELINE</span><h2>剧情线</h2></div><span>${sorted.length} 个关键节点</span></div><div class="timeline">${sorted.map((m,i) => `<article class="timeline-card"><span class="timeline-dot"></span><div class="timeline-top"><span class="chapter-tag">节点 ${String(i+1).padStart(2,'0')}</span><span class="timeline-date">${new Date(m.created_at).toLocaleDateString()}</span><h3>${esc(m.title || kindName(m.kind))}</h3></div><p>${esc(m.content)}</p><div class="timeline-meta"><span>${kindName(m.kind)}</span><span>${m.status === 'candidate' ? '待确认候选' : '已记录'}</span></div></article>`).join('')}</div>`;
}
function renderMemoryList(ms) {
  const list = $('#memoryList'); list.innerHTML = '';
  if (!ms.length) { const name = '悬念'; list.innerHTML = `<div class="view-empty"><span>✳</span><h3>${name}暂时为空</h3><p>这里收拢尚待回收的线索，以及角色之间尚未公开的信息差。</p><button class="primary" data-add-view>＋ 记录${name}</button></div>`; list.querySelector('[data-add-view]').onclick = () => openMemory('note', 'foreshadow'); return; }
  const sym = { character: '人', state: '态', relationship: '系', event: '事', world: '界', plot: '剧', rule: '则', note: '记', checkpoint: '点' };
  for (const m of ms) {
    const el = document.createElement('article'); el.className = 'memory-card';
    const isSecret = storyView(m) === 'secret';
    el.innerHTML = `<div class="memory-icon">${isSecret ? '⌑' : sym[m.kind] || '记'}</div><div><div class="story-card-title"><h3 class="memory-title">${esc(m.title || kindName(m.kind))}</h3>${isSecret ? '<span class="secret-tag">🔒 秘密 · 信息差</span>' : '<span class="status-tag">伏笔 · 待回收</span>'}</div><div class="memory-content ${isSecret ? 'secret-content is-hidden' : ''}">${esc(m.content)}</div>${isSecret ? '<button class="reveal-secret" type="button">揭示内容</button>' : ''}<div class="meta"><span class="badge ${m.scope_type === 'THREAD' ? 'thread' : ''}">${m.scope_type === 'THREAD' ? '线程私有' : m.scope_type === 'BRANCH' ? '分支共享' : m.scope_type === 'STORY' ? '故事共享' : '工作空间'}</span><span>${kindName(m.kind)}</span><span>${m.confidence || 'confirmed'}</span>${m.embedded ? '<span class="badge embedded">语义索引</span>' : ''}<span>${new Date(m.updated_at).toLocaleString()}</span>${m.status === 'candidate' ? '<span class="badge candidate">待确认候选</span>' : ''}</div></div><div class="card-actions">${m.scope_type === 'THREAD' ? '<button data-promote>申请晋升</button>' : ''}<button data-archive>归档</button></div>`;
    el.querySelector('.reveal-secret')?.addEventListener('click', e => { const body = el.querySelector('.secret-content'); const hidden = body.classList.toggle('is-hidden'); e.currentTarget.textContent = hidden ? '揭示内容' : '收起内容'; });
    el.querySelector('[data-archive]').onclick = async () => { if (confirm('归档这条记忆？')) { try { await api(`/api/memories/${m.id}`, { method: 'DELETE' }); toast('记忆已归档'); loadMemories(); } catch (e) { toast(e.message); } } };
    el.querySelector('[data-promote]')?.addEventListener('click', () => promote(m)); list.append(el);
  }
}
function edgeData(m) {
  const d = m.data || {}; const from = d.from || d.source_character || d.source || d.subject || d.from_character || '';
  const to = d.to || d.target_character || d.target || d.object || d.to_character || '';
  return from && to ? { from: String(from), to: String(to), label: String(d.label || d.relation || m.title || '关系') } : null;
}
function characterNames(m, knownNames = new Set()) {
  const d = m.data || {};
  const raw = Array.isArray(d.names) ? d.names : [d.name || m.title || ''];
  const suffixes = /(?:基本信息|身份与外貌|身体状况|身份信息|人物档案|角色档案|个人简介|外貌特征|身体状况|身份|外貌|简介|档案|设定|背景|信息)$/;
  const out = [];
  for (const value of raw) {
    const title = String(value || '').replace(/^(角色|人物|character)\s*[:：]\s*/i, '').trim();
    for (const part of title.split(/[、，,与和及/]+/).map(x => x.trim()).filter(Boolean)) {
      const matches = [...knownNames].filter(name => part === name || part.startsWith(name)).sort((a, b) => b.length - a.length);
      const name = matches[0] || part.replace(suffixes, '').trim();
      if (name && !out.includes(name)) out.push(name);
    }
  }
  return out;
}
function personRelatedMemory(m, name) {
  if (m.kind === 'character') return characterNames(m, new Set([name])).includes(name);
  if (m.kind === 'relationship') { const edge = edgeData(m); return !!edge && (edge.from === name || edge.to === name); }
  const haystack = `${m.title || ''} ${m.content || ''} ${JSON.stringify(m.data || {})}`;
  return name.length > 1 && haystack.includes(name);
}
function personFactValue(value) {
  if (Array.isArray(value)) return value.map(v => String(v)).join('、');
  if (value && typeof value === 'object') return '';
  return String(value ?? '').trim();
}
function personMemoryRows(items, secret = false) {
  if (!items.length) return '<p class="person-card-muted">暂时没有相关记录</p>';
  return items.slice(0, 5).map((m, i) => {
    const d = m.data || {}, knows = Array.isArray(d.knows) ? d.knows : [], unknown = Array.isArray(d.does_not_know) ? d.does_not_know : [];
    const knowledge = secret && (knows.length || unknown.length) ? `<div class="person-secret-knowledge is-hidden" data-secret-index="${i}">${knows.length ? `<span>知情：${esc(knows.join('、'))}</span>` : ''}${unknown.length ? `<span>不知情：${esc(unknown.join('、'))}</span>` : ''}</div>` : '';
    return `<article class="person-story-item"><strong>${esc(m.title || kindName(m.kind))}</strong><p class="${secret ? 'person-secret-text is-hidden' : ''}" ${secret ? `data-secret-index="${i}"` : ''}>${esc(m.content)}</p>${knowledge}${secret ? `<button class="person-secret-toggle" type="button" data-secret-index="${i}">揭示秘密</button>` : ''}</article>`;
  }).join('');
}
function renderGraph(memories) {
  const host = $('#relationGraph'); const characterMemories = memories.filter(m => m.kind === 'character');
  const relationRecords = memories.filter(m => m.kind === 'relationship');
  const relations = relationRecords.map(m => ({ ...edgeData(m), status: m.status })).filter(Boolean);
  const malformed = relationRecords.length - relations.length;
  const knownNames = new Set(relations.flatMap(e => [e.from, e.to]));
  const nodes = new Map();
  for (const m of characterMemories) for (const name of characterNames(m, knownNames)) nodes.set(name, { name, candidate: m.status === 'candidate' });
  for (const e of relations) { if (!nodes.has(e.from)) nodes.set(e.from, { name: e.from, candidate: false }); if (!nodes.has(e.to)) nodes.set(e.to, { name: e.to, candidate: false }); }
  if (!relations.length) {
    host.innerHTML = `<div class="graph-empty"><div class="graph-empty-icon">↗</div><h3>${malformed ? `${malformed} 条关系记录缺少人物端点` : nodes.size ? '人物已就位，关系还没记录' : '还没有可绘制的人物关系'}</h3><p>${malformed ? '这些旧记录只有关系描述，没有结构化的起点和终点。重新通过“整理对话”导入可由服务端补齐；也可以新增一条关系。' : '添加一条带起点、终点和关系描述的记忆，关系图会自动分层绘制。'}</p><button class="primary" data-add-relation>＋ 记录人物关系</button></div>`;
    host.querySelector('[data-add-relation]').onclick = openRelationship; return;
  }
  const names = [...nodes.keys()].filter(n => typeof n === 'string' && n.trim()).slice(0, 48); const chosen = new Set(names); const edges = relations.filter(e => chosen.has(e.from) && chosen.has(e.to));
  const nodeW = 224, nodeH = 92, ringCount = Math.max(1, names.length - 1);
  const radius = names.length <= 2 ? 0 : Math.max(250, ringCount * (nodeW + 38) / (2 * Math.PI));
  const width = Math.max(740, host.clientWidth - 24, radius * 2 + nodeW + 110);
  const height = Math.max(500, radius * 2 + nodeH + 110);
  const center = { x: width / 2, y: height / 2 }, pos = new Map();
  const degree = new Map(names.map(n => [n, 0]));
  for (const e of edges) { degree.set(e.from, degree.get(e.from) + 1); degree.set(e.to, degree.get(e.to) + 1); }
  const hub = [...names].sort((a, b) => degree.get(b) - degree.get(a) || a.localeCompare(b))[0];
  if (names.length === 1) pos.set(names[0], center);
  else if (names.length === 2) { pos.set(names[0], { x: center.x - 175, y: center.y }); pos.set(names[1], { x: center.x + 175, y: center.y }); }
  else {
    pos.set(hub, center);
    const outer = names.filter(n => n !== hub);
    outer.forEach((n, i) => { const angle = -Math.PI / 2 + (2 * Math.PI * i / outer.length); pos.set(n, { x: center.x + radius * Math.cos(angle), y: center.y + radius * Math.sin(angle) }); });
  }
  const layoutKey = `sme-graph-layout:${current?.story?.id || 'story'}:${current?.id || 'thread'}`;
  try {
    const saved = JSON.parse(localStorage.getItem(layoutKey) || '{}');
    for (const name of names) if (Number.isFinite(saved[name]?.x) && Number.isFinite(saved[name]?.y)) {
      pos.set(name, { x: Math.max(nodeW / 2 + 26, Math.min(width - nodeW / 2 - 26, saved[name].x * width)), y: Math.max(nodeH / 2 + 26, Math.min(height - nodeH / 2 - 26, saved[name].y * height)) });
    }
  } catch {}
  const edgeGeometry = (e, i) => {
    const a = pos.get(e.from), b = pos.get(e.to); if (!a || !b) return '';
    const dx = b.x - a.x, dy = b.y - a.y, distance = Math.max(1, Math.hypot(dx, dy));
    const ux = dx / distance, uy = dy / distance, px = -uy, py = ux;
    const edgeStart = Math.min((nodeW / 2) / Math.max(Math.abs(ux), .001), (nodeH / 2) / Math.max(Math.abs(uy), .001));
    const from = { x: a.x + ux * edgeStart, y: a.y + uy * edgeStart };
    const to = { x: b.x - ux * edgeStart, y: b.y - uy * edgeStart };
    const offset = ((i % 3) - 1) * 22;
    const c1 = { x: from.x + dx * .28 + px * offset, y: from.y + dy * .28 + py * offset };
    const c2 = { x: to.x - dx * .28 + px * offset, y: to.y - dy * .28 + py * offset };
    const lx = (from.x + to.x) / 2 + px * (offset + (i % 2 ? 18 : -18));
    const ly = (from.y + to.y) / 2 + py * (offset + (i % 2 ? 18 : -18));
    return { d: `M ${from.x} ${from.y} C ${c1.x} ${c1.y}, ${c2.x} ${c2.y}, ${to.x} ${to.y}`, lx, ly };
  };
  const lines = edges.map((e, i) => { const g = edgeGeometry(e, i); return g ? `<path class="graph-edge" data-edge-index="${i}" d="${g.d}" marker-end="url(#arrow)"/><text class="edge-label" data-edge-index="${i}" x="${g.lx}" y="${g.ly - 4}">${esc(e.label)}</text>` : ''; }).join('');
  const circles = names.map(n => { const p = pos.get(n), node = nodes.get(n); if (!p || !node) return ''; const name = String(n || ''); const status = node.candidate ? '候选人物' : '人物'; return `<g class="graph-node" data-name="${esc(name)}" transform="translate(${p.x-nodeW/2},${p.y-nodeH/2})"><rect width="${nodeW}" height="${nodeH}" rx="17"/><circle cx="34" cy="46" r="22"/><text class="node-initial" x="34" y="53">${esc(name.slice(0,1))}</text><text class="node-name" x="70" y="42">${esc(name.length > 12 ? name.slice(0,12)+'…' : name)}</text><text class="node-type" x="70" y="64">${status}</text></g>`; }).join('');
  host.innerHTML = `<div class="graph-canvas" style="width:${width}px"><svg viewBox="0 0 ${width} ${height}" role="img" aria-label="人物关系网"><defs><marker id="arrow" markerWidth="8" markerHeight="8" refX="7" refY="4" orient="auto"><path d="M0,0 L8,4 L0,8 z" fill="#979ca9"/></marker></defs>${lines}${circles}</svg></div><div class="graph-foot">${names.length} 位人物 · ${edges.length} 条关系${malformed ? ` · ${malformed} 条旧关系缺少端点` : ''}</div>`;
  const svg = host.querySelector('svg');
  host.querySelectorAll('.graph-node').forEach(g => {
    const name = g.dataset.name || '';
    g.setAttribute('tabindex','0'); g.setAttribute('role','button'); g.setAttribute('aria-label',`查看人物 ${name}`);
    const open = () => {
      host.querySelector('.person-peek')?.remove();
      const person = characterMemories.find(m => characterNames(m, knownNames).includes(name));
      const personFacts = person?.data ? Object.entries(person.data).filter(([key, value]) => !['name', 'names', 'story_view'].includes(key) && personFactValue(value)).slice(0, 8) : [];
      const related = memories.filter(m => m.id !== person?.id && personRelatedMemory(m, name));
      const events = related.filter(m => storyView(m) === 'plot');
      const foreshadows = related.filter(m => storyView(m) === 'foreshadow');
      const secrets = related.filter(m => storyView(m) === 'secret');
      const statusText = person?.status === 'candidate' ? '待确认人物 · 候选' : person ? '人物 · 档案已记录' : '人物 · 档案待补充';
      host.querySelectorAll('.graph-node.is-selected').forEach(node => node.classList.remove('is-selected'));
      g.classList.add('is-selected');
      const connected = edges.filter(e => e.from === name || e.to === name).map(e => ({ name: e.from === name ? e.to : e.from, label: e.label, direction: e.from === name ? '指向' : '来自' }));
      const links = connected.length ? connected.map(e => `<button class="person-link" type="button" data-person="${esc(e.name)}"><span>${esc(e.name)}</span><small>${esc(e.direction)} · ${esc(e.label)}</small></button>`).join('') : '<span class="person-card-empty">暂无关系记录</span>';
      const facts = personFacts.length ? `<div class="person-facts">${personFacts.map(([key,value]) => `<span><b>${esc(key)}</b>${esc(personFactValue(value))}</span>`).join('')}</div>` : '';
      host.insertAdjacentHTML('beforeend', `<aside class="person-peek"><div class="person-card-head"><span class="person-avatar">${esc(name.slice(0,1))}</span><div class="person-card-heading"><div class="eyebrow">人物档案</div><h3>${esc(name)}</h3><span class="person-card-status">${esc(statusText)}</span></div><button class="person-card-close" type="button" aria-label="关闭人物档案">×</button></div><div class="person-card-body"><section class="person-card-section"><h4>人物简介</h4><p>${esc(person?.content || '暂无人物档案内容。可以通过整理对话补充人物身份、经历与特征。')}</p>${facts}</section><section class="person-card-section"><h4>人物关系 <span>${connected.length}</span></h4><div class="person-links">${links}</div></section><section class="person-card-section"><h4>剧情参与 <span>${events.length}</span></h4>${personMemoryRows(events)}</section><section class="person-card-section"><h4>相关伏笔 <span>${foreshadows.length}</span></h4>${personMemoryRows(foreshadows)}</section><section class="person-card-section"><h4>相关秘密 <span>${secrets.length}</span></h4>${personMemoryRows(secrets, true)}</section></div></aside>`);
      host.querySelector('.person-peek button').onclick = () => host.querySelector('.person-peek')?.remove();
      host.querySelectorAll('.person-secret-toggle').forEach(button => button.onclick = () => { const secret = host.querySelector(`.person-secret-text[data-secret-index="${button.dataset.secretIndex}"]`), knowledge = host.querySelector(`.person-secret-knowledge[data-secret-index="${button.dataset.secretIndex}"]`); const hidden = secret.classList.toggle('is-hidden'); knowledge?.classList.toggle('is-hidden', hidden); button.textContent = hidden ? '揭示秘密' : '收起秘密'; });
      host.querySelectorAll('.person-link').forEach(link => link.onclick = () => {
        const target = link.dataset.person;
        const targetNode = [...host.querySelectorAll('.graph-node')].find(node => node.dataset.name === target);
        if (targetNode) { host.querySelectorAll('.graph-node.is-selected').forEach(node => node.classList.remove('is-selected')); targetNode.classList.add('is-selected'); }
        openPerson(target);
      });
    };
    const openPerson = target => {
      if (target !== name) {
        const targetNode = [...host.querySelectorAll('.graph-node')].find(node => node.dataset.name === target);
        if (targetNode) targetNode.focus();
      }
      const card = host.querySelector('.person-peek');
      if (target !== name && card) { card.remove(); const targetNode = [...host.querySelectorAll('.graph-node')].find(node => node.dataset.name === target); targetNode?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true })); }
    };
    let pointerStart = null, moved = false;
    g.addEventListener('pointerdown', e => {
      if (e.button !== 0) return;
      e.preventDefault();
      const point = svg.createSVGPoint(); point.x = e.clientX; point.y = e.clientY;
      const local = point.matrixTransform(svg.getScreenCTM().inverse());
      pointerStart = { x: local.x, y: local.y, nodeX: pos.get(name).x, nodeY: pos.get(name).y };
      moved = false; g.setPointerCapture(e.pointerId); g.classList.add('dragging');
    });
    g.addEventListener('pointermove', e => {
      if (!pointerStart) return;
      const point = svg.createSVGPoint(); point.x = e.clientX; point.y = e.clientY;
      const local = point.matrixTransform(svg.getScreenCTM().inverse());
      if (!moved && Math.hypot(local.x - pointerStart.x, local.y - pointerStart.y) < 4) return;
      moved = true;
      pos.set(name, { x: Math.max(nodeW / 2 + 26, Math.min(width - nodeW / 2 - 26, pointerStart.nodeX + local.x - pointerStart.x)), y: Math.max(nodeH / 2 + 26, Math.min(height - nodeH / 2 - 26, pointerStart.nodeY + local.y - pointerStart.y)) });
      const p = pos.get(name); g.setAttribute('transform', `translate(${p.x-nodeW/2},${p.y-nodeH/2})`);
      edges.forEach((edge, index) => { if (edge.from !== name && edge.to !== name) return; const geometry = edgeGeometry(edge, index); host.querySelector(`.graph-edge[data-edge-index="${index}"]`)?.setAttribute('d', geometry.d); const label = host.querySelector(`.edge-label[data-edge-index="${index}"]`); if (label) { label.setAttribute('x', geometry.lx); label.setAttribute('y', geometry.ly - 4); } });
    });
    g.addEventListener('pointerup', e => {
      if (!pointerStart) return;
      g.classList.remove('dragging');
      if (moved) {
        const saved = Object.fromEntries([...pos].map(([nodeName, p]) => [nodeName, { x: p.x / width, y: p.y / height }]));
        try { localStorage.setItem(layoutKey, JSON.stringify(saved)); } catch {}
      } else open();
      pointerStart = null;
      if (g.hasPointerCapture(e.pointerId)) g.releasePointerCapture(e.pointerId);
    });
    g.addEventListener('pointercancel', () => { pointerStart = null; g.classList.remove('dragging'); });
    g.addEventListener('keydown', e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); open(); } });
  });
}
async function promote(m) {
  const target = prompt('晋升到哪一层？输入 BRANCH、STORY 或 WORKSPACE', 'BRANCH'); if (!target) return;
  const scope = target.toUpperCase(), id = scope === 'BRANCH' ? current.branch.id : scope === 'STORY' ? current.story.id : scope === 'WORKSPACE' ? current.workspace.id : '';
  if (!id) { toast('目标范围请输入 BRANCH、STORY 或 WORKSPACE'); return; }
  const reason = prompt('说明晋升理由（可留空）', '');
  try { await api('/api/promotions', { method: 'POST', body: JSON.stringify({ memory_id: m.id, target_scope_type: scope, target_id: id, reason: reason || '' }) }); toast('已提交晋升审核'); } catch (e) { toast(e.message); }
}
function openCreate(type, parent) {
  createMode = type; $('#dialogTitle').textContent = `新建${labels[type]}`; $('#entityName').value = ''; $('#entityDescription').value = '';
  $('#parentLabel').classList.toggle('hidden', type === 'workspace'); $('#parentSelect').innerHTML = `<option value="${parent?.id || ''}">${esc(parent?.name || '')}</option>`; $('#createDialog').showModal();
}
async function createStory() {
  try {
    let workspace = tree[0];
    if (!workspace) { const created = await api('/api/workspaces', { method: 'POST', body: JSON.stringify({ name: '故事空间' }) }); workspace = { ...created, type: 'workspace', children: [] }; }
    openCreate('story', workspace);
  } catch (e) { toast(e.message); }
}
async function createThread() {
  const story = allStories().find(st => st.id === selectedStoryId);
  if (!story) { toast('先创建或选择一个故事'); return; }
  try {
    let branch = story.children[0];
    if (!branch) branch = await api(`/api/stories/${story.id}/branches`, { method: 'POST', body: JSON.stringify({ name: '默认' }) });
    openCreate('thread', branch);
  } catch (e) { toast(e.message); }
}
async function submitCreate(e) {
  e.preventDefault(); const name = $('#entityName').value.trim(), description = $('#entityDescription').value.trim();
  try { let result; if (createMode === 'workspace') result = await api('/api/workspaces', { method: 'POST', body: JSON.stringify({ name }) }); else { const parent = $('#parentSelect').value; const routes = { story: `/api/workspaces/${parent}/stories`, branch: `/api/stories/${parent}/branches`, thread: `/api/branches/${parent}/threads` }; result = await api(routes[createMode], { method: 'POST', body: JSON.stringify({ name, description }) }); }
    const createdType = createMode;
    if (createdType === 'story') { selectedWorkspaceId = $('#parentSelect').value; selectedStoryId = result.id; current = null; }
    $('#createDialog').close(); await refresh(); if (createdType === 'thread') { const th = allThreads().find(x => x.id === result.id); if (th) await select(th); } toast(`${labels[createdType]}已创建`);
  } catch (e) { toast(e.message); }
}
function openMemory(kind = 'event', board = 'auto') { $('#memoryKind').value = kind; $('#memoryKind').dispatchEvent(new Event('change')); $('#storyView').value = board; $('#storyViewLabel').classList.toggle('hidden', kind === 'character' || kind === 'state' || kind === 'relationship' || kind === 'world'); $('#memoryTitle').value = ''; $('#memoryContent').value = ''; $('#memoryScope').value = 'THREAD'; $('#memoryDialog').showModal(); }
function openRelationship() { openMemory('relationship'); $('#relationFrom').value = ''; $('#relationTo').value = ''; $('#relationLabel').value = ''; }
async function saveMemory(e) {
  e.preventDefault(); if (!current) { toast('先选择一个线程'); return; }
  const kind = $('#memoryKind').value; let data = {};
  const board = $('#storyView').value;
  if (board !== 'auto' && kind !== 'relationship' && kind !== 'character' && kind !== 'state') data.story_view = board;
  if (kind === 'relationship') { const from = $('#relationFrom').value.trim(), to = $('#relationTo').value.trim(), label = $('#relationLabel').value.trim(); if (!from || !to || !label) { toast('请补齐关系起点、终点和描述'); return; } data = { from, to, label, directed: true }; if (!$('#memoryTitle').value.trim()) $('#memoryTitle').value = `${from} → ${to}`; if (!$('#memoryContent').value.trim()) $('#memoryContent').value = `${from}${label}${to}。`; }
  try { await api('/api/memories', { method: 'POST', body: JSON.stringify({ session_id: current.session.id, kind, title: $('#memoryTitle').value, content: $('#memoryContent').value, data, scope_type: $('#memoryScope').value }) }); $('#memoryDialog').close(); $('#memoryContent').value = ''; $('#memoryTitle').value = ''; toast('记忆已保存'); await loadMemories(); } catch (e) { toast(e.message); }
}
async function loadPromotions() {
  try { const ps = await api('/api/promotions?status=pending'); $('#pendingCount').textContent = ps.length; const l = $('#promotionList'); l.innerHTML = '';
    if (!ps.length) { l.innerHTML = '<div class="empty-list"><div class="empty-list-mark">✓</div><strong>目前没有待审核申请</strong></div>'; return; }
    for (const p of ps) { const el = document.createElement('article'); el.className = 'memory-card'; el.innerHTML = `<div class="memory-icon">↑</div><div><h3 class="memory-title">${esc(p.title || '无标题')}</h3><div class="memory-content">${esc(p.content)}</div><div class="meta"><span class="badge">THREAD → ${esc(p.target_scope_type)}</span><span>${esc(p.reason || '无晋升理由')}</span><span>${new Date(p.created_at).toLocaleString()}</span></div></div><div class="approval-actions"><button class="approve" data-approve>批准</button><button data-reject>拒绝</button></div>`;
      for (const [sel, approve] of [['[data-approve]', true], ['[data-reject]', false]]) el.querySelector(sel).onclick = async () => { try { await api(`/api/promotions/${p.id}/review`, { method: 'POST', body: JSON.stringify({ approve }) }); toast(approve ? '已晋升到共享层' : '申请已拒绝'); loadPromotions(); loadMemories(); } catch (e) { toast(e.message); } }; l.append(el);
    }
  } catch (e) { toast(e.message); }
}
function showTab(tab) {
  activeTab = tab; $$('.tab').forEach(b => b.classList.toggle('active', b.dataset.tab === tab)); const promotions = tab === 'promotions';
  $('#memoriesPanel').classList.toggle('hidden', promotions); $('#promotionsPanel').classList.toggle('hidden', !promotions);
  if (promotions) loadPromotions(); else renderMemoryView();
}
$$('.tab').forEach(b => b.onclick = () => showTab(b.dataset.tab));
$('#reviewPromotions').onclick = () => showTab('promotions');
$('#newWorkspace').onclick = $('#emptyCreate').onclick = () => openCreate('workspace'); $('#createForm').addEventListener('submit', submitCreate); $('#memoryForm').addEventListener('submit', saveMemory);
$('#cancelCreate').onclick = $('#closeCreate').onclick = () => $('#createDialog').close();
$('#cancelMemory').onclick = $('#closeMemory').onclick = () => $('#memoryDialog').close();
$('#storySelect').onchange = () => { selectedStoryId = $('#storySelect').value; current = null; renderTree(); activateSelectedPath(); };
$('#threadSelect').onchange = activateSelectedPath;
$('#deleteLevel').onchange = () => { $('#deleteEntity').disabled = !({ story: selectedStoryId, thread: current?.id }[$('#deleteLevel').value]); };
$('#pathNewStory').onclick = createStory;
$('#pathNewThread').onclick = createThread;
$('#deleteEntity').onclick = async () => {
  const level = $('#deleteLevel').value;
  const selected = { story: allStories().find(st => st.id === selectedStoryId), thread: current }[level];
  if (!selected) return;
  const impacts = { story: '该故事下的所有线程、会话和记忆', thread: '该线程的会话和记忆' };
  if (!confirm(`确定永久删除「${selected.name}」？\n\n同时删除：${impacts[level]}。此操作无法撤销。`)) return;
  try {
    await api(`/api/${level === 'story' ? 'stories' : 'threads'}/${selected.id}`, { method: 'DELETE' });
    current = null; if (level === 'story') selectedStoryId = '';
    toast(`${labels[level]}已删除`); await refresh();
  } catch (e) { toast(e.message); }
};
$('#addMemory').onclick = () => openMemory(activeTab === 'network' ? 'character' : activeTab === 'plot' ? 'event' : 'note', activeTab === 'suspense' ? 'foreshadow' : 'auto');
$('#newRelationship').onclick = openRelationship; $('#memoryKind').onchange = () => $('#relationshipFields').classList.toggle('hidden', $('#memoryKind').value !== 'relationship');
$('#search').oninput = () => { clearTimeout(searchTimer); searchTimer = setTimeout(loadMemories, 180); }; $('#tokenButton').onclick = () => { $('#tokenInput').value = token; $('#tokenDialog').showModal(); };
$('#saveToken').onclick = e => { e.preventDefault(); token = $('#tokenInput').value.trim(); localStorage.setItem('sme-token', token); $('#tokenDialog').close(); toast('Token 已保存'); refresh(); };

function providerConfig(service) {
  const prefix = service === 'llm' ? 'llm' : 'embedding';
  const provider = $(`#${prefix}Provider`), selected = provider.selectedOptions[0];
  return { provider: provider.value, base_url: $(`#${prefix}BaseURL`).value.trim(), model: $(`#${prefix}Model`).value.trim(), api_key: $(`#${prefix}APIKey`).value.trim() };
}
function showSettings() {
  $('#pathBar').classList.add('hidden'); $('#empty').classList.add('hidden'); $('#workspace').classList.add('hidden'); $('#settingsView').classList.remove('hidden');
  $('#heading').textContent = '模型设置'; $('#breadcrumbs').textContent = 'LLM 记忆抽取 · Embedding 语义向量';
  loadSettings();
}
function hideSettings() {
  $('#settingsView').classList.add('hidden'); $('#pathBar').classList.toggle('hidden', !tree.length);
  if (current) { $('#empty').classList.add('hidden'); $('#workspace').classList.remove('hidden'); $('#heading').textContent = current.name; $('#breadcrumbs').textContent = `${current.story.name}  /  ${current.name}`; }
  else { $('#workspace').classList.add('hidden'); $('#empty').classList.remove('hidden'); }
}
async function loadSettings() {
  try {
    const data = await api('/api/settings');
    for (const [service, cfg] of [['llm', data.llm], ['embedding', data.embedding]]) {
      const prefix = service === 'llm' ? 'llm' : 'embedding', select = $(`#${prefix}Provider`);
      const known = [...select.options].some(o => o.value === cfg.provider);
      select.value = known ? cfg.provider : 'custom';
      $(`#${prefix}BaseURL`).value = cfg.base_url || '';
      $(`#${prefix}Model`).value = cfg.model || '';
      $(`#${prefix}APIKey`).value = '';
      $(`#${prefix}ClearKey`).checked = false;
      $(`#${prefix}KeyStatus`).textContent = cfg.key_configured ? '已配置 · 留空可保留' : '未配置';
      const status = $(`#${prefix}Status`); status.textContent = ''; status.className = 'provider-status';
    }
  } catch (e) { toast(e.message); }
}
$('#settingsButton').onclick = showSettings;
$('#settingsBack').onclick = hideSettings;
for (const service of ['llm', 'embedding']) {
  const prefix = service === 'llm' ? 'llm' : 'embedding';
  $(`#${prefix}Provider`).onchange = e => { const base = e.currentTarget.selectedOptions[0]?.dataset.base; if (base) $(`#${prefix}BaseURL`).value = base; };
  $(`[data-probe="${service}"]`).onclick = async e => {
    const button = e.currentTarget, status = $(`#${prefix}Status`); button.disabled = true; status.className = 'provider-status'; status.textContent = '正在探测模型…';
    try {
      const result = await api('/api/settings/models', { method: 'POST', body: JSON.stringify({ service, config: providerConfig(service) }) });
      const list = $(`#${prefix}Models`); list.innerHTML = result.models.map(id => `<option value="${esc(id)}"></option>`).join('');
      if (result.models.length && !$(`#${prefix}Model`).value) $(`#${prefix}Model`).value = result.models[0];
      status.className = 'provider-status success'; status.textContent = result.models.length ? `找到 ${result.models.length} 个模型，可在模型框中选择。` : '接口可用，但没有返回模型列表；可以手动填写模型 ID。';
    } catch (err) { status.className = 'provider-status error'; status.textContent = err.message; }
    finally { button.disabled = false; }
  };
  $(`[data-test="${service}"]`).onclick = async e => {
    const button = e.currentTarget, status = $(`#${prefix}Status`); button.disabled = true; status.className = 'provider-status'; status.textContent = '正在发送最小测试请求…';
    try {
      const result = await api('/api/settings/test', { method: 'POST', body: JSON.stringify({ service, config: providerConfig(service) }) });
      status.className = 'provider-status success'; status.textContent = result.message;
    } catch (err) { status.className = 'provider-status error'; status.textContent = err.message; }
    finally { button.disabled = false; }
  };
}
$('#settingsForm').addEventListener('submit', async e => {
  e.preventDefault(); const button = $('#saveSettings'); button.disabled = true;
  try {
    await api('/api/settings', { method: 'PUT', body: JSON.stringify({ llm: providerConfig('llm'), embedding: providerConfig('embedding'), clear_llm_key: $('#llmClearKey').checked, clear_embedding_key: $('#embeddingClearKey').checked }) });
    $('#llmAPIKey').value = ''; $('#embeddingAPIKey').value = '';
    toast('模型配置已保存并立即生效'); await loadSettings();
  } catch (err) { toast(err.message); }
  finally { button.disabled = false; }
});
refresh();
