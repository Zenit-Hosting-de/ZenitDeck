import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { TEXTE } from '../../i18n/texte';
import { AuditPage } from './audit-page';

describe('AuditPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('renders the German Audit hub linking to terminal sessions and notes missing central audit API', async () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([])],
    });
    const fixture = TestBed.createComponent(AuditPage);
    await fixture.whenStable();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('h1')?.textContent).toContain(TEXTE.audit.titel);
    expect(el.textContent).toContain(TEXTE.audit.untertitel);
    expect(el.textContent).toContain(TEXTE.audit.terminalTitel);
    expect(el.textContent).toContain(TEXTE.audit.terminalText);

    const link = el.querySelector<HTMLAnchorElement>('[data-testid="audit-terminal-link"]');
    expect(link).not.toBeNull();
    expect(link?.getAttribute('href')).toBe('/audit/terminal-sessions');
    expect(link?.textContent).toContain(TEXTE.audit.terminalOeffnen);

    const notice = el.querySelector('[data-testid="audit-api-notice"]');
    expect(notice?.textContent).toContain(TEXTE.audit.hinweisTitel);
    expect(notice?.textContent).toContain(TEXTE.audit.hinweisText);
  });
});
