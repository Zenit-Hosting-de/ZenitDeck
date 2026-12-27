import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';
import { ZToast } from 'zenit-ui';
import { Role } from '../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../core/auth/session-store';
import { Session } from '../core/auth/session';
import { AlertsLive } from '../features/alerts/alerts-live';
import { TEXTE } from '../i18n/texte';
import { testUser } from '../testing/fixtures';
import { NAV_AREAS } from './navigation';
import { Shell } from './shell';

@Component({ template: '<p>page</p>' })
class DummyPage {}

async function setup(options: {
  role?: Role;
  displayName?: string;
  logout?: () => Promise<void>;
  initialUrl?: string;
  criticalAlerts?: number;
  spyNavigate?: boolean;
} = {}) {
  const sessionStore = new SessionStore();
  sessionStore.set({
    ...testUser(options.role ?? Role.ADMIN),
    ...(options.displayName !== undefined ? { displayName: options.displayName } : {}),
  });
  const session = {
    user: sessionStore.user,
    logout: vi.fn(options.logout ?? (async () => undefined)),
  };
  const toast = { info: vi.fn(), success: vi.fn(), error: vi.fn(), warning: vi.fn() };
  const alertsLive = {
    feed: {
      loaded: signal(options.criticalAlerts !== undefined),
      critical: signal(options.criticalAlerts ?? 0),
    },
    acquire: vi.fn(() => () => undefined),
  };

  TestBed.configureTestingModule({
    providers: [
      provideRouter([
        { path: 'servers', component: DummyPage },
        { path: 'servers/:id', component: DummyPage },
        { path: 'api-tokens', component: DummyPage },
        { path: 'alerts', component: DummyPage },
        { path: 'login', component: DummyPage },
      ]),
      { provide: SessionStore, useValue: sessionStore },
      { provide: Session, useValue: session },
      { provide: ZToast, useValue: toast },
      { provide: AlertsLive, useValue: alertsLive },
    ],
  });
  const router = TestBed.inject(Router);
  if (options.initialUrl) {
    await router.navigateByUrl(options.initialUrl);
  }
  const navigateByUrl =
    options.spyNavigate === false
      ? undefined
      : vi.spyOn(router, 'navigateByUrl').mockResolvedValue(true);
  const fixture = TestBed.createComponent(Shell);
  await fixture.whenStable();
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, router, session, toast, alertsLive, navigateByUrl };
}

