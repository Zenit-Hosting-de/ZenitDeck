import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  resource,
} from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZPanel,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZPanelActions,
} from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiError, apiErrorText } from '../rollouts/api-errors';
import { BindingDialog, type BindingDialogData } from './binding-dialog';
import { toBindingGroups, type BindingRow } from './k8s-view';
import { KubernetesApi } from './kubernetes-api';
import { TEXTE } from '../../i18n/texte';

/**
 * RBAC tab of a cluster (ARCHITECTURE.md 5.4): the role bindings per scope
 * (cluster wide, then per namespace) with the built-in defaults marked, the
 * drift of the managed objects and, for admins on clusters in full mode,
 * adding and removing own bindings. Everybody else sees the list read-only.
 */
@Component({
  selector: 'app-k8s-rbac-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      @if (bindings.error(); as err) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="bindings.reload()">
            {{ K.erneutLaden }}
          </button>
        </z-alert>
      }
      @if (bindings.hasValue()) {
        @if (!managed()) {
          <z-alert
            status="info"
            icon="visibility"
            [title]="T.lesendTitel"
            data-testid="rbac-readonly"
          >
            {{ T.lesendText }}
          </z-alert>
        }
        @if (bindings.value().driftError; as driftError) {
          <z-alert status="warning" icon="sync_problem" [title]="T.driftFehler(driftError)" />
        } @else if (bindings.value().drift.length > 0) {
          <z-alert
            status="warning"
            icon="sync_problem"
            [title]="T.driftTitel(bindings.value().drift.length)"
            data-testid="rbac-drift"
          >
            <div>{{ T.driftText }}</div>
            @for (d of bindings.value().drift; track $index) {
              <div class="mono-sm">
                {{ T.driftArt[d.kind] ?? d.kind }}: {{ d.objectKind }}
                {{ d.namespace ? d.namespace + '/' : '' }}{{ d.name }}
                @if (d.detail) {
                  – {{ d.detail }}
                }
              </div>
            }
          </z-alert>
        }
      }

      <z-panel [title]="T.titel" headingLevel="2" flush [busy]="bindings.isLoading()">
        @if (canEdit()) {
          <button zPanelActions zBtn="secondary" size="sm" type="button" (click)="add()">
            <z-icon name="add" />{{ T.hinzufuegen }}
          </button>
        }
        <p class="body-sm" style="padding: var(--space-4) var(--space-4) 0">
          {{ T.text }}
          @if (!isAdmin()) {
            {{ T.nurAdmin }}
          }
        </p>
        @if (bindings.isLoading() && !bindings.hasValue()) {
          <div class="z-stack" style="padding: var(--space-4)">
            <z-skeleton width="60%" />
            <z-skeleton width="40%" />
          </div>
        } @else if (groups().length === 0) {
          <z-empty-state [title]="T.leerTitel">{{ T.leerText }}</z-empty-state>
        } @else {
          @for (group of groups(); track group.namespace) {
            <z-table-container [ariaLabel]="group.title + ', ' + T.region">
              <table zTable data-testid="rbac-group">
                <caption
                  class="title-sm"
                  style="text-align: start; padding: var(--space-3) var(--space-4)"
                >
                  {{
                    group.title
                  }}
                </caption>
                <thead>
                  <tr>
                    <th>{{ T.spalten.subjekt }}</th>
                    <th>{{ T.spalten.clusterRole }}</th>
                    <th>{{ T.spalten.kubernetesSubjekt }}</th>
                    <th>{{ T.spalten.quelle }}</th>
                    @if (canEdit()) {
                      <th>
                        <span class="z-visually-hidden">{{ T.spalten.aktionen }}</span>
                      </th>
                    }
                  </tr>
                </thead>
                <tbody>
                  @for (row of group.rows; track $index) {
                    <tr data-testid="binding-row">
                      <td>{{ row.subject }}</td>
                      <td class="mono-sm">{{ row.clusterRole }}</td>
                      <td class="mono-sm">{{ row.kubernetesSubject }}</td>
                      <td>
                        @if (row.isDefault) {
                          <z-badge status="info">{{ row.source }}</z-badge>
                        } @else {
                          <z-badge>{{ row.source }}</z-badge>
                        }
                      </td>
                      @if (canEdit()) {
                        <td>
                          @if (!row.isDefault && row.id) {
                            <button
                              zBtn="ghost"
                              size="sm"
                              type="button"
                              [attr.aria-label]="T.entfernenLabel(row.subject, row.clusterRole)"
                              (click)="remove(row)"
                            >
                              {{ T.entfernen }}
                            </button>
                          }
                        </td>
                      }
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          }
        }
      </z-panel>
    </div>
  `,
})
export class RbacPanel {
  readonly clusterId = input.required<string>();

  private readonly api = inject(KubernetesApi);
  private readonly dialog = inject(ZDialog);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  protected readonly isAdmin = inject(Session).isAdmin;

  protected readonly K = TEXTE.kubernetes;
  protected readonly T = TEXTE.kubernetes.rbac;

  protected readonly bindings = resource({
    params: () => ({ id: this.clusterId() }),
    loader: ({ params, abortSignal }) => this.api.listRoleBindings(params.id, abortSignal),
  });

  protected readonly managed = computed(() =>
    this.bindings.hasValue() ? this.bindings.value().managed : true,
  );
  /** Admins change bindings, and only where the panel manages them. */
  protected readonly canEdit = computed(
    () => this.isAdmin() && this.bindings.hasValue() && this.bindings.value().managed,
  );
  protected readonly groups = computed(() =>
    toBindingGroups(this.bindings.hasValue() ? this.bindings.value().bindings : []),
  );

  protected errorText(err: unknown): string {
    return apiError(err).message;
  }

  protected async add(): Promise<void> {
    const ref = this.dialog.open<boolean, BindingDialogData>(BindingDialog, {
      data: { clusterId: this.clusterId() },
    });
    if (await firstValueFrom(ref.closed, { defaultValue: undefined })) {
      this.bindings.reload();
    }
  }

  protected async remove(row: BindingRow): Promise<void> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.entfernenTitel(row.subject, row.clusterRole),
        body: this.T.entfernenText,
        confirmLabel: this.T.entfernenBestaetigen,
        cancelLabel: TEXTE.kubernetes.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    try {
      const reconcileError = await this.stepUp.run(() => this.api.deleteRoleBinding(row.id));
      if (reconcileError) {
        this.toast.warning(this.T.abgleichFehler(reconcileError));
      } else {
        this.toast.success(this.T.entfernt);
      }
      this.bindings.reload();
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(apiErrorText(err), { title: this.T.entfernenFehler });
      }
    }
  }
}
