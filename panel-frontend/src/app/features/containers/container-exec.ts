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
  ZInput,
  type ZBadgeStatus,
  type ZComboOption,
} from 'zenit-ui';
import { PhTerminal } from '../../placeholders/terminal/terminal';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { TERMINAL_SETTINGS } from '../terminal/terminal-settings';
import { parseCommand } from './container-rows';
import { ContainerStreamClient } from './container-stream-client';
import { regularEnd, streamEndMessage, type ContainerStream } from './container-stream';
import { containersError, type ContainersErrorView } from './containers-errors';
import { CONTAINERS_SETTINGS } from './containers-settings';
import { TEXTE } from '../../i18n/texte';

/** What the status bar shows. */
export type ExecStatus = 'idle' | 'connecting' | 'open' | 'ended' | 'error';

/**
 * Interactive terminal in a running container (CreateContainerStreamTicket
 * kind EXEC, then the WebSocket `/ws/containers/exec`). Uses the terminal
 * placeholder `app-ph-terminal` and the size settings of features/terminal;
 * `TerminalPanel` itself is bound to server logins and its connection speaks
 * the web-terminal protocol (`ready`, pings), so the container stream has its
 * own small connection ({@link ContainerStream}).
 *
 * The command is an argument array (no shell, each argument checked against
 * `exec.argumentPattern`); the panel may ask for a fresh second factor.
 */
@Component({
  selector: 'app-container-exec',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhTerminal, ZAlert, ZBadge, ZButton, ZCombobox, ZField, ZIcon, ZInput],
  template: `
    <div class="z-stack">
      @if (error(); as e) {
        <z-alert status="danger" icon="error" [title]="T.fehler" data-testid="ct-exec-error">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
        </z-alert>
      } @else if (canceled()) {
        <z-alert status="info" icon="info">{{ T.abgebrochen }}</z-alert>
      } @else if (stream()?.end(); as end) {
        <z-alert [status]="regular(end) ? 'info' : 'warning'" icon="info">{{
          endText(end)
        }}</z-alert>
      }
      @if (status() !== 'open' && status() !== 'connecting') {
        <form class="ct-exec__form" novalidate (submit)="connect($event)">
          <z-field
            [label]="T.befehl"
            for="ct-exec-command"
            [hint]="T.befehlHinweis"
            [error]="commandInvalid() ? T.befehlUngueltig : ''"
          >
            <z-combobox
              inputId="ct-exec-command"
              allowCustom
              [options]="commandOptions"
              [emptyText]="T.befehlKeinTreffer"
              [(value)]="command"
            />
          </z-field>
          <z-field
            [label]="T.benutzer"
            for="ct-exec-user"
            [hint]="T.benutzerHinweis"
            [error]="userInvalid() ? T.benutzerUngueltig : ''"
          >
            <input
              zInput
              mono
              id="ct-exec-user"
              autocomplete="off"
              spellcheck="false"
              [value]="user()"
              (input)="user.set($any($event.target).value)"
            />
          </z-field>
          <button
            zBtn="primary"
            type="submit"
            [loading]="requesting()"
            [disabled]="commandInvalid() || userInvalid()"
          >
            <z-icon name="terminal" />{{ stream() ? T.erneut : T.verbinden }}
          </button>
        </form>
      }
      <div class="z-cluster caption" role="group" [attr.aria-label]="T.titel">
        <span role="status">
          <z-badge [status]="statusView().badge" dot data-testid="ct-exec-status">{{
            statusView().text
          }}</z-badge>
        </span>
        @if (status() === 'open' || status() === 'connecting') {
          <span><z-icon name="videocam" size="sm" /> {{ T.aufzeichnung }}</span>
          <button
            zBtn="secondary"
            size="sm"
            type="button"
            [attr.data-testid]="status() === 'connecting' ? 'ct-exec-cancel' : 'ct-exec-disconnect'"
            (click)="disconnect()"
          >
            <z-icon [name]="status() === 'connecting' ? 'close' : 'link_off'" />{{
              status() === 'connecting' ? cancelLabel : T.trennen
            }}
          </button>
        }
      </div>
      <app-ph-terminal
        [label]="T.label(containerName())"
        [inputLabel]="T.eingabe"
        [sendLabel]="T.senden"
        [keyboardHint]="T.tastaturHinweis"
        [disabled]="status() !== 'open'"
        [scrollback]="terminalSettings.scrollbackLines"
        [resizeDebounceMs]="terminalSettings.resizeDebounceMs"
        [maxSize]="terminalSettings.maxSize"
        (typed)="stream()?.sendInput($event)"
        (resized)="stream()?.resize($event.cols, $event.rows)"
      />
    </div>
  `,
  styles: `
    .ct-exec__form {
      display: flex;
      flex-wrap: wrap;
      align-items: end;
      gap: var(--space-3) var(--space-4);
    }
  `,
})
export class ContainerExec {
  readonly serverId = input.required<string>();
  readonly containerId = input.required<string>();
  readonly containerName = input.required<string>();

