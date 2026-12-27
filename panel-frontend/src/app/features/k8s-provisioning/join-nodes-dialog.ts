import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, resource, signal } from '@angular/core';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZEmptyState,
  ZSkeleton,
} from 'zenit-ui';
import { errorMessage } from '../../core/api/errors';
import { ServerApi } from '../../core/api/server-api';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { checkSelection, toServerPickRows, type MemberSelection } from './members-model';
import { preflightView, type PreflightView } from './plan-model';
import { PreflightResults } from './preflight-results';
import { ProvisioningApi, type PlanWithReport } from './provisioning-api';
import { provisioningError, type ProvisioningErrorView } from './provisioning-errors';
import { ServerPicker } from './server-picker';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link JoinNodesDialog}. */
export interface JoinNodesData {
  readonly clusterId: string;
  readonly clusterName: string;
  /** Servers that are nodes already (left out of the picker). */
  readonly memberIds: readonly string[];
}

/** Result of {@link JoinNodesDialog}: the stored plan and the server names. */
export interface JoinNodesResult extends PlanWithReport {
  readonly serverNames: ReadonlyMap<string, string>;
}

/**
 * First half of "Knoten hinzufügen": pick servers and roles, then plan the
 * join (PlanJoin runs the preflight). Blocking preflight results (a report
 * that is not ok, or the panel's FailedPrecondition answer with its detail)
 * stay in the dialog; a stored plan closes it with {@link JoinNodesResult}, the
 * caller confirms it with the plan confirmation dialog.
 */
@Component({
  selector: 'app-k8s-join-nodes-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    PreflightResults,
    ServerPicker,
    ZAlert,
    ZAlertAction,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZEmptyState,
    ZSkeleton,
  ],
  template: `
    <z-dialog [title]="K.hinzufuegenTitel(data.clusterName)">
      <div class="z-stack">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="e.message" data-testid="join-error">{{
            e.detail
          }}</z-alert>
        }
        @if (servers.isLoading() && !servers.hasValue()) {
          <z-skeleton />
          <z-skeleton />
        } @else if (servers.error(); as err) {
          <z-alert
            status="danger"
            icon="error"
            [title]="loadError(err)"
            data-testid="join-servers-error"
          >
            <button
              zAlertAction
              zBtn="secondary"
              size="sm"
              type="button"
              (click)="servers.reload()"
            >
              {{ A.erneutLaden }}
            </button>
          </z-alert>
        } @else if (rows().length === 0) {
          <z-empty-state [title]="A.serverLeer">{{ A.serverLeerText }}</z-empty-state>
        } @else {
          <app-k8s-server-picker [rows]="rows()" [(members)]="members" [disabled]="busy()" />
        }
        @if (submitted() && selection().errors.length > 0) {
          <z-alert status="danger" icon="error" [title]="selection().errors[0]" />
        }
        @if (preflight(); as pf) {
          <app-k8s-preflight-results [view]="pf" [blockedHint]="A.preflightBlockiert" />
        }
      </div>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ K.abbrechen }}</button>
        <button
          zBtn="primary"
          type="button"
          data-testid="join-plan"
          [loading]="busy()"
          (click)="plan()"
        >
          {{ K.planen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class JoinNodesDialog {
  protected readonly ref = inject<DialogRef<JoinNodesResult>>(DialogRef);
  protected readonly data = inject<JoinNodesData>(DIALOG_DATA);
  private readonly api = inject(ProvisioningApi);
  private readonly serverApi = inject(ServerApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly maxNodes = inject(K8S_PROVISIONING_SETTINGS).maxNodes;

  protected readonly K = TEXTE.k8sProvisioning.knoten;
  protected readonly A = TEXTE.k8sProvisioning.assistent;
  protected readonly loadError = errorMessage;

  protected readonly servers = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });
  protected readonly members = signal<readonly MemberSelection[]>([]);
  protected readonly busy = signal(false);
  protected readonly submitted = signal(false);
  protected readonly error = signal<ProvisioningErrorView | undefined>(undefined);
  protected readonly preflight = signal<PreflightView | undefined>(undefined);

  protected readonly rows = computed(() =>
    toServerPickRows(
      this.servers.hasValue() ? this.servers.value() : [],
      new Set(this.data.memberIds),
      this.locale,
    ),
  );
  private readonly names = computed(() => new Map(this.rows().map((r) => [r.id, r.name] as const)));
  protected readonly selection = computed(() =>
    checkSelection(this.members(), this.maxNodes, false),
  );

  protected async plan(): Promise<void> {
    this.submitted.set(true);
    if (this.busy() || this.selection().errors.length > 0) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    this.preflight.set(undefined);
    try {
      const res = await this.api.planJoin(this.data.clusterId, this.members());
      const view = res.report ? preflightView(res.report, this.names()) : undefined;
      if (view && !view.ok) {
        this.preflight.set(view);
        return;
      }
      this.ref.close({ ...res, serverNames: this.names() });
    } catch (err) {
      this.error.set(provisioningError(err));
    } finally {
      this.busy.set(false);
    }
  }
}
