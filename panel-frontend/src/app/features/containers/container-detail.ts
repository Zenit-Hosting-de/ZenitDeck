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
} from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZSpecList,
  ZTabGroup,
  ZTabPanel,
  ZTable,
  ZTableContainer,
  type ZSpecItem,
} from 'zenit-ui';
import type { ContainerDetails } from '../../../gen/zenitdeck/api/v1/containers_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { ContainerExec } from './container-exec';
import { ContainerLogs } from './container-logs';
import { shortId, stateView } from './container-rows';
import { ContainersApi } from './containers-api';
import { containersError } from './containers-errors';
import { TEXTE } from '../../i18n/texte';

type DetailTab = 'overview' | 'env' | 'mounts' | 'logs' | 'terminal';

/** Facts of the overview tab. Environment values are never part of it (the panel redacts them). */
export function detailFacts(d: ContainerDetails, locale: string): ZSpecItem[] {
  const T = TEXTE.container.detail;
  const c = d.container;
  const dash = T.leer;
  const date = (ts: Parameters<typeof toDate>[0]) => {
    const v = toDate(ts);
    return v && v.getTime() > 0 ? formatDateTime(v, locale) : dash;
  };
  const items: ZSpecItem[] = [
    { term: T.id, value: c ? shortId(c.id) : dash, mono: true },
    { term: T.image, value: c?.image || dash, mono: true },
    { term: T.zustand, value: c ? stateView(c.state).text : dash },
    { term: T.gesundheit, value: d.health || dash },
    { term: T.befehl, value: d.command.join(' ') || dash, mono: true },
    { term: T.entrypoint, value: d.entrypoint.join(' ') || dash, mono: true },
    { term: T.neustartRichtlinie, value: d.restartPolicy || dash },
    { term: T.neustarts, value: String(c?.restartCount ?? 0), mono: true },
    { term: T.gestartet, value: date(d.startedAt) },
    { term: T.beendet, value: date(d.finishedAt) },
    { term: T.exitCode, value: String(d.exitCode), mono: true },
    { term: T.benutzer, value: d.user || dash, mono: true },
    { term: T.arbeitsverzeichnis, value: d.workingDir || dash, mono: true },
    { term: T.hostname, value: d.hostname || dash, mono: true },
    { term: T.netzwerke, value: d.networks.join(', ') || dash },
    {
      term: T.privilegiert,
      value: d.privileged ? TEXTE.container.runtime.ja : TEXTE.container.runtime.nein,
    },
  ];
  return items;
}

/**
 * Details of one container below the table: inspect summary, environment
 * (names only, values masked; the panel never returns them), mounts, live
 * logs and, for roles allowed to, an exec terminal in running containers.
 * Tabs are rendered lazily: logs and terminal only connect once opened.
 */
