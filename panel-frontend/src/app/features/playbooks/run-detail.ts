import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  resource,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZSkeleton,
  ZSpecList,
  ZTable,
  ZTableContainer,
  type ZSpecItem,
} from 'zenit-ui';
import type { PlaybookRun, PlaybookRunStep } from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { apiErrorText } from '../rollouts/api-errors';
import { kindText, runStatusView, runStepStatusView } from './playbook-model';
import { PlaybooksApi } from './playbooks-api';
import { TEXTE } from '../../i18n/texte';

/** Steps of one server in the run. */
export interface ServerSteps {
  readonly serverId: string;
  readonly serverName: string;
  readonly steps: readonly PlaybookRunStep[];
}

/** Groups the steps of a run by server (order of the panel: name, index). */
export function groupSteps(steps: readonly PlaybookRunStep[]): ServerSteps[] {
  const out: ServerSteps[] = [];
  const idx = new Map<string, number>();
  for (const s of steps) {
    let i = idx.get(s.serverId);
    if (i === undefined) {
      i = out.length;
      idx.set(s.serverId, i);
      out.push({ serverId: s.serverId, serverName: s.serverName, steps: [] });
    }
    (out[i].steps as PlaybookRunStep[]).push(s);
  }
  return out;
}

/**
 * Page "Ausführung" (`/playbooks/runs/:id`): status, parameters and rollout of
 * a playbook run and the result of every step per server.
 */
@Component({
  selector: 'app-playbook-run-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZSpecList,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="L.titel(currentRun()?.playbookName ?? '')">
        <a zBtn="ghost" routerLink="/playbooks"><z-icon name="arrow_back" />{{ L.zurueck }}</a>
      </z-page-header>
      @if (run.error(); as err) {
        <z-alert status="danger" icon="error" [title]="L.ladeFehlerTitel">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="run.reload()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }
      @if (run.isLoading() && !run.hasValue()) {
        <z-skeleton width="320px" [attr.aria-label]="L.laedt" />
      }
      @if (currentRun(); as r) {
        <z-panel [title]="L.fakten" headingLevel="2">
          <p><z-badge [status]="status().badge" dot data-testid="run-status">{{ status().text }}</z-badge></p>
          <z-spec-list [items]="facts()" />
          @if (r.rolloutId) {
            <a zBtn="secondary" size="sm" [routerLink]="['/rollouts', r.rolloutId]">{{ W.rolloutOeffnen }}</a>
          }
        </z-panel>
        <h2 class="title-md">{{ L.ergebnisse }}</h2>
        @for (g of groups(); track g.serverId) {
          <z-panel [title]="g.serverName" headingLevel="3" flush>
            <z-table-container [ariaLabel]="L.tabelle(g.serverName)">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ L.spalten.schritt }}</th>
                    <th>{{ L.spalten.art }}</th>
                    <th>{{ L.spalten.status }}</th>
                    <th>{{ L.spalten.meldung }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (s of g.steps; track s.index) {
                    <tr data-testid="run-step">
                      <td>{{ s.name }}</td>
                      <td>{{ kindText(s.kind) }}</td>
                      <td>
                        <z-badge [status]="stepStatus(s).badge" dot>{{ stepStatus(s).text }}</z-badge>
                      </td>
                      <td class="z-mono">{{ s.error }}</td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          </z-panel>
        }
      }
    </div>
  `,
})
export class PlaybookRunDetail {
  readonly id = input('');

  private readonly api = inject(PlaybooksApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.playbooks;
  protected readonly L = TEXTE.playbooks.lauf;
  protected readonly W = TEXTE.playbooks.wizard;
  protected readonly kindText = kindText;
  protected readonly errorText = apiErrorText;

  protected readonly run = resource({
    params: () => this.id(),
    loader: ({ params, abortSignal }) => this.api.getRun(params, abortSignal),
  });

  protected readonly currentRun = computed(() =>
    this.run.hasValue() ? this.run.value() : undefined,
  );
  protected readonly status = computed(() => runStatusView(this.currentRun()?.status ?? 0));
  protected readonly groups = computed(() => groupSteps(this.currentRun()?.steps ?? []));
  protected readonly facts = computed((): ZSpecItem[] => {
    const r: PlaybookRun | undefined = this.currentRun();
    if (!r) {
      return [];
    }
    const fmt = (t: Parameters<typeof toDate>[0]) => {
      const d = toDate(t);
      return d ? formatDateTime(d, this.locale) : '–';
    };
    return [
      { term: this.L.parameter, value: r.paramsJson, mono: true },
      { term: this.L.von, value: r.createdBy || '–' },
      { term: this.L.gestartet, value: fmt(r.startedAt), mono: true },
      { term: this.L.beendet, value: fmt(r.finishedAt), mono: true },
    ];
  });

  protected stepStatus(s: PlaybookRunStep) {
    return runStepStatusView(s.status);
  }
}
