import { expect, test } from '@playwright/test';
import { mockConnect } from './connect-mock';
import { login, servicesHandlers, type ServicesCalls } from './services-mock';

/**
 * Main navigation and server tabs of the Phase 3 areas: every area is a
 * built page (no "Geplant" badge) and the server pages link the container
 * tab. The areas' own flows are covered by their specs.
 */
const calls = (): ServicesCalls => ({ control: [], queries: [], follows: [], lists: 0 });

test.beforeEach(async ({ page }) => {
  await mockConnect(page, servicesHandlers({ units: [] }, calls()));
  await login(page);
});

const AREAS = [
  { link: 'Playbooks', url: /\/playbooks$/, heading: 'Playbooks' },
  { link: 'Compose', url: /\/compose$/, heading: 'Compose-Stacks' },
  { link: 'Gameserver', url: /\/gameservers$/, heading: 'Gameserver' },
  { link: 'Backups', url: /\/backups$/, heading: 'Backups' },
  { link: 'API-Tokens', url: /\/api-tokens$/, heading: 'API-Tokens' },
];

for (const area of AREAS) {
  test(`header link ${area.link} opens its page`, async ({ page }) => {
    const nav = page.getByRole('navigation', { name: 'Hauptnavigation' });
    const link = nav.getByRole('link', { name: area.link, exact: true });
    await expect(link).not.toContainText('Geplant');
    await link.click();
    await expect(page).toHaveURL(area.url);
    await expect(page.getByRole('heading', { level: 1, name: area.heading })).toBeVisible();
  });
}

test('server pages link the container tab', async ({ page }) => {
  await page.goto('/servers/srv-1/dienste');
  const tabs = page.getByRole('navigation', { name: 'Bereiche des Servers' });
  await tabs.getByRole('link', { name: 'Container' }).click();
  await expect(page).toHaveURL(/\/servers\/srv-1\/container$/);
  await expect(page.getByRole('heading', { level: 1, name: 'Container' })).toBeVisible();
});
