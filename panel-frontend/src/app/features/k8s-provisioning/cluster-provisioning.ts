import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  output,
  resource,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZTabGroup,
  ZTabPanel,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import {
  ProvRunStatus,
  type ProvPlan,
  type ProvRun,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { JoinNodesDialog, type JoinNodesData, type JoinNodesResult } from './join-nodes-dialog';
import { injectProvisioningPermissions } from './k8s-provisioning-permissions';
import { roleText } from './members-model';
import { PlanConfirmDialog, type PlanConfirmData } from './plan-confirm-dialog';
import { isFinalRun, toRunRows } from './plan-model';
import { ProvisioningApi } from './provisioning-api';
import {
  RemoveNodesDialog,
  initServerId,
  type ProvisionedNode,
  type RemoveNodesData,
} from './remove-nodes-dialog';
import { RunProgress } from './run-progress';
import { SnapshotsPanel } from './snapshots-panel';
import { UpgradeDialog, type UpgradeData } from './upgrade-dialog';
import { TEXTE } from '../../i18n/texte';

/** Distributions ZenitDeck provisions itself. */
const PROVISIONED_DISTRIBUTIONS = new Set(['k3s', 'rke2']);

/**
 * Standalone block "Bereitstellung" for the detail page of a Kubernetes
 * cluster (features/kubernetes): nodes with "Knoten hinzufügen" and "Knoten
 * entfernen" (admin), "Upgrade" with strategy (operator), the etcd snapshots
 * (create: operator, restore: admin) and the history of provisioning runs.
 * Every change runs as plan, confirmation (destructive plans with cluster
 * name and fresh TOTP) and live progress (steps per batch plus job log).
 *
 * Inputs come from the host's GetCluster answer; `nodes` takes the
 * `K8sMembership` messages as they are. Imported clusters (origin other than
 * "provisioned" or another distribution) only get a note. `changed` fires
 * after a run finished so the host can reload the cluster.
 *
 * ```html
 * <app-k8s-cluster-provisioning
 *   [clusterId]="c.id" [clusterName]="c.name" [origin]="c.origin"
 *   [distribution]="c.distribution" [version]="c.version"
 *   [nodes]="memberships()" (changed)="reload()" />
 * ```
 */
@Component({
  selector: 'app-k8s-cluster-provisioning',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RunProgress,
    SnapshotsPanel,
    ZAlert,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZTabGroup,
    ZTabPanel,
    ZTable,
    ZTableContainer,
  ],
  template: `
    @if (!provisioned()) {
      <z-alert
        status="info"
        icon="info"
        [title]="V.nichtBereitgestellt"
        data-testid="not-provisioned"
      />
    } @else {
      <div class="z-stack" data-testid="cluster-provisioning">
        @if (!perms().operate) {
          <p class="body-sm z-muted" data-testid="provisioning-readonly">{{ V.nurLesend }}</p>
        }
        @if (activeRun(); as r) {
          <app-k8s-run-progress
            [runId]="r.plan?.runId ?? ''"
            [initialRun]="r"
            [serverNames]="serverNames()"
            [canCancel]="perms().operate"
            (finished)="onFinished($event)"
            (closed)="activeRun.set(undefined)"
          />
        }
        <z-tab-group [ariaLabel]="V.tabs" [(value)]="tab">
          <z-tab-panel value="nodes" [label]="V.tabKnoten">
            <z-panel [title]="V.tabKnoten" headingLevel="3" flush>
              <ng-container zPanelActions>
                @if (perms().operate) {
                  <button
                    zBtn="secondary"
                    size="sm"
                    type="button"
                    data-testid="open-upgrade"
                    (click)="upgrade()"
                  >
                    <z-icon name="upgrade" />{{ U.oeffnen }}
                  </button>
                }
                @if (perms().administer) {
                  <button
                    zBtn="secondary"
                    size="sm"
                    type="button"
                    data-testid="open-join"
                    (click)="join()"
                  >
                    <z-icon name="add" />{{ K.hinzufuegen }}
                  </button>
                  <button
                    zBtn="ghost"
                    size="sm"
                    type="button"
                    data-testid="open-remove"
                    (click)="remove()"
                  >
                    <z-icon name="remove" />{{ K.entfernen }}
                  </button>
                }
              </ng-container>
              @if (nodes().length === 0) {
                <z-empty-state [title]="K.keineMitglieder" />
              } @else {
                <z-table-container [ariaLabel]="V.knotenTabelle">
                  <table zTable>
                    <thead>
                      <tr>
                        <th>{{ V.spalteServer }}</th>
                        <th>{{ V.spalteKnoten }}</th>
                        <th>{{ V.spalteRolle }}</th>
                      </tr>
                    </thead>
                    <tbody>
                      @for (n of nodes(); track n.serverId) {
                        <tr data-testid="node-row">
                          <td>
                            {{ n.serverName }}
                            @if (n.serverId === initId()) {
                              <z-badge status="info">{{ initLabel }}</z-badge>
                            }
                          </td>
                          <td class="z-mono">{{ n.nodeName || '–' }}</td>
                          <td>{{ role(n.role) }}</td>
                        </tr>
                      }
                    </tbody>
                  </table>
                </z-table-container>
              }
            </z-panel>
          </z-tab-panel>
          <z-tab-panel value="snapshots" [label]="V.tabSnapshots">
            <app-k8s-snapshots-panel
              [clusterId]="clusterId()"
              [clusterName]="clusterName()"
              [canOperate]="perms().operate"
              [canRestore]="perms().administer"
              [serverNames]="serverNames()"
              (runStarted)="show($event)"
            />
          </z-tab-panel>
          <z-tab-panel value="history" [label]="V.tabVerlauf">
            <z-panel [title]="V.tabVerlauf" headingLevel="3" flush>
              @if (runRows().length === 0) {
                <z-empty-state [title]="V.verlaufLeer">{{ V.verlaufLeerText }}</z-empty-state>
              } @else {
                <z-table-container [ariaLabel]="V.verlaufTabelle">
                  <table zTable>
                    <thead>
                      <tr>
                        <th>{{ V.spalteAktion }}</th>
                        <th>{{ V.spalteStatus }}</th>
                        <th>{{ V.spalteErstellt }}</th>
                        <th>{{ V.spalteVon }}</th>
                        <th>
                          <span class="z-visually-hidden">{{ V.anzeigen }}</span>
                        </th>
                      </tr>
                    </thead>
                    <tbody>
                      @for (r of runRows(); track r.id) {
                        <tr data-testid="run-row">
                          <td>{{ r.operation }}</td>
                          <td>
                            <z-badge [status]="r.status.badge" dot>{{ r.status.text }}</z-badge>
                            @if (r.error) {
                              <div class="caption">{{ r.error }}</div>
                            }
                          </td>
                          <td>{{ r.createdText }}</td>
                          <td>{{ r.createdBy }}</td>
                          <td>
                            <button zBtn="ghost" size="sm" type="button" (click)="showById(r.id)">
                              {{ V.anzeigen }}
                            </button>
                          </td>
                        </tr>
                      }
                    </tbody>
                  </table>
                </z-table-container>
              }
            </z-panel>
          </z-tab-panel>
        </z-tab-group>
      </div>
    }
  `,
})
export class ClusterProvisioning {
  readonly clusterId = input.required<string>();
  readonly clusterName = input.required<string>();
  /** "provisioned" for clusters ZenitDeck created; anything else only gets a note. */
  readonly origin = input('provisioned');
  /** "k3s" or "rke2". */
  readonly distribution = input.required<string>();
  /** Current version, e.g. "v1.31.4+k3s1". */
  readonly version = input.required<string>();
  /** Nodes in membership order (K8sMembership fits). */
  readonly nodes = input<readonly ProvisionedNode[]>([]);
  /** Emitted after a run finished (reload the cluster). */
  readonly changed = output<ProvRun>();

