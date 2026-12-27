import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, submit } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZOptionGroup,
  type ZOption,
} from 'zenit-ui';
import type { Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiError, type ApiErrorView } from './api-errors';
import { defaultStrategyModel } from './rollout-strategy';
import { RolloutStrategyForm } from './rollout-strategy-form';
import { RolloutsApi } from './rollouts-api';
import { ROLLOUTS_SETTINGS } from './rollouts-settings';
import {
  modelRebootsServers,
  startRolloutSchema,
  toPlanView,
  toStartRolloutRequest,
  type PlanView,
  type StartActionValue,
  type StartInstallMode,
  type StartRebootPolicy,
  type StartRolloutModel,
  type StartTargetValue,
} from './start-rollout';
import { TEXTE } from '../../i18n/texte';

/** A server the dialog offers for the target "selected servers". */
export interface StartRolloutServer {
  readonly id: string;
  readonly name: string;
}

/** What the "Rollout starten" dialog needs. */
export interface StartRolloutDialogData {
  /** Cluster whose members (optionally by role) are the default target. */
  readonly cluster?: {
    readonly id: string;
    readonly name: string;
    /** Roles of the members, offered as a filter. */
    readonly roles: readonly string[];
  };
  /** Servers offered for the target "selected servers". */
  readonly servers: readonly StartRolloutServer[];
  /** Preselected servers; with a selection the target starts as "selected servers". */
  readonly selectedServerIds?: readonly string[];
  /** True if the user may start rollouts that reboot (admin; the panel enforces it anyway). */
  readonly canReboot: boolean;
  /** Preselected action. */
  readonly action?: StartActionValue;
}

let nextDialogId = 0;

/**
 * Dialog "Rollout starten": action (install updates with scope and reboot
 * policy, restart a unit, reboot), target (cluster members by role or
 * selected servers), strategy and whether servers in maintenance take part.
 * "Plan anzeigen" asks the panel for a dry-run plan (batches, skipped
 * servers); "Starten" sends the same request for real, asks for a fresh
 * second factor when the panel requires it and closes with the rollout, so
 * the caller can open its page.
 */
