import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  signal,
  untracked,
} from '@angular/core';
import { form } from '@angular/forms/signals';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZField,
  ZIcon,
  ZInput,
  ZMetric,
  ZMetrics,
  ZOptionGroup,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZStepper,
  ZTable,
  ZTableContainer,
  type ZOption,
} from 'zenit-ui';
import type { Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import type { Playbook, PlaybookPlan } from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { ServerApi } from '../../core/api/server-api';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { ClustersApi } from '../clusters/clusters-api';
import { injectRolloutWatch } from '../rollouts/inject-rollout-watch';
import { apiError, type ApiErrorView } from '../rollouts/api-errors';
import { defaultStrategyModel, rolloutStrategySchema, toRolloutStrategy } from '../rollouts/rollout-strategy';
import { RolloutStrategyForm } from '../rollouts/rollout-strategy-form';
import { rolloutProgress, rolloutStatusView } from '../rollouts/rollout-view';
import { ROLLOUTS_SETTINGS } from '../rollouts/rollouts-settings';
import {
  initialParamValues,
  kindText,
  paramErrors,
  parseDefinition,
  toParamsJson,
  type ParamDef,
  type ParamValues,
} from './playbook-model';
import { PlaybooksApi, clusterTarget, serversTarget } from './playbooks-api';
import { PLAYBOOKS_SETTINGS } from './playbooks-settings';
import { TEXTE } from '../../i18n/texte';

let nextId = 0;

type TargetKind = 'servers' | 'cluster';

/**
 * Page "Playbook ausführen" (`/playbooks/:id/run`): parameters (form generated
 * from the definition), target (servers or logical cluster), plan preview per
 * server (rendered actions, skipped steps, warnings), strategy and start;
 * afterwards the live progress of the rollout.
 */
@Component({
  selector: 'app-playbook-run-wizard',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RolloutStrategyForm,
    RouterLink,
    ZAlert,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZField,
    ZIcon,
    ZInput,
    ZMetric,
    ZMetrics,
    ZOptionGroup,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZStepper,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="W.titel(playbook()?.title ?? '')">
        <a zBtn="ghost" routerLink="/playbooks"><z-icon name="arrow_back" />{{ W.zurueck }}</a>
      </z-page-header>

      @if (error(); as e) {
        <z-alert status="danger" icon="error" [title]="e.title" data-testid="wizard-error">
          {{ e.view.message }}
          @if (e.view.detail) {
            <div class="z-mono">{{ e.view.detail }}</div>
          }
        </z-alert>
      }

      @if (!started()) {
        <z-stepper [steps]="stepLabels" [current]="step()" />
      }

      @if (step() === 0 && !started()) {
        <z-panel [title]="W.parameter" headingLevel="2">
          <div class="z-stack">
            @for (p of params(); track p.name) {
              @if (p.type === 'bool') {
                <z-checkbox [checked]="values()[p.name] === true" (checkedChange)="setValue(p.name, $event)">{{
                  label(p)
                }}</z-checkbox>
              } @else if (p.type === 'enum') {
                <z-field [label]="label(p)" [for]="uid + p.name" [hint]="p.description ?? ''" [error]="shownError(p.name)">
                  <z-select>
                    <select [id]="uid + p.name" [attr.data-testid]="'param-' + p.name" (change)="setValue(p.name, val($event))">
                      @for (o of p.options ?? []; track o) {
                        <option [value]="o" [selected]="values()[p.name] === o">{{ o }}</option>
                      }
                    </select>
                  </z-select>
                </z-field>
              } @else if (p.type === 'list') {
                <z-field
                  [label]="label(p)"
                  [for]="uid + p.name"
                  [hint]="p.description || W.listeHinweis"
                  [error]="shownError(p.name)"
                >
                  <textarea
                    zInput
                    mono
                    rows="3"
                    [id]="uid + p.name"
                    [attr.data-testid]="'param-' + p.name"
                    [value]="values()[p.name]"
                    (input)="setValue(p.name, val($event))"
                  ></textarea>
                </z-field>
              } @else {
                <z-field [label]="label(p)" [for]="uid + p.name" [hint]="p.description ?? ''" [error]="shownError(p.name)">
                  <input
                    zInput
                    mono
                    autocomplete="off"
                    [attr.inputmode]="p.type === 'int' ? 'numeric' : null"
                    [id]="uid + p.name"
                    [attr.data-testid]="'param-' + p.name"
                    [value]="values()[p.name]"
                    (input)="setValue(p.name, val($event))"
                  />
                </z-field>
              }
            } @empty {
              <p>{{ W.keineParameter }}</p>
            }
            <div>
              <button zBtn="primary" type="button" data-testid="wizard-next" (click)="next()">{{ W.weiter }}</button>
            </div>
          </div>
        </z-panel>
      }

      @if (step() === 1 && !started()) {
        <z-panel [title]="W.ziel" headingLevel="2">
          <div class="z-stack">
            <z-option-group [legend]="W.zielArt" [options]="targetOptions" [value]="target()" (valueChange)="target.set($event)" />
            @if (target() === 'cluster') {
              <div class="z-cluster">
                <z-field [label]="W.cluster" [for]="uid + 'cluster'" [error]="touched() && !clusterId() ? W.fehler.cluster : ''">
                  <z-select>
                    <select [id]="uid + 'cluster'" data-testid="target-cluster" (change)="clusterId.set(val($event))">
                      <option value="" [selected]="!clusterId()">{{ W.clusterWaehlen }}</option>
                      @for (c of clusters(); track c.id) {
                        <option [value]="c.id" [selected]="clusterId() === c.id">{{ c.name }}</option>
                      }
                    </select>
                  </z-select>
                </z-field>
                <z-field [label]="W.rollen" [for]="uid + 'roles'">
                  <input zInput mono autocomplete="off" [id]="uid + 'roles'" [value]="roles()" (input)="roles.set(val($event))" />
                </z-field>
              </div>
            } @else {
              <fieldset class="z-stack pb-plain">
                <legend class="title-sm">{{ W.server }}</legend>
                @if (servers().length === 0) {
                  <p>{{ W.keineServer }}</p>
                } @else {
                  <z-checkbox
                    [checked]="serverIds().length === servers().length"
                    [indeterminate]="serverIds().length > 0 && serverIds().length < servers().length"
                    (checkedChange)="serverIds.set($event ? allServerIds() : [])"
                    >{{ W.serverAlle }}</z-checkbox
                  >
                  @for (s of servers(); track s.id) {
                    <z-checkbox
                      [attr.data-testid]="'server-' + s.name"
                      [checked]="serverIds().includes(s.id)"
                      (checkedChange)="toggleServer(s.id, $event)"
                      >{{ s.name }}</z-checkbox
                    >
                  }
                }
                @if (touched() && serverIds().length === 0) {
                  <p class="pb-error" role="alert">{{ W.fehler.server }}</p>
                }
              </fieldset>
            }
            <z-checkbox [checked]="includeMaintenance()" (checkedChange)="includeMaintenance.set($event)">{{
              W.wartung
            }}</z-checkbox>
            <div class="pb-buttons">
              <button zBtn="secondary" type="button" (click)="step.set(0)">{{ W.zurueck }}</button>
              <button zBtn="primary" type="button" data-testid="wizard-plan" [loading]="busy()" (click)="plan()">
                {{ W.planen }}
              </button>
            </div>
          </div>
        </z-panel>
      }

      @if (step() >= 2 && !started() && planned(); as p) {
        <z-panel [title]="W.plan" headingLevel="2">
          <div class="z-stack" data-testid="plan">
            <p>{{ W.planServer(runCount(), p.servers.length) }} · {{ W.planGueltigBis(expires()) }}</p>
            @if (p.warnings.length > 0) {
              <z-alert status="warning" icon="warning" [title]="W.planWarnungen">
                <ul>
                  @for (w of p.warnings; track $index) {
                    <li>{{ w }}</li>
                  }
                </ul>
              </z-alert>
            }
            @for (srv of p.servers; track srv.serverId) {
              <section class="z-stack" data-testid="plan-server">
                <h3 class="title-sm">
                  {{ srv.serverName }}
                  @if (srv.osFamily) {
                    <z-badge>{{ srv.osFamily }}</z-badge>
                  }
                  @if (srv.skipped) {
                    <z-badge status="warning">{{ W.planUebersprungen }}</z-badge>
                  }
                </h3>
                @if (srv.skipped) {
                  <p>{{ srv.skipReason }}</p>
                }
                @for (w of srv.warnings; track $index) {
                  <p class="pb-warn">{{ w }}</p>
                }
                <z-table-container [ariaLabel]="W.planSchritte + ' ' + srv.serverName">
                  <table zTable>
                    <thead>
                      <tr>
                        <th>{{ W.planSchritte }}</th>
                        <th>{{ W.planAktion }}</th>
                      </tr>
                    </thead>
                    <tbody>
                      @for (st of srv.steps; track st.stepId) {
                        <tr [class.pb-skipped]="st.skipped" data-testid="plan-step">
                          <td>
                            {{ st.name }}
                            <div class="pb-muted">{{ kindText(st.kind) }}</div>
                          </td>
                          <td class="z-mono">
                            @if (st.skipped) {
                              <z-badge>{{ W.planUebersprungen }}</z-badge> {{ st.skipReason }}
                            } @else {
                              {{ st.summary }}
                            }
                          </td>
                        </tr>
                      }
                    </tbody>
                  </table>
                </z-table-container>
              </section>
            }
            @if (step() === 2) {
              <div class="pb-buttons">
                <button zBtn="secondary" type="button" (click)="step.set(1)">{{ W.zurueck }}</button>
                <button zBtn="primary" type="button" data-testid="wizard-next" [disabled]="runCount() === 0" (click)="step.set(3)">
                  {{ W.weiter }}
                </button>
              </div>
            }
          </div>
        </z-panel>
      }

      @if (step() === 3 && !started() && planned(); as p) {
        <z-panel [title]="W.strategie" headingLevel="2">
          <div class="z-stack">
            <app-rollout-strategy-form [field]="strategyForm" />
            @if (p.destructive) {
              <z-field
                [label]="W.bestaetigen"
                [for]="uid + 'confirm'"
                [hint]="W.bestaetigenHinweis(p.playbookName)"
                [error]="touched() && confirm() !== p.playbookName ? W.bestaetigenFehler : ''"
              >
                <input
                  zInput
                  mono
                  autocomplete="off"
                  data-testid="confirm-name"
                  [id]="uid + 'confirm'"
                  [value]="confirm()"
                  (input)="confirm.set(val($event))"
                />
              </z-field>
            }
            <div class="pb-buttons">
              <button zBtn="secondary" type="button" (click)="step.set(2)">{{ W.zurueck }}</button>
              <button zBtn="primary" type="button" data-testid="wizard-start" [loading]="busy()" (click)="start()">
                {{ W.starten }}
              </button>
            </div>
          </div>
        </z-panel>
      }

      @if (started(); as s) {
        <z-panel [title]="W.fortschritt" headingLevel="2">
          <div class="z-stack" data-testid="progress">
            @if (watch.rollout(); as r) {
              <p>
                <z-badge [status]="statusOf(r).badge" dot>{{ statusOf(r).text }}</z-badge>
              </p>
              <z-metrics>
                <z-metric
                  [label]="W.fortschritt"
                  [value]="progressOf(r).text"
                  [percent]="progressOf(r).percent"
                  [sub]="progressOf(r).label"
                />
              </z-metrics>
            }
            <div class="pb-buttons">
              <a zBtn="secondary" [routerLink]="['/rollouts', s.rolloutId]">{{ W.rolloutOeffnen }}</a>
              <a zBtn="secondary" data-testid="open-run" [routerLink]="['/playbooks/runs', s.runId]">{{
                W.ausfuehrungOeffnen
              }}</a>
            </div>
          </div>
        </z-panel>
      }
    </div>
  `,
  styles: `
    .pb-buttons {
      display: flex;
      gap: var(--space-2);
    }
    .pb-muted {
      color: var(--text-muted);
    }
    .pb-warn {
      color: var(--warning);
      margin: 0;
    }
    .pb-error {
      color: var(--danger);
      margin: 0;
    }
    .pb-skipped td {
      color: var(--text-subtle);
    }
    .pb-plain {
      border: 0;
      padding: 0;
      margin: 0;
    }
    h3 {
      margin: 0;
      display: flex;
      gap: var(--space-2);
      align-items: center;
    }
  `,
})
export class PlaybookRunWizard {
  readonly id = input('');

  private readonly api = inject(PlaybooksApi);
  private readonly stepUp = inject(StepUp);
  private readonly serverApi = inject(ServerApi);
  private readonly clustersApi = inject(ClustersApi);
  private readonly settings = inject(PLAYBOOKS_SETTINGS);
  private readonly rolloutSettings = inject(ROLLOUTS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly watch = injectRolloutWatch();

  protected readonly W = TEXTE.playbooks.wizard;
  protected readonly uid = `pb-run-${nextId++}`;
  protected readonly stepLabels = [...TEXTE.playbooks.wizard.schritte];
  protected readonly kindText = kindText;
  protected readonly targetOptions: ZOption<TargetKind>[] = [
    { value: 'servers', title: this.W.zielServer, description: this.W.zielServerText },
    { value: 'cluster', title: this.W.zielCluster, description: this.W.zielClusterText },
  ];

  protected readonly playbook = signal<Playbook | undefined>(undefined);
  protected readonly params = signal<ParamDef[]>([]);
  protected readonly values = signal<ParamValues>({});
  protected readonly step = signal(0);
  protected readonly touched = signal(false);
  protected readonly busy = signal(false);
  protected readonly error = signal<{ title: string; view: ApiErrorView } | undefined>(undefined);

  protected readonly target = signal<TargetKind>('servers');
  protected readonly servers = signal<{ id: string; name: string }[]>([]);
  protected readonly clusters = signal<{ id: string; name: string }[]>([]);
  protected readonly serverIds = signal<string[]>([]);
  protected readonly clusterId = signal('');
  protected readonly roles = signal('');
  protected readonly includeMaintenance = signal(false);

  protected readonly planned = signal<PlaybookPlan | undefined>(undefined);
  protected readonly confirm = signal('');
  protected readonly started = signal<{ runId: string; rolloutId: string } | undefined>(undefined);
  private loadGen = 0;

  private readonly strategyModel = signal(defaultStrategyModel(this.rolloutSettings.strategy.defaults));
  protected readonly strategyForm = form(this.strategyModel, rolloutStrategySchema(this.rolloutSettings.strategy.limits));

  protected readonly errors = computed(() => paramErrors(this.params(), this.values(), this.settings.listItemsMax));
  protected readonly runCount = computed(() => this.planned()?.servers.filter((s) => !s.skipped).length ?? 0);
  protected readonly expires = computed(() => {
    const d = toDate(this.planned()?.expiresAt);
    return d ? formatDateTime(d, this.locale) : '–';
  });
  protected readonly allServerIds = computed(() => this.servers().map((s) => s.id));
  protected readonly statusOf = (r: Rollout) => rolloutStatusView(r.status);
  protected readonly progressOf = rolloutProgress;

  constructor() {
    effect(() => {
      const id = this.id();
      untracked(() => void this.load(id));
    });
  }

  private async load(id: string): Promise<void> {
    const gen = ++this.loadGen;
    this.playbook.set(undefined);
    this.params.set([]);
    this.values.set({});
    this.step.set(0);
    this.touched.set(false);
    this.busy.set(false);
    this.planned.set(undefined);
    this.confirm.set('');
    this.started.set(undefined);
    this.error.set(undefined);
    if (!id) {
      return;
    }
    try {
      const [pb, servers, clusters] = await Promise.all([
        this.api.getPlaybook(id),
        this.serverApi.listServers({}),
        this.clustersApi.listClusters(''),
      ]);
      if (gen !== this.loadGen) {
        return;
      }
      this.playbook.set(pb);
      const params = parseDefinition(pb.definitionJson).parameters ?? [];
      this.params.set(params);
      this.values.set(initialParamValues(params));
      this.servers.set(servers.map((s) => ({ id: s.id, name: s.name })).sort((a, b) => a.name.localeCompare(b.name)));
      this.clusters.set(clusters.clusters.map((c) => ({ id: c.id, name: c.name })));
    } catch (err) {
      if (gen !== this.loadGen) {
        return;
      }
      this.error.set({ title: TEXTE.playbooks.ladeFehlerTitel, view: apiError(err) });
    }
  }

  protected val(ev: Event): string {
    return (ev.target as HTMLInputElement).value;
  }

  protected label(p: ParamDef): string {
    return p.label || p.name;
  }

  protected shownError(name: string): string {
    return this.touched() ? (this.errors()[name] ?? '') : '';
  }

  protected setValue(name: string, v: string | boolean): void {
    this.values.update((vals) => ({ ...vals, [name]: v }));
  }

  protected toggleServer(id: string, on: boolean): void {
    this.serverIds.update((ids) => (on ? [...ids, id] : ids.filter((x) => x !== id)));
  }

  protected next(): void {
    this.touched.set(true);
    if (Object.keys(this.errors()).length > 0) {
      return;
    }
    this.touched.set(false);
    this.step.set(1);
  }

  protected async plan(): Promise<void> {
    this.touched.set(true);
    const pb = this.playbook();
    if (!pb) {
      return;
    }
    if (this.target() === 'servers' ? this.serverIds().length === 0 : !this.clusterId()) {
      return;
    }
    const target =
      this.target() === 'servers'
        ? serversTarget(this.serverIds())
        : clusterTarget(
            this.clusterId(),
            this.roles()
              .split(/[\s,]+/)
              .filter((r) => r !== ''),
          );
    const gen = this.loadGen;
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const p = await this.api.planPlaybook(
        pb.id,
        toParamsJson(this.params(), this.values()),
        target,
        this.includeMaintenance(),
      );
      if (gen !== this.loadGen) {
        return;
      }
      this.planned.set(p);
      this.touched.set(false);
      this.step.set(2);
    } catch (err) {
      if (gen !== this.loadGen) {
        return;
      }
      this.error.set({ title: this.W.planFehlerTitel, view: apiError(err) });
    } finally {
      if (gen === this.loadGen) {
        this.busy.set(false);
      }
    }
  }

  protected async start(): Promise<void> {
    const p = this.planned();
    if (!p) {
      return;
    }
    this.touched.set(true);
    if (this.strategyForm().invalid() || (p.destructive && this.confirm() !== p.playbookName)) {
      return;
    }
    const gen = this.loadGen;
    this.busy.set(true);
    this.error.set(undefined);
    try {
      // Playbooks with user or sudo steps need admin plus a fresh second
      // factor (like AccountService); StepUp asks for the TOTP code.
      const res = await this.stepUp.run(() =>
        this.api.runPlaybook(p.id, toRolloutStrategy(this.strategyModel()), this.confirm()),
      );
      if (gen !== this.loadGen) {
        return;
      }
      this.started.set(res);
      this.watch.start(res.rolloutId);
    } catch (err) {
      if (err instanceof StepUpCanceledError || gen !== this.loadGen) {
        return;
      }
      this.error.set({ title: this.W.startFehlerTitel, view: apiError(err) });
    } finally {
      if (gen === this.loadGen) {
        this.busy.set(false);
      }
    }
  }
}
