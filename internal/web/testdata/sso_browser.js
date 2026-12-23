// Run by TestSSOInBrowser (go test -tags browser). Each step throws on failure.
const { chromium } = require('playwright');
const assert = require('node:assert/strict');
const { ORIGIN, TUNNEL, EMERGENCY_PASSWORD, SCREENSHOTS } = process.env;

(async () => {
  const browser = await chromium.launch({ args: ['--no-proxy-server', '--host-resolver-rules=MAP replicant.test 127.0.0.1'] });
  const open = async () => (await browser.newContext({ ignoreHTTPSErrors: true, deviceScaleFactor: 2 })).newPage();
  const shot = async (page, name) => SCREENSHOTS && page.screenshot({ path: `${SCREENSHOTS}/${name}.png` });
  const step = (s) => console.log('ok', s);

  // Uninvited and personal accounts.
  let page = await open();
  await page.goto(ORIGIN + '/search?q=x&iso_min=800');
  await shot(page, 'login');
  assert.equal(await page.locator('input[type=password]').count(), 0);
  for (const who of ['sam@studio.example', 'ana@gmail.com']) {
    await page.click('text=Sign in with Google');
    await page.click(`text=${who}`);
    await page.waitForURL(/\/login\?reason=denied$/);
    assert.equal((await page.context().cookies()).length, 0);
  }
  await shot(page, 'denied');
  step('uninvited and personal accounts are denied without a cookie');

  // Invited owner, back to the page first asked for.
  await page.goto(ORIGIN + '/search?q=x&iso_min=800');
  await page.click('text=Sign in with Google');
  await page.click('text=ana@studio.example');
  await page.waitForURL(ORIGIN + '/search?q=x&iso_min=800');
  const c = (await page.context().cookies()).find((k) => k.name === '__Host-replicant_sso');
  assert.ok(c && c.secure && c.httpOnly && c.sameSite === 'Lax');
  assert.equal(await page.evaluate(() => document.cookie), '');
  await page.getByRole('link', { name: 'ana', exact: true }).waitFor();
  step('invited owner signs in, returns to the requested page, is named in the header');

  // Real form posts pass the cross-origin check.
  await page.goto(ORIGIN + '/settings/owners');
  await page.fill('input[name=email]', 'ben@studio.example');
  await page.click('button:has-text("Invite")');
  await page.waitForSelector('text=Invited. They can now sign in');
  await shot(page, 'owners');
  step('owner invites another owner');

  // Revoked elsewhere: the open page leaves by itself at the next poll.
  const other = await page.context().newPage();
  await other.goto(ORIGIN + '/drives');
  await page.click('text=Sign out everywhere');
  await other.waitForURL(ORIGIN + '/login', { timeout: 10000 });
  await other.waitForTimeout(3500);
  assert.equal(other.url(), ORIGIN + '/login');
  step('a revoked session clears open pages');

  // Logout, then Back shows nothing.
  await other.click('text=Sign in with Google');
  await other.click('text=ana@studio.example');
  await other.waitForURL(ORIGIN + '/drives');
  await other.click('text=Log out');
  await other.waitForURL(ORIGIN + '/login');
  await other.goBack().catch(() => {});
  await other.waitForURL(/\/login/);
  step('logout, and Back does not show the catalog');

  // Emergency access, on the normal address and through an SSH tunnel.
  for (const [base, name] of [[ORIGIN, 'canonical address'], [TUNNEL, 'http://localhost tunnel']]) {
    const e = await open();
    await e.goto(base + '/login');
    await e.click('text=Emergency access');
    await e.fill('input[name=password]', EMERGENCY_PASSWORD);
    let code = await (await e.request.get(base + '/test/code')).text();
    // A code works once, so the second login waits for the next one.
    for (const used = globalThis.used; code === used; ) {
      await e.waitForTimeout(1000);
      code = await (await e.request.get(base + '/test/code')).text();
    }
    globalThis.used = code;
    await e.fill('input[name=code]', code);
    if (base === ORIGIN) await shot(e, 'emergency');
    await e.click('button:has-text("Use emergency access")');
    await e.waitForURL(base + '/settings/owners');
    await e.goto(base + '/drives');
    await e.waitForSelector('.badge:has-text("Emergency access")');
    if (base === ORIGIN) await shot(e, 'emergency-session');
    step('emergency login on the ' + name);
  }

  // A plain-http, non-local address cannot keep the cookie; the page says so.
  const insecure = await open();
  await insecure.goto(TUNNEL.replace('localhost', 'replicant.test') + '/login/emergency');
  assert.ok(await insecure.locator('#insecure').isVisible());
  assert.ok(await insecure.locator('#submit').isDisabled());
  step('emergency form explains an insecure address');
  await browser.close();
})().catch((e) => { console.error(e); process.exit(1); });
