const $ = id => document.getElementById(id);
const work = $('work');
const projects = $('projects');
const search = $('search');
const sync = $('sync');
let selected = '';
let stateFilter = '';
let data;
let pending;
let recent = false;
let updated = 0;
let paused = false;

function element(tag, css, text) {
  const node = document.createElement(tag);
  if (css) node.className = css;
  if (text != null) node.textContent = text;
  return node;
}

function age(seconds) {
  if (!seconds) return '';
  const elapsed = Math.max(0, Date.now()/1000 - seconds);
  if (elapsed < 60) return 'just now';
  if (elapsed < 3600) return Math.floor(elapsed/60)+'m ago';
  if (elapsed < 86400) return Math.floor(elapsed/3600)+'h ago';
  return Math.floor(elapsed/86400)+'d ago';
}

function present(agent) {
  const {status, current_work, lane, summary} = agent;
  const terminal = ['done','idle','offline','failed','inactive'].includes(status);
  const text = current_work || summary || lane || '';
  let state = 'Present';
  if (terminal) state = 'Present';
  else if (status === 'blocked' || agent.activity_state === 'blocked') state = 'Blocked';
  else if (/\b(?:waiting (?:for|on|to)|awaiting|queued for)\b/i.test(text)) state = 'Waiting';
  else if (current_work || (status === 'working' && text)) state = 'Working';
  const title = terminal ? 'Last status: '+status : text || 'No task reported';
  const project = agent.repo || 'Unassigned';
  return {project, title, state, agent, key:agent.agent_id,
    searchable:[project, title, agent.agent_id, lane, agent.task_ref, agent.branch, state].join(' ').toLowerCase()};
}

function short(text) {
  const line = text.replace(/\bcompute_lease\s+cwait_[a-f0-9]+/gi, 'compute capacity')
    .replace(/\s*\(https?:\/\/[^ )]+\)/g, '')
    .replace(/\s+(?:->|→)\s+(?:Stage|Wave)\s.+$/i, '')
    .replace(/\s+/g,' ').trim() || text;
  if (line.length <= 119) return line;
  return line.slice(0,118).replace(/\s+\S*$/, '')+'…';
}

function field(node, label, value) {
  if (!value) return;
  const row = element('p');
  row.append(element('strong','',label),document.createTextNode(value));
  node.append(row);
}

function card(row) {
  const box = element('details');
  box.dataset.key = row.key;
  const head = element('summary');
  const meta = element('div','byline');
  const a = row.agent;
  meta.append(element('span','status '+row.state.toLowerCase(),row.state), element('code','',a.agent_id));
  if (a.task_ref && a.task_ref.length < 42) meta.append(element('span','',a.task_ref));
  const seen = element('span','age',a.push_connected ? 'Online' : a.last_seen_at ? 'Seen '+age(a.last_seen_at) : '');
  if (a.last_seen_at) seen.title = new Date(a.last_seen_at*1000).toLocaleString();
  meta.append(seen);
  head.append(meta,element('div','line',short(row.title)));
  const detail = element('div','detail');
  if (short(row.title) !== row.title) field(detail,'Work',row.title);
  if (a.lane !== row.title) field(detail,'Focus',a.lane);
  field(detail,'Task',a.task_ref);
  field(detail,'Branch',a.branch);
  field(detail,'Parent',a.parent_agent_id);
  field(detail,'Runtime',[a.model,a.host].filter(Boolean).join(' · '));
  field(detail,'Presence',[a.status, a.push_connected && 'live connection', a.active_lease_count && a.active_lease_count+' active leases'].filter(Boolean).join(' · '));
  box.append(head,detail);
  return box;
}

