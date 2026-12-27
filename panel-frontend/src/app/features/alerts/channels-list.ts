import { CdkMenuTrigger } from '@angular/cdk/menu';
import {
  ChangeDetectionStrategy,
  Component,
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
  ZEmptyAction,
  ZEmptyState,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  Z_MENU,
} from 'zenit-ui';
import type { AlertChannel } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { AlertsApi } from './alerts-api';
import { alertsError, alertsErrorText } from './alerts-errors';
import { injectAlertPermissions } from './alerts-permissions';
import { ChannelDialog, type ChannelDialogData } from './channel-dialog';
import { channelKind, channelTarget } from './channel-model';
import { TEXTE } from '../../i18n/texte';

/** One row of the channels table. */
export interface ChannelRow {
  readonly channel: AlertChannel;
  readonly id: string;
  readonly name: string;
  readonly kind: string;
  readonly target: string;
  readonly enabled: boolean;
}

/** Builds the rows of the channels table, sorted by name. */
export function toChannelRows(channels: readonly AlertChannel[]): ChannelRow[] {
  return [...channels]
    .sort((a, b) => a.name.localeCompare(b.name))
    .map((channel) => {
      const kind = channelKind(channel);
      return {
        channel,
        id: channel.id,
        name: channel.name,
        kind: kind ? TEXTE.alarme.kanaele.arten[kind] : TEXTE.alarme.liste.unbekannt,
        target: channelTarget(channel),
        enabled: channel.enabled,
      };
    });
}

/**
 * Channels sub-page: notification channels (SMTP, Discord, Telegram).
 * Operators send test messages; admins create, edit and delete channels.
 */
@Component({
  selector: 'app-channels-list',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CdkMenuTrigger,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
    Z_MENU,
  ],
  templateUrl: './channels-list.html',
})
export class ChannelsList {
  private readonly api = inject(AlertsApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);

  protected readonly T = TEXTE.alarme.kanaele;
  protected readonly L = TEXTE.alarme.liste;
  protected readonly permissions = injectAlertPermissions();
  protected readonly skeletonRows = [0, 1];
  protected readonly busy = signal<ReadonlySet<string>>(new Set());

  protected readonly channels = resource({
    loader: ({ abortSignal }) => this.api.listChannels(abortSignal),
  });

  protected readonly rows = computed(() =>
    this.channels.hasValue() ? toChannelRows(this.channels.value()) : [],
  );

  protected readonly loadError = computed(() => {
    const err = this.channels.error();
    return err ? alertsError(err) : undefined;
  });

  protected reload(): void {
    this.channels.reload();
  }

  protected isBusy(id: string): boolean {
    return this.busy().has(id);
  }

  /** Opens the channel dialog (new channel without argument). */
  async edit(channel?: AlertChannel): Promise<void> {
    const ref = this.dialog.open<AlertChannel, ChannelDialogData>(ChannelDialog, {
      data: { channel },
    });
    const saved = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!saved) {
      return;
    }
    this.channels.update((list) => {
      const current = list ?? [];
      return current.some((c) => c.id === saved.id)
        ? current.map((c) => (c.id === saved.id ? saved : c))
        : [...current, saved];
    });
    this.toast.success(channel ? this.T.gespeichert(saved.name) : this.T.angelegt(saved.name));
  }

  /** Sends a test message and reports the outcome. */
  async test(row: ChannelRow): Promise<void> {
    await this.withBusy(row.id, async () => {
      try {
        const result = await this.api.testChannel(row.id);
        if (result.ok) {
          this.toast.success(this.T.testGesendet(row.name));
        } else {
          const detail = result.error ? ` (${result.error})` : '';
          this.toast.error(`${TEXTE.alarme.fehler.kanalTest}${detail}`, {
            title: this.T.testFehler(row.name),
          });
        }
      } catch (err) {
        this.toast.error(alertsErrorText(err), { title: this.T.testFehler(row.name) });
      }
    });
  }

  /** Deletes a channel after a confirmation. */
  async remove(channel: AlertChannel): Promise<void> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.loeschenTitel(channel.name),
        body: this.T.loeschenText,
        confirmLabel: this.T.loeschenKnopf,
        cancelLabel: TEXTE.alarme.kanalDialog.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    await this.withBusy(channel.id, async () => {
      try {
        await this.api.deleteChannel(channel.id);
        this.channels.update((list) => (list ?? []).filter((c) => c.id !== channel.id));
        this.toast.success(this.T.geloescht(channel.name));
      } catch (err) {
        this.toast.error(alertsErrorText(err), { title: this.T.loeschenFehler(channel.name) });
      }
    });
  }

  private async withBusy(id: string, action: () => Promise<void>): Promise<void> {
    this.busy.update((set) => new Set(set).add(id));
    try {
      await action();
    } finally {
      this.busy.update((set) => {
        const next = new Set(set);
        next.delete(id);
        return next;
      });
    }
  }
}
