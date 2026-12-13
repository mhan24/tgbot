// Run with Node's test runner and playwright-core + Chromium installed.
// All requests, including Telegram and Cloudflare, are intercepted locally.
const { test, before, after } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { chromium } = require('playwright-core');

const html = readFileSync(join(__dirname, '..', 'verify_page.html'), 'utf8');
const url = 'https://verify.example/';
const launch = url + '#challenge=nonce&signature=signed';
const cf = `window.turnstile = {
  render(element, options) { window.options = options; return 'widget'; },
  remove() {}, reset() {}
}`;
let browser;
before(async () => { browser = await chromium.launch(); });
after(async () => { await browser.close(); });

async function openPage(t, {target = launch, cloudflare, respond} = {}) {
  const page = await browser.newPage({viewport: {width: 360, height: 640}});
  t.after(() => page.close());
  page.setDefaultTimeout(3000);
  const posts = [];
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  t.after(() => assert.deepEqual(errors, []));
  await page.clock.install();
  await page.route('**/*', route => {
    const req = route.request();
    const {hostname} = new URL(req.url());
    if (hostname === 'telegram.org') errors.push('unexpected Telegram SDK request');
    if (hostname === 'challenges.cloudflare.com') return cloudflare && cloudflare(route);
    if (hostname !== 'verify.example') return route.abort();
    if (req.method() === 'GET') return route.fulfill({contentType: 'text/html', body: html});
    posts.push(req.postDataJSON());
    if (respond) return respond(route, posts.length);
    return route.fulfill({json: req.postDataJSON().operation ? {question: '2 + 3'} : {message: '已通过'}});
  });
  await page.goto(target, {waitUntil: 'domcontentloaded'});
  return {page, posts};
}

test('stalled third-party scripts do not block the question or enable submission', async t => {
  const {page, posts} = await openPage(t);
  await page.waitForSelector('#question');
  assert.deepEqual(posts, [{challenge: 'nonce', signature: 'signed', operation: 'question'}]);
  await page.clock.fastForward(11000);
  await page.waitForSelector('#again');
  assert.match(await page.innerText('#message'), /人机验证/);
  assert.equal(await page.isDisabled('#submit'), true);
});

test('retry preserves the answer and rejects a stale widget token', async t => {
  const {page, posts} = await openPage(t, {
    cloudflare: route => route.fulfill({contentType: 'text/javascript', body: cf})
  });
  await page.waitForFunction(() => window.options);
  await page.fill('#answer', '5');
  await page.evaluate(() => {
    window.stale = window.options;
    window.options['error-callback']('200500');
  });
  await page.click('#again');
  assert.equal(await page.inputValue('#answer'), '5');
  await page.evaluate(() => window.stale.callback('stale-token'));
  assert.equal(await page.isDisabled('#submit'), true);
  await page.evaluate(() => window.options.callback('widget-token'));
  await page.click('#submit');
  await page.waitForSelector('#back');
  assert.equal(posts.length, 2);
  assert.deepEqual(posts[1], {challenge: 'nonce', signature: 'signed', answer: '5', token: 'widget-token'});
});

test('retry a timed out question without reloading', async t => {
  const {page, posts} = await openPage(t, {
    respond: (route, count) => {
      if (count > 1) return route.fulfill({json: {question: '2 + 3'}});
    }
  });
  await page.getByText('正在获取计算题…').waitFor();
  await page.clock.fastForward(11000);
  await page.click('#again');
  await page.waitForSelector('#question');
  assert.equal(posts.length, 2);
  assert.equal(posts[1].signature, 'signed');
});

test('a missing signature never requests a question', async t => {
  const {page, posts} = await openPage(t, {target: url + '#challenge=nonce'});
  await page.waitForSelector('#back');
  assert.match(await page.innerText('#message'), /机器人私聊/);
  assert.deepEqual(posts, []);
});

test('an invalid private link never opens the form', async t => {
  const {page, posts} = await openPage(t, {
    respond: route => route.fulfill({status: 401, json: {message: '身份已失效'}})
  });
  await page.getByText('身份已失效').waitFor();
  await page.waitForSelector('#back');
  assert.equal(await page.isHidden('#form'), true);
  assert.equal(posts.length, 1);
});

test('a delayed challenge can succeed after the retry hint appears', async t => {
  const {page} = await openPage(t, {
    cloudflare: route => route.fulfill({contentType: 'text/javascript', body: cf})
  });
  await page.waitForFunction(() => window.options);
  await page.clock.fastForward(16000);
  await page.waitForSelector('#again');
  await page.evaluate(() => window.options.callback('valid-token'));
  assert.equal(await page.isHidden('#again'), true);
  assert.equal(await page.isEnabled('#submit'), true);
});
