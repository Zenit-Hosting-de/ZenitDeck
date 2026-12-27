import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { testUser } from '../../testing/fixtures';
import { ServerNav, serverTabs, type ServerSection } from './server-nav';

describe('serverTabs', () => {
  it.each([
    {
      name: 'read-only',
      canOperate: false,
      want: ['uebersicht', 'dienste', 'updates', 'container', 'benutzer', 'firewall'],
    },
    {
      name: 'operator',
      canOperate: true,
      want: ['uebersicht', 'dienste', 'updates', 'container', 'benutzer', 'firewall', 'terminal'],
    },
  ])('lists the pages for $name', ({ canOperate, want }) => {
    const tabs = serverTabs('srv-1', canOperate);
    expect(tabs.map((t) => t.section)).toEqual(want);
    expect(tabs[0].link).toEqual(['/servers', 'srv-1']);
    expect(tabs.find((t) => t.section === 'benutzer')?.link).toEqual([
      '/servers',
      'srv-1',
      'accounts',
    ]);
    expect(tabs.find((t) => t.section === 'container')?.link).toEqual([
      '/servers',
      'srv-1',
      'container',
    ]);
    expect(tabs.at(-1)?.link.at(-1)).toBe(canOperate ? 'terminal' : 'firewall');
  });
});

describe('ServerNav', () => {
  it.each<{ role: Role; active: ServerSection; links: number }>([
    { role: Role.READONLY, active: 'dienste', links: 6 },
    { role: Role.READONLY, active: 'container', links: 6 },
    { role: Role.OPERATOR, active: 'terminal', links: 7 },
    { role: Role.ADMIN, active: 'benutzer', links: 7 },
  ])('renders $links tabs for role $role and marks $active', ({ role, active, links }) => {
    TestBed.configureTestingModule({ providers: [provideRouter([])] });
    TestBed.inject(SessionStore).set(testUser(role));
    const fixture = TestBed.createComponent(ServerNav);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('active', active);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const nav = el.querySelector('nav');
    expect(nav?.getAttribute('aria-label')).toBe(TEXTE.serverNavigation.label);
    const anchors = [...el.querySelectorAll('a')];
    expect(anchors).toHaveLength(links);
    const current = anchors.filter((a) => a.getAttribute('aria-current') === 'page');
    expect(current.map((a) => a.textContent?.trim())).toEqual([TEXTE.serverNavigation[active]]);
    const inactive = anchors.filter((a) => a.textContent?.trim() !== TEXTE.serverNavigation[active]);
    expect(inactive.every((a) => !a.hasAttribute('aria-current'))).toBe(true);
    expect(anchors.map((a) => a.getAttribute('href'))).toEqual(
      serverTabs('srv-1', role !== Role.READONLY).map((tab) => tab.link.join('/')),
    );
  });

  it('updates active marker and terminal tab reactively when inputs or role change', () => {
    TestBed.configureTestingModule({ providers: [provideRouter([])] });
    const store = TestBed.inject(SessionStore);
    store.set(testUser(Role.READONLY));
    const fixture = TestBed.createComponent(ServerNav);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('active', 'terminal');
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    // Terminal is hidden for READONLY so no link carries aria-current.
    expect(el.querySelectorAll('a')).toHaveLength(6);
    expect(el.querySelector('a[aria-current="page"]')).toBeNull();

    // Promoting to OPERATOR exposes Terminal and marks it active.
    store.set(testUser(Role.OPERATOR));
    fixture.detectChanges();
    expect(el.querySelectorAll('a')).toHaveLength(7);
    expect(el.querySelector('a[aria-current="page"]')?.textContent?.trim()).toBe(
      TEXTE.serverNavigation.terminal,
    );

    // Switching active section moves aria-current="page".
    fixture.componentRef.setInput('active', 'firewall');
    fixture.detectChanges();
    const current = [...el.querySelectorAll('a[aria-current="page"]')];
    expect(current.map((a) => a.textContent?.trim())).toEqual([TEXTE.serverNavigation.firewall]);
  });
});