describe('Shell', () => {
  it.each([
    { role: Role.ADMIN, label: TEXTE.rollen.admin },
    { role: Role.OPERATOR, label: TEXTE.rollen.operator },
    { role: Role.READONLY, label: TEXTE.rollen.lesen },
    { role: Role.UNSPECIFIED, label: TEXTE.rollen.unbekannt },
  ])('renders the display name, role label, and all areas for $role', async ({ role, label }) => {
    const { el } = await setup({ role });
    expect(el.textContent).toContain(`Ada Admin · ${label}`);
    // Every top-level area permits RoleReadonly on the panel API, so all links remain visible.
    const nav = el.querySelector('nav');
    for (const area of NAV_AREAS) {
      expect(nav?.querySelector(`a[href="/${area.path}"]`)).not.toBeNull();
    }
  });

  it('falls back to username when displayName is empty', async () => {
    const { el } = await setup({ displayName: '', role: Role.OPERATOR });
    expect(el.textContent).toContain(`admin · ${TEXTE.rollen.operator}`);
  });

  it('renders semantic landmarks without redundant roles and hides decorative icons', async () => {
    const { el } = await setup({ initialUrl: '/servers' });

    const mains = el.querySelectorAll('main');
    expect(mains).toHaveLength(1);
    expect(mains[0].id).toBe('inhalt');
    expect(mains[0].getAttribute('tabindex')).toBe('-1');
    expect(mains[0].hasAttribute('role')).toBe(false);

    expect(el.querySelectorAll('[role="banner"]')).toHaveLength(1);
    expect(el.querySelectorAll('[role="contentinfo"]')).toHaveLength(1);

    const navs = el.querySelectorAll('nav');
    expect(navs).toHaveLength(1);
    expect(navs[0].hasAttribute('role')).toBe(false);
    expect(navs[0].getAttribute('aria-label')).toBe(TEXTE.app.hauptnavigation);

    const menuBtn = el.querySelector<HTMLButtonElement>('button.z-header__menu');
    expect(menuBtn?.getAttribute('aria-label')).toBe('Menü');
    expect(menuBtn?.getAttribute('aria-expanded')).toBe('false');
    expect(menuBtn?.getAttribute('aria-controls')).toBe(navs[0].id);

    for (const icon of el.querySelectorAll('z-icon')) {
      expect(icon.getAttribute('aria-hidden')).toBe('true');
    }
  });

  it('focuses main on skip-link click and prevents base-href navigation', async () => {
    const { el } = await setup({ initialUrl: '/api-tokens' });
    const skipLink = el.querySelector<HTMLAnchorElement>('a.z-skip-link');
    const main = el.querySelector<HTMLElement>('main#inhalt');
    expect(skipLink?.getAttribute('href')).toBe('#inhalt');

    const event = new MouseEvent('click', { bubbles: true, cancelable: true });
    skipLink?.dispatchEvent(event);

    expect(event.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(main);
  });

  it('renders all configured navigation areas and marks planned ones', async () => {
    const { el, alertsLive } = await setup({ initialUrl: '/api-tokens' });
    for (const area of NAV_AREAS) {
      expect(el.textContent).toContain(area.label);
    }
    if (NAV_AREAS.some((a) => a.planned)) {
      expect(el.textContent).toContain(TEXTE.navigation.gruppeGeplant);
    } else {
      expect(el.textContent).not.toContain(TEXTE.navigation.gruppeGeplant);
    }
    expect(alertsLive.acquire).toHaveBeenCalledTimes(1);
    const activeLinks = el.querySelectorAll<HTMLAnchorElement>('a[aria-current="page"]');
    expect(activeLinks).toHaveLength(1);
    expect(activeLinks[0].getAttribute('href')).toBe('/api-tokens');
  });

  it('marks parent navigation link as current on nested routes', async () => {
    const { el } = await setup({ initialUrl: '/servers/srv-1' });
    const activeLinks = el.querySelectorAll<HTMLAnchorElement>('a[aria-current="page"]');
    expect(activeLinks).toHaveLength(1);
    expect(activeLinks[0].getAttribute('href')).toBe('/servers');
    expect(activeLinks[0].closest('nav')).not.toBeNull();
    expect(el.querySelector('a.z-header__brand')?.hasAttribute('aria-current')).toBe(false);
  });

  it('closes the mobile menu on Escape inside header and restores focus to the toggle', async () => {
    const { fixture, el } = await setup({ initialUrl: '/servers' });
    const menuBtn = el.querySelector<HTMLButtonElement>('button.z-header__menu')!;
    const navLink = el.querySelector<HTMLAnchorElement>('nav a[href="/api-tokens"]')!;

    menuBtn.click();
    await fixture.whenStable();
    expect(menuBtn.getAttribute('aria-expanded')).toBe('true');

    navLink.focus();
    navLink.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await fixture.whenStable();

    expect(menuBtn.getAttribute('aria-expanded')).toBe('false');
    expect(document.activeElement).toBe(menuBtn);
  });

  it('closes the mobile menu on Escape outside header without stealing focus', async () => {
    const { fixture, el } = await setup({ initialUrl: '/servers' });
    const menuBtn = el.querySelector<HTMLButtonElement>('button.z-header__menu')!;
    const main = el.querySelector<HTMLElement>('main#inhalt')!;

    menuBtn.click();
    await fixture.whenStable();
    main.focus();

    main.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await fixture.whenStable();

    expect(menuBtn.getAttribute('aria-expanded')).toBe('false');
    expect(document.activeElement).toBe(main);
  });

  it('closes the mobile menu on outside click, focus leaving header, brand click, and navigation', async () => {
    const { fixture, el, router } = await setup({ initialUrl: '/servers', spyNavigate: false });
    const menuBtn = el.querySelector<HTMLButtonElement>('button.z-header__menu')!;
    const brand = el.querySelector<HTMLAnchorElement>('a.z-header__brand')!;
    const main = el.querySelector<HTMLElement>('main#inhalt')!;

    // Outside click
    menuBtn.click();
    await fixture.whenStable();
    expect(menuBtn.getAttribute('aria-expanded')).toBe('true');
    main.click();
    await fixture.whenStable();
    expect(menuBtn.getAttribute('aria-expanded')).toBe('false');

    // Focus moving outside header
    menuBtn.click();
    await fixture.whenStable();
    brand.dispatchEvent(new FocusEvent('focusout', { bubbles: true, relatedTarget: main }));
    await fixture.whenStable();
    expect(menuBtn.getAttribute('aria-expanded')).toBe('false');

    // Modified brand click leaves menu open; plain click closes even on same route
    menuBtn.click();
    await fixture.whenStable();
    brand.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true, ctrlKey: true }));
    await fixture.whenStable();
    expect(menuBtn.getAttribute('aria-expanded')).toBe('true');
    brand.click();
    await fixture.whenStable();
    expect(menuBtn.getAttribute('aria-expanded')).toBe('false');

    // Router navigation (e.g. alert badge or back/forward)
    menuBtn.click();
    await fixture.whenStable();
    await router.navigateByUrl('/alerts');
    await fixture.whenStable();
    expect(menuBtn.getAttribute('aria-expanded')).toBe('false');
  });

  it('logs out, shows the logout toast, and navigates to /login', async () => {
    const { fixture, el, session, toast, navigateByUrl } = await setup();
    const logoutBtn = [...el.querySelectorAll('button')].find((b) =>
      b.textContent?.includes(TEXTE.app.abmelden),
    )!;
    logoutBtn.click();
    await fixture.whenStable();
    await Promise.resolve();
    expect(session.logout).toHaveBeenCalledTimes(1);
    expect(toast.info).toHaveBeenCalledWith(TEXTE.app.abgemeldet);
    expect(navigateByUrl).toHaveBeenCalledWith('/login');
  });

  it('still shows logout toast and navigates to /login when logout RPC rejects', async () => {
    const { fixture, el, session, toast, navigateByUrl } = await setup({
      logout: async () => {
        throw new Error('panel down');
      },
    });
    const logoutBtn = [...el.querySelectorAll('button')].find((b) =>
      b.textContent?.includes(TEXTE.app.abmelden),
    )!;
    logoutBtn.click();
    await fixture.whenStable();
    await Promise.resolve();
    expect(session.logout).toHaveBeenCalledTimes(1);
    expect(toast.info).toHaveBeenCalledWith(TEXTE.app.abgemeldet);
    expect(navigateByUrl).toHaveBeenCalledWith('/login');
  });
});
