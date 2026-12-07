import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { testUser } from '../../testing/fixtures';
import { ServerNav, serverTabs, type ServerSection } from './server-nav';

describe('serverTabs', () => {
  it.each([
    { name: 'read-only', canOperate: false, want: ['uebersicht', 'dienste', 'updates'] },
    { name: 'operator', canOperate: true, want: ['uebersicht', 'dienste', 'updates', 'terminal'] },
  ])('lists the pages for $name', ({ canOperate, want }) => {
    const tabs = serverTabs('srv-1', canOperate);
    expect(tabs.map((t) => t.section)).toEqual(want);
    expect(tabs[0].link).toEqual(['/servers', 'srv-1']);
    expect(tabs.at(-1)?.link.at(-1)).toBe(canOperate ? 'terminal' : 'updates');
  });
});

describe('ServerNav', () => {
  it.each<{ role: Role; active: ServerSection; links: number }>([
    { role: Role.READONLY, active: 'dienste', links: 3 },
    { role: Role.OPERATOR, active: 'terminal', links: 4 },
    { role: Role.ADMIN, active: 'uebersicht', links: 4 },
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
  });
});
