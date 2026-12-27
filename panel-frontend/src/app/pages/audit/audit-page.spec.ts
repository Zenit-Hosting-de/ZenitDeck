import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { testUser } from '../../testing/fixtures';
import { AuditPage } from './audit-page';

describe('AuditPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it.each([Role.READONLY, Role.OPERATOR, Role.ADMIN])(
    'renders the accessible German Audit hub for role %s',
    async (role) => {
      TestBed.configureTestingModule({
        providers: [provideRouter([])],
      });
      TestBed.inject(SessionStore).set(testUser(role));
      const fixture = TestBed.createComponent(AuditPage);
      await fixture.whenStable();
      fixture.detectChanges();
      const el = fixture.nativeElement as HTMLElement;

      expect(el.querySelectorAll('h1')).toHaveLength(1);
      expect(el.querySelector('h1')?.textContent).toContain(TEXTE.audit.titel);
      expect(el.querySelector('h2')?.textContent).toContain(TEXTE.audit.terminalTitel);
      expect(el.textContent).toContain(TEXTE.audit.untertitel);
      expect(el.textContent).toContain(TEXTE.audit.terminalText);

      const link = el.querySelector<HTMLAnchorElement>('[data-testid="audit-terminal-link"]');
      expect(link).not.toBeNull();
      expect(link?.getAttribute('href')).toBe('/audit/terminal-sessions');
      expect(link?.textContent?.trim()).toBe(
        `terminal${TEXTE.audit.terminalOeffnen}`,
      );
      expect(link?.querySelector('z-icon')?.getAttribute('aria-hidden')).toBe('true');

      const notice = el.querySelector('[data-testid="audit-api-notice"]');
      expect(notice?.classList.contains('z-alert--info')).toBe(true);
      expect(notice?.getAttribute('role')).toBeNull();
      expect(notice?.textContent).toContain(TEXTE.audit.hinweisTitel);
      expect(notice?.textContent).toContain(TEXTE.audit.hinweisText);
      expect(notice?.querySelector('z-icon')?.getAttribute('aria-hidden')).toBe('true');
    },
  );
});
