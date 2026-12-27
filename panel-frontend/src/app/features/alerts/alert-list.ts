import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  resource,
  signal,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
} from 'zenit-ui';
import type { Alert, AlertSilence } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { ServerApi } from '../../core/api/server-api';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { AckDialog, type AckDialogData } from './ack-dialog';
import { rulesById, toAlertRows, type AlertRow } from './alert-model';
import { AlertsApi } from './alerts-api';
import { alertsError, alertsErrorText } from './alerts-errors';
import { AlertsLive } from './alerts-live';
import { injectAlertPermissions } from './alerts-permissions';
import { ALERTS_SETTINGS } from './alerts-settings';
import { SilenceDialog, type SilenceDialogData } from './silence-dialog';
import { TEXTE } from '../../i18n/texte';

/** A silence row of the "Aktive Stummschaltungen" table. */
export interface SilenceRow {
  readonly id: string;
  readonly target: string;
  readonly until: string;
  readonly comment: string;
  readonly createdBy: string;
}

/**
 * Alerts sub-page: firing alerts (most severe first) with acknowledge and
 * silence actions for operators, the active silences, and the most recently
 * resolved alerts. Updates live through the shared {@link AlertsLive} feed.
 */
@Component({
  selector: 'app-alert-list',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './alert-list.html',
})
export class AlertList {
  private readonly api = inject(AlertsApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly settings = inject(ALERTS_SETTINGS);
  private readonly live = inject(AlertsLive);

  protected readonly T = TEXTE.alarme;
  protected readonly feed = this.live.feed;
  protected readonly permissions = injectAlertPermissions();
  protected readonly skeletonRows = [0, 1, 2];
  /** Reference time of the relative columns, advanced every 30 s. */
  protected readonly now = signal(new Date());
  /** Ids of alerts or silences with a call in flight. */
  protected readonly busy = signal<ReadonlySet<string>>(new Set());

  protected readonly rules = resource({
    loader: ({ abortSignal }) => this.api.listRules(abortSignal),
  });
  protected readonly silences = resource({
    loader: ({ abortSignal }) => this.api.listSilences(abortSignal),
  });
  private readonly servers = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  private readonly context = computed(() => ({
    rules: rulesById(this.rules.hasValue() ? this.rules.value() : []),
    silences: this.silences.hasValue() ? this.silences.value() : [],
    now: this.now(),
    locale: this.locale,
  }));

  protected readonly openRows = computed(() =>
    toAlertRows(this.feed.lists().open, this.context(), false),
  );
  protected readonly resolvedRows = computed(() =>
    toAlertRows(this.feed.lists().resolved, this.context(), true),
  );

  protected readonly silenceRows = computed<SilenceRow[]>(() => {
    const S = TEXTE.alarme.stummschaltungen;
    const ctx = this.context();
    const serverNames = new Map(
      (this.servers.hasValue() ? this.servers.value() : []).map((s) => [s.id, s.name]),
    );
    return ctx.silences
      .filter((s) => (toDate(s.endsAt)?.getTime() ?? 0) > ctx.now.getTime())
      .map((s) => {
        const end = toDate(s.endsAt);
        const rule = s.ruleId ? (ctx.rules.get(s.ruleId)?.name ?? s.ruleId) : S.alleRegeln;
        const server = s.serverId ? (serverNames.get(s.serverId) ?? s.serverId) : S.alleServer;
        return {
          id: s.id,
          target: S.regelAufServer(rule, server),
          until: end ? formatDateTime(end, this.locale) : TEXTE.alarme.liste.unbekannt,
          comment: s.comment,
          createdBy: s.createdBy,
        };
      });
  });

  protected readonly loadError = computed(() => {
    const err = this.feed.error();
    return err ? alertsError(err) : undefined;
  });

  constructor() {
    const destroyRef = inject(DestroyRef);
    this.live.acquire(destroyRef);
    onVisibleInterval(30_000, () => this.now.set(new Date()), { destroyRef });
  }

  protected isBusy(id: string): boolean {
    return this.busy().has(id);
  }

  protected reload(): void {
    this.now.set(new Date());
    void this.feed.reload();
    this.silences.reload();
    this.rules.reload();
  }

  /** Opens the acknowledge dialog and takes over the updated alert. */
  async acknowledge(row: AlertRow): Promise<void> {
    const ref = this.dialog.open<Alert, AckDialogData>(AckDialog, { data: { alert: row.alert } });
    const alert = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (alert) {
      this.feed.upsert(alert);
      this.toast.success(TEXTE.alarme.bestaetigenDialog.erfolg(row.ruleName));
    }
  }

  /** Opens the silence dialog and reloads the silences afterwards. */
  async silence(row: AlertRow): Promise<void> {
    const ref = this.dialog.open<AlertSilence, SilenceDialogData>(SilenceDialog, {
      data: { alert: row.alert },
    });
    const silence = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (silence) {
      const end = toDate(silence.endsAt);
      this.toast.success(
        TEXTE.alarme.stummDialog.erfolg(row.ruleName, end ? formatDateTime(end, this.locale) : ''),
      );
      this.now.set(new Date());
      this.silences.reload();
    }
  }

  /** Ends a silence right away. */
  async endSilence(id: string): Promise<void> {
    this.busy.update((set) => new Set(set).add(id));
    try {
      await this.api.deleteSilence(id);
      this.toast.success(TEXTE.alarme.stummschaltungen.beendet);
      this.silences.reload();
    } catch (err) {
      this.toast.error(alertsErrorText(err), { title: TEXTE.alarme.stummschaltungen.fehler });
    } finally {
      this.busy.update((set) => {
        const next = new Set(set);
        next.delete(id);
        return next;
      });
    }
  }
}
