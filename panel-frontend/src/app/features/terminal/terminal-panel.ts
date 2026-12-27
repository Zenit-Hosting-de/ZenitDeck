import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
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
  ZPanel,
  ZPanelActions,
  type ZBadgeStatus,
  type ZComboOption,
} from 'zenit-ui';
import { onVisibleInterval } from '../../core/visibility';
import { PhTerminal, type TerminalSize } from '../../placeholders/terminal/terminal';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { formatClock } from './asciicast';
import { TerminalClient } from './terminal-client';
import type { TerminalConnection, TerminalEnd } from './terminal-connection';
import { terminalError, type TerminalErrorView } from './terminal-errors';
import { TERMINAL_SETTINGS } from './terminal-settings';
import { TEXTE } from '../../i18n/texte';

/** What the status bar shows. */
export type PanelStatus = 'idle' | 'connecting' | 'open' | 'ended' | 'error';

/** German sentence for the end of a session. */
export function endMessage(end: TerminalEnd): string {
  const E = TEXTE.terminal.ende;
  switch (end.reason) {
    case 'exit':
      return end.exitCode === undefined ? E.normal : E.exit(end.exitCode);
    case 'client':
      return E.getrennt;
    case 'normal':
      return end.exitCode === undefined ? E.normal : E.exit(end.exitCode);
    case 'idle':
      return E.leerlauf;
    case 'maxDuration':
      return E.maxDauer;
    case 'recordingFailed':
      return E.aufzeichnungFehler;
    case 'shutdown':
      return E.panelStopp;
    case 'agentError':
      return E.agentFehler;
    case 'protocolError':
      return E.protokoll;
    case 'sessionEnded':
      return E.sitzungBeendet;
    case 'openFailed':
      return E.oeffnenFehler;
    case 'rejected':
      return E.abgelehnt;
    case 'lost':
      return E.verloren;
  }
}

/** True if the end is a normal one (alert in `info` instead of `warning`). */
function regularEnd(end: TerminalEnd): boolean {
  return end.reason === 'exit' || end.reason === 'client' || end.reason === 'normal';
}

/**
 * Interactive web terminal of one server (docs/ARCHITECTURE.md 3.5):
 * login account, "Verbinden", the terminal (placeholder `app-ph-terminal`)
 * and a status bar with state, duration, size and the recording notice.
 *
 * Connecting asks for a one-time ticket (fresh second factor prompt when the
 * panel answers "fresh second factor required"), then opens the WebSocket.
 * Size changes of the terminal area are sent as resize (debounced in the
 * placeholder). Leaving the page closes the session cleanly.
 *
 * Inputs: `serverId` (required), `serverName` (for labels).
 */
@Component({
  selector: 'app-terminal-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhTerminal, ZAlert, ZBadge, ZButton, ZCombobox, ZField, ZIcon, ZPanel, ZPanelActions],
  templateUrl: './terminal-panel.html',
  styles: `
    .terminal-statusbar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--space-2) var(--space-4);
    }
    .terminal-connect {
      display: flex;
      flex-wrap: wrap;
      align-items: end;
      gap: var(--space-3);
    }
    .terminal-connect z-field {
      min-inline-size: calc(var(--space-9) * 4);
    }
  `,
})
export class TerminalPanel {
  /** Server the shell runs on. */
  readonly serverId = input.required<string>();
  /** Name of the server, for labels; the id is used while it is empty. */
  readonly serverName = input('');

  private readonly client = inject(TerminalClient);
  private readonly settings = inject(TERMINAL_SETTINGS);
  private readonly loginPattern = new RegExp(this.settings.loginUserPattern);

  protected readonly T = TEXTE.terminal;
  protected readonly cancelLabel = 'Abbrechen';
  protected readonly scrollback = this.settings.scrollbackLines;
  protected readonly resizeDebounceMs = this.settings.resizeDebounceMs;
  protected readonly maxSize = this.settings.maxSize;
  protected readonly loginOptions: readonly ZComboOption[] = this.settings.loginUsers.map((u) => ({
    value: u,
    label: u,
  }));

  private readonly terminal = viewChild.required(PhTerminal);

  protected readonly loginUser = signal('');
  protected readonly connection = signal<TerminalConnection | undefined>(undefined);
  protected readonly requesting = signal(false);
  protected readonly error = signal<TerminalErrorView | undefined>(undefined);
  protected readonly canceled = signal(false);
  protected readonly size = signal<TerminalSize | undefined>(undefined);
  private readonly now = signal(Date.now());

  protected readonly serverLabel = computed(() => this.serverName() || this.serverId());
  protected readonly loginInvalid = computed(() => {
    const user = this.loginUser().trim();
    return user !== '' && !this.loginPattern.test(user);
  });

