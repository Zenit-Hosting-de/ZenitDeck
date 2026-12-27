import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { ZAlert, ZBadge, ZDisclosure } from 'zenit-ui';
import type { HelmPlan } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { PhDiffView } from '../../placeholders/diff-view/diff-view';
import { changeActionView, changeTitle, planCounts } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Result of PlanInstall/PlanUpgrade (server side dry run): summary, chart
 * warnings, one unified diff per changed resource (Secret data redacted by
 * the panel), the new manifest and the chart notes. Read-only.
 */
@Component({
  selector: 'app-helm-plan-view',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhCodeEditor, PhDiffView, ZAlert, ZBadge, ZDisclosure],
  template: `
    <div class="z-stack" data-testid="helm-plan">
      <div class="z-cluster body-sm">
        <span data-testid="helm-plan-summary">{{ summary() }}</span>
        <span class="mono-sm z-muted">{{ T.version(plan().chartVersion) }}</span>
        @if (plan().currentRevision > 0) {
          <span class="mono-sm z-muted">{{ T.basis(plan().currentRevision) }}</span>
        }
      </div>
      @if (plan().warnings.length > 0) {
        <z-alert status="warning" icon="warning" [title]="T.warnungen">
          <ul class="helm-plan__list">
            @for (w of plan().warnings; track $index) {
              <li>{{ w }}</li>
            }
          </ul>
        </z-alert>
      }
      @if (plan().changes.length === 0) {
        <p class="body-sm z-muted">{{ T.keineAenderungen }}</p>
      }
      <section class="z-stack" [attr.aria-label]="T.region">
        @for (change of changes(); track $index) {
          <div class="z-stack helm-plan__change" data-testid="helm-plan-change">
            <div class="z-cluster">
              <z-badge [status]="change.view.badge">{{ change.view.text }}</z-badge>
              <span class="mono-sm">{{ change.title }}</span>
              @if (change.truncated) {
                <span class="caption z-subtle">{{ T.diffGekuerzt }}</span>
              }
            </div>
            @if (change.diff) {
              <app-ph-diff-view [text]="change.diff" [label]="T.diff(change.title)" />
            }
          </div>
        }
      </section>
      @if (plan().notes) {
        <app-ph-code-editor readonly language="text" [label]="T.hinweise" [value]="plan().notes" />
      }
      <z-disclosure [title]="T.manifest">
        @if (plan().manifestTruncated) {
          <p class="caption z-subtle">{{ T.manifestGekuerzt }}</p>
        }
        <app-ph-code-editor readonly [label]="T.manifest" [value]="plan().manifest" />
      </z-disclosure>
      @if (plan().valuesSha256) {
        <p class="caption mono-sm z-subtle">{{ T.werteSha(plan().valuesSha256) }}</p>
      }
    </div>
  `,
  styles: `
    .helm-plan__list {
      margin: 0;
      padding-inline-start: var(--space-5);
    }
    .helm-plan__change {
      gap: var(--space-2);
    }
  `,
})
export class HelmPlanView {
  readonly plan = input.required<HelmPlan>();

  protected readonly T = TEXTE.helm.plan;
  protected readonly summary = computed(() => {
    const c = planCounts(this.plan());
    return this.T.zusammenfassung(c.create, c.update, c.remove, this.plan().unchangedCount);
  });
  protected readonly changes = computed(() =>
    this.plan().changes.map((c) => ({
      view: changeActionView(c.action),
      title: changeTitle(c),
      diff: c.diff,
      truncated: c.diffTruncated,
    })),
  );
}