@Component({
  selector: 'app-container-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ContainerExec,
    ContainerLogs,
    ZAlert,
    ZBadge,
    ZButton,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZSpecList,
    ZTabGroup,
    ZTabPanel,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <z-panel
      [title]="T.titel(name())"
      headingLevel="3"
      [busy]="details.isLoading()"
      data-testid="container-detail"
    >
      <button
        zPanelActions
        zBtn="ghost"
        iconOnly
        size="sm"
        type="button"
        [attr.aria-label]="T.schliessen"
        (click)="closed.emit()"
      >
        <z-icon name="close" />
      </button>
      @if (details.error(); as err) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler">{{ errorText(err) }}</z-alert>
      } @else if (detail(); as d) {
        @if (d.privileged) {
          <z-alert status="warning" icon="gpp_maybe">{{ T.privilegiertWarnung }}</z-alert>
        }
        <z-tab-group [ariaLabel]="T.ansichten" [(value)]="tab" keepAlive>
          <z-tab-panel value="overview" [label]="T.tabs.uebersicht">
            <z-spec-list [items]="facts()" />
          </z-tab-panel>
          <z-tab-panel value="env" [label]="T.tabs.umgebung">
            <p class="body-sm z-muted">{{ T.umgebungHinweis }}</p>
            @if (d.envKeys.length === 0) {
              <p class="body-sm z-subtle">{{ T.umgebungLeer }}</p>
            } @else {
              <z-table-container [ariaLabel]="T.umgebungTabelle">
                <table zTable>
                  <thead>
                    <tr>
                      <th>{{ T.variable }}</th>
                      <th>{{ T.wert }}</th>
                    </tr>
                  </thead>
                  <tbody>
                    @for (key of d.envKeys; track key) {
                      <tr>
                        <td class="z-mono">{{ key }}</td>
                        <td class="z-mono z-subtle" data-testid="env-masked">{{ T.maskiert }}</td>
                      </tr>
                    }
                  </tbody>
                </table>
              </z-table-container>
            }
          </z-tab-panel>
          <z-tab-panel value="mounts" [label]="T.tabs.mounts">
            @if (d.mounts.length === 0) {
              <p class="body-sm z-subtle">{{ T.mountsLeer }}</p>
            } @else {
              <z-table-container [ariaLabel]="T.mountsTabelle">
                <table zTable>
                  <thead>
                    <tr>
                      <th>{{ T.mountSpalten.typ }}</th>
                      <th>{{ T.mountSpalten.quelle }}</th>
                      <th>{{ T.mountSpalten.ziel }}</th>
                      <th>{{ T.mountSpalten.modus }}</th>
                    </tr>
                  </thead>
                  <tbody>
                    @for (m of d.mounts; track m.destination) {
                      <tr>
                        <td>
                          <z-badge>{{ m.type }}</z-badge>
                        </td>
                        <td class="z-mono">{{ m.source }}</td>
                        <td class="z-mono">{{ m.destination }}</td>
                        <td>{{ m.readOnly ? T.nurLesen : T.lesenSchreiben }}</td>
                      </tr>
                    }
                  </tbody>
                </table>
              </z-table-container>
            }
          </z-tab-panel>
          <z-tab-panel value="logs" [label]="T.tabs.logs">
            @if (tab() === 'logs' || opened().has('logs')) {
              <app-container-logs
                [serverId]="serverId()"
                [containerId]="containerId()"
                [containerName]="name()"
              />
            }
          </z-tab-panel>
          @if (canExec()) {
            <z-tab-panel value="terminal" [label]="T.tabs.terminal">
              @if (!running()) {
                <p class="body-sm z-subtle">{{ TT.nichtLaufend }}</p>
              } @else if (tab() === 'terminal' || opened().has('terminal')) {
                <app-container-exec
                  [serverId]="serverId()"
                  [containerId]="containerId()"
                  [containerName]="name()"
                />
              }
            </z-tab-panel>
          }
        </z-tab-group>
      } @else {
        <z-skeleton width="60%" />
      }
    </z-panel>
  `,
})
export class ContainerDetail {
  readonly serverId = input.required<string>();
  readonly containerId = input.required<string>();
  /** Name shown while loading (from the table row). */
  readonly containerName = input('');
  /** True if the role may open an exec terminal (`execMinRole`). */
  readonly canExec = input(false);
  /** Bumped by the tab after an action on this container, so the details reload. */
  readonly revision = input(0);
  readonly closed = output<void>();

  private readonly api = inject(ContainersApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.container.detail;
  protected readonly TT = TEXTE.container.terminal;

  protected readonly tab = signal('overview');
  /** Tabs opened once stay rendered (keepAlive), so a running log stream survives tab switches. */
  protected readonly opened = signal<ReadonlySet<DetailTab>>(new Set());
  private lastServerId = '';
  private lastContainerId = '';

  constructor() {
    effect(() => {
      const serverId = this.serverId();
      const containerId = this.containerId();
      const current = this.tab();
      untracked(() => {
        const targetChanged =
          serverId !== this.lastServerId || containerId !== this.lastContainerId;
        if (targetChanged) {
          this.lastServerId = serverId;
          this.lastContainerId = containerId;
          this.opened.set(
            current === 'logs' || current === 'terminal' ? new Set([current]) : new Set(),
          );
          return;
        }
        if ((current === 'logs' || current === 'terminal') && !this.opened().has(current)) {
          this.opened.update((prev) => new Set([...prev, current]));
        }
      });
    });
  }

  protected readonly details = resource<
    {
      readonly serverId: string;
      readonly containerId: string;
      readonly data: ContainerDetails | undefined;
    },
    { readonly serverId: string; readonly id: string; readonly rev: number }
  >({
    params: () => ({ serverId: this.serverId(), id: this.containerId(), rev: this.revision() }),
    loader: async ({ params, abortSignal }) => ({
      serverId: params.serverId,
      containerId: params.id,
      data: await this.api.inspect(params.serverId, params.id, abortSignal),
    }),
  });

  protected readonly detail = computed(() => {
    if (!this.details.hasValue()) {
      return undefined;
    }
    const loaded = this.details.value();
    return loaded.serverId === this.serverId() && loaded.containerId === this.containerId()
      ? loaded.data
      : undefined;
  });

  protected readonly name = computed(() => {
    const c = this.detail()?.container;
    return c?.name || this.containerName() || shortId(this.containerId());
  });
  protected readonly running = computed(() => {
    const c = this.detail()?.container;
    return c?.state.toLowerCase() === 'running';
  });
  protected readonly facts = computed(() => {
    const d = this.detail();
    return d ? detailFacts(d, this.locale) : [];
  });

  protected errorText(err: unknown): string {
    return containersError(err).message;
  }
}
