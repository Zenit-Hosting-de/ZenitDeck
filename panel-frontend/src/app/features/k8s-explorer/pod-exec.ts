import {
  ChangeDetectionStrategy,
  Component,
  DOCUMENT,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  linkedSignal,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZCombobox,
  ZField,
  ZIcon,
  ZSelect,
  type ZBadgeStatus,
  type ZComboOption,
} from 'zenit-ui';
import { PhTerminal } from '../../placeholders/terminal/terminal';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { TERMINAL_SOCKET_FACTORY } from '../terminal/terminal-client';
import { TerminalConnection, terminalSocketUrl } from '../terminal/terminal-connection';
import { endMessage } from '../terminal/terminal-panel';
import { TERMINAL_SETTINGS } from '../terminal/terminal-settings';
import { explorerError, type ExplorerErrorView } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { parseCommand, type PodContainer } from './object-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Terminal in a container of a pod (CreateExecTicket, then the WebSocket of
 * the web terminal, same protocol as terminal.proto). Reuses the terminal
 * building blocks of `features/terminal` (`TerminalConnection`,
 * `terminalSocketUrl`, `TERMINAL_SOCKET_FACTORY`, `TERMINAL_SETTINGS`,
 * `endMessage`) and the placeholder `app-ph-terminal`; `TerminalPanel`
 * itself is bound to servers (login user) and therefore not embedded.
 *
 * The command is an argument array (no shell, every argument checked
 * against `exec.argumentPattern`); a fresh second factor is requested
 * through StepUp when the panel asks for it.
 */
@Component({
  selector: 'app-k8s-pod-exec',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhTerminal, ZAlert, ZBadge, ZButton, ZCombobox, ZField, ZIcon, ZSelect],
  template: `
    <div class="z-stack">
      @if (error(); as e) {
        <z-alert status="danger" icon="error" [title]="T.fehler" data-testid="k8s-exec-error">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
        </z-alert>
      } @else if (canceled()) {
        <z-alert status="info" icon="info">{{ T.abgebrochen }}</z-alert>
      } @else if (endText()) {
        <z-alert status="info" icon="info">{{ endText() }}</z-alert>
      }
      @if (status() !== 'open' && status() !== 'connecting') {
        <form class="k8s-exec__form" novalidate (submit)="connect($event)">
          <z-field [label]="T.container" for="k8s-exec-container">
            <z-select size="sm">
              <select
                id="k8s-exec-container"
                [value]="container()"
                (change)="container.set($any($event.target).value)"
              >
                @for (c of runnable(); track c.name) {
                  <option [value]="c.name">{{ c.name }}</option>
                }
              </select>
            </z-select>
          </z-field>
          <z-field
            [label]="T.befehl"
            for="k8s-exec-command"
            [hint]="T.befehlHinweis"
            [error]="commandInvalid() ? T.befehlUngueltig : ''"
          >
            <z-combobox
              inputId="k8s-exec-command"
              allowCustom
              [options]="commandOptions"
              [emptyText]="T.befehlKeinTreffer"
              [(value)]="command"
            />
          </z-field>
          <button
            zBtn="primary"
            type="submit"
            [loading]="requesting()"
            [disabled]="commandInvalid()"
          >
            <z-icon name="terminal" />{{ connection() ? T.erneut : T.verbinden }}
          </button>
        </form>
      }
      <div class="z-cluster caption" role="group" [attr.aria-label]="T.titel">
        <span role="status">
          <z-badge [status]="statusView().badge" dot data-testid="k8s-exec-status">{{
            statusView().text
          }}</z-badge>
        </span>
        @if (status() === 'open' || status() === 'connecting') {
          <span><z-icon name="videocam" size="sm" /> {{ T.aufzeichnung }}</span>
          <button zBtn="secondary" size="sm" type="button" (click)="disconnect()">
            <z-icon name="link_off" />{{ status() === 'connecting' ? TX.abbrechen : T.trennen }}
          </button>
        }
      </div>
      <app-ph-terminal
        [label]="T.label(pod(), container())"
        [inputLabel]="T.eingabe"
        [sendLabel]="T.senden"
        [keyboardHint]="T.tastaturHinweis"
        [disabled]="status() !== 'open'"
        [scrollback]="terminalSettings.scrollbackLines"
        [resizeDebounceMs]="terminalSettings.resizeDebounceMs"
        [maxSize]="terminalSettings.maxSize"
        (typed)="connection()?.sendInput($event)"
        (resized)="connection()?.resize($event.cols, $event.rows)"
      />
    </div>
  `,
  styles: `
    .k8s-exec__form {
      display: flex;
      flex-wrap: wrap;
      align-items: end;
      gap: var(--space-3) var(--space-4);
    }
  `,
})
export class PodExec {
  readonly clusterId = input.required<string>();
  readonly namespace = input.required<string>();
  readonly pod = input.required<string>();
  readonly containers = input.required<readonly PodContainer[]>();

  private readonly api = inject(K8sExplorerApi);
  private readonly stepUp = inject(StepUp);
  private readonly socketFactory = inject(TERMINAL_SOCKET_FACTORY);
  private readonly location = inject(DOCUMENT).location;
  private readonly settings = inject(K8S_EXPLORER_SETTINGS).exec;
  protected readonly terminalSettings = inject(TERMINAL_SETTINGS);
  private readonly argPattern = new RegExp(this.settings.argumentPattern);
  private readonly terminal = viewChild.required(PhTerminal);

