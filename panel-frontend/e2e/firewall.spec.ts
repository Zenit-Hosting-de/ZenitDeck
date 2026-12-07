import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import {
  firewallHandlers,
  login,
  newCalls,
  type FirewallCalls,
  type FirewallMockOptions,
} from './firewall-mock';

/**
 * Firewall: the server tab (rules, foreign rules, draft, plan with lockout
 * warnings, apply with automatic rollback and live status) and the page
 * "Firewall-Vorlagen" (list, apply a template to a server).
 *
 * The tests open the routed pages `/servers/:id/firewall` (FirewallPage) and
 * `/firewall-templates` (TemplatesPage).
 */
async function setup(page: Page, options: FirewallMockOptions = {}): Promise<FirewallCalls> {
  const calls = newCalls();
  await mockConnect(page, firewallHandlers(calls, options));
  await login(page);
  return calls;
}

async function open(page: Page, path: string, heading: string): Promise<void> {
  await page.goto(path);
  await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible();
}

const comments = (page: Page) => page.getByTestId('rule-comment');

test('read-only users see rules and foreign rules without edit actions', async ({ page }) => {
  await setup(page, { role: 'ROLE_READONLY' });
  await open(page, '/servers/srv-1/firewall', 'Firewall');

  await expect(page.getByTestId('firewall-status')).toContainText('nftables');
  await expect(comments(page)).toHaveText(['SSH admin', 'Web']);
  await expect(page.getByTestId('readonly-hint')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Regel hinzufügen' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Plan erstellen' })).toHaveCount(0);

  const foreign = page.getByTestId('foreign-rules');
  await expect(foreign).toContainText('1 Regel, nur lesbar');
  await foreign.getByText('Fremde Regeln').click();
  await expect(page.getByTestId('foreign-rule')).toContainText('table inet docker');
});

test('adds a rule with validation, reorders it and discards the draft', async ({ page }) => {
  await setup(page);
  await open(page, '/servers/srv-1/firewall', 'Firewall');

  await page.getByRole('button', { name: 'Regel hinzufügen' }).click();
  const dialog = page.getByRole('dialog', { name: 'Regel hinzufügen' });
  await dialog.getByLabel('Ports').fill('53, 70000');
  await dialog.getByLabel('Quelladressen').fill('10.0.0.0/8');
  await dialog.getByRole('button', { name: 'Regel übernehmen' }).click();
  await expect(dialog).toContainText('„70000“ ist kein gültiger Port');
  await dialog.getByLabel('Protokoll', { exact: true }).selectOption('udp');
  await dialog.getByLabel('Ports').fill('53');
  await dialog.getByLabel('Kommentar').fill('DNS intern');
  await dialog.getByRole('button', { name: 'Regel übernehmen' }).click();
  await expect(dialog).toBeHidden();

  await expect(comments(page)).toHaveText(['SSH admin', 'Web', 'DNS intern']);
  await expect(page.getByTestId('draft-badge')).toBeVisible();
  await page.getByRole('button', { name: 'Regel 3 nach oben' }).click();
  await expect(comments(page)).toHaveText(['SSH admin', 'DNS intern', 'Web']);

  await page.getByTestId('draft-discard').click();
  await expect(comments(page)).toHaveText(['SSH admin', 'Web']);
  await expect(page.getByTestId('draft-badge')).toHaveCount(0);
});

