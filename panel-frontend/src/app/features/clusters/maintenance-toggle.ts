import { ChangeDetectionStrategy, Component, computed, inject, input, resource, signal } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { ZAlert, ZBadge, ZButton, ZDialog, ZIcon, ZPanel, ZSkeleton, ZToast } from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { apiError, apiErrorText } from '../rollouts/api-errors';
import { MaintenanceApi } from './clusters-api';
import {
  MaintenanceDialog,
  type MaintenanceChoice,
  type MaintenanceDialogData,
} from './maintenance-dialog';
import { TEXTE } from '../../i18n/texte';

/**
 * Maintenance mode of one server, to be mounted in the server detail page:
 * `<app-maintenance-toggle [serverId]="id()" [serverName]="server.name" />`.
 * Shows whether the server is in maintenance (until when, why, set by whom);
 * operators start a window (end and reason), change it or end it early.
 * While in maintenance, alerts are silenced and rollouts skip the server;
 * Kubernetes nodes are drained first (Phase 2, done by the panel).
 */
@Component({
  selector: 'app-maintenance-toggle',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZBadge, ZButton, ZIcon, ZPanel, ZSkeleton],
  template: `
    <z-panel [title]="T.titel" headingLevel="2" [busy]="windows.isLoading() || busy()">
      <div class="z-stack">
        @if (windows.isLoading() && !windows.hasValue()) {
          <z-skeleton width="50%" />
        } @else if (loadError(); as error) {
          <z-alert status="danger" icon="error" [title]="T.ladeFehler">{{ error.message }}</z-alert>
        } @else {
          <div class="z-cluster" data-testid="maintenance-state">
            @if (window(); as w) {
              <z-badge status="info" dot>{{ T.aktiv }}</z-badge>
              <span class="body-sm">{{ T.bis(w.untilText) }}</span>
              @if (w.setBy) {
                <span class="caption z-subtle">{{ T.gesetztVon(w.setBy) }}</span>
              }
            } @else {
              <z-badge dot>{{ T.inaktiv }}</z-badge>
            }
          </div>
          @if (window(); as w) {
            <p class="body-sm" data-testid="maintenance-reason">{{ w.reason }}</p>
          }
          <p class="caption z-muted">{{ T.hinweis }}</p>
          @if (canWrite()) {
            <div class="z-cluster">
              @if (window()) {
                <button zBtn="secondary" size="sm" type="button" (click)="start()">
                  <z-icon name="edit_calendar" />{{ T.aendern }}
                </button>
                <button zBtn="secondary" size="sm" type="button" (click)="end()">
                  <z-icon name="event_available" />{{ T.beenden }}
                </button>
              } @else {
                <button zBtn="secondary" size="sm" type="button" (click)="start()">
                  <z-icon name="construction" />{{ T.starten }}
                </button>
              }
            </div>
          }
        }
      </div>
    </z-panel>
  `,
})
export class MaintenanceToggle {
  /** The server whose maintenance mode is shown. */
  readonly serverId = input.required<string>();
  /** Display name for the dialogs; empty uses a generic wording. */
  readonly serverName = input('');

  private readonly api = inject(MaintenanceApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly canWrite = inject(Session).canWrite;
  protected readonly T = TEXTE.cluster.wartung;
  protected readonly busy = signal(false);

  protected readonly windows = resource({
    params: () => ({ id: this.serverId() }),
    loader: ({ abortSignal }) => this.api.listMaintenance(abortSignal),
  });

  /** The active window of this server, if any. */
  protected readonly window = computed(() => {
    if (!this.windows.hasValue()) {
      return undefined;
    }
    const w = this.windows.value().find((x) => x.serverId === this.serverId());
    const until = toDate(w?.until);
    if (!w || !until || until <= new Date()) {
      return undefined;
    }
    return {
      until,
      untilText: formatDateTime(until, this.locale),
      reason: w.reason,
      setBy: w.setBy,
    };
  });

  protected readonly loadError = computed(() => {
    const err = this.windows.error();
    return err ? apiError(err) : undefined;
  });

  private name(): string {
    return this.serverName() || this.T.dieserServer;
  }

  async start(): Promise<void> {
    const current = this.window();
    const ref = this.dialog.open<MaintenanceChoice, MaintenanceDialogData>(MaintenanceDialog, {
      data: { serverName: this.name(), until: current?.until, reason: current?.reason },
    });
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice) {
      return;
    }
    this.busy.set(true);
    try {
      await this.api.setMaintenance(this.serverId(), choice.until, choice.reason);
      this.toast.success(this.T.gestartet(formatDateTime(choice.until, this.locale)));
      this.windows.reload();
    } catch (err) {
      this.toast.error(apiErrorText(err), { title: this.T.fehlerTitel });
    } finally {
      this.busy.set(false);
    }
  }

  async end(): Promise<void> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.beendenTitel,
        body: this.T.beendenText,
        confirmLabel: this.T.beendenBestaetigen,
        cancelLabel: this.T.behalten,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.busy.set(true);
    try {
      await this.api.clearMaintenance(this.serverId());
      this.toast.success(this.T.beendet);
      this.windows.reload();
    } catch (err) {
      this.toast.error(apiErrorText(err), { title: this.T.fehlerTitel });
    } finally {
      this.busy.set(false);
    }
  }
}
