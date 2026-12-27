import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, resource, signal } from '@angular/core';
import { takeUntilDestroyed } from '@angular/core/rxjs-interop';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZDisclosure,
  ZField,
  ZInput,
  ZInputGroup,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { ServerApi } from '../../core/api/server-api';
import { statusView } from '../../core/server-status';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { CLUSTERS_SETTINGS } from '../clusters/clusters-settings';
import { rolesError } from '../clusters/config-kinds';
import { parseRoles } from '../clusters/validation';
import { JobProgress } from '../updates/job-progress';
import { ClusterPluginsApi, type PlanMemberInput } from './cluster-plugins-api';
import { actionError, type ActionErrorView } from './plugin-model';
import {
  labelTexts,
  matchesServerFilter,
  planStaleReason,
  planView,
  toProtoOperation,
  toggledSet,
  type PlanOperation,
  type PlanStaleReason,
  type PlanView,
} from './plan-model';
import { TEXTE } from '../../i18n/texte';

/** A current member of the plugin cluster. */
export interface MemberPlanMember {
  readonly serverId: string;
  readonly serverName: string;
}

/** What the membership plan dialog needs. */
export interface MemberPlanData {
  readonly clusterId: string;
  /** Name of the logical cluster; typed as confirmation of a destructive plan. */
  readonly clusterName: string;
  readonly operation: PlanOperation;
  /** Current members: offered for "remove", excluded for "join". */
  readonly members: readonly MemberPlanMember[];
  /** True for the role admin (destructive plans need it; the panel checks again). */
  readonly isAdmin: boolean;
}

/** Closing value: the started job and its final state, if it already ended. */
export interface MemberPlanResult {
  readonly jobId: string;
  readonly state: JobState | undefined;
}

interface ExecModel {
  password: string;
  confirmName: string;
}

interface Candidate {
  readonly id: string;
  readonly name: string;
  readonly badge?: ReturnType<typeof statusView>;
  readonly labels?: Readonly<Record<string, string>>;
  /** Labels as sorted `key=value` texts. */
  readonly labelTexts: readonly string[];
}

interface DialogError {
  readonly title: string;
  readonly view: ActionErrorView;
  /** Set when ExecutePlan refused because the plan changed; offers a new plan. */
  readonly stale?: PlanStaleReason;
}

let nextDialogId = 0;

/**
 * Join servers to a plugin cluster or remove members from it
 * (ClusterPluginService.PlanMembers/ExecutePlan), in three phases:
 * selection (servers, roles of joining servers), the plan of the panel
 * (summary, warnings, steps per batch, agent actions, destructive flag) and,
 * once executed, the live progress of the job `clusterplugins.plan`
 * (`app-job-progress`). Destructive plans need the typed cluster name, the
 * role admin and a fresh second factor (StepUp). The Proxmox VE root
 * password is asked for only when a step needs it and is never kept after
 * the call. Closes with a {@link MemberPlanResult} once a job was started.
 *
 * The panel plans again when it executes. If the cluster changed in between
 * (the plan became destructive, needs the root password or is refused), the
 * dialog explains it and offers to create the plan again with one click
 * instead of showing the raw error. Joining servers can be filtered by name
 * and labels; the selection survives the filter.
 */
