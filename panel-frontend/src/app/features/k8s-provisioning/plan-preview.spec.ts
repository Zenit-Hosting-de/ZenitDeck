import { TestBed } from '@angular/core/testing';
import { PlanPreview } from './plan-preview';
import { find } from './spec-helpers';
import { testPlan, testStep } from './testing';

describe('PlanPreview', () => {
  it('shows summary, facts, warnings, destructive hint, and grouped batches', async () => {
    const fixture = TestBed.createComponent(PlanPreview);
    fixture.componentRef.setInput(
      'plan',
      testPlan({
        operation: 'upgrade',
        targetVersion: 'v1.31.4+k3s1',
        maxFailures: 2,
        destructive: true,
        warnings: ['nodes may restart'],
      }),
    );
    fixture.componentRef.setInput('serverNames', new Map([['srv-1', 'cp-1']]));
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;

    expect(find(el, '[data-testid="plan-summary"]').textContent).toContain('create k3s cluster');
    expect(find(el, '[data-testid="plan-destructive"]').textContent).toContain('Destruktiv');
    expect(el.textContent).toContain('nicht automatisch wiederherstellen');
    expect(find(el, '[data-testid="plan-warnings"]').textContent).toContain('nodes may restart');

    const text = el.textContent ?? '';
    expect(text).toContain('Upgrade');
    expect(text).toContain('v1.31.4+k3s1');
    expect(text).toContain('Tolerierte Fehler');
    expect(text).toContain('Gültig bis');

    expect(el.querySelectorAll('[data-testid^="plan-batch-"]').length).toBe(3);
    expect(el.querySelectorAll('[data-testid="plan-step"]').length).toBe(4);
    expect(el.querySelector('[data-testid="step-status"]')).toBeNull();
    // srv-1 mapped to cp-1, srv-2 falls back to srv-2, empty serverId shows dash
    expect(find(el, '[data-testid="plan-batch-1"]').textContent).toContain('cp-1');
    expect(find(el, '[data-testid="plan-batch-2"]').textContent).toContain('srv-2');
    expect(find(el, '[data-testid="plan-batch-3"]').textContent).toContain('–');
  });

  it('omits facts in compact mode', async () => {
    const fixture = TestBed.createComponent(PlanPreview);
    fixture.componentRef.setInput('plan', testPlan());
    fixture.componentRef.setInput('compact', true);
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('z-spec-list')).toBeNull();
    expect(el.querySelector('[data-testid="plan-destructive"]')).toBeNull();
  });

  it('shows step status, active batch badge, pause duration, tolerable mark, and messages in run mode', async () => {
    const steps = [
      testStep(0, {
        batch: 1,
        name: 'drain w-1',
        status: 'failed',
        error: 'timeout',
        tolerable: true,
        pauseAfterSeconds: 30,
      }),
      testStep(1, {
        batch: 2,
        name: 'upgrade w-2',
        status: 'running',
        message: 'downloading binary',
      }),
    ];
    const fixture = TestBed.createComponent(PlanPreview);
    fixture.componentRef.setInput('plan', testPlan({ steps, batches: 2 }));
    fixture.componentRef.setInput('steps', steps);
    fixture.componentRef.setInput('currentBatch', 2);
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;

    expect(el.textContent).not.toContain('Gültig bis');
    const batch1 = find(el, '[data-testid="plan-batch-1"]').textContent ?? '';
    expect(batch1).toContain('darf fehlschlagen');
    expect(batch1).toContain('Pause.');
    expect(batch1).toContain('Fehlgeschlagen');
    expect(batch1).toContain('timeout');

    const batch2 = find(el, '[data-testid="plan-batch-2"]').textContent ?? '';
    expect(batch2).toContain('Läuft');
    expect(batch2).toContain('downloading binary');
  });
});
