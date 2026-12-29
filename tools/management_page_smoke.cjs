// Run with Node.js and Playwright installed: node tools/management_page_smoke.cjs
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');

function latch() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return {promise, resolve};
}

async function reached(gate) {
  let timer;
  try {
    await Promise.race([gate.promise, new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error('Mock request did not reach its checkpoint')), 12000);
    })]);
  } finally {
    clearTimeout(timer);
  }
}

const root = path.resolve(__dirname, '..');
const read = name => fs.readFileSync(path.join(root, 'resources', name), 'utf8');
const quota = '/v0/management/plugins/opencode-go-omni/quota-usage';
const diagnostics = '/v0/management/plugins/opencode-go-omni/catalog-diagnostics';
const configPath = '/v0/management/plugins/opencode-go-omni/config';
const html = read('quota_page.html')
  .replace('__QUOTA_ENDPOINT__', quota)
  .replace('__DIAGNOSTICS_ENDPOINT__', diagnostics)
  .replace('__SETTINGS_FORM__', () => read('settings_form.html'))
  .replace('__SETTINGS_STYLES__', () => read('settings_styles.css'))
  .replace('__SETTINGS_SCRIPT__', () => read('settings_script.js'));
const origin = 'http://omni.test';
const card = (key_id, label = 'Synthetic label') => ({key_id, label});
const credential = {value: 'synthetic-original', remark: 'Synthetic label'};

async function fixture(browser, handlers, waitForInitialCards = true) {
  const page = await browser.newPage();
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.addInitScript(() => {
    localStorage.setItem('cli-proxy-auth', JSON.stringify({state: {managementKey: 'synthetic-management'}}));
  });
  await page.route('**/*', async route => {
    const url = new URL(route.request().url());
    assert.equal(url.origin, origin);
    if (url.pathname === '/') return route.fulfill({contentType: 'text/html; charset=utf-8', body: html});
    const json = (data, status = 200) => route.fulfill({json: data, status});
    if (url.pathname === diagnostics) return json({});
    if (url.pathname === configPath) return handlers.config(route, json);
    if (url.pathname === quota) return handlers.quota(route, json);
    return route.abort();
  });
  await page.goto(origin);
  if (waitForInitialCards) await page.locator('.credential-name').first().waitFor();
  return {page, errors};
}

async function staleSave(browser, newerFails) {
  let configuration = {'api-keys': [credential]};
  let patches = 0;
  let lists = 0;
  const entered = latch();
  const release = latch();
  const answered = latch();
  const {page, errors} = await fixture(browser, {
    config: (route, json) => {
      if (route.request().method() === 'GET') return json(configuration);
      if (++patches === 2 && newerFails) return json({}, 503);
      configuration = {...configuration, ...route.request().postDataJSON()};
      return json({});
    },
    quota: async (_route, json) => {
      if (++lists === 1) return json({cards: [card('old')]});
      entered.resolve();
      await release.promise;
      if (newerFails) await json({cards: [card('new')]});
      else await json({}, 503);
      answered.resolve();
    }
  });
  try {
    await page.locator('#settings-btn').click();
    await page.locator('#key-list input[type=password]').fill('synthetic-replacement');
    await page.locator('#save-settings').click();
    await reached(entered);
    await page.locator('#request-timeout').fill('6m');
    await page.locator('#save-settings').click();
    await page.waitForFunction(() => !document.querySelector('#save-settings').disabled);
    release.resolve();
    await reached(answered);
    await page.waitForTimeout(100);
    assert.match(await page.locator('#settings-status').innerText(), newerFails ? /HTTP 503/ : /^配置写回已确认，插件应用待确认。$/);
    assert.ok(await page.locator('#save-settings').isEnabled());
    assert.deepEqual(errors, []);
  } finally {
    release.resolve();
    await page.close();
  }
}

