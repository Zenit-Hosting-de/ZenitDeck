import {
  ChangeDetectionStrategy,
  Component,
  DOCUMENT,
  DestroyRef,
  InjectionToken,
  computed,
  effect,
  inject,
  input,
  signal,
  untracked,
} from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZConsole,
  ZIcon,
  ZPanel,
  ZPanelActions,
  type ZConsoleLine,
} from 'zenit-ui';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { terminalSocketUrl, type SocketFactory } from '../terminal/terminal-connection';
import { ConsoleSocket } from './console-socket';
import { GameserversApi } from './gameservers-api';
import { gameserversErrorText } from './gameservers-errors';
import { GAMESERVERS_SETTINGS } from './gameservers-settings';
import { TEXTE } from '../../i18n/texte';

/** Creates the console WebSocket; tests replace it with a fake. */
export const GAMESERVER_SOCKET_FACTORY = new InjectionToken<SocketFactory>(
  'GAMESERVER_SOCKET_FACTORY',
  { providedIn: 'root', factory: () => (url: string) => new WebSocket(url) },
);

/** Level of a console line: echoed commands, notes of the panel/agent, output. */
export function lineLevel(text: string): ZConsoleLine['level'] {
  if (text.startsWith('> ')) {
    return 'cmd';
  }
  if (text.startsWith('[zenitdeck]')) {
    return 'warn';
  }
  return /\b(ERROR|SEVERE|FATAL|\w*Exception)\b/.test(text) ? 'error' : 'info';
}

/**
 * Live console of an instance: "Konsole öffnen" asks for a one-time ticket
 * (CreateConsoleTicket) and connects `/ws/gameservers/console`; the journal
 * of the service streams in, every command is sent as one input message
 * (the panel validates and audits it, the agent runs it over RCON and
 * echoes the answer). Without an open console a command goes through
 * SendConsoleCommand. Games without a remote console show the log only.
 */
@Component({
  selector: 'app-gameserver-console',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZBadge, ZButton, ZConsole, ZIcon, ZPanel, ZPanelActions],
  template: `
    <z-panel [title]="K.titel" headingLevel="3" flush data-testid="gameserver-console">
      <span zPanelActions class="z-cluster">
        <z-badge [status]="stateBadge().status" dot data-testid="console-state">{{
          stateBadge().text
        }}</z-badge>
        @if (connection()?.state() === 'open' || connection()?.state() === 'connecting') {
          <button zBtn="ghost" size="sm" type="button" (click)="disconnect()">
            <z-icon name="link_off" />{{ K.trennen }}
          </button>
        } @else {
          <button
            zBtn="secondary"
            size="sm"
            type="button"
            [disabled]="!enabled() || opening()"
            [loading]="opening()"
            (click)="connect()"
          >
            <z-icon name="terminal" />{{ K.verbinden }}
          </button>
        }
      </span>
      <div class="z-stack">
        @if (!interactive()) {
          <z-alert status="info" icon="info">{{ K.ohneKonsole }}</z-alert>
        }
        @if (problem(); as p) {
          <z-alert status="warning" icon="warning" [title]="p.title">{{ p.detail }}</z-alert>
        }
        <z-console
          [lines]="lines()"
          [disabled]="!enabled() || !interactive()"
          [placeholder]="interactive() ? K.platzhalter : K.platzhalterOhne"
          [logLabel]="K.logLabel"
          [inputLabel]="K.befehlLabel"
          [endLabel]="K.zumEnde"
          (command)="send($event)"
        >
          {{ K.leer }}
        </z-console>
      </div>
    </z-panel>
  `,
})
export class GameserverConsole {
  /** Instance id. */
  readonly instanceId = input.required<string>();
  /** False while the instance is not operable or the agent is offline. */
  readonly enabled = input(true);
  /** False for games without a remote console (template console "none"). */
  readonly interactive = input(true);

