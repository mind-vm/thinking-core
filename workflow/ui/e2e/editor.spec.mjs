// Drei Personen am Browser-Editor gegen eine laufende Engine (ui/demo/setup.sh):
// ben ändert im Diagramm und schlägt vor, petra bestätigt und veröffentlicht.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { expect, test } from '@playwright/test';

const tokensFile = process.env.WORKFLOW_UI_TOKENS ?? resolve(import.meta.dirname, '../demo/.state/tokens.env');
const tokens = Object.fromEntries(
  readFileSync(tokensFile, 'utf8')
    .split('\n')
    .filter((l) => l.includes('='))
    .map((l) => [l.slice(0, l.indexOf('=')), l.slice(l.indexOf('=') + 1)]),
);

/** Eine Person in einem eigenen Browser-Kontext, angemeldet, mit Fehlerprotokoll. */
async function person(browser, name) {
  const context = await browser.newContext();
  const page = await context.newPage();
  const errors = [];
  page.on('pageerror', (e) => errors.push(`pageerror: ${e.message}`));
  page.on('console', (m) => {
    if (m.type() === 'error') errors.push(`console: ${m.text()}`);
  });
  await page.addInitScript(() => {
    window.__csp = [];
    document.addEventListener('securitypolicyviolation', (e) => window.__csp.push(`${e.violatedDirective} ${e.blockedURI}`));
  });
  await page.goto('/ui/');
  await page.getByLabel('Token').fill(tokens[name.toUpperCase()]);
  await page.getByRole('button', { name: 'Anmelden' }).click();
  await expect(page.getByTestId('who')).toHaveText(name);
  return {
    page,
    errors,
    async clean() {
      const csp = await page.evaluate(() => window.__csp);
      expect(csp, 'CSP-Verstöße').toEqual([]);
      // Ein abgelehnter Aufruf (403, 409) erscheint als Netzfehler in der Konsole; das ist kein Fehler der Seite.
      expect(errors.filter((e) => !/Failed to load resource/.test(e))).toEqual([]);
      await context.close();
    },
  };
}

const node = (page, id) => page.locator(`.flowit-node[data-id="${id}"]`);
const control = (page, id, pin) => node(page, id).locator(`.flowit-bp-pin[data-pin="${pin}"] .flowit-bp-field`).locator('input, select');
const LIMIT = ['#const:LIMIT', 'v'];
const MAHNFRIST = ['#zahlung/wait:signal zahlungseingang#timeout', 'a:1'];

async function openWorkflow(page) {
  await page.goto('/ui/#/');
  await page.getByTestId('workflows').getByRole('link', { name: 'rechnungsfreigabe' }).click();
  await expect(page.locator('body[data-ready="1"]')).toHaveCount(1);
}

async function currentVersion(page) {
  await page.goto('/ui/#/');
  const cell = page.getByTestId('workflows').locator('tr', { hasText: 'rechnungsfreigabe' }).locator('td').nth(1);
  return Number((await cell.textContent()).replace('v', ''));
}

