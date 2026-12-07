import { expect, test, type Page } from '@playwright/test';
import { mockConnect } from './connect-mock';
import { login, playbooksHandlers, type PlaybooksCalls } from './playbooks-mock';

/**
 * Playbooks: list with built-in badge, run wizard (params, target, plan,
 * start, progress), run history and the editor. Needs PLAYBOOKS_ROUTES in
 * app.routes (see the wiring notes of the feature).
 */
async function setup(page: Page): Promise<PlaybooksCalls> {
  const calls: PlaybooksCalls = { plans: [], runs: [], creates: [] };
  await mockConnect(page, playbooksHandlers(calls));
  await login(page);
  return calls;
}

test('lists playbooks with the built-in badge and the run history', async ({ page }) => {
  await setup(page);
  await page.goto('/playbooks');
  await expect(page.getByRole('heading', { level: 1, name: 'Playbooks' })).toBeVisible();
  await expect(page.getByTestId('playbook-title')).toHaveText(['Server härten', 'Demo']);
  await expect(page.getByTestId('builtin-badge')).toHaveCount(1);
  await expect(page.getByTestId('playbook-delete')).toHaveCount(1);
  await expect(page.getByTestId('run-row')).toContainText('Erfolgreich');

  await page.getByRole('link', { name: 'Ausführung von demo ansehen' }).click();
  await expect(page).toHaveURL(/\/playbooks\/runs\/run-1$/);
  await expect(page.getByTestId('run-step')).toHaveCount(2);
});

test('runs a playbook through the wizard', async ({ page }) => {
  const calls = await setup(page);
  await page.goto('/playbooks/pb-1/run');
  await expect(page.getByTestId('param-unit')).toHaveValue('nginx.service');
  await page.getByTestId('param-unit').fill('caddy.service');
  await page.getByTestId('wizard-next').click();

  await page.getByTestId('server-web-1').locator('input').check();
  await page.getByTestId('server-web-2').locator('input').check();
  await page.getByTestId('wizard-plan').click();
  await expect(page.getByTestId('plan-server')).toHaveCount(2);
  expect(JSON.parse(calls.plans[0]['paramsJson'] as string)).toEqual({ unit: 'caddy.service' });

  await page.getByTestId('wizard-next').click();
  await page.getByTestId('wizard-start').click();
  await expect(page.getByTestId('progress')).toBeVisible();
  expect(calls.runs).toHaveLength(1);
  expect(calls.runs[0]['planId']).toBe('plan-1');
  await page.getByTestId('open-run').click();
  await expect(page).toHaveURL(/\/playbooks\/runs\/run-1$/);
});

test('creates a playbook in the editor', async ({ page }) => {
  const calls = await setup(page);
  await page.goto('/playbooks/new');
  await page.getByTestId('def-name').fill('web-restart');
  await page.getByTestId('def-title').fill('Web neu starten');
  await page.getByTestId('step-name').fill('Neustart');
  await page.getByTestId('field-unit').fill('nginx.service');
  await page.getByTestId('editor-save').click();
  await expect.poll(() => calls.creates.length).toBe(1);
  const def = JSON.parse(calls.creates[0]['definitionJson'] as string);
  expect(def.steps[0]).toMatchObject({ kind: 'service', action: { unit: 'nginx.service' } });
});
