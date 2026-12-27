import { ChangeDetectionStrategy, Component, computed, inject, input } from '@angular/core';
import { ZAlert, ZBadge, ZSpecList, ZTable, ZTableContainer, type ZSpecItem } from 'zenit-ui';
import type { ProvPlan, ProvStep } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { formatDuration } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { groupByBatch, planFacts } from './plan-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Preview of a provisioning plan (also the step view of a running plan):
 * summary, facts (operation, number of batches and actions, target version,
 * validity), the warnings of the plan, a "Destruktiv" badge with its
 * explanation and the steps grouped by batch. Steps of a batch run in
 * parallel. With `steps` set (a run), the step status is shown as well and
 * `currentBatch` is marked.
 */
@Component({
  selector: 'app-k8s-plan-preview',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZBadge, ZSpecList, ZTable, ZTableContainer],
  template: `
    <div class="z-stack" data-testid="plan-preview">
      <div class="z-cluster">
        @if (plan().summary) {
          <p class="body-sm" data-testid="plan-summary">{{ plan().summary }}</p>
        }
        @if (plan().destructive) {
          <z-badge status="danger" data-testid="plan-destructive">{{ T.destruktiv }}</z-badge>
        }
      </div>
      @if (!compact()) {
        <z-spec-list [items]="facts()" />
      }
      @if (plan().destructive) {
        <p class="body-sm">{{ T.destruktivHinweis }}</p>
      }
      @if (plan().warnings.length > 0) {
        <z-alert
          status="warning"
          icon="warning"
          [title]="T.warnungenTitel"
          data-testid="plan-warnings"
        >
          <ul class="k8s-list">
            @for (w of plan().warnings; track $index) {
              <li>{{ w }}</li>
            }
          </ul>
        </z-alert>
      }
      <p class="body-sm z-muted">{{ T.parallel }}</p>
      @for (b of batches(); track b.batch) {
        <section class="z-stack" [attr.data-testid]="'plan-batch-' + b.batch">
          <div class="z-cluster">
            <h4 class="title-sm">{{ b.title }}</h4>
            @if (b.current) {
              <z-badge status="info" dot>{{ running }}</z-badge>
            }
            @if (b.pauseAfterSeconds > 0) {
              <span class="caption z-muted">{{ T.pauseDanach(pause(b.pauseAfterSeconds)) }}</span>
            }
          </div>
          <z-table-container [ariaLabel]="T.tabelle(b.batch)">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ T.spalteAktion }}</th>
                  <th>{{ T.spalteArt }}</th>
                  <th>{{ T.spalteZiel }}</th>
                  @if (showStatus()) {
                    <th>{{ T.spalteStatus }}</th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (s of b.steps; track s.index) {
                  <tr data-testid="plan-step">
                    <td>
                      {{ s.name }}
                      @if (s.tolerable) {
                        <span class="caption z-muted">({{ T.tolerierbar }})</span>
                      }
                    </td>
                    <td class="body-sm">{{ s.kindText }}</td>
                    <td class="z-mono">{{ s.target || '–' }}</td>
                    @if (showStatus()) {
                      <td>
                        <z-badge [status]="s.status.badge" dot data-testid="step-status">{{
                          s.status.text
                        }}</z-badge>
                        @if (s.message) {
                          <div class="caption" [class.z-muted]="!s.failed">{{ s.message }}</div>
                        }
                      </td>
                    }
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        </section>
      }
    </div>
  `,
  styles: `
    .k8s-list {
      margin: 0;
      padding-inline-start: var(--space-5);
    }
  `,
})
export class PlanPreview {
  readonly plan = input.required<ProvPlan>();
  /** Steps with their state (a run); defaults to the planned steps. */
  readonly steps = input<readonly ProvStep[] | undefined>(undefined);
  /** Running batch of a run (0 = none). */
  readonly currentBatch = input(0);
  /** Server id -> name, for the target column. */
  readonly serverNames = input<ReadonlyMap<string, string>>(new Map());
  /** Leaves out the facts (dialogs). */
  readonly compact = input(false);

  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.k8sProvisioning.plan;
  protected readonly running = TEXTE.k8sProvisioning.lauf.schritt.laeuft;

  protected readonly showStatus = computed(() => this.steps() !== undefined);

  protected readonly batches = computed(() =>
    groupByBatch(this.steps() ?? this.plan().steps, this.serverNames(), this.currentBatch()),
  );

  protected readonly facts = computed<ZSpecItem[]>(() => {
    const p = this.plan();
    const f = planFacts(p, this.locale);
    const items: ZSpecItem[] = [
      { term: this.T.operation, value: f.operation },
      { term: this.T.anzahlBatches, value: String(f.batches), mono: true },
      { term: this.T.anzahlAktionen, value: String(f.steps), mono: true },
    ];
    if (p.targetVersion) {
      items.push({ term: this.T.zielversion, value: p.targetVersion, mono: true });
    }
    if (p.maxFailures > 0) {
      items.push({ term: this.T.maxFehler, value: String(p.maxFailures), mono: true });
    }
    if (f.expires && !this.showStatus()) {
      items.push({ term: this.T.gueltigBis, value: f.expires });
    }
    return items;
  });

  protected pause(seconds: number): string {
    return formatDuration(seconds);
  }
}