@Component({
  selector: 'app-member-plan-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    JobProgress,
    PhCodeBlock,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZDisclosure,
    ZField,
    ZInput,
    ZInputGroup,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <z-dialog [title]="title">
      @if (jobId(); as job) {
        <app-job-progress
          [jobId]="job"
          [canWrite]="true"
          [closable]="false"
          (finished)="jobState.set($event)"
        />
      } @else {
        @if (error(); as e) {
          @if (e.stale; as reason) {
            <z-alert status="warning" icon="sync_problem" [title]="P.veraltetTitel" data-testid="plan-stale">
              {{ P.veraltet[reason] }}
              @if (e.view.detail) {
                <div class="mono-sm z-subtle">{{ e.view.detail }}</div>
              }
              <button
                zAlertAction
                zBtn="secondary"
                size="sm"
                type="button"
                data-testid="plan-replan"
                [loading]="busy()"
                (click)="replan()"
              >
                {{ P.neuPlanen }}
              </button>
            </z-alert>
          } @else {
            <z-alert status="danger" icon="error" [title]="e.title" data-testid="plan-error">
              {{ e.view.message }}
              @if (e.view.detail) {
                <div class="mono-sm">{{ e.view.detail }}</div>
              }
            </z-alert>
          }
        }
        @if (plan(); as p) {
          <form [id]="id + '-exec'" class="z-stack" novalidate (submit)="execute($event)">
            <section class="z-stack plan" [attr.aria-label]="P.planRegion" data-testid="plan-view">
              <div class="z-cluster">
                <h3 class="title-sm">{{ P.planTitel }}</h3>
                <z-badge status="info">{{ p.operationText }}</z-badge>
                @if (p.destructive) {
                  <z-badge status="danger" dot data-testid="plan-destructive">{{ P.destruktiv }}</z-badge>
                }
              </div>
              @if (p.summary) {
                <p class="body-sm" data-testid="plan-summary">{{ p.summary }}</p>
              }
              @if (p.destructive) {
                <z-alert status="danger" icon="warning" [title]="P.destruktivTitel">
                  {{ P.destruktivText }}
                  @if (!data.isAdmin) {
                    <div data-testid="plan-admin-only">{{ P.nurAdmin }}</div>
                  }
                </z-alert>
              }
              @if (p.warnings.length > 0) {
                <z-alert status="warning" icon="warning" [title]="P.warnungen" data-testid="plan-warnings">
                  @for (w of p.warnings; track $index) {
                    <div>{{ w }}</div>
                  }
                </z-alert>
              }
              @if (p.stepCount === 0) {
                <p class="body-sm z-muted">{{ P.keineSchritte }}</p>
              } @else {
                <span class="caption z-subtle">{{ P.stufenHinweis(p.stepCount, p.batches.length) }}</span>
                <z-table-container [ariaLabel]="P.schritteRegion">
                  <table zTable>
                    <thead>
                      <tr>
                        <th>{{ P.spalten.stufe }}</th>
                        <th>{{ P.spalten.schritt }}</th>
                        <th>{{ P.spalten.art }}</th>
                        <th>{{ P.spalten.server }}</th>
                        <th>{{ P.spalten.rolle }}</th>
                      </tr>
                    </thead>
                    <tbody>
                      @for (b of p.batches; track b.number) {
                        @for (s of b.steps; track $index) {
                          <tr data-testid="plan-step">
                            <td>{{ P.stufe(b.number) }}</td>
                            <td class="mono-sm">
                              {{ s.name }}
                              @if (s.needsSecret) {
                                <z-badge status="warning">{{ P.geheimnis }}</z-badge>
                              }
                            </td>
                            <td>{{ s.kindText }}</td>
                            <td>{{ s.server }}</td>
                            <td>{{ s.role || '–' }}</td>
                          </tr>
                        }
                      }
                    </tbody>
                  </table>
                </z-table-container>
              }
              @if (p.actionCount > 0) {
                <z-disclosure [title]="P.aktionen" [summary]="P.aktionenZusammenfassung(p.actionCount)">
                  <app-ph-code-block
                    [code]="p.actionsJson"
                    [label]="P.aktionenLabel"
                    [copyLabel]="P.aktionenKopieren"
                    [rows]="10"
                  />
                </z-disclosure>
              }
            </section>

            @if (p.needsSecret) {
              <z-field
                [label]="P.passwort"
                [for]="id + '-password'"
                [hint]="P.passwortHinweis"
                [error]="fieldError(execForm.password())"
              >
                <input
                  zInput
                  type="password"
                  autocomplete="off"
                  [id]="id + '-password'"
                  [formField]="execForm.password"
                />
              </z-field>
            }
            @if (p.destructive) {
              <z-field
                [label]="P.name"
                [for]="id + '-confirm'"
                [hint]="P.nameHinweis(data.clusterName)"
                [error]="fieldError(execForm.confirmName())"
              >
                <input
                  zInput
                  mono
                  autocomplete="off"
                  spellcheck="false"
                  [id]="id + '-confirm'"
                  [placeholder]="data.clusterName"
                  [formField]="execForm.confirmName"
                />
              </z-field>
            }
          </form>
        } @else {
          <form [id]="id + '-select'" class="z-stack" novalidate (submit)="createPlan($event)">
            <p class="body-sm">{{ isJoin ? P.textJoin : P.textRemove }}</p>
            <fieldset class="picker">
              <legend class="title-sm">{{ isJoin ? P.server : P.mitglieder }}</legend>
              @if (isJoin && servers.isLoading() && !servers.hasValue()) {
                <div class="z-stack" [attr.aria-label]="P.laedt" aria-busy="true">
                  <z-skeleton width="60%" />
                  <z-skeleton width="40%" />
                </div>
              } @else if (isJoin && servers.error()) {
                <p class="z-field__error" role="alert">{{ P.ladeFehler }}</p>
              } @else if (candidates().length === 0) {
                <p class="body-sm z-muted" data-testid="plan-no-candidates">
                  {{ isJoin ? P.keineServer : P.keineMitglieder }}
                </p>
              } @else {
                @if (isJoin) {
                  <z-field [label]="P.filter" [for]="id + '-filter'" [hint]="P.filterHinweis">
                    <z-input-group icon="search">
                      <input
                        zInput
                        type="search"
                        autocomplete="off"
                        spellcheck="false"
                        placeholder="env=prod"
                        data-testid="plan-filter"
                        [id]="id + '-filter'"
                        [value]="filter()"
                        (input)="setFilter($event)"
                        (keydown.enter)="$event.preventDefault()"
                      />
                    </z-input-group>
                  </z-field>
                }
                @if (visible().length === 0) {
                  <p class="body-sm z-muted" data-testid="plan-no-match">{{ P.filterKeineTreffer }}</p>
                } @else {
                  <z-checkbox
                    [checked]="allSelected().checked"
                    [indeterminate]="allSelected().indeterminate"
                    (checkedChange)="toggleAll($event)"
                  >
                    {{ P.alleAuswaehlen }}
                  </z-checkbox>
                  @for (c of visible(); track c.id) {
                    <div class="z-cluster" data-testid="plan-candidate">
                      <z-checkbox [checked]="selected().has(c.id)" (checkedChange)="toggle(c.id, $event)">
                        {{ c.name }}
                      </z-checkbox>
                      @if (c.badge; as b) {
                        <z-badge [status]="b.badge" dot>{{ b.text }}</z-badge>
                      }
                      @if (c.labelTexts.length > 0) {
                        <span class="mono-sm z-subtle" data-testid="plan-candidate-labels">
                          {{ c.labelTexts.join(' ') }}
                        </span>
                      }
                    </div>
                  }
                }
              }
              @if (filtering()) {
                <span class="caption z-subtle" data-testid="plan-filter-count">
                  {{ P.filterAngezeigt(visible().length, candidates().length) }}
                </span>
              }
              <span class="caption" role="status">{{ P.ausgewaehlt(selected().size) }}</span>
              @if (hiddenSelected() > 0) {
                <span class="caption z-subtle" data-testid="plan-hidden-selected">
                  {{ P.filterAusgeblendet(hiddenSelected()) }}
                </span>
              }
              @if (selectionError()) {
                <span class="z-field__error" role="alert">{{ P.keineAuswahl }}</span>
              }
            </fieldset>
            @if (isJoin) {
              <z-field
                [label]="P.rollen"
                [for]="id + '-roles'"
                [hint]="P.rollenHinweis(maxRoles)"
                [error]="fieldError(rolesForm.roles())"
              >
                <input
                  zInput
                  mono
                  autocomplete="off"
                  spellcheck="false"
                  [id]="id + '-roles'"
                  [formField]="rolesForm.roles"
                />
              </z-field>
            }
          </form>
        }
      }
      <ng-container zDialogActions>
        @if (jobId()) {
          <button zBtn="secondary" type="button" (click)="close()">{{ P.fertig }}</button>
        } @else if (plan(); as p) {
          <button zBtn="ghost" type="button" [disabled]="busy()" (click)="back()">{{ P.zurueck }}</button>
          <button
            [zBtn]="p.destructive ? 'danger' : 'primary'"
            type="submit"
            data-testid="plan-execute"
            [attr.form]="id + '-exec'"
            [disabled]="(p.destructive && !data.isAdmin) || stale()"
            [loading]="busy()"
          >
            {{ P.ausfuehren }}
          </button>
        } @else {
          <button zBtn="ghost" type="button" (click)="close()">{{ P.abbrechen }}</button>
          <button
            zBtn="primary"
            type="submit"
            data-testid="plan-create"
            [attr.form]="id + '-select'"
            [loading]="busy()"
          >
            {{ P.planErstellen }}
          </button>
        }
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .picker {
      border: 0;
      margin: 0;
      padding: 0;
      min-inline-size: 0;
      display: grid;
      gap: var(--space-2);
    }
    .plan h3 {
      margin: 0;
    }
  `,
})
export class MemberPlanDialog {
  protected readonly data = inject<MemberPlanData>(DIALOG_DATA);
  private readonly ref = inject<DialogRef<MemberPlanResult>>(DialogRef);
  private readonly api = inject(ClusterPluginsApi);
  private readonly serverApi = inject(ServerApi);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);

  protected readonly P = TEXTE.clusterPlugins.plan;
  protected readonly fieldError = fieldError;
  protected readonly id = `member-plan-${nextDialogId++}`;
  protected readonly isJoin = this.data.operation === 'join';
  protected readonly title = this.isJoin
    ? this.P.titelJoin(this.data.clusterName)
    : this.P.titelRemove(this.data.clusterName);
  protected readonly maxRoles = inject(CLUSTERS_SETTINGS).limits.rolesPerMember;

  protected readonly busy = signal(false);
  protected readonly error = signal<DialogError | undefined>(undefined);
  /** Filter text of the join selection (name or labels). */
  protected readonly filter = signal('');
  protected readonly selected = signal<ReadonlySet<string>>(new Set());
  protected readonly selectionError = signal(false);
  protected readonly plan = signal<PlanView | undefined>(undefined);
  protected readonly jobId = signal('');
  protected readonly jobState = signal<JobState | undefined>(undefined);
  /** The members the shown plan was made for; ExecutePlan sends exactly these. */
  private planned: readonly PlanMemberInput[] = [];

  constructor() {
    // Escape and the backdrop close through close(), so a started job still
    // reaches the caller (status reload, toast); not while a call is running,
    // whose job would otherwise start unseen.
    this.ref.disableClose = true;
    this.ref.keydownEvents.pipe(takeUntilDestroyed()).subscribe((e) => {
      if (e.key === 'Escape' && !e.altKey && !e.ctrlKey && !e.metaKey && !e.shiftKey) {
        e.preventDefault();
        this.dismiss();
      }
    });
    this.ref.backdropClick.pipe(takeUntilDestroyed()).subscribe(() => this.dismiss());
  }

  /** Servers offered for a join (all servers that are not yet members). */
  protected readonly servers = resource({
    params: () => (this.isJoin ? {} : undefined),
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  protected readonly candidates = computed<Candidate[]>(() => {
    if (!this.isJoin) {
      return this.data.members
        .map((m) => ({ id: m.serverId, name: m.serverName || m.serverId, labelTexts: [] }))
        .sort((a, b) => a.name.localeCompare(b.name));
    }
    if (!this.servers.hasValue()) {
      return [];
    }
    const members = new Set(this.data.members.map((m) => m.serverId));
    return this.servers
      .value()
      .filter((s) => !members.has(s.id))
      .map((s) => ({
        id: s.id,
        name: s.name,
        badge: statusView(s.status),
        labels: s.labels,
        labelTexts: labelTexts(s.labels),
      }))
      .sort((a, b) => a.name.localeCompare(b.name));
  });

  /** Server id → name of members and candidates, for the plan steps. */
  private readonly names = computed(() => {
    const map = new Map<string, string>();
    for (const m of this.data.members) {
      map.set(m.serverId, m.serverName || m.serverId);
    }
    for (const c of this.candidates()) {
      map.set(c.id, c.name);
    }
    return map;
  });

  /** The shown plan is outdated (ExecutePlan refused it); only a new plan can run. */
  protected readonly stale = computed(() => this.error()?.stale !== undefined);

  protected readonly filtering = computed(() => this.isJoin && this.filter().trim() !== '');

  /** Candidates that match the filter; the selection keeps hidden ones. */
  protected readonly visible = computed<Candidate[]>(() => {
    const query = this.filter();
    return this.filtering() ? this.candidates().filter((c) => matchesServerFilter(c, query)) : this.candidates();
  });

  /** Selected candidates the filter hides; they are planned as well. */
  protected readonly hiddenSelected = computed(() => {
    const shown = new Set(this.visible().map((c) => c.id));
    return this.candidates().filter((c) => this.selected().has(c.id) && !shown.has(c.id)).length;
  });

  protected readonly allSelected = computed(() => {
    const ids = this.visible().map((c) => c.id);
    const n = ids.filter((id) => this.selected().has(id)).length;
    return { checked: ids.length > 0 && n === ids.length, indeterminate: n > 0 && n < ids.length };
  });

  protected readonly rolesModel = signal({ roles: '' });
  protected readonly rolesForm = form(this.rolesModel, (p) => {
    validate(p.roles, ({ value }) => {
      const message = rolesError(value(), this.maxRoles);
      return message ? { kind: 'roles', message } : undefined;
    });
  });

  protected readonly execModel = signal<ExecModel>({ password: '', confirmName: '' });
  protected readonly execForm = form(this.execModel, (p) => {
    validate(p.password, ({ value }) =>
      this.plan()?.needsSecret && value() === '' ? { kind: 'required', message: this.P.passwortFehlt } : undefined,
    );
    validate(p.confirmName, ({ value }) => {
      if (!this.plan()?.destructive) {
        return undefined;
      }
      const v = value().trim();
      if (v === '') {
        return { kind: 'required', message: this.P.nameFehlt };
      }
      return v === this.data.clusterName ? undefined : { kind: 'confirmName', message: this.P.nameFalsch };
    });
  });

  protected toggle(id: string, checked: boolean): void {
    this.selectionError.set(false);
    this.selected.update((set) => toggledSet(set, id, checked));
  }

  /** Selects or clears the visible candidates; hidden selections stay. */
  protected toggleAll(checked: boolean): void {
    this.selectionError.set(false);
    this.selected.update((set) => {
      let next = set;
      for (const c of this.visible()) {
        next = toggledSet(next, c.id, checked);
      }
      return next;
    });
  }

  protected setFilter(event: Event): void {
    this.filter.set((event.target as HTMLInputElement).value);
  }

  /** Asks the panel for the plan of the selection. */
  protected createPlan(event: Event): void {
    event.preventDefault();
    if (this.busy()) {
      return;
    }
    void submit(this.rolesForm, async () => {
      if (this.busy()) {
        return;
      }
      const ids = this.candidates()
        .map((c) => c.id)
        .filter((id) => this.selected().has(id));
      if (ids.length === 0) {
        this.selectionError.set(true);
        return;
      }
      const parsed = this.isJoin ? parseRoles(this.rolesModel().roles, this.maxRoles) : { ok: true as const, roles: [] };
      if (!parsed.ok) {
        return;
      }
      const members = ids.map((serverId) => ({ serverId, roles: parsed.roles }));
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const plan = await this.api.planMembers(
          this.data.clusterId,
          toProtoOperation(this.data.operation),
          members,
        );
        this.planned = members;
        this.execModel.set({ password: '', confirmName: '' });
        this.plan.set(planView(plan, this.names()));
      } catch (err) {
        this.error.set({ title: this.P.fehlerPlan, view: actionError(err) });
      } finally {
        this.busy.set(false);
      }
    });
  }

  /** Back to the selection; the plan is discarded. */
  protected back(): void {
    this.plan.set(undefined);
    this.error.set(undefined);
    this.execModel.set({ password: '', confirmName: '' });
  }

  /** Runs the shown plan as a job (fresh second factor through StepUp if required). */
  protected execute(event: Event): void {
    event.preventDefault();
    const plan = this.plan();
    if (this.busy() || !plan || (plan.destructive && !this.data.isAdmin) || this.stale()) {
      return;
    }
    void submit(this.execForm, async () => {
      if (this.busy() || this.stale()) {
        return;
      }
      this.busy.set(true);
      this.error.set(undefined);
      const { password, confirmName } = this.execModel();
      try {
        const res = await this.stepUp.run(() =>
          this.api.executePlan(
            this.data.clusterId,
            toProtoOperation(this.data.operation),
            this.planned,
            plan.destructive ? confirmName.trim() : '',
            plan.needsSecret ? password : '',
          ),
        );
        this.execModel.set({ password: '', confirmName: '' });
        this.jobId.set(res.jobId);
        this.toast.success(this.P.gestartet);
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set({
            title: this.P.fehlerAusfuehren,
            view: actionError(err),
            stale: planStaleReason(err, plan),
          });
        }
      } finally {
        this.busy.set(false);
      }
    });
  }

  /**
   * Plans the same members again after ExecutePlan refused a changed plan.
   * Typed confirmation and password are cleared: the new plan must be
   * reviewed and confirmed on its own. A refusal of the new plan goes back
   * to the selection, like a refused first plan.
   */
  protected async replan(): Promise<void> {
    if (this.busy() || !this.plan()) {
      return;
    }
    this.busy.set(true);
    this.execForm().reset({ password: '', confirmName: '' });
    try {
      const plan = await this.api.planMembers(this.data.clusterId, toProtoOperation(this.data.operation), this.planned);
      this.error.set(undefined);
      this.plan.set(planView(plan, this.names()));
      this.toast.info(this.P.neuGeplant);
    } catch (err) {
      this.plan.set(undefined);
      this.error.set({ title: this.P.fehlerPlan, view: actionError(err) });
    } finally {
      this.busy.set(false);
    }
  }

  private dismiss(): void {
    if (!this.busy()) {
      this.close();
    }
  }

  protected close(): void {
    this.execModel.set({ password: '', confirmName: '' });
    const jobId = this.jobId();
    this.ref.close(jobId ? { jobId, state: this.jobState() } : undefined);
  }
}
