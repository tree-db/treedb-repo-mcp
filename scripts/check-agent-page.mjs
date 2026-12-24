// Run from the repo root with playwright-core installed and Chrome available:
//   node scripts/check-agent-page.mjs
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { extname } from 'node:path';
import { chromium } from 'playwright-core';

const dir = 'internal/dashboard/';
const html = readFileSync(dir + 'dist/index.html', 'utf8')
  .replace('<!--brand-->', readFileSync(dir + 'site/brand.html', 'utf8'));

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.woff2': 'font/woff2',
  '.txt': 'text/plain; charset=utf-8',
};

function makeFixtureHandlers(mode = 'multi-repo') {
  const overview = {
    mode,
    allow_repo_admin: true,
    default_repo: 'tree-db/treedb',
    repos: ['tree-db/treedb', 'tree-db/treedb-repo-mcp'],
    counts: {
      active_agents: 2,
      stale_leases: 0,
      unread_messages: 1,
      compute_waitlist: 0,
    },
  };
  const agents = [
    {
      agent_id: 'writer',
      status: 'working',
      lane: 'Unified Control Plane',
      current_work: 'Reviewing <img src=x> code',
      repo: 'tree-db/treedb',
      push_connected: true,
    },
    {
      agent_id: 'reader',
      status: 'working',
      lane: 'Lease Scheduler',
      current_work: 'Waiting on compute_lease cwait_0123 for PR #4',
      repo: 'tree-db/treedb-repo-mcp',
      push_connected: false,
    },
  ];
  const turns = [
    {
      id: 't1',
      task_ref: '#123',
      lane: 'Lookup latency',
      status: 'done',
      agent_id: 'writer',
      repo: 'tree-db/treedb',
      files_touched: ['engine/kv/read.go'],
      work_summary: 'Reduced read latency from 23 ms to 18 ms.',
      head_sha: '012abcf',
    },
  ];
  const apiResponse = (path) => {
    const clean = path.split('?')[0];
    if (clean === '/api/overview') return overview;
    if (clean === '/api/agents') return { agents, active_before_search: agents.length };
    if (clean === '/api/turns') return { turns };
    if (clean === '/api/compute') {
      return {
        hosts: [{ host_id: 'host185', status: 'active', active_leases: 0, max_slots: 4 }],
        leases: [],
        waitlist: [],
        waitlist_count: 0,
      };
    }
    if (clean === '/api/leases') return { leases: [] };
    if (clean === '/api/messages') {
      return {
        messages: [
          {
            id: 'm1',
            from_agent: 'writer',
            to_agent: '*',
            subject: 'Cutover check',
            body: 'Unified app check <img src=x>',
            priority: 'normal',
            created_at: new Date().toISOString(),
          },
        ],
      };
    }
    if (clean === '/api/memories') return { memories: [] };
    if (clean === '/api/activity-log') return { entries: [], counts: {} };
    if (clean === '/api/dashboard') {
      return {
        mode,
        default_repo: 'tree-db/treedb',
        repos: [{ name: 'tree-db/treedb', status: 'ready', doc_outlines_count: 3 }],
        storage_history: [],
        embedding_telemetry: { active: [], samples: [] },
        tool_health: [],
        failure_groups: [],
        client_breakdown: [],
        model_breakdown: [],
      };
    }
    if (clean === '/api/auto-reviews') return { enabled: true, mode: 'shadow', allowlist: ['tree-db/treedb'], items: [] };
    if (clean === '/api/schema-health') return { storage_hygiene: { databases: [] } };
    if (clean === '/api/events') return { events: [], tool_breakdown: [] };
    if (clean === '/api/sessions') return { sessions: [] };
    if (clean === '/api/traces') return { enabled: true, traces: [] };
    return {};
  };

  return async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (url.pathname === '/dashboard' || url.pathname === '/dashboard/' || url.pathname === '/dashboard/operations') {
      return route.fulfill({ body: html, contentType: 'text/html; charset=utf-8' });
    }
    if (url.pathname === '/dashboard/outcomes.mjs') {
      return route.fulfill({ path: dir + 'outcomes.mjs', contentType: MIME['.mjs'] });
    }
    if (
      url.pathname.startsWith('/dashboard/dist/') ||
      url.pathname.startsWith('/dashboard/app/') ||
      url.pathname.startsWith('/dashboard/site/')
    ) {
      const rel = url.pathname.slice('/dashboard/'.length);
      return route.fulfill({ path: dir + rel, contentType: MIME[extname(rel)] || 'application/octet-stream' });
    }
    if (url.pathname === '/favicon.svg') {
      return route.fulfill({ path: dir + 'assets/favicon.svg', contentType: 'image/svg+xml' });
    }
    if (url.pathname === '/api/batch' && req.method() === 'POST') {
      const body = JSON.parse(req.postData() || '{}');
      const results = {};
      for (const item of body.requests || []) {
        results[item.id] = { status: 200, body: apiResponse(item.path) };
      }
      return route.fulfill({ json: { results } });
    }
    if (url.pathname.startsWith('/api/')) {
      return route.fulfill({ json: apiResponse(url.pathname) });
    }
    return route.abort();
  };
}

