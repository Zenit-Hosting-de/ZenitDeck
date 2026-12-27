import {
  ChangeDetectionStrategy,
  Component,
  DOCUMENT,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSegment,
  ZSkeleton,
  type ZSegmentOption,
} from 'zenit-ui';
import { formatBytes, formatDateTime } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhTerminal } from '../../placeholders/terminal/terminal';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import {
  AsciicastFormatError,
  AsciicastPlayer,
  formatClock,
  parseAsciicast,
  type Asciicast,
} from './asciicast';
import { RecordingTooLargeError, TerminalApi } from './terminal-api';
import { terminalError } from './terminal-errors';
import { TERMINAL_SETTINGS } from './terminal-settings';
import { TEXTE } from '../../i18n/texte';

const DOWNLOAD_REVOKE_DELAY_MS = 60_000;

/**
 * Replay of a recorded terminal session (`audit/terminal-sessions/:sessionId`,
 * admin): loads the asciicast v2 recording (GetRecording, audited, fresh
 * second factor when the panel asks for it) and plays it into a read-only
 * placeholder terminal with play/pause, "from the start" and speed.
 * The recording can also be downloaded as `.cast` file.
 */
@Component({
  selector: 'app-terminal-replay-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    PhTerminal,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZButton,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSegment,
    ZSkeleton,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="W.titel" [sub]="W.untertitel(sessionId())">
        <a zBtn="secondary" routerLink="/audit/terminal-sessions"
          ><z-icon name="arrow_back" />{{ W.zurueck }}</a
        >
      </z-page-header>
      @if (error(); as e) {
        <z-alert
          status="danger"
          icon="error"
          [title]="W.ladeFehlerTitel"
          data-testid="replay-error"
        >
          {{ e }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="load()">
            {{ W.erneutLaden }}
          </button>
        </z-alert>
      }
      @if (cast(); as c) {
        @if (c.skipped > 0) {
          <z-alert status="warning" icon="warning">{{ W.uebersprungen(c.skipped) }}</z-alert>
        }
      }
      @if (marker(); as m) {
        <p class="caption z-subtle" data-testid="replay-marker">{{ W.markierung(m) }}</p>
      }
      <z-panel
        [title]="W.terminal"
        headingLevel="2"
        [busy]="loading()"
        [attr.aria-label]="loading() ? W.laedt : null"
      >
        <ng-container zPanelActions>
          @if (recordingBlob()) {
            <button
              zBtn="ghost"
              size="sm"
              type="button"
              data-testid="replay-download"
              (click)="download()"
            >
              <z-icon name="download" />{{ W.herunterladen }}
            </button>
          }
        </ng-container>
        <div class="z-stack">
          @if (loading()) {
            <z-skeleton width="320px" />
          }
          @if (headerText()) {
            <p class="caption z-mono z-subtle" data-testid="replay-header">{{ headerText() }}</p>
          }
          <div class="z-cluster">
            <button
              zBtn="primary"
              size="sm"
              type="button"
              data-testid="replay-toggle"
              [disabled]="!player()"
              (click)="toggle()"
            >
              <z-icon [name]="playing() ? 'pause' : 'play_arrow'" />{{
                playing() ? W.pausieren : W.abspielen
              }}
            </button>
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              [disabled]="!player()"
              (click)="restart()"
            >
              <z-icon name="replay" />{{ W.vonVorn }}
            </button>
            <z-segment [options]="speedOptions" [(value)]="speed" [ariaLabel]="W.geschwindigkeit" />
            <span class="caption z-mono" role="status" data-testid="replay-position">{{
              positionText()
            }}</span>
          </div>
          <app-ph-terminal readonly [label]="W.terminal" [scrollback]="scrollback" />
        </div>
      </z-panel>
    </div>
  `,
})
export class TerminalReplayPage {
  /** Session id from the route. */
  readonly sessionId = input.required<string>();

  private readonly doc = inject(DOCUMENT);
  private readonly api = inject(TerminalApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(TERMINAL_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly terminal = viewChild.required(PhTerminal);

  protected readonly W = TEXTE.terminal.wiedergabe;
  protected readonly scrollback = this.settings.scrollbackLines;
  protected readonly speedOptions: readonly ZSegmentOption[] = this.settings.replaySpeeds
    .slice(0, 4)
    .map((f) => ({
      value: String(f),
      label: TEXTE.terminal.wiedergabe.tempo(new Intl.NumberFormat(this.locale).format(f)),
    }));

  protected readonly loading = signal(false);
  protected readonly error = signal('');
  protected readonly cast = signal<Asciicast | undefined>(undefined);
  protected readonly player = signal<AsciicastPlayer | undefined>(undefined);
  protected readonly recordingBlob = signal<Blob | undefined>(undefined);
  protected readonly marker = signal('');
  protected readonly speed = signal(String(this.settings.replaySpeeds[0] ?? 1));

  protected readonly playing = computed(() => this.player()?.playing() ?? false);
  protected readonly positionText = computed(() => {
    const c = this.cast();
    const p = this.player();
    if (!c || !p) {
      return '';
    }
    const text = this.W.position(formatClock(p.position()), formatClock(c.duration));
    return p.finished() ? `${text} · ${this.W.fertig}` : text;
  });
  protected readonly headerText = computed(() => {
    const h = this.cast()?.header;
    if (!h) {
      return '';
    }
    const K = this.W.kopf;
    const parts = [`${K.groesse} ${h.width} × ${h.height}`];
    if (h.timestamp) {
      parts.push(`${K.beginn} ${formatDateTime(new Date(h.timestamp * 1000), this.locale)}`);
    }
    if (h.env?.['TERM']) {
      parts.push(`${K.term} ${h.env['TERM']}`);
    }
    if (h.title) {
      parts.push(`${K.titel} ${h.title}`);
    }
    return parts.join(' · ');
  });
  protected readonly fileName = computed(() => `terminal-${this.sessionId()}.cast`);

  private controller: AbortController | undefined;

  constructor() {
    effect(() => {
      this.sessionId();
      untracked(() => void this.load());
    });
    effect(() => {
      const factor = Number(this.speed());
      untracked(() => this.player()?.setSpeed(factor));
    });
    inject(DestroyRef).onDestroy(() => this.cleanup());
  }

  /** Loads and parses the recording; does not start playback. */
  async load(): Promise<void> {
    this.cleanup();
    const controller = new AbortController();
    this.controller = controller;
    this.loading.set(true);
    this.error.set('');
    this.marker.set('');
    try {
      const data = await this.stepUp.run(() =>
        this.api.getRecording(this.sessionId(), this.settings.replayMaxBytes, controller.signal),
      );
      if (controller.signal.aborted) {
        return;
      }
      const cast = parseAsciicast(new TextDecoder().decode(data));
      this.cast.set(cast);
      this.recordingBlob.set(new Blob([data], { type: 'application/x-asciicast' }));
      const term = this.terminal();
      const player = new AsciicastPlayer(
        cast,
        {
          output: (d) => term.write(d),
          reset: () => term.clear(),
          marker: (m) => this.marker.set(m),
        },
        { maxIdleSeconds: this.settings.replayMaxIdleSeconds },
      );
      player.setSpeed(Number(this.speed()));
      this.player.set(player);
    } catch (err) {
      if (controller.signal.aborted) {
        return;
      }
      if (err instanceof StepUpCanceledError) {
        this.error.set(TEXTE.terminal.ende.abgebrochen);
      } else if (err instanceof RecordingTooLargeError) {
        this.error.set(this.W.zuGross(formatBytes(err.limit, this.locale)));
      } else if (err instanceof AsciicastFormatError) {
        this.error.set(this.W.formatFehler);
      } else {
        this.error.set(terminalError(err).message);
      }
    } finally {
      if (this.controller === controller) {
        this.loading.set(false);
      }
    }
  }

  protected toggle(): void {
    const p = this.player();
    if (!p) {
      return;
    }
    if (p.playing()) {
      p.pause();
    } else {
      p.play();
    }
  }

  protected restart(): void {
    this.player()?.restart();
  }

  protected download(): void {
    const blob = this.recordingBlob();
    if (!blob) {
      return;
    }
    const url = URL.createObjectURL(blob);
    let link: HTMLAnchorElement | undefined;
    try {
      link = this.doc.createElement('a');
      link.href = url;
      link.download = this.fileName();
      link.rel = 'noopener';
      link.style.display = 'none';
      this.doc.body.appendChild(link);
      link.click();
    } finally {
      link?.remove();
      setTimeout(() => URL.revokeObjectURL(url), DOWNLOAD_REVOKE_DELAY_MS);
    }
  }

  private cleanup(): void {
    this.controller?.abort();
    this.player()?.dispose();
    this.player.set(undefined);
    this.cast.set(undefined);
    this.recordingBlob.set(undefined);
  }
}
