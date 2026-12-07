import { expect, test, type Page } from '@playwright/test';
import { mockConnect, type ConnectHandler } from './connect-mock';
import { clustersHandlers, login, newCalls, type ClustersCalls } from './clusters-mock';

/**
 * How the features of Phase 1 steps 3 to 7 hang together in the app: the
 * main navigation, the tab bar of the server pages (overview, services,
 * updates, terminal; the terminal only from the operator role on), the
 * maintenance mode on the server detail page and the cluster filter of the
 * server overview. The pages themselves are covered by their own specs.
 */
type Role = 'ROLE_READONLY' | 'ROLE_OPERATOR' | 'ROLE_ADMIN';

async function setup(page: Page, role: Role = 'ROLE_ADMIN'): Promise<ClustersCalls> {
  const calls = newCalls();
  const handlers = clustersHandlers(calls);
  const user = { id: 'u1', username: 'ada', displayName: 'Ada', role };
  let signedIn = false;
  const withRole: Record<string, ConnectHandler> = {
    ...handlers,
    'AuthService/Me': (body) => (signedIn ? { user } : handlers['AuthService/Me'](body)),
    'AuthService/VerifyTotp': () => {
      signedIn = true;
      return { user };
    },
  };
  await mockConnect(page, withRole);
  await login(page);
  return calls;
}

test('main navigation links the built areas and marks the planned ones', async ({ page }) => {
  await setup(page);
  const nav = page.getByRole('navigation', { name: 'Hauptnavigation' });
  for (const [name, path] of [
    ['Updates', '/updates'],
    ['Cluster', '/clusters'],
    ['Rollouts', '/rollouts'],
    ['Alarme', '/alerts'],
  ]) {
    const link = nav.getByRole('link', { name, exact: true });
    await expect(link).toHaveAttribute('href', path);
  }
  await expect(nav.getByRole('link', { name: 'Kubernetes Geplant' })).toBeVisible();

  await nav.getByRole('link', { name: 'Cluster', exact: true }).click();
  await expect(page).toHaveURL(/\/clusters$/);
  await expect(page.getByTestId('cluster-row').first()).toBeVisible();
});

test('server pages share one tab bar and the detail page starts maintenance', async ({ page }) => {
  const calls = await setup(page);
  await page.getByRole('link', { name: 'web-01' }).click();
  await expect(page).toHaveURL(/\/servers\/srv-1$/);

  const tabs = page.getByRole('navigation', { name: 'Bereiche des Servers' });
  await expect(tabs.getByRole('link')).toHaveText(['Übersicht', 'Dienste', 'Updates', 'Terminal']);
  await expect(tabs.getByRole('link', { name: 'Übersicht' })).toHaveAttribute(
    'aria-current',
    'page',
  );

  // Maintenance mode on the overview.
  const maintenance = page.getByTestId('maintenance-state');
  await expect(maintenance).toContainText('Nicht in Wartung');
  await page.getByRole('button', { name: 'Wartung starten' }).click();
  const dialog = page.getByRole('dialog', { name: 'Wartung für web-01' });
  await dialog.getByLabel('Grund').fill('Kernel-Update');
  await dialog.getByRole('button', { name: 'Wartung starten' }).click();
  await expect.poll(() => calls.setMaintenance.length).toBe(1);
  expect(calls.setMaintenance[0]).toMatchObject({ serverId: 'srv-1', reason: 'Kernel-Update' });

  for (const [name, path, heading] of [
    ['Dienste', /\/servers\/srv-1\/dienste$/, 'Dienste'],
    ['Updates', /\/servers\/srv-1\/updates$/, 'Updates'],
    ['Terminal', /\/servers\/srv-1\/terminal$/, 'Terminal'],
  ] as const) {
    await tabs.getByRole('link', { name }).click();
    await expect(page).toHaveURL(path);
    await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible();
    await expect(tabs.getByRole('link', { name })).toHaveAttribute('aria-current', 'page');
  }

  await tabs.getByRole('link', { name: 'Übersicht' }).click();
  await expect(page).toHaveURL(/\/servers\/srv-1$/);
  await expect(page.getByRole('heading', { level: 1, name: 'web-01' })).toBeVisible();
});

test('read-only users get no terminal tab and no maintenance actions', async ({ page }) => {
  await setup(page, 'ROLE_READONLY');
  await page.goto('/servers/srv-1');
  const tabs = page.getByRole('navigation', { name: 'Bereiche des Servers' });
  await expect(tabs.getByRole('link')).toHaveText(['Übersicht', 'Dienste', 'Updates']);
  await expect(page.getByTestId('maintenance-state')).toContainText('Nicht in Wartung');
  await expect(page.getByRole('button', { name: 'Wartung starten' })).toHaveCount(0);
});

test('server overview filters by logical cluster', async ({ page }) => {
  await setup(page);
  const names = page.getByRole('table').getByRole('link');
  const shown = async () => (await names.allInnerTexts()).map((n) => n.trim()).sort();
  await expect.poll(shown).toEqual(['db-01', 'web-01', 'web-02', 'web-03']);

  const filter = page.getByLabel('Cluster', { exact: true });
  await filter.selectOption({ label: 'web' });
  await expect.poll(shown).toEqual(['web-01', 'web-02']);

  await filter.selectOption({ value: '' });
  await expect.poll(shown).toEqual(['db-01', 'web-01', 'web-02', 'web-03']);
});