/** ben reicht ein, petra bestätigt, ben schlägt vor; zurück kommt die Seite der Vorlage bei ben. */
async function editConfirmPropose(ben, petra, [id, pin], value) {
  await openWorkflow(ben.page);
  await control(ben.page, id, pin).fill(String(value));
  await expect(ben.page.getByTestId('changes').locator('li')).toHaveCount(1);
  await ben.page.getByTestId('submit').click();
  await expect(ben.page).toHaveURL(/#\/case\//);
  const caseUrl = ben.page.url();

  await petra.page.goto(caseUrl);
  await expect(petra.page.getByTestId('criteria').locator('li')).toHaveCount(5);
  await expect(petra.page.getByTestId('propose')).toHaveCount(0);
  await petra.page.getByTestId('confirm').click();
  await expect(petra.page.getByTestId('confirm')).toHaveCount(0);

  await ben.page.reload();
  await expect(ben.page.getByTestId('confirm')).toHaveCount(0);
  await ben.page.getByTestId('propose').click();
  await expect(ben.page).toHaveURL(/#\/proposal\//);
  await expect(ben.page.getByTestId('proposal-status')).not.toHaveAttribute('data-status', 'checking', { timeout: 90_000 });
  return { caseUrl, proposalUrl: ben.page.url() };
}

test('Anmeldung, Liste und Blueprint; Felder nur für Autoren bedienbar', async ({ browser }) => {
  const ben = await person(browser, 'ben');
  const petra = await person(browser, 'petra');
  await openWorkflow(ben.page);
  expect(await ben.page.locator('.flowit-node').count()).toBeGreaterThan(20);
  await expect(control(ben.page, ...LIMIT)).toBeEnabled();
  await expect(ben.page.getByTestId('submit')).toBeDisabled();
  // Der Graph selbst ist gesperrt: kein Löschen, kein Verschieben über die Tastatur.
  const before = await ben.page.locator('.flowit-node').count();
  await node(ben.page, ...LIMIT.slice(0, 1)).click({ position: { x: 10, y: 10 } });
  await ben.page.keyboard.press('Delete');
  await expect(ben.page.locator('.flowit-node')).toHaveCount(before);

  await openWorkflow(petra.page);
  await expect(control(petra.page, ...LIMIT)).toBeDisabled();
  await expect(petra.page.getByTestId('submit')).toHaveCount(0);
  await ben.clean();
  await petra.clean();
});

test('Schwelle 15 000 wird blockiert, petra lehnt ab, ben schließt den Fall', async ({ browser }) => {
  const ben = await person(browser, 'ben');
  const petra = await person(browser, 'petra');
  const v = await currentVersion(ben.page);
  const { proposalUrl } = await editConfirmPropose(ben, petra, LIMIT, 15000);
  await expect(ben.page.getByTestId('proposal-status')).toHaveAttribute('data-status', 'blocked');
  await expect(ben.page.getByTestId('regressions').locator('li')).toHaveCount(3);
  await expect(ben.page.getByTestId('fields')).toContainText('15000');
  await expect(ben.page.getByTestId('publish')).toHaveCount(0);

  await petra.page.goto(proposalUrl);
  await expect(petra.page.getByTestId('publish')).toHaveCount(0);
  await petra.page.getByLabel('Grund der Ablehnung').fill('Über 10 000 EUR bleibt die Freigabe Pflicht (K1).');
  await petra.page.getByTestId('decline').click();
  await expect(petra.page.getByTestId('proposal-status')).toHaveAttribute('data-status', 'declined');

  await ben.page.getByRole('link', { name: /^Fall / }).click();
  ben.page.once('dialog', (d) => d.accept());
  await ben.page.getByRole('button', { name: 'Fall schließen' }).click();
  await expect(ben.page.getByText('geschlossen', { exact: true })).toBeVisible();
  expect(await currentVersion(ben.page)).toBe(v);
  await ben.clean();
  await petra.clean();
});

test('Mahnfrist geändert: bereit, petra veröffentlicht die nächste Version', async ({ browser }) => {
  const ben = await person(browser, 'ben');
  const petra = await person(browser, 'petra');
  const v = await currentVersion(ben.page);
  await openWorkflow(ben.page);
  const now = await control(ben.page, ...MAHNFRIST).inputValue();
  const next = now === '45d' ? '30d' : '45d';
  const { proposalUrl } = await editConfirmPropose(ben, petra, MAHNFRIST, next);
  await expect(ben.page.getByTestId('proposal-status')).toHaveAttribute('data-status', 'ready');
  await expect(ben.page.getByTestId('blockers')).toHaveCount(0);
  // Wer vorschlägt, veröffentlicht nicht.
  await expect(ben.page.getByTestId('publish')).toHaveCount(0);

  await petra.page.goto(proposalUrl);
  await expect(petra.page.getByTestId('stories').getByText('bestanden', { exact: true })).toHaveCount(8);
  await petra.page.getByTestId('publish').click();
  await expect(petra.page.getByTestId('proposal-status')).toHaveAttribute('data-status', 'published');
  expect(await currentVersion(petra.page)).toBe(v + 1);
  await openWorkflow(petra.page);
  await expect(control(petra.page, ...MAHNFRIST)).toHaveValue(next);
  await ben.clean();
  await petra.clean();
});

test('Szenarien zurückziehen, Rollen am Fall: anna zieht zurück, schlägt nicht vor; ben schließt', async ({ browser }) => {
  const ben = await person(browser, 'ben');
  const anna = await person(browser, 'anna');
  const petra = await person(browser, 'petra');
  await openWorkflow(ben.page);
  await control(ben.page, ...LIMIT).fill('20000');
  await ben.page.getByTestId('submit').click();
  await expect(ben.page).toHaveURL(/#\/case\//);
  const caseUrl = ben.page.url();
  // ben hat eröffnet: kein Bestätigen (er ist author), Vorschlagen erst nach der Bestätigung.
  await expect(ben.page.getByTestId('confirm')).toHaveCount(0);
  await expect(ben.page.getByTestId('propose')).toBeDisabled();

  // anna trägt die acht übernommenen Szenarien.
  await anna.page.goto(caseUrl);
  const scen = anna.page.getByTestId('scenarios');
  await expect(scen.locator('li')).toHaveCount(8);
  await expect(scen.locator('li').first()).not.toContainText('(ohne Namen)');
  await expect(anna.page.getByTestId('propose')).toHaveCount(0);
  await expect(anna.page.getByTestId('why-not')).toContainText('schlägt nicht vor');
  await expect(anna.page.getByRole('button', { name: 'Fall schließen' })).toHaveCount(0);
  await scen.locator('li', { hasText: 'ueber_limit_abgelehnt' }).getByRole('button', { name: 'Zurückziehen' }).click();
  await expect(scen.locator('li')).toHaveCount(7);
  await expect(scen).toContainText('Zurückgezogen: ueber_limit_abgelehnt (anna)');

  // petra hat weder eröffnet noch zurückgezogen: sie bestätigt; danach kein Zurückziehen mehr.
  await petra.page.goto(caseUrl);
  await petra.page.getByTestId('confirm').click();
  await expect(petra.page.getByText('bestätigt', { exact: true })).toBeVisible();
  await anna.page.reload();
  await expect(anna.page.getByTestId('scenarios').getByRole('button', { name: 'Zurückziehen' })).toHaveCount(0);

  // Die Übersicht verlinkt offene Fälle; ben schließt seinen.
  await ben.page.goto('/ui/#/');
  await expect(ben.page.getByTestId('cases').locator('tr', { hasText: '20 000' })).toHaveCount(1);
  await ben.page.goto(caseUrl);
  ben.page.once('dialog', (d) => d.accept());
  await ben.page.getByRole('button', { name: 'Fall schließen' }).click();
  await expect(ben.page.getByText('geschlossen', { exact: true })).toBeVisible();
  await ben.clean();
  await anna.clean();
  await petra.clean();
});

test('Instanz: Stand und Live-Strom', async ({ browser }) => {
  const ben = await person(browser, 'ben');
  const start = await ben.page.evaluate(async (tok) => {
    const r = await fetch('/v1/agents', {
      method: 'POST',
      headers: { Authorization: `Bearer ${tok}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ definition: 'rechnungsfreigabe', input: { auftrag: 'Test GmbH bestellt für 4200 EUR' } }),
    });
    return r.json();
  }, tokens.TENANT_TOKEN);
  try {
    await ben.page.getByLabel('Instanz-ID').fill(start.id);
    await ben.page.getByRole('button', { name: 'Öffnen' }).click();
    await expect(ben.page.locator('body[data-ready="1"]')).toHaveCount(1);
    await expect(ben.page.getByTestId('run-log')).toContainText('run.start');
    await expect(ben.page.locator('.flowit-node[data-id="/agent:klassifizieren"]')).toHaveAttribute('data-flowit-status', /running|done|error/);
  } finally {
    await ben.page.evaluate(
      async ([tok, id]) => fetch(`/v1/agents/${id}/kill`, { method: 'POST', headers: { Authorization: `Bearer ${tok}` } }),
      [tokens.TENANT_TOKEN, start.id],
    );
  }
  await ben.clean();
});
