import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  afterRenderEffect,
  computed,
  input,
  model,
  viewChild,
} from '@angular/core';
import { ZBadge, ZButton, ZIcon, type ZBadgeStatus } from 'zenit-ui';

/** One log line of {@link PhLogViewer}. */
export interface LogViewerEntry {
  /** Stable key of the line (e.g. the journal cursor); the index is used without it. */
  readonly id?: string;
  /** Time of the entry; `undefined` renders an empty time cell. */
  readonly time: Date | undefined;
  /** Syslog priority, 0 (emerg) to 7 (debug). */
  readonly priority: number;
  /** Source of the line: unit or syslog identifier. */
  readonly unit: string;
  readonly message: string;
}

/** Syslog keywords of the priorities 0 to 7, the default of `priorityNames`. */
export const SYSLOG_PRIORITY_NAMES: readonly string[] = [
  'emerg',
  'alert',
  'crit',
  'err',
  'warning',
  'notice',
  'info',
  'debug',
];

/** Badge colour of a syslog priority: 0-3 danger, 4 warning, 5 info, 6-7 neutral. */
export function priorityStatus(priority: number): ZBadgeStatus {
  if (priority <= 3) {
    return 'danger';
  }
  if (priority === 4) {
    return 'warning';
  }
  return priority === 5 ? 'info' : 'neutral';
}

/** Slack in pixels below which the view still counts as "at the end". */
const BOTTOM_SLACK_PX = 4;

/** Maximum number of cached Intl.DateTimeFormat instances across log viewers. */
const MAX_FORMAT_CACHE = 32;
const timeFormatCache = new Map<string, Intl.DateTimeFormat>();

