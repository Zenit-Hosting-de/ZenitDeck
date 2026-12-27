import { TestBed } from '@angular/core/testing';
import { PreflightResults } from './preflight-results';
import { preflightView } from './plan-model';
import { find } from './spec-helpers';
import { testCheck, testReport } from './testing';

describe('PreflightResults', () => {
  it('shows a message when no checks were reported', async () => {
    const fixture = TestBed.createComponent(PreflightResults);
    fixture.componentRef.setInput('view', preflightView(testReport([]), new Map()));
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain('Das Panel hat keine Prüfungen gemeldet.');
    expect(el.querySelector('[data-testid="preflight-ok"]')).toBeNull();
    expect(el.querySelector('[data-testid="preflight-blocked"]')).toBeNull();
  });

  it('shows success when all checks pass without warnings', async () => {
    const fixture = TestBed.createComponent(PreflightResults);
    fixture.componentRef.setInput(
      'view',
      preflightView(
        testReport([testCheck({ name: 'control_plane_count' })]),
        new Map(),
      ),
    );
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    const ok = find(el, '[data-testid="preflight-ok"]');
    expect(ok.textContent).toContain('Alle Prüfungen bestanden.');
    expect(ok.textContent).not.toContain('Warnung');
    expect(find(el, '[data-testid="preflight-server-cluster"]').textContent).toContain(
      'Bestanden',
    );
  });

  it('shows warning summary when only non-blocking checks fail', async () => {
    const fixture = TestBed.createComponent(PreflightResults);
    fixture.componentRef.setInput(
      'view',
      preflightView(
        testReport([
          testCheck({
            name: 'resources',
            serverId: 'srv-1',
            ok: false,
            blocking: false,
            message: 'low RAM',
          }),
        ]),
        new Map([['srv-1', 'cp-1']]),
      ),
    );
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    expect(find(el, '[data-testid="preflight-ok"]').textContent).toContain('1 Warnung');
    const group = find(el, '[data-testid="preflight-server-srv-1"]');
    expect(group.textContent).toContain('cp-1');
    expect(group.textContent).toContain('low RAM');
    expect(group.querySelector('[data-outcome="warning"]')).not.toBeNull();
  });

  it('shows blocking alert with hint and per-server badges', async () => {
    const fixture = TestBed.createComponent(PreflightResults);
    fixture.componentRef.setInput(
      'view',
      preflightView(
        testReport([
          testCheck({
            name: 'agent_online',
            serverId: 'srv-2',
            ok: false,
            blocking: true,
            message: 'offline',
          }),
          testCheck({
            name: 'resources',
            serverId: 'srv-2',
            ok: false,
            blocking: false,
            message: '2 CPU',
          }),
        ]),
        new Map(),
      ),
    );
    fixture.componentRef.setInput('blockedHint', 'Behebe zuerst den Agent.');
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    const blocked = find(el, '[data-testid="preflight-blocked"]');
    expect(blocked.textContent).toContain('1 Prüfung blockiert');
    expect(blocked.textContent).toContain('Behebe zuerst den Agent.');
    const group = find(el, '[data-testid="preflight-server-srv-2"]');
    expect(group.textContent).toContain('srv-2');
    expect(group.textContent).toContain('Blockiert');
    expect(group.textContent).toContain('Warnung');
    expect(group.querySelector('[data-outcome="blocking"]')).not.toBeNull();
    expect(group.querySelector('[data-outcome="warning"]')).not.toBeNull();
  });
});