  protected readonly T = TEXTE.k8sExplorer.terminal;
  protected readonly TX = TEXTE.k8sExplorer;
  protected readonly commandOptions: readonly ZComboOption[] = this.settings.commandOptions.map(
    (c) => ({ value: c, label: c }),
  );

  /** Init containers have ended; only main and ephemeral containers can run a command. */
  protected readonly runnable = computed(() => this.containers().filter((c) => c.kind !== 'init'));
  protected readonly container = linkedSignal(() => this.runnable()[0]?.name ?? '');
  protected readonly command = signal(this.settings.defaultCommand);
  protected readonly connection = signal<TerminalConnection | undefined>(undefined);
  protected readonly requesting = signal(false);
  protected readonly error = signal<ExplorerErrorView | undefined>(undefined);
  protected readonly canceled = signal(false);

  protected readonly args = computed(() =>
    parseCommand(this.command(), this.argPattern, this.settings.maxArguments),
  );
  protected readonly commandInvalid = computed(() => this.args() === undefined);

  protected readonly status = computed(() => {
    if (this.requesting()) {
      return 'connecting';
    }
    const state = this.connection()?.state();
    if (state === 'connecting' || state === 'open') {
      return state;
    }
    return state === 'ended' ? 'ended' : this.error() ? 'error' : 'idle';
  });
  protected readonly statusView = computed<{ text: string; badge: ZBadgeStatus }>(() => {
    const S = this.T.status;
    switch (this.status()) {
      case 'connecting':
        return { text: S.verbindet, badge: 'info' };
      case 'open':
        return { text: S.verbunden, badge: 'success' };
      case 'ended':
        return { text: S.beendet, badge: 'neutral' };
      case 'error':
        return { text: S.fehler, badge: 'danger' };
      default:
        return { text: S.bereit, badge: 'neutral' };
    }
  });
  protected readonly endText = computed(() => {
    const end = this.connection()?.end();
    return end ? endMessage(end) : '';
  });

  private destroyed = false;
  private connectSeq = 0;
  private connectAbort: AbortController | undefined;

  constructor() {
    effect(() => {
      const conn = this.connection();
      if (conn?.state() === 'open') {
        untracked(() => {
          const size = this.terminal().measure();
          if (size) {
            conn.resize(size.cols, size.rows);
          }
          this.terminal().focus();
        });
      }
    });
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.connectSeq++;
      this.connectAbort?.abort();
      this.connectAbort = undefined;
      this.connection()?.close();
    });
  }

  /** Requests a ticket and opens the WebSocket. */
  async connect(event?: Event): Promise<void> {
    event?.preventDefault();
    const args = this.args();
    if (!args || this.requesting()) {
      return;
    }
    const seq = ++this.connectSeq;
    this.connectAbort?.abort();
    const abort = new AbortController();
    this.connectAbort = abort;
    this.connection()?.close();
    this.connection.set(undefined);
    this.error.set(undefined);
    this.canceled.set(false);
    this.requesting.set(true);
    const term = this.terminal();
    term.clear();
    const size = term.measure() ?? {
      cols: this.terminalSettings.defaultCols,
      rows: this.terminalSettings.defaultRows,
    };
    try {
      const ticket = await this.stepUp.run(() =>
        this.api.execTicket(
          this.clusterId(),
          {
            namespace: this.namespace(),
            pod: this.pod(),
            container: this.container(),
            command: args,
          },
          size.cols,
          size.rows,
          abort.signal,
        ),
      );
      if (this.destroyed || seq !== this.connectSeq || abort.signal.aborted) {
        return;
      }
      const url = terminalSocketUrl(
        this.location,
        ticket.websocketPath || this.terminalSettings.websocketPath,
        ticket.ticket,
      );
      const conn = new TerminalConnection(this.socketFactory, url, {
        output: (data) => {
          if (!this.destroyed && seq === this.connectSeq) {
            term.write(data);
          }
        },
        pingIntervalMs: this.terminalSettings.pingIntervalMs,
        maxSize: this.terminalSettings.maxSize,
      });
      conn.setInitialSize(size.cols, size.rows);
      if (this.destroyed || seq !== this.connectSeq || abort.signal.aborted) {
        conn.close();
        return;
      }
      this.connection.set(conn);
    } catch (err) {
      if (this.destroyed || seq !== this.connectSeq || abort.signal.aborted) {
        return;
      }
      if (err instanceof StepUpCanceledError) {
        this.canceled.set(true);
      } else if (err instanceof Error && err.message.startsWith('invalid WebSocket path')) {
        this.error.set({ message: this.T.fehler, detail: err.message });
      } else {
        this.error.set(explorerError(err));
      }
    } finally {
      if (seq === this.connectSeq) {
        this.connectAbort = undefined;
        if (!this.destroyed) {
          this.requesting.set(false);
        }
      }
    }
  }

  protected disconnect(): void {
    this.connectSeq++;
    this.connectAbort?.abort();
    this.connectAbort = undefined;
    if (this.requesting()) {
      this.requesting.set(false);
    }
    this.connection()?.close();
  }
}