  private readonly api = inject(ProvisioningApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly perms = injectProvisioningPermissions();

  protected readonly V = TEXTE.k8sProvisioning.verwaltung;
  protected readonly K = TEXTE.k8sProvisioning.knoten;
  protected readonly U = TEXTE.k8sProvisioning.upgrade;
  protected readonly initLabel = TEXTE.k8sProvisioning.assistent.initServer;

  protected readonly tab = signal('nodes');
  protected readonly activeRun = signal<ProvRun | undefined>(undefined);
  private readonly snapshotsPanel = viewChild(SnapshotsPanel);

  protected readonly provisioned = computed(
    () => this.origin() === 'provisioned' && PROVISIONED_DISTRIBUTIONS.has(this.distribution()),
  );
  protected readonly initId = computed(() => initServerId(this.nodes()));
  protected readonly serverNames = computed(
    () => new Map(this.nodes().map((n) => [n.serverId, n.serverName] as const)),
  );

  protected readonly runs = resource({
    params: () => (this.provisioned() ? { id: this.clusterId() } : undefined),
    loader: ({ params, abortSignal }) => this.api.listRuns(params.id, 0, abortSignal),
  });
  protected readonly runRows = computed(() =>
    this.runs.hasValue() ? toRunRows(this.runs.value(), this.locale) : [],
  );

  constructor() {
    // Show a run that is still queued or running when the block opens.
    let checked = false;
    effect(() => {
      if (checked || !this.runs.hasValue()) {
        return;
      }
      checked = true;
      const active = this.runs
        .value()
        .find((r) => r.status === ProvRunStatus.QUEUED || r.status === ProvRunStatus.RUNNING);
      untracked(() => {
        if (active && !this.activeRun()) {
          this.activeRun.set(active);
        }
      });
    });
  }

  protected role(r: string): string {
    return roleText(r);
  }

  /** Shows the progress of a started run. */
  protected show(run: ProvRun): void {
    this.activeRun.set(run);
    this.runs.reload();
  }

  protected showById(id: string): void {
    const run = this.runs.hasValue()
      ? this.runs.value().find((r) => r.plan?.runId === id)
      : undefined;
    if (run) {
      this.activeRun.set(run);
    }
  }

  protected onFinished(run: ProvRun): void {
    this.runs.reload();
    this.snapshotsPanel()?.reload();
    if (isFinalRun(run.status)) {
      this.changed.emit(run);
    }
  }

  protected async join(): Promise<void> {
    const ref = this.dialog.open<JoinNodesResult, JoinNodesData>(JoinNodesDialog, {
      data: {
        clusterId: this.clusterId(),
        clusterName: this.clusterName(),
        memberIds: this.nodes().map((n) => n.serverId),
      },
    });
    const res = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (res) {
      const names = new Map([...this.serverNames(), ...res.serverNames]);
      await this.confirm(res.plan, this.K.hinzufuegenBestaetigen, names, () =>
        this.api.joinNodes(res.plan.runId),
      );
    }
  }

  protected async remove(): Promise<void> {
    const ref = this.dialog.open<ProvPlan, RemoveNodesData>(RemoveNodesDialog, {
      data: { clusterId: this.clusterId(), clusterName: this.clusterName(), nodes: this.nodes() },
    });
    const plan = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (plan) {
      await this.confirm(plan, this.K.entfernenBestaetigen, this.serverNames(), (name) =>
        this.api.removeNodes(plan.runId, name),
      );
    }
  }

  protected async upgrade(): Promise<void> {
    const ref = this.dialog.open<ProvPlan, UpgradeData>(UpgradeDialog, {
      data: {
        clusterId: this.clusterId(),
        clusterName: this.clusterName(),
        distribution: this.distribution(),
        currentVersion: this.version(),
      },
    });
    const plan = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (plan) {
      await this.confirm(plan, this.U.bestaetigen, this.serverNames(), () =>
        this.api.upgradeCluster(plan.runId),
      );
    }
  }

  private async confirm(
    plan: ProvPlan,
    label: string,
    names: ReadonlyMap<string, string>,
    run: (confirmName: string) => Promise<ProvRun>,
  ): Promise<void> {
    const ref = this.dialog.open<ProvRun, PlanConfirmData>(PlanConfirmDialog, {
      data: {
        title: label,
        plan,
        clusterName: this.clusterName(),
        serverNames: names,
        confirmLabel: label,
        note: plan.operation === 'remove' ? this.K.entfernenHinweis : undefined,
        confirm: run,
      },
    });
    const started = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (started) {
      this.toast.success(this.K.gestartet);
      this.show(started);
    }
  }
}
