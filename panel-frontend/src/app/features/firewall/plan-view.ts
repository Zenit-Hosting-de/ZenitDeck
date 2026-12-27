import { ChangeDetectionStrategy, Component, computed, input, output } from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZDisclosure,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import type { PlanFirewallResponse } from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { PhDiffView } from '../../placeholders/diff-view/diff-view';
import { diffSummary, toDraftRule, toRuleRows, toWarningViews } from './firewall-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Result of PlanFirewall as a panel: the lockout warnings first and
 * prominently (a danger alert when SSH or the panel connection is affected
 * or anything is blocked for every address, else a warning alert), the
 * summary of the difference, the added and removed rules, the native diff of
 * the backend and, folded away, the complete native configuration. "Anwenden"
 * (`canApply`) emits `applyRequested`; the caller opens the apply dialog.
 */
@Component({
  selector: 'app-firewall-plan-view',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    PhDiffView,
    ZAlert,
    ZBadge,
    ZButton,
    ZDisclosure,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <z-panel [title]="title() || T.panel" headingLevel="3" data-testid="plan-view">
      <div zPanelActions class="z-cluster">
        @if (canApply() && !unchanged()) {
          <button
            zBtn="primary"
            size="sm"
            type="button"
            data-testid="plan-apply"
            (click)="applyRequested.emit()"
          >
            <z-icon name="published_with_changes" />{{ T.anwenden }}
          </button>
        }
        <button
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="T.schliessen"
          (click)="closed.emit()"
        >
          <z-icon name="close" />
        </button>
      </div>
      <div class="z-stack">
        @if (warnings().length > 0) {
          <z-alert
            [status]="lockout() ? 'danger' : 'warning'"
            [icon]="lockout() ? 'gpp_bad' : 'warning'"
            [title]="
              lockout()
                ? T.warnungenTitel(warnings().length)
                : T.warnungenEinschraenkungTitel(warnings().length)
            "
            data-testid="plan-warnings"
          >
            <ul class="fw-warnings">
              @for (w of warnings(); track $index) {
                <li data-testid="plan-warning">
                  {{ w.text }}
                  <span class="z-mono">{{ w.port }}</span>
                  <span class="caption">({{ w.source }})</span>
                </li>
              }
            </ul>
            {{ T.warnungenText }}
          </z-alert>
        }

        @if (unchanged()) {
          <p class="body-sm" data-testid="plan-unchanged">{{ T.unveraendert }}</p>
        } @else {
          <p class="body-sm" data-testid="plan-summary">{{ summary() }}</p>
        }
        @if (!plan().currentKnown) {
          <p class="caption z-subtle">{{ T.aktuellUnbekannt }}</p>
        }
        @if (plan().backend) {
          <p class="caption z-subtle">{{ T.backend(plan().backend) }}</p>
        }

        @if (changes().length > 0) {
          <z-table-container [ariaLabel]="T.aenderungen">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ T.aenderung }}</th>
                  <th>{{ S.richtung }}</th>
                  <th>{{ S.aktion }}</th>
                  <th>{{ S.protokoll }}</th>
                  <th>{{ S.ports }}</th>
                  <th>{{ S.quellen }}</th>
                  <th>{{ S.kommentar }}</th>
                </tr>
              </thead>
              <tbody>
                @for (row of changes(); track row.key) {
                  <tr data-testid="plan-change">
                    <td>
                      <z-badge [status]="row.added ? 'success' : 'danger'">{{
                        row.added ? T.regelHinzu : T.regelWeg
                      }}</z-badge>
                    </td>
                    <td>{{ row.direction }}</td>
                    <td>{{ row.action }}</td>
                    <td>{{ row.protocol }}</td>
                    <td class="z-mono">{{ row.ports }}</td>
                    <td class="z-mono">{{ row.sources }}</td>
                    <td>{{ row.comment }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }

        <div class="z-stack fw-native">
          <span class="title-sm">{{ T.nativDiff }}</span>
          <app-ph-diff-view
            [text]="plan().nativeDiff"
            [label]="T.nativDiff"
            [emptyText]="T.nativDiffLeer"
          />
        </div>
        @if (plan().rendered) {
          <z-disclosure [title]="T.nativ" [summary]="T.nativZusammenfassung(plan().backend)">
            <app-ph-diff-view [text]="plan().rendered" [label]="T.nativ" mode="plain" />
          </z-disclosure>
        }
      </div>
    </z-panel>
  `,
  styles: `
    .fw-warnings {
      margin: 0 0 var(--space-2);
      padding-inline-start: var(--space-5);
    }
    .fw-native {
      gap: var(--space-2);
    }
  `,
})
export class PlanView {
  readonly plan = input.required<PlanFirewallResponse>();
  /** Panel title; defaults to "Plan". */
  readonly title = input('');
  /** Shows "Anwenden" (role operator or admin, agent connected). */
  readonly canApply = input(false);

  readonly applyRequested = output<void>();
  readonly closed = output<void>();

  protected readonly T = TEXTE.firewall.plan;
  protected readonly S = TEXTE.firewall.regeln.spalten;

  protected readonly warnings = computed(() => toWarningViews(this.plan().warnings));
  protected readonly lockout = computed(() => this.warnings().some((w) => w.lockout));
  protected readonly unchanged = computed(() => this.plan().diff?.unchanged ?? false);
  protected readonly summary = computed(() => diffSummary(this.plan().diff));

  protected readonly changes = computed(() => {
    const diff = this.plan().diff;
    if (!diff) {
      return [];
    }
    const added = toRuleRows(diff.added.map(toDraftRule)).map((r) => ({ ...r, added: true }));
    const removed = toRuleRows(diff.removed.map(toDraftRule)).map((r) => ({ ...r, added: false }));
    return [...added, ...removed];
  });
}
