import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import {
  HelmChangeAction,
  HelmPlanSchema,
  type HelmPlan,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { settle } from '../clusters/spec-helpers';
import { HelmPlanView } from './helm-plan-view';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.plan;

async function render(plan: HelmPlan) {
  const fixture = TestBed.createComponent(HelmPlanView);
  fixture.componentRef.setInput('plan', plan);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('HelmPlanView', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('renders summary, warnings, diffs, notes, truncated flags and values digest', async () => {
    const { el } = await render(
      create(HelmPlanSchema, {
        chartVersion: '15.2.0',
        currentRevision: 4,
        unchangedCount: 3,
        warnings: ['Deprecated API used'],
        changes: [
          {
            action: HelmChangeAction.CREATE,
            kind: 'Service',
            namespace: 'apps',
            name: 'web',
            diff: '+ kind: Service',
            diffTruncated: true,
          },
          {
            action: HelmChangeAction.UPDATE,
            kind: 'Deployment',
            namespace: 'apps',
            name: 'web',
          },
        ],
        notes: 'Visit https://example.com',
        manifest: 'kind: Service',
        manifestTruncated: true,
        valuesSha256: 'abc123',
      }),
    );

    expect(text(el.querySelector('[data-testid="helm-plan-summary"]'))).toBe(
      T.zusammenfassung(1, 1, 0, 3),
    );
    expect(text(el)).toContain(T.version('15.2.0'));
    expect(text(el)).toContain(T.basis(4));
    expect(text(el)).toContain('Deprecated API used');
    const rows = el.querySelectorAll('[data-testid="helm-plan-change"]');
    expect(rows).toHaveLength(2);
    expect(text(rows[0])).toContain('Service apps/web');
    expect(text(rows[0])).toContain(T.diffGekuerzt);
    expect(rows[0].querySelector('app-ph-diff-view')).not.toBeNull();
    expect(rows[1].querySelector('app-ph-diff-view')).toBeNull();
    expect(text(el)).toContain(T.manifestGekuerzt);
    expect(text(el)).toContain(T.werteSha('abc123'));
  });

  it('shows empty changes text and omits optional sections when unset', async () => {
    const { el } = await render(
      create(HelmPlanSchema, {
        chartVersion: '1.0.0',
        currentRevision: 0,
        unchangedCount: 1,
        changes: [],
      }),
    );

    expect(text(el)).toContain(T.keineAenderungen);
    expect(text(el)).not.toContain(T.basis(0));
    expect(el.querySelector('z-alert')).toBeNull();
    expect(text(el)).not.toContain(T.manifestGekuerzt);
  });
});