test('applying a ruleset that blocks SSH needs name and fresh TOTP, then confirms', async ({
  page,
}) => {
  const calls = await setup(page, { outcome: 'FIREWALL_APPLY_STATE_CONFIRMED', statusPolls: 2 });
  await open(page, '/servers/srv-1/firewall', 'Firewall');

  await page.getByRole('button', { name: 'Regel 1 entfernen' }).click();
  await page.getByRole('button', { name: 'Plan erstellen' }).click();

  const warnings = page.getByTestId('plan-warnings');
  await expect(warnings).toContainText('SSH wird für alle Adressen blockiert.');
  await expect(warnings).toContainText('22/tcp');
  await expect(page.getByRole('region', { name: 'Änderung im Format des Backends' })).toContainText(
    '-  tcp dport 80 accept',
  );
  expect(calls.plans[0]).toMatchObject({ serverId: 'srv-1' });

  await page.getByTestId('plan-apply').click();
  const dialog = page.getByRole('dialog', { name: 'Firewall von web-01 ändern?' });
  await expect(dialog.getByTestId('rollback-explanation')).toContainText(
    'stellt der Agent den vorherigen Regelsatz selbst wieder her',
  );
  await dialog.getByLabel('Automatischer Rollback nach').selectOption('120');
  const confirm = dialog.getByRole('button', { name: 'Trotz Warnungen anwenden' });

  await confirm.click();
  await expect(dialog).toContainText('Gib den Servernamen ein.');
  await dialog.getByLabel('Servername zur Bestätigung').fill('web-01');
  await dialog.getByLabel('Einmalcode').fill('111111');
  await confirm.click();
  await expect(dialog).toContainText('Der Einmalcode ist falsch oder abgelaufen.');
  expect(calls.applies).toHaveLength(0);

  await dialog.getByLabel('Einmalcode').fill('654321');
  await confirm.click();
  await expect(dialog).toBeHidden();
  expect(calls.totp).toEqual(['111111', '654321']);
  expect(calls.applies[0]).toMatchObject({
    serverId: 'srv-1',
    rollbackAfterSeconds: 120,
    force: true,
    confirmName: 'web-01',
    expectedCurrentHash: 'hash-current',
  });

  const status = page.getByTestId('apply-status');
  await expect(status.getByTestId('apply-state')).toHaveText(/Wartet auf Bestätigung|Bestätigt/);
  await expect(status.getByTestId('apply-state')).toHaveText('Bestätigt', { timeout: 15_000 });
  await expect(status.getByTestId('apply-outcome')).toContainText('Die Änderung ist bestätigt.');
  await expect(comments(page)).toHaveText(['Web']);
});

test('shows the countdown and an automatic rollback', async ({ page }) => {
  await setup(page, { outcome: 'FIREWALL_APPLY_STATE_ROLLED_BACK', statusPolls: 3 });
  await open(page, '/servers/srv-1/firewall', 'Firewall');

  await page.getByRole('button', { name: 'Regel 1 nach unten' }).click();
  await page.getByRole('button', { name: 'Plan erstellen' }).click();
  await expect(page.getByTestId('plan-warnings')).toHaveCount(0);
  await page.getByTestId('plan-apply').click();
  const dialog = page.getByRole('dialog', { name: 'Firewall von web-01 ändern?' });
  await expect(dialog.getByLabel('Einmalcode')).toHaveCount(0);
  await dialog.getByRole('button', { name: 'Anwenden' }).click();
  await expect(dialog).toBeHidden();

  const status = page.getByTestId('apply-status');
  await expect(status.getByTestId('apply-countdown')).toContainText(/Rollback in [01]:\d\d/);
  await expect(status.getByTestId('apply-state')).toHaveText('Zurückgerollt', { timeout: 15_000 });
  await expect(status.getByTestId('apply-outcome')).toContainText(
    'Der vorherige Regelsatz wurde wiederhergestellt.',
  );
});

test('applies a template to a server from the templates page', async ({ page }) => {
  const calls = await setup(page);
  await open(page, '/firewall-templates', 'Firewall-Vorlagen');

  await expect(page.getByTestId('template-name')).toHaveText(['webserver']);
  await page.getByRole('button', { name: 'Vorlage webserver auf einen Server anwenden' }).click();
  const pick = page.getByRole('dialog', { name: 'Vorlage „webserver“ anwenden' });
  await pick.getByLabel('Server').selectOption('srv-1');
  await pick.getByRole('button', { name: 'Plan erstellen' }).click();

  await expect(page.getByTestId('plan-view')).toContainText('Plan: Vorlage „webserver“ auf web-01');
  expect(calls.plans[0]).toMatchObject({ serverId: 'srv-1', templateName: 'webserver' });
  await page.getByTestId('plan-apply').click();
  const dialog = page.getByRole('dialog', { name: 'Vorlage „webserver“ auf web-01 anwenden?' });
  await dialog.getByRole('button', { name: 'Anwenden' }).click();
  await expect(dialog).toBeHidden();
  expect(calls.applies[0]).toMatchObject({ serverId: 'srv-1', templateName: 'webserver' });
  await expect(page.getByTestId('apply-status')).toBeVisible();
});