function getTimeFormat(locale: string): Intl.DateTimeFormat {
  const cached = timeFormatCache.get(locale);
  if (cached) {
    return cached;
  }
  const formatter = new Intl.DateTimeFormat(locale, {
    day: '2-digit',
    month: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
  if (timeFormatCache.size >= MAX_FORMAT_CACHE) {
    const oldest = timeFormatCache.keys().next().value;
    if (oldest !== undefined) {
      timeFormatCache.delete(oldest);
    }
  }
  timeFormatCache.set(locale, formatter);
  return formatter;
}

function isAtBottom(el: HTMLElement): boolean {
  return el.scrollHeight - el.scrollTop - el.clientHeight <= BOTTOM_SLACK_PX;
}

/**
 * PLACEHOLDER for a zenit-ui log viewer, which the library does not offer yet
 * (requested in docs/zenit-ui-requests.md, "Log-Viewer"). `z-console` always
 * renders a command line and has no priority or source column, so it does not
 * fit a read-only journal.
 *
 * Shows the newest `maxLines` entries as a `role="log"` region (live
 * announcements off, like `z-console`), one line per entry with time, the
 * priority as a `z-badge` (colour plus the written keyword, never colour
 * alone), the source and the message. Long lines wrap; the view never scrolls
 * sideways.
 *
 * `follow` is two-way: while it is true the view sticks to the newest entry.
 * Scrolling up sets it to false, scrolling back to the end or pressing the
 * "to the end" button sets it to true again, so a caller can pause a live
 * stream with it. Entries are owned and capped by the caller; the component
 * keeps no buffer. All texts come from the caller. Styled with tokens only.
 */
@Component({
  selector: 'app-ph-log-viewer',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZBadge, ZButton, ZIcon],
  host: { class: 'ph-log' },
  template: `
    <div
      #log
      class="ph-log__lines"
      role="log"
      aria-live="off"
      tabindex="0"
      [attr.aria-label]="label()"
      (scroll)="onScroll()"
    >
      @for (line of lines(); track line.key) {
        <div
          class="ph-log__line"
          [class]="'ph-log__line--' + line.status"
          [class.ph-log__line--no-unit]="!showUnit()"
          data-testid="log-line"
        >
          <time class="ph-log__time mono-sm z-subtle" [attr.datetime]="line.iso">{{ line.time }}</time>
          <z-badge class="ph-log__prio" [status]="line.status">{{ line.priority }}</z-badge>
          @if (showUnit()) {
            <span class="ph-log__unit mono-sm z-muted">{{ line.unit }}</span>
          }
          <span class="ph-log__msg mono-sm">{{ line.message }}</span>
        </div>
      } @empty {
        <p class="ph-log__empty body-sm z-muted">{{ emptyText() }}</p>
      }
    </div>
    @if (!follow() && lines().length > 0) {
      <button class="ph-log__end" zBtn="secondary" size="sm" type="button" (click)="toEnd()">
        <z-icon name="arrow_downward" size="sm" />{{ endLabel() }}
      </button>
    }
  `,
  styles: `
    :host {
      display: block;
      position: relative;
    }
    .ph-log__lines {
      max-block-size: var(--ph-log-height, calc(var(--space-9) * 5));
      min-block-size: calc(var(--space-9) * 2);
      overflow-y: auto;
      overflow-x: hidden;
      overflow-anchor: auto;
      padding: var(--space-2) var(--space-3);
      background: var(--surface);
      border: 1px solid var(--border);
      border-radius: var(--radius-md);
    }
    .ph-log__line {
      display: grid;
      grid-template-columns: auto auto auto minmax(0, 1fr);
      gap: var(--space-2);
      align-items: baseline;
      padding-block: calc(var(--space-1) / 2);
      content-visibility: auto;
      contain-intrinsic-size: auto none auto 1.5rem;
    }
    .ph-log__line--no-unit {
      grid-template-columns: auto auto minmax(0, 1fr);
    }
    .ph-log__msg {
      white-space: pre-wrap;
      overflow-wrap: anywhere;
      color: var(--text-muted);
    }
    .ph-log__line--danger .ph-log__msg {
      color: var(--danger);
    }
    .ph-log__line--warning .ph-log__msg {
      color: var(--warning);
    }
    .ph-log__unit {
      white-space: nowrap;
    }
    .ph-log__empty {
      margin: 0;
      padding: var(--space-3) 0;
    }
    .ph-log__end {
      position: absolute;
      inset-block-end: var(--space-3);
      inset-inline-end: var(--space-4);
    }
  `,
})
export class PhLogViewer {
  /** The entries, oldest first. Only the newest `maxLines` are rendered. */
  readonly entries = input.required<readonly LogViewerEntry[]>();
  /** Accessible name of the log region. */
  readonly label = input.required<string>();
  /** Caption of the button that jumps back to the end and resumes following. */
  readonly endLabel = input.required<string>();
  /** Shown instead of lines while `entries` is empty. */
  readonly emptyText = input('');
  /** Upper bound of rendered lines. */
  readonly maxLines = input(2000);
  /** BCP 47 locale of the time column. */
  readonly locale = input('de-DE');
  /** Keyword per priority 0 to 7, written into the priority badge. */
  readonly priorityNames = input<readonly string[]>(SYSLOG_PRIORITY_NAMES);
  /** Shows the source column (off for a view filtered to a single unit). */
  readonly showUnit = input(true);
  /** Sticks to the newest entry; set to false by scrolling up, true by returning to the end. */
  readonly follow = model(true);

  private readonly log = viewChild.required<ElementRef<HTMLElement>>('log');

  private readonly timeFormat = computed(() => getTimeFormat(this.locale()));

  protected readonly lines = computed(() => {
    const all = this.entries();
    const max = Math.max(0, this.maxLines());
    const visible = all.length > max ? all.slice(all.length - max) : all;
    const offset = all.length - visible.length;
    const names = this.priorityNames();
    const format = this.timeFormat();
    return visible.map((entry, i) => ({
      key: entry.id ?? `#${offset + i}`,
      time: entry.time ? format.format(entry.time) : '',
      iso: entry.time?.toISOString() ?? null,
      priority: names[entry.priority] ?? String(entry.priority),
      status: priorityStatus(entry.priority),
      unit: entry.unit,
      message: entry.message,
    }));
  });

  constructor() {
    afterRenderEffect({
      write: () => {
        this.lines();
        if (this.follow()) {
          const el = this.log().nativeElement;
          if (!isAtBottom(el)) {
            el.scrollTop = el.scrollHeight;
          }
        }
      },
    });
  }

  protected onScroll(): void {
    const atEnd = isAtBottom(this.log().nativeElement);
    if (atEnd !== this.follow()) {
      this.follow.set(atEnd);
    }
  }

  protected toEnd(): void {
    this.follow.set(true);
    const el = this.log().nativeElement;
    el.scrollTop = el.scrollHeight;
    el.focus();
  }
}