  protected readonly status = computed<PanelStatus>(() => {
    if (this.requesting()) {
      return 'connecting';
    }
    const conn = this.connection();
    if (!conn) {
      return this.error() ? 'error' : 'idle';
    }
    const state = conn.state();
    if (state === 'connecting') {
      return 'connecting';
    }
    if (state === 'open') {
      return 'open';
    }
    return 'ended';
  });

  protected readonly statusView = computed<{ text: string; badge: ZBadgeStatus }>(() => {
    const S = TEXTE.terminal.status;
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

  protected readonly duration = computed(() => {
    const conn = this.connection();
    const opened = conn?.openedAt();
    if (!conn || opened === undefined) {
      return '';
    }
    const end = conn.state() === 'ended' ? this.endedAt() : this.now();
    return formatClock((end - opened) / 1000);
  });

  protected readonly end = computed(() => this.connection()?.end());
  protected readonly endView = computed(() => {
    const end = this.end();
    return end
      ? { message: endMessage(end), regular: regularEnd(end), detail: end.detail }
      : undefined;
  });
  protected readonly notices = computed(() => this.connection()?.notices() ?? []);
  protected readonly sessionId = computed(() => this.connection()?.sessionId() ?? '');

  private readonly endedAt = signal(0);
  private ticker: (() => void) | undefined;
  private connectAbort: AbortController | undefined;
  private attempt = 0;
  private destroyed = false;

  constructor() {
    // When the PTY is ready: focus the terminal and send the real size.
    effect(() => {
      const conn = this.connection();
      const state = conn?.state();
      untracked(() => {
        if (state === 'open') {
          this.startTicker();
          const size = this.terminal().measure();
          if (size && conn) {
            this.size.set(size);
            conn.resize(size.cols, size.rows);
          }
          this.terminal().focus();
        } else if (state === 'ended') {
          this.endedAt.set(Date.now());
          this.stopTicker();
        }
      });
    });
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.attempt++;
      this.connectAbort?.abort();
      this.connectAbort = undefined;
      this.stopTicker();
      this.connection()?.close();
    });
  }

  /** Requests a ticket and opens the WebSocket. Closes an open session first. */
  async connect(): Promise<void> {
    if (this.requesting() || this.loginInvalid()) {
      return;
    }
    this.connectAbort?.abort();
    const abort = new AbortController();
    this.connectAbort = abort;
    const attempt = ++this.attempt;
    this.connection()?.close();
    this.connection.set(undefined);
    this.error.set(undefined);
    this.canceled.set(false);
    this.requesting.set(true);
    const term = this.terminal();
    term.clear();
    const size = term.measure() ?? {
      cols: this.settings.defaultCols,
      rows: this.settings.defaultRows,
    };
    this.size.set(size);
    try {
      const conn = await this.client.open({
        serverId: this.serverId(),
        loginUser: this.loginUser().trim(),
        cols: size.cols,
        rows: size.rows,
        output: (data) => term.write(data),
        signal: abort.signal,
      });
      if (this.destroyed || this.attempt !== attempt || abort.signal.aborted) {
        conn.close();
        return;
      }
      this.connection.set(conn);
    } catch (err) {
      if (this.destroyed || this.attempt !== attempt || abort.signal.aborted) {
        return;
      }
      if (err instanceof StepUpCanceledError) {
        this.canceled.set(true);
        return;
      }
      const view =
        err instanceof Error && err.message.startsWith('invalid WebSocket path')
          ? { kind: 'other' as const, message: TEXTE.terminal.fehler.pfad, detail: err.message }
          : terminalError(err);
      this.error.set(view);
    } finally {
      if (this.attempt === attempt) {
        this.connectAbort = undefined;
        this.requesting.set(false);
      }
    }
  }

  /** Ends the session cleanly or cancels an in-flight connection or handshake. */
  protected disconnect(): void {
    this.attempt++;
    this.connectAbort?.abort();
    this.connectAbort = undefined;
    this.requesting.set(false);
    this.stopTicker();
    this.connection()?.close();
  }

  protected onTyped(data: string): void {
    this.connection()?.sendInput(data);
  }

  protected onResized(size: TerminalSize): void {
    this.size.set(size);
    this.connection()?.resize(size.cols, size.rows);
  }

  protected focusTerminal(): void {
    this.terminal().focus();
  }

  private startTicker(): void {
    this.stopTicker();
    this.now.set(Date.now());
    this.ticker = onVisibleInterval(this.settings.durationTickMs, () => this.now.set(Date.now()));
  }

  private stopTicker(): void {
    this.ticker?.();
    this.ticker = undefined;
  }
}
