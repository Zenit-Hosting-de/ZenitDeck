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
  const navigateByUrl = vi.spyOn(router, 'navigateByUrl').mockResolvedValue(true);
  const fixture = TestBed.createComponent(Shell);
  await fixture.whenStable();
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, session, toast, alertsLive, navigateByUrl };
}

describe('Shell', () => {
  it.each([
    { role: Role.ADMIN, label: TEXTE.rollen.admin },
    { role: Role.OPERATOR, label: TEXTE.rollen.operator },
    { role: Role.READONLY, label: TEXTE.rollen.lesen },
    { role: Role.UNSPECIFIED, label: TEXTE.rollen.unbekannt },
  ])('renders the display name and role label for $role', async ({ role, label }) => {
    const { el } = await setup({ role });
    expect(el.textContent).toContain(`Ada Admin · ${label}`);
  });

  it('falls back to username when displayName is empty', async () => {
    const { el } = await setup({ displayName: '', role: Role.OPERATOR });
    expect(el.textContent).toContain(`admin · ${TEXTE.rollen.operator}`);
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
    const activeLink = el.querySelector<HTMLAnchorElement>('a[href="/api-tokens"]');
    expect(activeLink?.getAttribute('aria-current')).toBe('page');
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