function reportCard(row) {
  const {turn, report, measurements, component, subsystem} = row;
  const box = element('details');
  box.dataset.key = row.key;
  const head = element('summary');
  const meta = element('div','byline');
  if (subsystem !== 'General') meta.append(element('strong','',subsystem));
  if (component !== 'Unclassified') meta.append(element('span','',component));
  meta.append(element('code','',turn.agent_id));
  const seconds = turn.created_at || Date.parse(turn.created_at_iso)/1000;
  if (seconds) {
    const time = element('time','age',age(seconds));
    time.title = new Date(seconds*1000).toLocaleString();
    meta.append(time);
  }
  head.append(meta,element('div','line',row.title));
  if (measurements.length) head.append(element('p','metric',measurements[0]));
  if (row.qualification && !measurements[0]?.includes(row.qualification)) head.append(element('small','',short(row.qualification)));
  const detail = element('div','detail');
  for (const metric of measurements.slice(1)) detail.append(element('p','metric',metric));
  field(detail,'Agent report',report);
  field(detail,'Focus',turn.lane);
  field(detail,'Task',turn.task_ref);
  field(detail,'Revision',turn.head_sha);
  field(detail,'Branch',turn.branch);
  field(detail,'Reported',turn.created_at_iso);
  if (Array.isArray(turn.files_touched)) field(detail,'Files',turn.files_touched.join(', '));
  if (Array.isArray(turn.next_steps)) field(detail,'Next',turn.next_steps.join(' · '));
  if (/^[a-z0-9.-]+\/[a-z0-9_.-]+$/i.test(row.project) && !row.project.split('/').includes('..')) {
    const ref = /^#(\d+)$/.exec(turn.task_ref);
    const sha = /^[a-f0-9]{7,40}$/i.test(turn.head_sha);
    if (ref || sha) {
      const link = element('a','',sha ? 'View commit' : 'View #'+ref[1]);
      link.href = 'https://github.com/'+row.project+(sha ? '/commit/'+turn.head_sha : '/issues/'+ref[1]);
      link.rel = 'noreferrer';
      detail.append(link);
    }
  }
  box.append(head,detail);
  return box;
}

function projectReports(rows) {
  const byIssue = new Map();
  for (const row of rows) {
    if (!row.issue) continue;
    if (!byIssue.has(row.issue)) byIssue.set(row.issue, []);
    byIssue.get(row.issue).push(row);
  }
  const items = [];
  for (const row of rows) {
    const group = byIssue.get(row.issue);
    if (group && group[0] !== row) continue;
    const latest = reportCard(row);
    items.push(latest);
    if (!group || group.length < 2) continue;
    const toggle = element('button','earlier',row.issue+' · '+group.length+' reports');
    toggle.setAttribute('aria-expanded','false');
    const earlier = element('div','previous');
    earlier.hidden = true;
    earlier.append(...group.slice(1).map(reportCard));
    toggle.onclick = () => {
      earlier.hidden = !earlier.hidden;
      toggle.setAttribute('aria-expanded',String(!earlier.hidden));
    };
    items.push(toggle,earlier);
  }
  return items;
}

function stateMatches(row,state) {
  return !state || (state==='Measured' ? row.measurements?.length : row.state===state);
}

