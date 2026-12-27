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
  Z_MENU,
} from 'zenit-ui';
import type { AlertRule } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { ServerApi } from '../../core/api/server-api';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { severityView, type SeverityView } from './alert-model';
import { AlertsApi } from './alerts-api';
import { alertsError, alertsErrorText } from './alerts-errors';
import { AlertsLive } from './alerts-live';
import { injectAlertPermissions } from './alerts-permissions';
import { RuleDialog, type RuleDialogData } from './rule-dialog';
import { channelNames, conditionSummary, scopeSummary } from './rule-model';
import { TEXTE } from '../../i18n/texte';

/** One row of the rules table. */
export interface RuleRow {
  readonly rule: AlertRule;
  readonly id: string;
  readonly name: string;
  readonly description: string;
  readonly condition: string;
  readonly scope: string;
  readonly severity: SeverityView;
  readonly channels: string;
  readonly enabled: boolean;
}

/**
 * Rules sub-page: all alert rules with condition, scope, severity and
 * channels. Admins create, edit and delete rules; everyone else reads.
 */
@Component({
  selector: 'app-rules-list',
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
    Z_MENU,
  ],
  templateUrl: './rules-list.html',
})
export class RulesList {
  private readonly api = inject(AlertsApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly live = inject(AlertsLive);

  protected readonly T = TEXTE.alarme.regeln;
  protected readonly L = TEXTE.alarme.liste;
  protected readonly permissions = injectAlertPermissions();
  protected readonly skeletonRows = [0, 1, 2];
  protected readonly busy = signal<ReadonlySet<string>>(new Set());

  protected readonly rules = resource({
    loader: ({ abortSignal }) => this.api.listRules(abortSignal),
  });
  protected readonly channels = resource({
    loader: ({ abortSignal }) => this.api.listChannels(abortSignal),
  });
  private readonly servers = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  protected readonly rows = computed<RuleRow[]>(() => {
    if (!this.rules.hasValue()) {
      return [];
    }
    const channels = this.channels.hasValue() ? this.channels.value() : [];
    const serverNames = new Map(
      (this.servers.hasValue() ? this.servers.value() : []).map((s) => [s.id, s.name]),
    );
    return [...this.rules.value()]
      .sort((a, b) => a.name.localeCompare(b.name))
      .map((rule) => ({
        rule,
        id: rule.id,
        name: rule.name,
        description: rule.description,
        condition: conditionSummary(rule.condition, this.locale),
        scope: scopeSummary(rule.scope, serverNames),
        severity: severityView(rule.severity),
        channels: channelNames(rule.channelIds, channels),
        enabled: rule.enabled,
      }));
  });

  protected readonly loadError = computed(() => {
    const err = this.rules.error();
    return err ? alertsError(err) : undefined;
  });

  protected reload(): void {
    this.rules.reload();
    this.channels.reload();
  }

  protected isBusy(id: string): boolean {
    return this.busy().has(id);
  }

  /** Opens the rule dialog (new rule without argument) and stores the result in the list. */
  async edit(rule?: AlertRule): Promise<void> {
    const data: RuleDialogData = {
      rule,
      channels: this.channels.hasValue() ? this.channels.value() : [],
      servers: this.servers.hasValue() ? this.servers.value() : undefined,
    };
    const ref = this.dialog.open<AlertRule, RuleDialogData>(RuleDialog, { data });
    const saved = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!saved) {
      return;
    }
    this.rules.update((list) => {
      const current = list ?? [];
      return current.some((r) => r.id === saved.id)
        ? current.map((r) => (r.id === saved.id ? saved : r))
        : [...current, saved];
    });
    this.toast.success(rule ? this.T.gespeichert(saved.name) : this.T.angelegt(saved.name));
  }

  /** Deletes a rule after a confirmation. */
  async remove(rule: AlertRule): Promise<void> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.loeschenTitel(rule.name),
        body: this.T.loeschenText,
        confirmLabel: this.T.loeschenKnopf,
        cancelLabel: TEXTE.alarme.regelDialog.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.busy.update((set) => new Set(set).add(rule.id));
    try {
      await this.api.deleteRule(rule.id);
      this.rules.update((list) => (list ?? []).filter((r) => r.id !== rule.id));
      this.toast.success(this.T.geloescht(rule.name));
      // The panel deleted the alerts of the rule; refresh the shared lists.
      void this.live.feed.reload();
    } catch (err) {
      this.toast.error(alertsErrorText(err), { title: this.T.loeschenFehler(rule.name) });
    } finally {
      this.busy.update((set) => {
        const next = new Set(set);
        next.delete(rule.id);
        return next;
      });
    }
  }
}