async function replaceCredentials(browser, all) {
  let configuration = {'api-keys': [credential, {value: 'synthetic-keep', remark: ''}]};
  const keep = card('keep', 'OpenCode Go credential last');
  const oldCards = [card('old'), keep];
  const entered = latch();
  const release = latch();
  const answered = latch();
  let updated = false;
  let oldReads = 0;
  let otherReads = 0;
  const {page, errors} = await fixture(browser, {
    config: (route, json) => {
      if (route.request().method() === 'GET') return json(configuration);
      configuration = {...configuration, ...route.request().postDataJSON()};
      updated = true;
      return json({});
    },
    quota: async (route, json) => {
      const {key_id} = route.request().postDataJSON();
      if (!key_id) return json({cards: updated ? [keep, card('new')] : oldCards});
      if (key_id !== 'old') { otherReads++; return json({usage: {}}); }
      if (++oldReads === 1) return json({usage: {}});
      entered.resolve();
      await release.promise;
      await json({usage: {}});
      answered.resolve();
    }
  });
  try {
    await page.locator('.quota-refresh').first().click();
    await page.waitForFunction(() => 'old' in JSON.parse(sessionStorage.getItem('opencode-go-omni:quota')));
    if (all) await page.locator('#refresh-all-btn').click();
    else await page.locator('.quota-refresh').first().click();
    await reached(entered);
    await page.locator('#settings-btn').click();
    await page.locator('#key-list input[type=password]').first().fill('synthetic-replacement');
    await page.locator('#save-settings').click();
    await page.waitForFunction(() => /更新的凭据列表/.test(document.querySelector('#settings-status').textContent));
    assert.match(await page.locator('#settings-status').innerText(), /插件应用待确认/);
    assert.deepEqual(await page.locator('.credential-name').allTextContents(), ['last', 'Synthetic label']);
    release.resolve();
    await reached(answered);
    await page.locator('#settings-back').click();
    await page.waitForFunction(() => !document.querySelector('#refresh-all-btn').disabled);
    await page.waitForTimeout(300);
    assert.equal(otherReads, 0);
    assert.deepEqual(await page.locator('.credential-name').allTextContents(), ['last', 'Synthetic label']);
    const cache = await page.evaluate(() => JSON.parse(sessionStorage.getItem('opencode-go-omni:quota')));
    assert.equal(Object.hasOwn(cache, 'old'), false);
    assert.deepEqual(errors, []);
  } finally {
    release.resolve();
    await page.close();
  }
}

async function supersedeInitialList(browser) {
  let configuration = {'api-keys': [credential]};
  let lists = 0;
  const entered = latch();
  const release = latch();
  const answered = latch();
  const {page, errors} = await fixture(browser, {
    config: (route, json) => {
      if (route.request().method() === 'GET') return json(configuration);
      configuration = {...configuration, ...route.request().postDataJSON()};
      return json({});
    },
    quota: async (_route, json) => {
      if (++lists > 1) return json({cards: [card('new', 'Current credential')]});
      entered.resolve();
      await release.promise;
      await json({cards: [card('old', 'Outdated credential')]});
      answered.resolve();
    }
  }, false);
  try {
    await reached(entered);
    await page.locator('#settings-btn').click();
    await page.locator('#key-list input[type=password]').fill('synthetic-new');
    await page.locator('#save-settings').click();
    await page.waitForFunction(() => /更新的凭据列表/.test(document.querySelector('#settings-status').textContent));
    release.resolve();
    await reached(answered);
    await page.waitForTimeout(100);
    assert.deepEqual(await page.locator('.credential-name').allTextContents(), ['Current credential']);
    assert.deepEqual(errors, []);
  } finally {
    release.resolve();
    await page.close();
  }
}

async function editsDuringSaveAndListTimeout(browser) {
  let configuration = {'api-keys': [credential]};
  const entered = latch();
  const release = latch();
  const drafts = [];
  const {page, errors} = await fixture(browser, {
    config: async (route, json) => {
      if (route.request().method() === 'GET') return json(configuration);
      const patch = route.request().postDataJSON();
      drafts.push(patch['api-keys'][0].value);
      if (drafts.length === 1) {
        entered.resolve();
        await release.promise;
        configuration = {...configuration, ...patch};
        return json({});
      }
      return route.abort();
    },
    quota: (_route, json) => json({cards: [card('old')]})
  });
  try {
    await page.locator('#settings-btn').click();
    const key = page.locator('#key-list input[type=password]');
    await key.fill('synthetic-submitted');
    await page.locator('#save-settings').click();
    await reached(entered);
    assert.equal(await page.locator('#save-settings').isEnabled(), false);
    await key.fill('synthetic-post-submit-edit');
    release.resolve();
    await page.waitForFunction(() => /超时/.test(document.querySelector('#settings-status').textContent), null, {timeout: 12000});
    assert.match(await page.locator('#settings-status').innerText(), /插件应用待确认/);
    assert.equal(await key.inputValue(), 'synthetic-post-submit-edit');
    await page.locator('#save-settings').click();
    await page.locator('#settings-status[data-kind=error]').waitFor();
    assert.ok(await page.locator('#save-settings').isEnabled());
    assert.deepEqual(drafts, ['synthetic-submitted', 'synthetic-post-submit-edit']);
    assert.deepEqual(errors, []);
  } finally {
    release.resolve();
    await page.close();
  }
}

(async () => {
  const browser = await chromium.launch({headless: true, channel: process.env.PLAYWRIGHT_CHANNEL || 'msedge'});
  try {
    await staleSave(browser, true);
    await staleSave(browser, false);
    console.log('PASS save completions resolved in reverse order');
    await replaceCredentials(browser, false);
    await replaceCredentials(browser, true);
    await supersedeInitialList(browser);
    console.log('PASS same-label replacement, blank remarks, reorder, stale single/all refresh and cache pruning');
    await editsDuringSaveAndListTimeout(browser);
    console.log('PASS edits during save, unchanged-list timeout, and rejected network request');
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