function render() {
  if (!data) return;
  const query = search.value.toLowerCase().trim();
  const groups = new Map();
  const results = data.rows.filter(row => row.searchable.includes(query));
  const stateButtons = [];
  const focused = document.activeElement;
  const focusedState = focused.dataset.state;
  const states = recent ? ['','Measured',...new Set(data.rows.map(r=>r.subsystem))] : ['','Working','Waiting','Blocked','Present'];
  for (const state of states) {
    const label = recent ? (state==='Measured' ? 'With measurements' : state || 'All reports')
      : state === 'Present' ? 'Presence only' : state || 'All statuses';
    const count = results.filter(r=>stateMatches(r,state) && (!selected || r.project===selected)).length;
    if (state && !count && stateFilter!==state) continue;
    const btn = element('button','',label);
    btn.dataset.state = state;
    btn.append(element('b','',count));
    btn.setAttribute('aria-pressed',String(stateFilter===state));
    btn.onclick = () => { stateFilter=state; render(); };
    stateButtons.push(btn);
  }
  $('states').replaceChildren(...stateButtons);
  const matches = results.filter(r=>stateMatches(r,stateFilter));
  for (const row of matches) {
    if (!groups.has(row.project)) groups.set(row.project, []);
    groups.get(row.project).push(row);
  }
  const sorted = [...groups].sort(([a,x],[b,y])=>{
    if (recent) return Number(y.some(r=>r.measurements.length))-Number(x.some(r=>r.measurements.length)) || y.length-x.length || a.localeCompare(b);
    for (const state of ['Blocked','Waiting','Working']) {
      const difference = y.filter(r=>r.state===state).length-x.filter(r=>r.state===state).length;
      if (difference) return difference;
    }
    return y.length-x.length || a.localeCompare(b);
  });
  const focusKey = focused.closest('details')?.dataset.key;
  const expanded = new Set([...work.querySelectorAll('details[open]')].map(d=>d.dataset.key));
  const buttons = new Map([['',matches.length], ...sorted.map(([key,rows])=>[key,rows.length])]);
  if (selected && !buttons.has(selected)) buttons.set(selected,0);
  const list = [];
  for (const [key,count] of buttons) {
    const btn = element('button','',key || 'All projects');
    btn.dataset.project = key;
    btn.append(element('b','',count));
    btn.setAttribute('aria-pressed',String(selected === key));
    btn.onclick = () => { selected=key; render(); };
    list.push(btn);
  }
  projects.replaceChildren(...list);
  const content = [];
  if (data.notice) content.push(element('p','notice',data.notice));
  for (const [key,rows] of sorted) {
    if (selected && selected !== key) continue;
    const group = element('div','group');
    group.append(element('h2','',key),element('b','',rows.length));
    content.push(group);
    let visible = rows;
    if (recent) {
      const counts = new Map();
      for (const {subsystem} of rows) counts.set(subsystem,(counts.get(subsystem)||0)+1);
      if (counts.size>1) {
        const breakdown = element('div','breakdown');
        for (const [name,count] of counts) {
          const drill = element('button','',name+' · '+count);
          drill.onclick = () => drillDown(key,name);
          breakdown.append(drill);
        }
        content.push(breakdown);
      }
      if (!selected) {
        visible = [...rows].sort((a,b)=>Number(!!b.measurements.length)-Number(!!a.measurements.length)).slice(0,2);
      }
    }
    const collapse = !recent && !stateFilter && !selected && !query;
    if (collapse) visible = rows.filter(r=>r.state!=='Present');
    if (recent && selected && !query && !stateFilter) {
      content.push(...projectReports(rows));
      continue;
    }
    for (const row of visible) {
      const item = recent ? reportCard(row) : card(row);
      item.open = expanded.has(row.key);
      content.push(item);
    }
    if (collapse && visible.length<rows.length) {
      const show = element('button','showPresence','Presence only · '+(rows.length-visible.length)+' →');
      show.dataset.presence = key;
      show.onclick = () => {
        selected = key;
        stateFilter = 'Present';
        render();
        work.querySelector('summary')?.focus();
      };
      content.push(show);
    }
    if (recent && visible.length<rows.length) {
      const more = element('button','more','View all '+rows.length+' reports →');
      more.onclick = () => drillDown(key,stateFilter);
      content.push(more);
    }
  }
  if (!content.some(item=>item.tagName==='DETAILS' || item.dataset.presence)) {
    content.push(element('p','empty',query || selected ? 'No matches. Try another project or search.' : recent ? 'No completed work reported in this period.' : 'No active agents.'));
  }
  work.replaceChildren(...content);
  // A poll can remove the focused filter or agent. Keep keyboard users
  // within the same filter group or return them to the work search.
  let next;
  if (focusedState!==undefined) next = stateButtons.find(b=>b.dataset.state===focusedState) || stateButtons[0];
  else if (focused.dataset.project!==undefined) next = list.find(b=>b.dataset.project===focused.dataset.project) || list[0];
  else if (focused.dataset.presence) next = content.find(b=>b.dataset.presence===focused.dataset.presence) || search;
  else if (focusKey) next = content.find(d=>d.dataset.key===focusKey)?.querySelector('summary') || search;
  next?.focus({preventScroll:true});
}

function drillDown(project, subsystem) {
  selected = project;
  stateFilter = subsystem;
  render();
  work.querySelector('summary')?.focus({preventScroll:true});
  work.scrollIntoView({block:'start'});
}

async function read(url, signal) {
  const response = await fetch(url,{signal,cache:'no-store'});
  if (!response.ok) throw new Error(String(response.status));
  return response.json();
}

async function active(signal) {
  const result = await read('/api/agents?view=now&limit=300',signal);
  const rows = result.agents.map(present);
  const ranks = ['Blocked','Waiting','Working','Present'];
  rows.sort((a,b)=>ranks.indexOf(a.state)-ranks.indexOf(b.state));
  const total = result.active_before_search ?? rows.length;
  if (!signal.aborted) $('total').textContent = total;
  return {rows,notice: total>rows.length ? 'Showing '+rows.length+' of '+total+' active agents.' : ''};
}

