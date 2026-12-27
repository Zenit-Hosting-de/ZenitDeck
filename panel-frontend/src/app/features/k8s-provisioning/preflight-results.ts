import { ChangeDetectionStrategy, Component, input } from '@angular/core';
import { ZAlert, ZBadge, ZTable, ZTableContainer } from 'zenit-ui';
import type { CheckOutcome, PreflightView } from './plan-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Preflight results grouped per server (cluster-wide checks first): a
 * summary alert (blocking or passed, with the number of warnings) and one
 * table per server with every check, its outcome as a badge and the
 * message of the panel or agent.
 */
@Component({
  selector: 'app-k8s-preflight-results',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZBadge, ZTable, ZTableContainer],
  template: `
    <div class="z-stack" data-testid="preflight-results">
      @if (view().blocking > 0) {
        <z-alert
          status="danger"
          icon="block"
          [title]="T.blockiert(view().blocking)"
          data-testid="preflight-blocked"
        >
          {{ blockedHint() }}
        </z-alert>
      } @else if (view().groups.length === 0) {
        <p class="body-sm z-muted">{{ T.keine }}</p>
      } @else {
        <z-alert
          [status]="view().warnings > 0 ? 'warning' : 'success'"
          [icon]="view().warnings > 0 ? 'warning' : 'check_circle'"
          [title]="T.ok"
          data-testid="preflight-ok"
        >
          @if (view().warnings > 0) {
            {{ T.warnungen(view().warnings) }}
          }
        </z-alert>
      }
      @for (g of view().groups; track g.serverId) {
        <section
          class="z-stack"
          [attr.data-testid]="'preflight-server-' + (g.serverId || 'cluster')"
        >
          <div class="z-cluster">
            <h4 class="title-sm">{{ g.title }}</h4>
            @if (g.blocking > 0) {
              <z-badge status="danger">{{ T.blockiert(g.blocking) }}</z-badge>
            }
            @if (g.warnings > 0) {
              <z-badge status="warning">{{ T.warnungen(g.warnings) }}</z-badge>
            }
          </div>
          <z-table-container [ariaLabel]="g.title">
            <table zTable>
              <tbody>
                @for (c of g.checks; track $index) {
                  <tr [attr.data-outcome]="c.outcome" data-testid="preflight-check">
                    <td>{{ c.nameText }}</td>
                    <td>
                      <z-badge [status]="badge(c.outcome)" dot>{{ word(c.outcome) }}</z-badge>
                    </td>
                    <td class="body-sm">{{ c.message }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        </section>
      }
    </div>
  `,
})
export class PreflightResults {
  readonly view = input.required<PreflightView>();
  /** Sentence under the blocking alert, e.g. what to do next. */
  readonly blockedHint = input('');

  protected readonly T = TEXTE.k8sProvisioning.preflight;

  protected badge(o: CheckOutcome): 'danger' | 'warning' | 'success' {
    return o === 'blocking' ? 'danger' : o === 'warning' ? 'warning' : 'success';
  }

  protected word(o: CheckOutcome): string {
    return o === 'blocking'
      ? this.T.blockierend
      : o === 'warning'
        ? this.T.warnung
        : this.T.bestanden;
  }
}