  private readonly client = inject(ContainerStreamClient);
  private readonly settings = inject(CONTAINERS_SETTINGS).exec;
  protected readonly terminalSettings = inject(TERMINAL_SETTINGS);
  private readonly argPattern = new RegExp(this.settings.argumentPattern);
  private readonly userPattern = new RegExp(this.settings.userPattern);
  private readonly terminal = viewChild.required(PhTerminal);

  protected readonly T = TEXTE.container.terminal;
  protected readonly cancelLabel = 'Abbrechen';
  protected readonly endText = streamEndMessage;
  protected readonly regular = regularEnd;
  protected readonly commandOptions: readonly ZComboOption[] = this.settings.commandOptions.map(
    (c) => ({
      value: c,
      label: c,
    }),
  );

  protected readonly command = signal(this.settings.defaultCommand);
  protected readonly user = signal('');
  protected readonly stream = signal<ContainerStream | undefined>(undefined);
  protected readonly requesting = signal(false);
  protected readonly error = signal<ContainersErrorView | undefined>(undefined);
  protected readonly canceled = signal(false);

  protected readonly args = computed(() =>
    parseCommand(this.command(), this.argPattern, this.settings.maxArguments),
  );
  protected readonly commandInvalid = computed(() => this.args() === undefined);
  protected readonly userInvalid = computed(() => {
    const u = this.user().trim();
    return u !== '' && !this.userPattern.test(u);
  });

  protected readonly status = computed<ExecStatus>(() => {
    if (this.requesting()) {
      return 'connecting';
    }
    const state = this.stream()?.state();
    if (state) {
      return state;
    }
    return this.error() ? 'error' : 'idle';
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

  private destroyed = false;
  private connectAttempt = 0;
  private connectAbort: AbortController | undefined;
  private lastTarget: string | undefined;

  constructor() {
    effect(() => {
      const s = this.stream();
      if (s?.state() === 'open') {
        untracked(() => {
          const size = this.terminal().measure();
          if (size) {
            s.resize(size.cols, size.rows);
          }
          this.terminal().focus();
        });
      }
    });
    effect(() => {
      const target = `${this.serverId()}\0${this.containerId()}`;
      untracked(() => {
        if (this.lastTarget !== undefined && this.lastTarget !== target) {
          this.disconnect();
          this.stream.set(undefined);
          this.error.set(undefined);
          this.canceled.set(false);
        }
        this.lastTarget = target;
      });
    });
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.disconnect();
    });
  }

  /** Requests a ticket and opens the WebSocket. */
  async connect(event?: Event): Promise<void> {
    event?.preventDefault();
    const args = this.args();
    if (!args || this.userInvalid() || this.requesting() || this.destroyed) {
      return;
    }
    this.disconnect();
    this.stream.set(undefined);
    this.error.set(undefined);
    this.canceled.set(false);
    this.requesting.set(true);
    const attempt = ++this.connectAttempt;
    const abort = new AbortController();
    this.connectAbort = abort;
    const term = this.terminal();
    term.clear();
    const size = term.measure() ?? {
      cols: this.terminalSettings.defaultCols,
      rows: this.terminalSettings.defaultRows,
    };
    try {
      const stream = await this.client.openExec(
        this.serverId(),
        this.containerId(),
        { command: args, user: this.user().trim(), cols: size.cols, rows: size.rows },
        (data) => term.write(data),
        this.terminalSettings.maxSize,
        abort.signal,
      );
      if (this.destroyed || attempt !== this.connectAttempt || abort.signal.aborted) {
        stream.close();
        return;
      }
      this.stream.set(stream);
    } catch (err) {
      if (this.destroyed || attempt !== this.connectAttempt || abort.signal.aborted) {
        return;
      }
      if (err instanceof StepUpCanceledError) {
        this.canceled.set(true);
      } else if (err instanceof Error && err.message.startsWith('invalid WebSocket path')) {
        this.error.set({ kind: 'other', message: this.T.fehler, detail: err.message });
      } else {
        this.error.set(containersError(err));
      }
    } finally {
      if (attempt === this.connectAttempt) {
        this.connectAbort = undefined;
        this.requesting.set(false);
      }
    }
  }

  protected disconnect(): void {
    this.connectAttempt++;
    this.connectAbort?.abort();
    this.connectAbort = undefined;
    this.requesting.set(false);
    this.stream()?.close();
  }
}
