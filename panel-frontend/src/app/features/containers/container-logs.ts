import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  effect,
  inject,
  input,
  signal,
  untracked,
} from '@angular/core';
import { ZAlert, ZBadge, ZButton, ZCheckbox, ZField, ZIcon, ZSelect } from 'zenit-ui';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhLogViewer, type LogViewerEntry } from '../../placeholders/log-viewer/log-viewer';
import { ContainerStreamClient } from './container-stream-client';
import {
  capEntries,
  logEntry,
  regularEnd,
  splitLogChunk,
  streamEndMessage,
  type ContainerStream,
} from './container-stream';
import { containersError, type ContainersErrorView } from './containers-errors';
import { CONTAINERS_SETTINGS } from './containers-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Live logs of one container (CreateContainerStreamTicket kind LOGS, then
 * the WebSocket `/ws/containers/logs`): lines from the end, timestamps,
 * start/stop. Lines are shown in the placeholder `app-ph-log-viewer` (the
 * same one the journal of features/server-services uses) with the timestamp
 * split off and a level guessed from the text; the browser keeps at most
 * `streams.maxLines` lines.
 */
@Component({
  selector: 'app-container-logs',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhLogViewer, ZAlert, ZBadge, ZButton, ZCheckbox, ZField, ZIcon, ZSelect],
  template: `
    <div class="z-stack">
      <form class="ct-logs__form" novalidate (submit)="start($event)">
        <z-field [label]="T.zeilen" for="ct-logs-tail">
          <z-select size="sm">
            <select
              id="ct-logs-tail"
              [value]="tail()"
              (change)="tail.set(+$any($event.target).value)"
            >
              @for (n of settings.streams.tailOptions; track n) {
                <option [value]="n">{{ n }}</option>
              }
            </select>
          </z-select>
        </z-field>
        <z-checkbox [(checked)]="timestamps">{{ T.zeitstempel }}</z-checkbox>
        <div class="z-cluster">
          <button zBtn="primary" size="sm" type="submit" [loading]="requesting()">
            <z-icon name="article" />{{ T.starten }}
          </button>
          @if (stream()?.state() === 'open') {
            <button zBtn="secondary" size="sm" type="button" (click)="stop()">
              <z-icon name="pause" />{{ T.anhalten }}
            </button>
          }
        </div>
      </form>
      <div class="z-cluster caption">
        @if (stream()?.state() === 'open') {
          <z-badge status="success" dot data-testid="ct-logs-state">{{ T.laeuft }}</z-badge>
        } @else if (stream()?.state() === 'ended') {
          <z-badge dot data-testid="ct-logs-state">{{ T.beendet }}</z-badge>
        }
        @if (entries().length > 0) {
          <span class="z-subtle">{{ T.zeilenAnzahl(entries().length) }}</span>
        }
      </div>
      @if (error(); as e) {
        <z-alert status="danger" icon="error" [title]="T.fehler">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
        </z-alert>
      } @else if (stream()?.end(); as end) {
        @if (!end.byClient) {
          <z-alert [status]="regular(end) ? 'info' : 'warning'" icon="info">{{
            endText(end)
          }}</z-alert>
        }
      }
      <app-ph-log-viewer
        [entries]="entries()"
        [label]="T.region(containerName())"
        [endLabel]="T.zumEnde"
        [emptyText]="T.leer"
        [maxLines]="settings.streams.maxLines"
        [locale]="locale"
        [priorityNames]="T.stufen"
        [showUnit]="false"
        [(follow)]="stick"
      />
    </div>
  `,
  styles: `
    .ct-logs__form {
      display: flex;
      flex-wrap: wrap;
      align-items: end;
      gap: var(--space-3) var(--space-4);
    }
  `,
})
export class ContainerLogs {
  readonly serverId = input.required<string>();
  readonly containerId = input.required<string>();
  readonly containerName = input.required<string>();

  private readonly client = inject(ContainerStreamClient);
  protected readonly settings = inject(CONTAINERS_SETTINGS);
  protected readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.container.logs;
  protected readonly endText = streamEndMessage;
  protected readonly regular = regularEnd;

  protected readonly tail = signal(this.settings.streams.defaultTail);
  protected readonly timestamps = signal(this.settings.streams.timestamps);
  protected readonly stick = signal(true);
  protected readonly entries = signal<LogViewerEntry[]>([]);
  protected readonly stream = signal<ContainerStream | undefined>(undefined);
  protected readonly requesting = signal(false);
  protected readonly error = signal<ContainersErrorView | undefined>(undefined);

  private destroyed = false;
  /** Incomplete last line and next entry id of the running stream. */
  private rest = '';
  private nextId = 0;

  constructor() {
    effect(() => {
      if (this.stream()?.state() === 'ended') {
        untracked(() => this.flush());
      }
    });
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.stream()?.close();
    });
  }

  /** (Re)starts the log stream with the current options. */
  async start(event?: Event): Promise<void> {
    event?.preventDefault();
    if (this.requesting()) {
      return;
    }
    this.stream()?.close();
    this.stream.set(undefined);
    this.entries.set([]);
    this.error.set(undefined);
    this.stick.set(true);
    this.requesting.set(true);
    this.rest = '';
    this.nextId = 0;
    const source = this.containerName();
    const decoder = new TextDecoder();
    const max = this.settings.streams.maxLines;
    try {
      const stream = await this.client.openLogs(
        this.serverId(),
        this.containerId(),
        { tailLines: this.tail(), timestamps: this.timestamps() },
        (data) => {
          const split = splitLogChunk(
            this.rest,
            decoder.decode(data, { stream: true }),
            source,
            this.nextId,
          );
          this.rest = split.rest;
          this.nextId += split.entries.length;
          if (split.entries.length > 0) {
            this.entries.update((list) => capEntries(list, split.entries, max));
          }
        },
      );
      if (this.destroyed) {
        stream.close();
        return;
      }
      this.stream.set(stream);
    } catch (err) {
      this.error.set(containersError(err));
    } finally {
      this.requesting.set(false);
    }
  }

  /** Stops following; the lines stay. */
  stop(): void {
    this.stream()?.close();
  }

  /** Shows an incomplete last line once the stream ended. */
  private flush(): void {
    if (this.rest) {
      const entry = logEntry(this.rest, this.containerName(), this.nextId++);
      this.rest = '';
      this.entries.update((list) => capEntries(list, [entry], this.settings.streams.maxLines));
    }
  }
}
