import { ChangeDetectionStrategy, Component, computed, effect, inject, input, signal, untracked } from '@angular/core';
import { FormField, debounce, form, maxLength } from '@angular/forms/signals';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZField,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZSelect,
  ZToggle,
  type ZBadgeStatus,
} from 'zenit-ui';
import { formatNumber } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhLogViewer } from '../../placeholders/log-viewer/log-viewer';
import { fieldError } from '../../shared/forms';
import { injectJournalSession } from './inject-journal-session';
import type { FollowMode } from './journal-session';
import { SERVICES_SETTINGS } from './services-settings';
import { TEXTE } from '../../i18n/texte';

let nextId = 0;

/** Status badge of the live follow. */
export function followStatusView(
  mode: FollowMode,
  paused: boolean,
  retryInMs: number,
): { badge: ZBadgeStatus; text: string } {
  const T = TEXTE.dienste.journal.status;
  switch (mode) {
    case 'off':
      return { badge: 'neutral', text: T.aus };
    case 'connecting':
      return { badge: 'info', text: T.verbindet };
    case 'live':
      return paused ? { badge: 'warning', text: T.pausiert } : { badge: 'success', text: T.live };
    case 'reconnecting':
      return { badge: 'warning', text: T.wiederverbinden(Math.max(1, Math.ceil(retryInMs / 1000))) };
    case 'failed':
      return { badge: 'danger', text: T.fehler };
  }
}

/**
 * Journal of a server or of one unit: filter by time range, priority and
 * text, "load older" pages and an optional live follow with pause/resume
 * (see {@link JournalSession}). Renders no panel of its own, so it can sit in
 * the caller's `z-panel`.
 */
@Component({
  selector: 'app-journal-view',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    PhLogViewer,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZField,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZSelect,
    ZToggle,
  ],
  templateUrl: './journal-view.html',
  styles: `
    .journal-filters {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(calc(var(--space-9) * 2), 1fr));
      gap: var(--space-3);
      align-items: end;
    }
  `,
})
export class JournalView {
  /** Server whose journal is shown. */
  readonly serverId = input.required<string>();
  /** Unit to filter on; empty shows the whole journal. */
  readonly unit = input('');
  /** Accessible name of the log region, e.g. "Protokoll von nginx.service". */
  readonly title = input.required<string>();
  /** Starts with the live follow switched on. */
  readonly startLive = input(false);

  private readonly settings = inject(SERVICES_SETTINGS).journal;
  protected readonly locale = inject(APP_SETTINGS).locale;
  protected readonly session = injectJournalSession();
  protected readonly T = TEXTE.dienste.journal;
  protected readonly fieldError = fieldError;
  protected readonly maxLines = this.settings.maxLines;
  protected readonly ids = (() => {
    const n = ++nextId;
    return {
      range: `journal-range-${n}`,
      priority: `journal-priority-${n}`,
      grep: `journal-grep-${n}`,
      live: `journal-live-${n}`,
    };
  })();

  protected readonly rangeOptions = this.settings.rangesSeconds.map((seconds) => ({
    value: String(seconds),
    label: this.T.zeitraeume[seconds] ?? this.T.zeitraumSekunden(seconds),
  }));
  protected readonly priorityOptions = [
    { value: '', label: this.T.prioritaetAlle },
    ...this.T.prioritaeten.map((name, i) => ({ value: String(i), label: this.T.prioritaetBis(name) })),
  ];

  protected readonly filterModel = signal({
    range: String(this.settings.defaultRangeSeconds),
    priority: '',
    grep: '',
    bootCurrent: false,
  });
  protected readonly filterForm = form(this.filterModel, (p) => {
    debounce(p.grep, 400);
    maxLength(p.grep, this.settings.grepMaxLength, {
      message: this.T.sucheZuLang(this.settings.grepMaxLength),
    });
  });

  /** Live follow requested by the user. */
  protected readonly live = signal(false);

  /** The request sent to the panel; an over-long text filter keeps the previous request. */
  private readonly request = computed(
    () => {
      const f = this.filterModel();
      const grep = f.grep.length <= this.settings.grepMaxLength ? f.grep.trim() : '';
      return {
        filter: {
          serverId: this.serverId(),
          unit: this.unit(),
          maxPriority: f.priority === '' ? undefined : Number(f.priority),
          grep,
        },
        rangeSeconds: Number(f.range),
        bootCurrent: f.bootCurrent,
      };
    },
    { equal: (a, b) => JSON.stringify(a) === JSON.stringify(b) },
  );

  protected readonly status = computed(() =>
    followStatusView(this.session.mode(), this.session.paused(), this.session.retryInMs()),
  );
  protected readonly countText = computed(() =>
    this.T.anzahl(formatNumber(this.session.entries().length, this.locale)),
  );
  protected readonly droppedText = computed(() =>
    this.session.dropped() > 0 ? this.T.verworfen(formatNumber(this.session.dropped(), this.locale)) : '',
  );
  protected readonly cappedText = this.T.gekappt(formatNumber(this.settings.maxLines, this.locale));

  constructor() {
    let first = true;
    effect(() => {
      const request = this.request();
      untracked(() => {
        if (first) {
          first = false;
          this.live.set(this.startLive());
        }
        void this.session.load(request, this.live());
      });
    });
  }

  protected reload(): void {
    void this.session.load(this.request(), this.live());
  }

  protected setLive(on: boolean): void {
    this.live.set(on);
    this.session.setFollow(on);
  }

  protected togglePause(): void {
    if (this.session.paused()) {
      this.session.resume();
    } else {
      this.session.pause();
    }
  }

  /** The viewer reports scrolling away from the end (pause) and back (resume). */
  protected viewerFollow(follow: boolean): void {
    if (follow) {
      this.session.resume();
    } else if (this.live()) {
      this.session.pause();
    }
  }
}