  private readonly api = inject(GameserversApi);
  private readonly settings = inject(GAMESERVERS_SETTINGS);
  private readonly socketFactory = inject(GAMESERVER_SOCKET_FACTORY);
  private readonly location = inject(DOCUMENT).location;
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly K = TEXTE.gameserver.konsole;
  protected readonly lines = signal<ZConsoleLine[]>([]);
  protected readonly opening = signal(false);
  protected readonly connection = signal<ConsoleSocket | undefined>(undefined);
  private readonly error = signal<{ title: string; detail: string } | undefined>(undefined);

  protected readonly stateBadge = computed(() => {
    switch (this.connection()?.state()) {
      case 'open':
        return { status: 'success' as const, text: this.K.verbunden };
      case 'connecting':
        return { status: 'warning' as const, text: this.K.verbindet };
      default:
        return { status: 'neutral' as const, text: this.K.getrennt };
    }
  });

  protected readonly problem = computed(() => {
    const err = this.error();
    if (err) {
      return err;
    }
    const end = this.connection()?.end();
    return end && !end.byClient ? { title: end.message, detail: end.detail } : undefined;
  });

  /** Set on destroy: a ticket that arrives later must not open a socket. */
  private destroyed = false;
  private connectAttempt = 0;
  private connectAbort: AbortController | undefined;
  private lastInstanceId: string | undefined;

  constructor() {
    effect(() => {
      const id = this.instanceId();
      untracked(() => {
        if (this.lastInstanceId !== undefined && this.lastInstanceId !== id) {
          this.disconnect();
          this.connection.set(undefined);
          this.lines.set([]);
          this.error.set(undefined);
        }
        this.lastInstanceId = id;
      });
    });
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.disconnect();
    });
  }

  private append(texts: readonly string[]): void {
    const time = new Date().toLocaleTimeString(this.locale);
    const max = this.settings.consoleMaxLines;
    this.lines.update((old) =>
      [...old, ...texts.map((text) => ({ time, text, level: lineLevel(text) }))].slice(-max),
    );
  }

  async connect(): Promise<void> {
    if (this.opening() || this.destroyed) {
      return;
    }
    this.connection()?.close();
    this.error.set(undefined);
    this.opening.set(true);
    const attempt = ++this.connectAttempt;
    const abort = new AbortController();
    this.connectAbort = abort;
    const instanceId = this.instanceId();
    try {
      const ticket = await this.api.consoleTicket(
        instanceId,
        this.settings.consoleTailLines,
        abort.signal,
      );
      if (this.destroyed || attempt !== this.connectAttempt || abort.signal.aborted) {
        return; // disconnected, switched instance, or left the page while the ticket was requested
      }
      this.connection()?.close();
      this.lines.set([]);
      const url = terminalSocketUrl(
        this.location,
        ticket.path || this.settings.consolePath,
        ticket.ticket,
      );
      this.connection.set(new ConsoleSocket(this.socketFactory, url, (l) => this.append(l)));
    } catch (err) {
      if (this.destroyed || attempt !== this.connectAttempt || abort.signal.aborted) {
        return;
      }
      this.error.set({ title: this.K.fehler, detail: gameserversErrorText(err) });
    } finally {
      if (attempt === this.connectAttempt) {
        this.connectAbort = undefined;
        this.opening.set(false);
      }
    }
  }

  disconnect(): void {
    this.connectAttempt++;
    this.connectAbort?.abort();
    this.connectAbort = undefined;
    this.opening.set(false);
    this.connection()?.close();
  }

  async send(command: string): Promise<void> {
    if (new TextEncoder().encode(command).length > this.settings.maxCommandBytes) {
      this.error.set({ title: this.K.befehlZuLang(this.settings.maxCommandBytes), detail: '' });
      return;
    }
    this.error.set(undefined);
    if (this.connection()?.send(command)) {
      return; // the agent echoes command and answer into the stream
    }
    const instanceId = this.instanceId();
    this.append([`> ${command}`]);
    try {
      const out = await this.api.sendCommand(instanceId, command);
      if (this.destroyed || this.instanceId() !== instanceId) {
        return;
      }
      if (out) {
        this.append(out.split(/\r?\n/).filter((l) => l !== ''));
      }
    } catch (err) {
      if (this.destroyed || this.instanceId() !== instanceId) {
        return;
      }
      this.append([`[zenitdeck] ${gameserversErrorText(err)}`]);
    }
  }
}
