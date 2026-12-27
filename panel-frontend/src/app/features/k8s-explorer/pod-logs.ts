import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  inject,
  input,
  linkedSignal,
  signal,
} from '@angular/core';
import { ZAlert, ZBadge, ZButton, ZCheckbox, ZField, ZIcon, ZSelect } from 'zenit-ui';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhLogViewer, type LogViewerEntry } from '../../placeholders/log-viewer/log-viewer';
import { explorerError, type ExplorerErrorView } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { capEntries, logEntry, splitLog, type PodContainer } from './object-view';
import { TEXTE } from '../../i18n/texte';

/** State of the log stream. */
export type LogState = 'idle' | 'streaming' | 'ended' | 'failed';

/**
 * Log viewer of a pod (GetPodLogs): container selection, number of lines
 * from the end, "live anhängen" (follow) and the previous container
 * instance. Lines are shown in `app-ph-log-viewer` with the timestamp split
 * off and a pseudo level (error, warning, log) guessed from the text; the
 * browser keeps at most `logs.maxLines` lines.
 */
@Component({
  selector: 'app-k8s-pod-logs',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhLogViewer, ZAlert, ZBadge, ZButton, ZCheckbox, ZField, ZIcon, ZSelect],
  template: `
    <div class="z-stack">
      @if (containers().length === 0) {
        <p class="body-sm z-muted">{{ T.keineContainer }}</p>
      } @else {
        <form class="k8s-logs__form" novalidate (submit)="start($event)">
          <z-field [label]="T.container" for="k8s-logs-container">
            <z-select size="sm">
              <select
                id="k8s-logs-container"
                [value]="container()"
                (change)="container.set($any($event.target).value)"
              >
                @for (c of containers(); track c.name) {
                  <option [value]="c.name">{{ c.name }}{{ T.containerArten[c.kind] }}</option>
                }
              </select>
            </z-select>
          </z-field>
          <z-field [label]="T.zeilen" for="k8s-logs-tail">
            <z-select size="sm">
              <select
                id="k8s-logs-tail"
                [value]="tail()"
                (change)="tail.set(+$any($event.target).value)"
              >
                @for (n of settings.logs.tailOptions; track n) {
                  <option [value]="n">{{ n }}</option>
                }
              </select>
            </z-select>
          </z-field>
          <div class="z-stack k8s-logs__checks">
            <z-checkbox [(checked)]="follow">{{ T.folgen }}</z-checkbox>
            <z-checkbox [(checked)]="previous">{{ T.vorherige }}</z-checkbox>
          </div>
          <div class="z-cluster">
            <button zBtn="primary" size="sm" type="submit">
              <z-icon name="article" />{{ T.laden }}
            </button>
            @if (state() === 'streaming') {
              <button zBtn="secondary" size="sm" type="button" (click)="stop()">
                <z-icon name="pause" />{{ T.anhalten }}
              </button>
            }
          </div>
        </form>
        <div class="z-cluster caption">
          @if (state() === 'streaming') {
            <z-badge status="success" dot data-testid="k8s-logs-state">{{ T.laeuft }}</z-badge>
          } @else if (state() === 'ended') {
            <z-badge dot data-testid="k8s-logs-state">{{ T.beendet }}</z-badge>
          }
          @if (entries().length > 0) {
            <span class="z-subtle">{{ T.zeilenAnzahl(entries().length) }}</span>
          }
        </div>
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.ladeFehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        @if (truncated()) {
          <z-alert status="warning" icon="content_cut">{{ T.gekappt }}</z-alert>
        }
        <app-ph-log-viewer
          [entries]="entries()"
          [label]="T.region(pod(), container())"
          [endLabel]="T.zumEnde"
          [emptyText]="T.leer"
          [maxLines]="settings.logs.maxLines"
          [locale]="locale"
          [priorityNames]="T.stufen"
          [showUnit]="false"
          [(follow)]="stick"
        />
      }
    </div>
  `,
  styles: `
    .k8s-logs__form {
      display: flex;
      flex-wrap: wrap;
      align-items: end;
      gap: var(--space-3) var(--space-4);
    }
    .k8s-logs__checks {
      gap: var(--space-1);
    }
  `,
})
export class PodLogs {
  readonly clusterId = input.required<string>();
  readonly namespace = input.required<string>();
  readonly pod = input.required<string>();
  readonly containers = input.required<readonly PodContainer[]>();

  private readonly api = inject(K8sExplorerApi);
  protected readonly settings = inject(K8S_EXPLORER_SETTINGS);
  protected readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.k8sExplorer.logs;

  protected readonly container = linkedSignal(() => this.containers()[0]?.name ?? '');
  protected readonly tail = signal(this.settings.logs.tailLines);
  protected readonly follow = signal(true);
  protected readonly previous = signal(false);
  protected readonly stick = signal(true);

  protected readonly entries = signal<LogViewerEntry[]>([]);
  protected readonly state = signal<LogState>('idle');
  protected readonly error = signal<ExplorerErrorView | undefined>(undefined);
  protected readonly truncated = signal(false);

  private controller: AbortController | undefined;

  constructor() {
    inject(DestroyRef).onDestroy(() => this.controller?.abort());
  }

  /** Starts (or restarts) the stream with the current options. */
  async start(event?: Event): Promise<void> {
    event?.preventDefault();
    this.controller?.abort();
    const controller = new AbortController();
    this.controller = controller;
    const container = this.container();
    this.entries.set([]);
    this.error.set(undefined);
    this.truncated.set(false);
    this.stick.set(true);
    this.state.set('streaming');
    let rest = '';
    let id = 0;
    try {
      const stream = this.api.logs(
        this.clusterId(),
        {
          namespace: this.namespace(),
          pod: this.pod(),
          container,
          follow: this.follow() && !this.previous(),
          tailLines: this.tail(),
          timestamps: true,
          previous: this.previous(),
        },
        controller.signal,
      );
      for await (const chunk of stream) {
        if (chunk.data) {
          const split = splitLog(rest, chunk.data, container, id);
          rest = split.rest;
          id += split.entries.length;
          if (split.entries.length > 0) {
            this.entries.update((list) =>
              capEntries(list, split.entries, this.settings.logs.maxLines),
            );
          }
        }
        if (chunk.truncated) {
          this.truncated.set(true);
        }
      }
      if (rest) {
        this.entries.update((list) =>
          capEntries(list, [logEntry(rest, container, id)], this.settings.logs.maxLines),
        );
      }
      if (this.controller === controller) {
        this.state.set('ended');
      }
    } catch (err) {
      if (controller.signal.aborted) {
        return;
      }
      this.error.set(explorerError(err));
      this.state.set('failed');
    }
  }

  /** Stops a followed stream; the lines stay. */
  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.state.set('ended');
  }
}
