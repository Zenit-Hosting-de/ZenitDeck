import { CdkMenuTrigger } from '@angular/cdk/menu';
import { Component, computed, inject, input, linkedSignal, resource, signal } from '@angular/core';
import { form, submit } from '@angular/forms/signals';
import { Router, RouterLink } from '@angular/router';
import { Code } from '@connectrpc/connect';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZSkeleton,
  ZSpecList,
  ZTable,
  ZTableContainer,
  ZToast,
  Z_MENU,
} from 'zenit-ui';
import { errorCode, errorDetail, errorMessage } from '../../core/api/errors';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { formatMilliseconds } from '../../core/format';
import { statusView } from '../../core/server-status';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { LabelEditor } from '../../shared/label-editor/label-editor';
import { labelRowsSchema } from '../../shared/label-editor/label-schema';
import {
  formatLabel,
  labelsToRows,
  rowsToLabels,
  sameLabels,
  type LabelRow,
} from '../../shared/label-editor/labels';
import { agentItems, capabilityItems, inventoryItems, lastSeenText } from './server-detail-view';

/**
 * Detail page of one server: agent facts, inventory, network interfaces,
 * capabilities, the label editor, a ping with round trip time and deletion
 * behind a confirmation that requires typing the server name.
 */
@Component({
  selector: 'app-server-detail',
  imports: [
    CdkMenuTrigger,
    LabelEditor,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZSpecList,
    ZTable,
    ZTableContainer,
    Z_MENU,
  ],
  templateUrl: './server-detail.html',
})
export class ServerDetail {
  private readonly api = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly settings = inject(APP_SETTINGS);
  private readonly session = inject(Session);

  /** Server id from the route. */
  readonly id = input.required<string>();

  protected readonly T = TEXTE.detail;
  protected readonly TEXT_RELOAD = TEXTE.server.erneutLaden;
  protected readonly canWrite = this.session.canWrite;

  protected readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  protected readonly pinging = signal(false);
  protected readonly lastPing = signal('');
  protected readonly deleting = signal(false);
  protected readonly savingLabels = signal(false);

  /** Editable copy of the labels; follows the server whenever it is (re)loaded or saved. */
  protected readonly labelRows = linkedSignal<LabelRow[]>(() =>
    this.server.hasValue() ? labelsToRows(this.server.value().labels) : [],
  );
  protected readonly labelForm = form(this.labelRows, labelRowsSchema(this.settings));

  protected readonly labelsChanged = computed(
    () =>
      this.server.hasValue() &&
      !sameLabels(rowsToLabels(this.labelRows()), this.server.value().labels),
  );

  protected readonly view = computed(() => {
    if (!this.server.hasValue()) {
      return undefined;
    }
    const server = this.server.value();
    const locale = this.settings.locale;
    const now = new Date();
    const status = statusView(server.status);
    return {
      server,
      status,
      subtitle: TEXTE.detail.untertitel(status.text, lastSeenText(server, now, locale)),
      agent: agentItems(server, now, locale, this.lastPing()),
      inventory: server.inventory ? inventoryItems(server.inventory, locale) : undefined,
      interfaces: server.inventory?.interfaces ?? [],
      capabilities: server.capabilities ? capabilityItems(server.capabilities) : undefined,
      labels: labelsToRows(server.labels).map((row) => formatLabel(row.key, row.value)),
    };
  });

  protected readonly loadError = computed(() => {
    const err = this.server.error();
    if (!err) {
      return undefined;
    }
    const notFound = errorCode(err) === Code.NotFound;
    return {
      notFound,
      title: notFound ? TEXTE.detail.nichtGefundenTitel : TEXTE.detail.ladeFehlerTitel,
      message: notFound ? TEXTE.detail.nichtGefundenText : errorMessage(err),
      detail: notFound ? '' : errorDetail(err),
    };
  });

  /** Sends a ping and reports the round trip. */
  protected async ping(): Promise<void> {
    this.pinging.set(true);
    try {
      const rtt = formatMilliseconds(await this.api.ping(this.id()), this.settings.locale);
      this.lastPing.set(rtt);
      this.toast.success(TEXTE.detail.pingErgebnis(rtt));
    } catch (err) {
      this.toast.error(errorMessage(err), { title: TEXTE.detail.pingFehler });
    } finally {
      this.pinging.set(false);
    }
  }

  /** Saves the edited labels. */
  protected saveLabels(event: Event): void {
    event.preventDefault();
    void submit(this.labelForm, async () => {
      this.savingLabels.set(true);
      try {
        const updated = await this.api.updateLabels(this.id(), rowsToLabels(this.labelRows()));
        this.server.set(updated);
        this.toast.success(TEXTE.detail.labelsGespeichert);
      } catch (err) {
        this.toast.error(errorMessage(err));
      } finally {
        this.savingLabels.set(false);
      }
    });
  }

  /** Throws away unsaved label changes. */
  protected discardLabels(): void {
    if (this.server.hasValue()) {
      this.labelForm().reset(labelsToRows(this.server.value().labels));
    }
  }

  /** Asks for the server name and deletes the server. */
  protected async delete(): Promise<void> {
    const view = this.view();
    if (!view) {
      return;
    }
    const name = view.server.name;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: TEXTE.detail.loeschenTitel(name),
        body: TEXTE.detail.loeschenText,
        confirmLabel: TEXTE.detail.loeschenBestaetigen,
        cancelLabel: TEXTE.detail.abbrechen,
        danger: true,
        requireText: name,
        requireLabel: TEXTE.detail.loeschenFeld,
      }),
    );
    if (!confirmed) {
      return;
    }
    this.deleting.set(true);
    try {
      await this.api.deleteServer(view.server.id, name);
      this.toast.success(TEXTE.detail.geloescht(name));
      await this.router.navigateByUrl('/servers');
    } catch (err) {
      this.toast.error(errorMessage(err));
    } finally {
      this.deleting.set(false);
    }
  }
}