const browser = await chromium.launch({ channel: process.env.CHROME_CHANNEL || 'chrome' });
try {
  // 1. Multi-repo mode: exercise all 6 workspaces, XSS safety, dark & light themes, and mobile 375x800.
  const page = await browser.newPage();
  const errors = [];
  page.on('pageerror', (err) => errors.push(err.message));
  await page.route('**/*', makeFixtureHandlers('multi-repo'));

  await page.goto('http://localhost/dashboard');
  await page.waitForSelector('#viewRoot[aria-busy="false"]');
  assert.equal(await page.locator('#viewRoot img').count(), 0, 'XSS img tag must not render on agents view');

  for (const view of ['agents', 'compute', 'messages', 'knowledge', 'repos', 'telemetry']) {
    const link = page.locator(`#primaryNav a[data-view="${view}"]`);
    assert.equal(await link.isVisible(), true, `nav link ${view} must be visible in multi-repo mode`);
    await link.click();
    await page.waitForSelector(`#primaryNav a[data-view="${view}"][aria-current="page"]`);
    await page.waitForSelector('#viewRoot[aria-busy="false"]');
    assert.equal(await page.locator('#viewRoot img').count(), 0, `XSS img tag must not render on ${view}`);
  }

  // Dark & light theme switch.
  const initialTheme = await page.locator('html').getAttribute('data-theme');
  await page.locator('#themeToggle').click();
  const toggledTheme = await page.locator('html').getAttribute('data-theme');
  assert.notEqual(toggledTheme, initialTheme, 'theme toggle must flip html[data-theme]');
  await page.locator('#themeToggle').click();
  assert.equal(await page.locator('html').getAttribute('data-theme'), initialTheme, 'theme toggle must flip back');

  // Mobile 375x800 viewport: no horizontal overflow.
  await page.setViewportSize({ width: 375, height: 800 });
  await page.locator('#primaryNav a[data-view="agents"]').click();
  await page.waitForSelector('#viewRoot[aria-busy="false"]');
  assert.ok(
    await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth),
    'mobile 375x800 must not overflow horizontally',
  );

  // 2. /dashboard/operations compatibility route opens compute view.
  const ops = await browser.newPage();
  ops.on('pageerror', (err) => errors.push(err.message));
  await ops.route('**/*', makeFixtureHandlers('multi-repo'));
  await ops.goto('http://localhost/dashboard/operations');
  await ops.waitForSelector('#primaryNav a[data-view="compute"][aria-current="page"]');
  await ops.waitForSelector('#viewRoot[aria-busy="false"]');

  // 3. Standalone memory-serve mode hides repos and telemetry links.
  const standalone = await browser.newPage();
  standalone.on('pageerror', (err) => errors.push(err.message));
  await standalone.route('**/*', makeFixtureHandlers('memory-serve'));
  await standalone.goto('http://localhost/dashboard');
  await standalone.waitForSelector('#viewRoot[aria-busy="false"]');
  assert.equal(await standalone.locator('#primaryNav a[data-view="repos"]').isHidden(), true);
  assert.equal(await standalone.locator('#primaryNav a[data-view="telemetry"]').isHidden(), true);
  assert.equal(await standalone.locator('#primaryNav a[data-view="agents"]').isVisible(), true);
  assert.equal(await standalone.locator('#primaryNav a[data-view="compute"]').isVisible(), true);
  assert.equal(await standalone.locator('#primaryNav a[data-view="messages"]').isVisible(), true);
  assert.equal(await standalone.locator('#primaryNav a[data-view="knowledge"]').isVisible(), true);

  assert.deepEqual(errors, [], `unexpected page errors: ${errors.join('; ')}`);
} finally {
  await browser.close();
}
