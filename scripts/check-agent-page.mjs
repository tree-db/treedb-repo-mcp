// Run from the repo root with playwright-core installed and Chrome available.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { chromium } from 'playwright-core';

const dir = 'internal/dashboard/';
const html = readFileSync(dir+'agents.html','utf8').replace('<!--brand-->',readFileSync(dir+'site/brand.html','utf8'));
const browser = await chromium.launch({channel:process.env.CHROME_CHANNEL || 'chrome'});
try {
  const page = await browser.newPage();
  const calls = [], errors = [];
  const agents = [
    ...Array.from({length:6},(_,i)=>({agent_id:'quiet'+i,repo:'org/big',status:'idle',push_connected:true})),
    {agent_id:'reader',status:'working',current_work:'Waiting on compute_lease cwait_0123 for PR #4',repo:'org/tree'},
    {agent_id:'retry',status:'working',current_work:'Waiting to retry CI',repo:'org/retry'},
    {agent_id:'writer',status:'working',current_work:'Reviewing <img src=x> code',repo:'org/core'},
    {agent_id:'observer',status:'done',push_connected:true,summary:'Finished old task',repo:'org/core'},
    {agent_id:'builder',status:'blocked',current_work:'Needs samples',repo:'org/core'},
  ];
  let fail = false;
  let release;
  const slow = new Promise(resolve=>{release=resolve;});
  page.on('pageerror',err=>errors.push(err.message));
  await page.route('**/*',async route=>{
    const url = new URL(route.request().url());
    if (url.pathname==='/dashboard') return route.fulfill({body:html,contentType:'text/html'});
    if (url.pathname.startsWith('/dashboard/')) return route.fulfill({path:dir+url.pathname.slice(11)});
    if (url.pathname==='/api/agents') {
      calls.push(url.href);
      await slow;
      return route.fulfill(fail ? {status:503} : {json:{agents,active_before_search:agents.length}});
    }
    return route.abort();
  });
  await page.clock.install();
  await page.goto('http://localhost/dashboard');
  await page.waitForSelector('#work[aria-busy=true]');
  await page.clock.fastForward(25000);
  assert.deepEqual(calls,['http://localhost/api/agents?view=now&limit=300']);
  release();
  await page.waitForSelector('#work[aria-busy=false]');
  const text = await page.locator('#work').innerText();
  for (const word of ['Waiting','Working','Presence only','Blocked','<img src=x>']) assert.ok(text.includes(word),word);
  assert.ok(!text.includes('Finished old task'));
  assert.equal(await page.locator('#work h2').first().innerText(),'org/core');
  await page.locator('[data-presence="org/big"]').click();
  assert.equal(await page.locator('details').count(),6);
  await page.locator('[data-state=""]').click();
  await page.locator('[data-project=""]').click();
  assert.equal(await page.locator('#work img').count(),0);
  assert.equal(await page.locator('[data-state="Waiting"] b').innerText(),'2');
  const removeWhileFocused = async (selector, match, fallback) => {
    await page.locator(selector).first().focus();
    for (let i=agents.length-1;i>=0;i--) if (match(agents[i])) agents.splice(i,1);
    await page.evaluate(()=>document.getElementById('reload').click());
    await page.waitForSelector(selector,{state:'detached',timeout:4000});
    assert.ok(await page.locator(fallback).evaluate(el=>el===document.activeElement),selector);
  };
  await removeWhileFocused('[data-state="Blocked"]',a=>a.agent_id==='builder','[data-state=""]');
  await removeWhileFocused('[data-project="org/retry"]',a=>a.agent_id==='retry','[data-project=""]');
  await removeWhileFocused('[data-presence="org/big"]',a=>a.repo==='org/big','#search');
  await removeWhileFocused('summary:has-text("Reviewing")',a=>a.agent_id==='writer','#search');
  await page.locator('[data-project="org/tree"]').click();
  await page.locator('summary').focus();
  await page.keyboard.press('Enter');
  await page.waitForSelector('details[open]');
  await page.setViewportSize({width:375,height:800});
  await page.locator('#theme').click();
  assert.equal(await page.locator('html').getAttribute('data-theme'),'light');
  assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth));
  fail=true;
  await page.locator('#reload').click();
  await page.waitForSelector('#sync[data-error]');
  assert.equal(await page.locator('details[open]').count(),1);
  await page.reload();
  await page.waitForSelector('#work button');
  fail=false;
  agents.length=0;
  await page.locator('#work button').click();
  await page.getByText('No active agents.').waitFor();
  const operations = await browser.newPage();
  await operations.route('**/*', route=>new URL(route.request().url()).pathname.startsWith('/dashboard')
    ? route.fulfill({path:dir+'dashboard.html',contentType:'text/html'})
    : route.fulfill({json:{}}));
  await operations.goto('http://localhost/dashboard?repo=org/tree#fleet');
  await operations.locator('#clearScopeBtn').click({timeout:4000});
  assert.equal(operations.url(),'http://localhost/dashboard/operations#fleet');
  assert.deepEqual(errors,[]);
} finally {
  await browser.close();
}