// Dynamic imports have no AbortSignal and the browser can reuse a failed
// module URL. Give Retry a fresh URL only if the import failed or stalled.
let moduleAttempt = 0;
async function loadOutcomes(signal) {
  const url = './outcomes.mjs' + (moduleAttempt ? '?retry='+moduleAttempt : '');
  let onAbort;
  const aborted = new Promise((_,reject)=>{
    onAbort = () => reject(signal.reason);
    signal.addEventListener('abort',onAbort,{once:true});
  });
  try {
    return await Promise.race([import(url),aborted]);
  } catch (error) {
    moduleAttempt++;
    throw error;
  } finally {
    signal.removeEventListener('abort',onAbort);
  }
}

async function historyReports(signal) {
  const [{outcomes}, result] = await Promise.all([
    loadOutcomes(signal),
    read('/api/turns?status=done&limit=101&window='+$('period').value,signal)
  ]);
  const turns = result.turns ?? [];
  const rows = outcomes(turns.slice(0,100)).map((row,index)=>({
    ...row, key:row.turn.id || String(index), state:row.subsystem,
    searchable:[row.project,row.subsystem,row.component,row.turn.agent_id,row.turn.lane,row.turn.task_ref,row.turn.head_sha,row.report].join(' ').toLowerCase()
  }));
  const notice = (turns.length>100 ? 'Latest 100 checkpoints · ' : '')+rows.length+
    (rows.length===1 ? ' agent report' : ' agent reports')+' · Measurements as reported';
  return {rows,notice};
}

async function refresh() {
  if (pending) return;
  const controller = new AbortController();
  pending = controller;
  work.setAttribute('aria-busy','true');
  sync.removeAttribute('data-error');
  sync.textContent = data ? 'Refreshing…' : recent ? 'Loading reports…' : 'Loading agents…';
  const timeout = setTimeout(()=>controller.abort(),30000);
  try {
    const next = await (recent ? historyReports : active)(controller.signal);
    if (pending !== controller) return;
    data = next;
    render();
    updated = Date.now();
    sync.textContent = 'Updated '+new Date(updated).toLocaleTimeString();
    $('reload').setAttribute('aria-label','Refresh');
  } catch {
    if (pending !== controller) return;
    controller.abort();
    sync.dataset.error = '';
    sync.textContent = data ? 'Refresh failed · showing '+new Date(updated).toLocaleTimeString() : recent ? 'Could not load reports' : 'Could not load agents';
    $('reload').setAttribute('aria-label','Retry');
    if (!data) {
      const retry = element('button','empty','Retry');
      retry.onclick = refresh;
      work.replaceChildren(retry);
    }
  } finally {
    clearTimeout(timeout);
    if (pending === controller) {
      pending = null;
      work.setAttribute('aria-busy','false');
    }
  }
}

search.oninput = render;
$('reload').onclick = refresh;
function switchView(showReports) {
  pending?.abort();
  pending = null;
  recent = showReports;
  selected = stateFilter = search.value = '';
  data = undefined;
  $('now').setAttribute('aria-pressed',String(!recent));
  $('recent').setAttribute('aria-pressed',String(recent));
  $('period').hidden = !recent;
  $('pause').hidden = recent;
  $('filterTitle').textContent = recent ? 'Subsystems' : 'Status';
  const aside = projects.parentElement;
  const titles = [$('projectsTitle'),projects];
  if (recent) aside.prepend(...titles);
  else aside.append(...titles);
  $('total').textContent = '';
  $('total').hidden = recent;
  projects.replaceChildren();
  $('states').replaceChildren();
  work.replaceChildren(...Array.from({length:3},()=>element('div','placeholder')));
  refresh();
}
$('now').onclick = () => switchView(false);
$('recent').onclick = $('period').onchange = () => switchView(true);
$('pause').onclick = () => {
  paused = !paused;
  $('pause').textContent = paused ? '▷' : 'Ⅱ';
  $('pause').title = paused ? 'Resume refresh' : 'Pause refresh';
  $('pause').setAttribute('aria-label',$('pause').title);
  if (!paused) refresh();
};
$('theme').onclick = () => {
  const root = document.documentElement;
  root.dataset.theme = root.dataset.theme==='light' ? 'dark' : 'light';
  try { localStorage.setItem('treedb-theme',root.dataset.theme); } catch {}
};
setInterval(()=>{ if (!recent && !paused && !document.hidden && !window.getSelection()?.toString()) refresh(); },15000);
document.addEventListener('visibilitychange',()=>{ if (!recent && !paused && !document.hidden && Date.now()-updated>15000) refresh(); });
if (!location.hash || location.hash==='#main') refresh();