@Component({
  selector: 'app-start-rollout-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    RolloutStrategyForm,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZOptionGroup,
  ],
  template: `
    <z-dialog [title]="title">
      <form [id]="id" class="z-stack" novalidate (submit)="start($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="e.title" data-testid="start-rollout-error">
            {{ e.view.message }}
            @if (e.view.detail) {
              <div class="mono-sm">{{ e.view.detail }}</div>
            }
          </z-alert>
        }
        <p class="body-sm">{{ T.text }}</p>

        <z-field
          [label]="T.name"
          [for]="id + '-name'"
          [hint]="T.nameHinweis"
          [error]="fieldError(startForm.name())"
        >
          <input zInput autocomplete="off" [id]="id + '-name'" [formField]="startForm.name" />
        </z-field>

        <z-option-group
          compact
          [legend]="T.aktion"
          [options]="actionOptions"
          [formField]="startForm.action"
        />

        @switch (model().action) {
          @case ('install') {
            <z-option-group
              compact
              [legend]="T.umfang"
              [options]="installModeOptions"
              [formField]="startForm.installMode"
            />
            <z-checkbox [formField]="startForm.autoremove">{{ T.autoremove }}</z-checkbox>
            <z-option-group
              compact
              [legend]="T.neustart"
              [hint]="data.canReboot ? '' : T.neustartNurAdmin"
              [options]="rebootPolicyOptions"
              [formField]="startForm.rebootPolicy"
            />
          }
          @case ('restart') {
            <z-field
              [label]="T.dienst"
              [for]="id + '-unit'"
              [hint]="T.dienstHinweis"
              [error]="fieldError(startForm.unit())"
            >
              <input
                zInput
                mono
                autocomplete="off"
                spellcheck="false"
                placeholder="nginx.service"
                [id]="id + '-unit'"
                [formField]="startForm.unit"
              />
            </z-field>
          }
          @case ('reboot') {
            <z-field
              [label]="T.verzoegerung"
              [for]="id + '-delay'"
              [hint]="T.verzoegerungHinweis(limits.rebootDelayMaxSeconds)"
              [error]="fieldError(startForm.rebootDelaySeconds())"
            >
              <input
                zInput
                mono
                inputmode="numeric"
                autocomplete="off"
                [id]="id + '-delay'"
                [formField]="startForm.rebootDelaySeconds"
              />
            </z-field>
          }
        }
        @if (reboots()) {
          <z-alert status="warning" icon="warning">{{ T.neustartHinweis }}</z-alert>
        }

        @if (data.cluster) {
          <z-option-group
            compact
            [legend]="T.ziel"
            [options]="targetOptions"
            [formField]="startForm.target"
          />
        }
        @if (model().target === 'cluster' && data.cluster; as cluster) {
          <fieldset class="choices">
            <legend class="title-sm">{{ T.rollen }}</legend>
            @if (cluster.roles.length === 0) {
              <p class="body-sm z-muted">{{ T.keineRollen }}</p>
            } @else {
              <span class="caption z-subtle">{{ T.rollenHinweis }}</span>
              @for (role of cluster.roles; track role) {
                <z-checkbox
                  [checked]="model().roles.includes(role)"
                  (checkedChange)="toggleRole(role, $event)"
                >
                  {{ role }}
                </z-checkbox>
              }
            }
          </fieldset>
        } @else {
          <fieldset class="choices" data-testid="start-rollout-servers">
            <legend class="title-sm">{{ T.server }}</legend>
            @if (data.servers.length === 0) {
              <p class="body-sm z-muted">{{ T.keineServerVerfuegbar }}</p>
            } @else {
              <span class="caption z-subtle">
                {{ T.serverAnzahl(model().serverIds.length, data.servers.length) }}
              </span>
              <z-checkbox
                [checked]="allServers().checked"
                [indeterminate]="allServers().indeterminate"
                (checkedChange)="toggleAllServers($event)"
              >
                {{ T.alleServer }}
              </z-checkbox>
              @for (server of data.servers; track server.id) {
                <z-checkbox
                  [checked]="model().serverIds.includes(server.id)"
                  (checkedChange)="toggleServer(server.id, $event)"
                >
                  {{ server.name }}
                </z-checkbox>
              }
            }
            @if (fieldError(startForm.serverIds()); as message) {
              <span class="z-field__error" role="alert" data-testid="start-rollout-servers-error">
                {{ message }}
              </span>
            }
          </fieldset>
        }

        <div class="choices">
          <z-checkbox
            [formField]="startForm.includeMaintenance"
            [ariaDescribedby]="id + '-maintenance-hint'"
          >
            {{ T.wartung }}
          </z-checkbox>
          <span class="caption z-subtle" [id]="id + '-maintenance-hint'">{{
            T.wartungHinweis
          }}</span>
        </div>

        <app-rollout-strategy-form [field]="startForm.strategy" />

        @if (plan(); as p) {
          <section
            class="z-stack plan"
            [attr.aria-label]="T.planRegion"
            data-testid="start-rollout-plan"
          >
            <h3 class="title-sm">{{ T.plan }}</h3>
            @if (planStale()) {
              <z-alert status="info" icon="info">{{ T.planVeraltet }}</z-alert>
            }
            <p class="body-sm" data-testid="start-rollout-plan-summary">
              {{ T.planZusammenfassung(p.servers, p.batches.length, p.skipped.length) }}
            </p>
            @for (w of p.warnings; track $index) {
              <z-alert status="warning" icon="warning">{{ w }}</z-alert>
            }
            <ol class="batches">
              @for (b of p.batches; track b.number) {
                <li class="body-sm" data-testid="start-rollout-plan-batch">
                  <span class="title-sm">{{ T.planBatch(b.number) }}:</span>
                  {{ b.servers.join(', ') }}
                </li>
              }
            </ol>
            @if (p.skipped.length > 0) {
              <h4 class="title-sm">{{ T.uebersprungen }}</h4>
              <ul class="batches">
                @for (s of p.skipped; track $index) {
                  <li class="body-sm" data-testid="start-rollout-plan-skipped">
                    {{ s.server }}
                    @if (s.reason) {
                      <span class="z-muted">– {{ s.reason }}</span>
                    }
                  </li>
                }
              </ul>
            }
          </section>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          zBtn="secondary"
          type="button"
          [loading]="busy() === 'plan'"
          [disabled]="busy() === 'start'"
          (click)="preview()"
        >
          {{ T.planAnzeigen }}
        </button>
        <button
          zBtn="primary"
          type="submit"
          [attr.form]="id"
          [loading]="busy() === 'start'"
          [disabled]="busy() === 'plan'"
        >
          {{ T.starten }}
        </button>
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .choices {
      border: 0;
      margin: 0;
      padding: 0;
      min-inline-size: 0;
      display: grid;
      gap: var(--space-2);
    }
    .batches {
      margin: 0;
      padding-inline-start: var(--space-5);
      display: grid;
      gap: var(--space-1);
    }
    .plan h3,
    .plan h4 {
      margin: 0;
    }
  `,
})
export class StartRolloutDialog {
  protected readonly ref = inject<DialogRef<Rollout>>(DialogRef);
  protected readonly data = inject<StartRolloutDialogData>(DIALOG_DATA);
  private readonly api = inject(RolloutsApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(ROLLOUTS_SETTINGS);

  protected readonly T = TEXTE.rollouts.start;
  protected readonly fieldError = fieldError;
  protected readonly limits = this.settings.start;
  protected readonly id = `start-rollout-${nextDialogId++}`;
  protected readonly title = this.data.cluster
    ? this.T.titelCluster(this.data.cluster.name)
    : this.T.titel;

  protected readonly actionOptions: ZOption<StartActionValue>[] = [
    { value: 'install', title: this.T.aktionUpdates, description: this.T.aktionUpdatesText },
    { value: 'restart', title: this.T.aktionDienst, description: this.T.aktionDienstText },
    {
      value: 'reboot',
      title: this.T.aktionNeustart,
      description: this.T.aktionNeustartText,
      disabled: !this.data.canReboot,
      disabledReason: this.data.canReboot ? undefined : this.T.nurAdmin,
    },
  ];
  protected readonly installModeOptions: ZOption<StartInstallMode>[] = [
    { value: 'all', title: this.T.umfangAlle },
    { value: 'security', title: this.T.umfangSicherheit },
  ];
  protected readonly rebootPolicyOptions: ZOption<StartRebootPolicy>[] = [
    { value: 'never', title: this.T.neustartNie },
    { value: 'if_required', title: this.T.neustartWennNoetig, disabled: !this.data.canReboot },
    { value: 'always', title: this.T.neustartImmer, disabled: !this.data.canReboot },
  ];
  protected readonly targetOptions: ZOption<StartTargetValue>[] = [
    { value: 'cluster', title: this.T.zielCluster, description: this.T.zielClusterText },
    { value: 'servers', title: this.T.zielServer, description: this.T.zielServerText },
  ];

  protected readonly model = signal<StartRolloutModel>(this.initialModel());
  protected readonly startForm = form(
    this.model,
    startRolloutSchema({ start: this.settings.start, strategy: this.settings.strategy.limits }),
  );

  protected readonly reboots = computed(() => modelRebootsServers(this.model()));
  protected readonly busy = signal<'plan' | 'start' | undefined>(undefined);
  protected readonly error = signal<{ title: string; view: ApiErrorView } | undefined>(undefined);
  private readonly planState = signal<{ key: string; view: PlanView } | undefined>(undefined);
  protected readonly plan = computed(() => this.planState()?.view);
  protected readonly planStale = computed(() => {
    const state = this.planState();
    return state !== undefined && state.key !== JSON.stringify(this.model());
  });

  protected readonly allServers = computed(() => {
    const n = this.model().serverIds.length;
    const total = this.data.servers.length;
    return { checked: total > 0 && n === total, indeterminate: n > 0 && n < total };
  });

  private initialModel(): StartRolloutModel {
    const offered = new Set(this.data.servers.map((s) => s.id));
    const selected = (this.data.selectedServerIds ?? []).filter((id) => offered.has(id));
    const action = this.data.action ?? 'install';
    return {
      name: '',
      action: action === 'reboot' && !this.data.canReboot ? 'install' : action,
      installMode: 'all',
      autoremove: false,
      rebootPolicy: 'never',
      unit: '',
      rebootDelaySeconds: '0',
      target: this.data.cluster && selected.length === 0 ? 'cluster' : 'servers',
      roles: [],
      serverIds: selected,
      includeMaintenance: false,
      strategy: defaultStrategyModel(this.settings.strategy.defaults),
    };
  }

  protected toggleRole(role: string, checked: boolean): void {
    this.model.update((m) => ({ ...m, roles: toggled(m.roles, role, checked) }));
  }

  protected toggleServer(id: string, checked: boolean): void {
    this.model.update((m) => ({ ...m, serverIds: toggled(m.serverIds, id, checked) }));
    this.startForm.serverIds().markAsTouched();
  }

  protected toggleAllServers(checked: boolean): void {
    this.model.update((m) => ({
      ...m,
      serverIds: checked ? this.data.servers.map((s) => s.id) : [],
    }));
    this.startForm.serverIds().markAsTouched();
  }

  /** Asks the panel for the plan (dry run) and shows batches and skipped servers. */
  protected preview(): void {
    if (this.busy()) {
      return;
    }
    void submit(this.startForm, async () => {
      const model = this.model();
      this.busy.set('plan');
      this.error.set(undefined);
      try {
        const plan = await this.api.startRollout(
          toStartRolloutRequest(model, this.context(), true),
        );
        this.planState.set({ key: JSON.stringify(model), view: toPlanView(plan) });
      } catch (err) {
        this.planState.set(undefined);
        this.error.set({ title: this.T.planFehlerTitel, view: apiError(err) });
      } finally {
        this.busy.set(undefined);
      }
    });
  }

  /** Starts the rollout (with step-up when the panel requires it) and closes with it. */
  protected start(event: Event): void {
    event.preventDefault();
    if (this.busy()) {
      return;
    }
    void submit(this.startForm, async () => {
      const request = toStartRolloutRequest(this.model(), this.context(), false);
      this.busy.set('start');
      this.error.set(undefined);
      try {
        const rollout = await this.stepUp.run(() => this.api.startRollout(request));
        this.ref.close(rollout);
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set({ title: this.T.fehlerTitel, view: apiError(err) });
        }
      } finally {
        this.busy.set(undefined);
      }
    });
  }

  private context(): { clusterId: string } {
    return { clusterId: this.data.cluster?.id ?? '' };
  }
}

function toggled(list: readonly string[], value: string, on: boolean): string[] {
  const rest = list.filter((v) => v !== value);
  return on ? [...rest, value] : rest;
}
