import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, signal } from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZIcon,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { containersError, type ContainersErrorView } from '../containers/containers-errors';
import { ComposeApi } from './compose-api';
import { deployProgress, deploymentStateView, type DeployProgress } from './compose-model';
import { COMPOSE_SETTINGS } from './compose-settings';
import { TEXTE } from '../../i18n/texte';

/** What the deploy dialog needs. */
export interface DeployDialogData {
  readonly stackId: string;
  readonly name: string;
  readonly privileged: boolean;
  /** Preselected servers (the stack's targets). */
  readonly targetServerIds: readonly string[];
  /** Servers to choose from. */
  readonly servers: readonly { readonly id: string; readonly name: string }[];
}

/**
 * Dialog "Stack ausrollen": server selection (preselected with the stack's
 * target servers), pull option and, for privileged stacks, the explicit
 * privileged override. DeployStack runs through {@link StepUp} (privileged
 * stacks need a fresh second factor). Afterwards the dialog shows the job
 * progress per server by polling ListDeployments until every started job
 * finished or `deployPollTimeoutMs` passed. Closes with `true` once a deploy
 * was started.
 */
@Component({
  selector: 'app-deploy-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZIcon,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <z-dialog [title]="L.titel(data.name)">
      <div class="z-stack">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="L.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        @if (canceled()) {
          <z-alert status="info" icon="info">{{ TE.abgebrochen }}</z-alert>
        }
        @if (!started()) {
          <fieldset class="z-stack deploy__servers">
            <legend class="title-sm">{{ L.server }}</legend>
            <span class="caption z-subtle">{{ L.serverHinweis }}</span>
            @if (data.servers.length === 0) {
              <p class="body-sm z-subtle">{{ L.keineServer }}</p>
            } @else {
              <div class="z-cluster">
                <button zBtn="ghost" size="sm" type="button" (click)="selectAll(true)">
                  {{ L.alle }}
                </button>
                <button zBtn="ghost" size="sm" type="button" (click)="selectAll(false)">
                  {{ L.keine }}
                </button>
              </div>
              @for (s of data.servers; track s.id) {
                <z-checkbox
                  [checked]="selected().has(s.id)"
                  (checkedChange)="toggle(s.id, $event)"
                  >{{ s.name }}</z-checkbox
                >
              }
            }
          </fieldset>
          <z-checkbox [(checked)]="pull">{{ L.pull }}</z-checkbox>
          @if (data.privileged) {
            <z-checkbox [(checked)]="allowPrivileged">{{ L.privilegiert }}</z-checkbox>
            <span class="caption z-subtle">{{ L.privilegiertHinweis }}</span>
          }
          @if (selected().size === 0) {
            <span class="caption z-subtle" role="status">{{ L.keineAuswahl }}</span>
          }
        } @else {
          <span class="title-sm">{{ L.fortschritt }}</span>
          <p class="body-sm" role="status" data-testid="deploy-progress">
            @if (progress().finished) {
              {{ L.fertig(progress().ok, progress().total) }}
            } @else {
              {{ L.laeuft(progress().done, progress().total) }}
            }
          </p>
          @if (timedOut()) {
            <z-alert status="info" icon="schedule">{{ L.zeitueberschritten }}</z-alert>
          }
          <z-table-container [ariaLabel]="L.fortschrittRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ TD.spalten.server }}</th>
                  <th>{{ TD.spalten.zustand }}</th>
                  <th>{{ TD.spalten.fehler }}</th>
                </tr>
              </thead>
              <tbody>
                @for (id of serverIds(); track id) {
                  <tr>
                    <td>{{ serverName(id) }}</td>
                    <td>
                      @if (stateOf(id); as st) {
                        <z-badge [status]="st.badge" dot>{{ st.text }}</z-badge>
                      } @else {
                        <z-badge status="warning" dot>{{ TD.zustaende['pending'] }}</z-badge>
                      }
                    </td>
                    <td class="mono-sm">{{ errorOf(id) }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
      </div>
      <ng-container zDialogActions>
        @if (!started()) {
          <button zBtn="ghost" type="button" (click)="ref.close(false)">{{ L.abbrechen }}</button>
          <button
            zBtn="primary"
            type="button"
            [loading]="requesting()"
            [disabled]="selected().size === 0 || (data.privileged && !allowPrivileged())"
            (click)="deploy()"
          >
            <z-icon name="rocket_launch" />{{ L.starten }}
          </button>
        } @else {
          <button zBtn="primary" type="button" (click)="ref.close(true)">{{ L.schliessen }}</button>
        }
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .deploy__servers {
      border: 0;
      padding: 0;
      margin: 0;
      gap: var(--space-2);
    }
  `,
})
export class DeployDialog {
  protected readonly ref = inject<DialogRef<boolean>>(DialogRef);
  protected readonly data = inject<DeployDialogData>(DIALOG_DATA);
  private readonly api = inject(ComposeApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(COMPOSE_SETTINGS);

  protected readonly L = TEXTE.compose.ausrollen;
  protected readonly TD = TEXTE.compose.deployments;
  protected readonly TE = TEXTE.compose.editor;

  private readonly known = new Set(this.data.servers.map((s) => s.id));
  protected readonly selected = signal<ReadonlySet<string>>(
    new Set(this.data.targetServerIds.filter((id) => this.known.has(id))),
  );
  protected readonly pull = signal(false);
  protected readonly allowPrivileged = signal(false);
  protected readonly requesting = signal(false);
  protected readonly started = signal(false);
  protected readonly timedOut = signal(false);
  protected readonly canceled = signal(false);
  protected readonly error = signal<ContainersErrorView | undefined>(undefined);
  protected readonly serverIds = signal<readonly string[]>([]);
  private readonly jobIds = signal<ReadonlySet<string>>(new Set());
  protected readonly progress = signal<DeployProgress>({
    items: [],
    done: 0,
    ok: 0,
    total: 0,
    finished: false,
  });

  private readonly names = new Map(this.data.servers.map((s) => [s.id, s.name]));
  private timer: ReturnType<typeof setTimeout> | undefined;
  private destroyed = false;

  protected readonly byServer = computed(
    () => new Map(this.progress().items.map((d) => [d.serverId, d])),
  );

  constructor() {
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      clearTimeout(this.timer);
    });
  }

  protected serverName(id: string): string {
    return this.names.get(id) ?? id;
  }
  protected stateOf(id: string) {
    const d = this.byServer().get(id);
    return d ? deploymentStateView(d.state) : undefined;
  }
  protected errorOf(id: string): string {
    return this.byServer().get(id)?.error ?? '';
  }

  protected toggle(id: string, on: boolean): void {
    this.selected.update((s) => {
      const next = new Set(s);
      if (on) {
        next.add(id);
      } else {
        next.delete(id);
      }
      return next;
    });
  }

  protected selectAll(on: boolean): void {
    this.selected.set(on ? new Set(this.known) : new Set());
  }

  /** Starts DeployStack and then polls the progress. */
  async deploy(): Promise<void> {
    const ids = this.data.servers.map((s) => s.id).filter((id) => this.selected().has(id));
    if (ids.length === 0 || this.requesting()) {
      return;
    }
    this.error.set(undefined);
    this.canceled.set(false);
    this.requesting.set(true);
    try {
      const res = await this.stepUp.run(() =>
        this.api.deploy(
          this.data.stackId,
          ids,
          this.pull(),
          this.data.privileged && this.allowPrivileged(),
        ),
      );
      this.serverIds.set(ids);
      this.jobIds.set(
        new Set(res.jobIds.concat(res.deployments.map((d) => d.jobId)).filter((j) => j)),
      );
      this.progress.set(deployProgress(res.deployments, ids, this.jobIds()));
      this.started.set(true);
      this.poll(Date.now() + this.settings.deployPollTimeoutMs);
    } catch (err) {
      if (err instanceof StepUpCanceledError) {
        this.canceled.set(true);
      } else {
        this.error.set(containersError(err));
      }
    } finally {
      this.requesting.set(false);
    }
  }

  private poll(deadline: number): void {
    if (this.destroyed || this.progress().finished) {
      return;
    }
    if (Date.now() >= deadline) {
      this.timedOut.set(true);
      return;
    }
    this.timer = setTimeout(async () => {
      try {
        const list = await this.api.listDeployments({ stackId: this.data.stackId });
        this.progress.set(deployProgress(list, this.serverIds(), this.jobIds()));
      } catch {
        // Transient errors: keep polling until the deadline.
      }
      this.poll(deadline);
    }, this.settings.deployPollMs);
  }
}
