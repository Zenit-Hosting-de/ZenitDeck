import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  resource,
  signal,
} from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
} from 'zenit-ui';
import type { EnrollToken } from '../../../gen/zenitdeck/api/v1/server_pb';
import { errorDetail, errorMessage } from '../../core/api/errors';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { TEXTE } from '../../i18n/texte';
import { formatLabel, labelsToRows } from '../../shared/label-editor/labels';

/** Delay before skeleton rows replace an empty table, per zenit-ui guidance. */
const SKELETON_DELAY_MS = 300;

/** A point in time, prepared for a `<time>` element. */
export interface TimeCell {
  /** ISO 8601 for the `datetime` attribute. */
  readonly iso: string;
  /** Relative text, e.g. "in 59 Minuten". */
  readonly text: string;
  /** Absolute date and time for the tooltip. */
  readonly title: string;
}

/** One row of the open-token table. */
export interface EnrollTokenRow {
  readonly id: string;
  /** Name requested for the server; empty means the agent's hostname. */
  readonly name: string;
  /** Text naming the token in labels and dialogs. */
  readonly displayName: string;
  /** Labels as "key=value", sorted by key. */
  readonly labels: readonly string[];
  /** Creator; empty when the user was deleted. */
  readonly createdBy: string;
  readonly createdAt: TimeCell | undefined;
  readonly expiresAt: TimeCell | undefined;
}

function timeCell(date: Date | undefined, now: Date, locale: string): TimeCell | undefined {
  return date
    ? {
        iso: date.toISOString(),
        text: formatRelative(date, now, locale),
        title: formatDateTime(date, locale),
      }
    : undefined;
}

/**
 * Turns open enrollment tokens into table rows: drops tokens that expired by
 * `now` (the panel lists them until the next load) and sorts by expiry,
 * soonest first.
 */
export function toEnrollTokenRows(
  tokens: readonly EnrollToken[],
  now: Date,
  locale: string,
): EnrollTokenRow[] {
  const expiry = (t: EnrollToken) => toDate(t.expiresAt)?.getTime() ?? Number.POSITIVE_INFINITY;
  return tokens
    .filter((t) => expiry(t) > now.getTime())
    .sort((a, b) => expiry(a) - expiry(b))
    .map((t) => ({
      id: t.id,
      name: t.name,
      displayName: t.name || TEXTE.enrollTokens.hostname,
      labels: labelsToRows(t.labels).map((row) => formatLabel(row.key, row.value)),
      createdBy: t.createdBy,
      createdAt: timeCell(toDate(t.createdAt), now, locale),
      expiresAt: timeCell(toDate(t.expiresAt), now, locale),
    }));
}

/**
 * Panel "Offene Registrierungstokens" of the server overview, for operators
 * and admins: every enrollment token that is neither used nor expired, with
 * name, labels, creator, creation and expiry time. Admins can revoke a token
 * behind a confirmation (SECURITY.md 5.4: an intercepted token is revoked
 * before it is used). The list reloads on a timer, after every token this
 * client creates or revokes, and drops a token locally once it expired.
 */
@Component({
  selector: 'app-enroll-tokens',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './enroll-tokens.html',
})
export class EnrollTokens {
  private readonly api = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(APP_SETTINGS);

  protected readonly T = TEXTE.enrollTokens;
  protected readonly canRevoke = inject(Session).isAdmin;
  protected readonly skeletonRows = [0, 1];

  /** Reference time of the relative texts and the local expiry, advanced by the timer. */
  protected readonly now = signal(new Date());
  /** Id of the token whose revocation is running. */
  protected readonly revoking = signal<string | undefined>(undefined);

  protected readonly tokens = resource({
    params: () => ({ changed: this.api.enrollTokensChanged() }),
    loader: ({ abortSignal }) => this.api.listEnrollTokens(abortSignal),
  });

  private readonly skeletonDelay = resource({
    params: () => (this.tokens.status() === 'loading' ? true : undefined),
    loader: ({ abortSignal }) =>
      new Promise<boolean>((resolve) => {
        const timer = setTimeout(() => resolve(true), SKELETON_DELAY_MS);
        abortSignal.addEventListener('abort', () => clearTimeout(timer));
      }),
  });

  protected readonly showSkeleton = computed(
    () => this.tokens.status() === 'loading' && this.skeletonDelay.value() === true,
  );

  protected readonly rows = computed(() =>
    this.tokens.hasValue() ? toEnrollTokenRows(this.tokens.value(), this.now(), this.settings.locale) : [],
  );

  protected readonly loadError = computed(() => {
    const err = this.tokens.error();
    return err ? { message: errorMessage(err), detail: errorDetail(err) } : undefined;
  });

  constructor() {
    onVisibleInterval(this.settings.enrollTokensRefreshMs, () => this.refresh(), {
      destroyRef: inject(DestroyRef),
    });
  }

  /** Reloads the list unless a load is already running. */
  protected refresh(): void {
    this.now.set(new Date());
    if (!this.tokens.isLoading()) {
      this.tokens.reload();
    }
  }

  /** Asks for confirmation and revokes the token; the list reloads afterwards. */
  protected async revoke(row: EnrollTokenRow): Promise<void> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.widerrufenTitel(row.displayName),
        body: this.T.widerrufenText,
        confirmLabel: this.T.widerrufenBestaetigen,
        cancelLabel: this.T.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.revoking.set(row.id);
    try {
      // A successful revocation bumps ServerApi.enrollTokensChanged, which reloads the list.
      await this.api.revokeEnrollToken(row.id);
      this.toast.success(this.T.widerrufenOk(row.displayName));
    } catch (err) {
      this.toast.error(errorMessage(err));
      this.refresh();
    } finally {
      this.revoking.set(undefined);
    }
  }
}
