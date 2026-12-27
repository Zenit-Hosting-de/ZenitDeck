import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  output,
  signal,
  untracked,
} from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSpecList,
  ZToast,
  type ZAlertStatus,
  type ZSpecItem,
} from 'zenit-ui';
import { FirewallApplyState, type FirewallApply } from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { StepUp } from '../../shared/step-up/step-up';
import { JobProgress } from '../updates/job-progress';
import { FirewallApi } from './firewall-api';
import { firewallError } from './firewall-errors';
import { applyStateView, formatCountdown, formatSeconds, secondsLeft } from './firewall-model';
import { FIREWALL_SETTINGS } from './firewall-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Live status of one firewall apply: state badge, the countdown until the
 * agent rolls back on its own while the change waits for its confirmation
 * over a new connection, and the outcome (confirmed, rolled back, failed).
 * Polls GetApplyStatus until a final state, then emits `finished`.
 * "Jetzt zurückrollen" (`canWrite`, state "applied") asks the agent to
 * restore the previous ruleset immediately. The job log of the apply opens
 * in the generic {@link JobProgress} view below on demand.
 */
@Component({
  selector: 'app-firewall-apply-status',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [JobProgress, ZAlert, ZBadge, ZButton, ZIcon, ZPanel, ZPanelActions, ZSpecList],
  template: `
    <div class="z-stack">
      <z-panel [title]="T.panel" headingLevel="3" [busy]="!apply()" data-testid="apply-status">
        <div zPanelActions class="z-cluster">
          @if (canWrite() && rollbackable()) {
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              data-testid="apply-rollback"
              [loading]="rollingBack()"
              (click)="rollbackNow()"
            >
              <z-icon name="undo" />{{ T.jetztZurueck }}
            </button>
          }
          @if (apply()?.jobId) {
            <button zBtn="ghost" size="sm" type="button" (click)="showJob.set(!showJob())">
              {{ showJob() ? T.auftragVerbergen : T.auftragZeigen }}
            </button>
          }
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="T.schliessen"
            (click)="closed.emit()"
          >
            <z-icon name="close" />
          </button>
        </div>
        <div class="z-stack">
          <div class="z-cluster">
            <z-badge [status]="stateView().badge" dot data-testid="apply-state">{{
              stateView().text
            }}</z-badge>
            @if (countdown(); as c) {
              <span class="body-sm" role="timer" data-testid="apply-countdown">{{ c }}</span>
            }
          </div>
          @if (pollError()) {
            <p class="caption z-subtle" role="status">{{ T.statusFehler }}</p>
          }
          @if (outcome(); as o) {
            <z-alert
              [status]="o.status"
              [icon]="o.icon"
              [title]="o.title"
              data-testid="apply-outcome"
            >
              {{ o.text }}
            </z-alert>
          }
          @if (facts().length > 0) {
            <z-spec-list [items]="facts()" />
          }
        </div>
      </z-panel>
      @if (showJob() && apply()?.jobId; as jobId) {
        <app-job-progress [jobId]="jobId" [canWrite]="false" (closed)="showJob.set(false)" />
      }
    </div>
  `,
})
export class ApplyStatus {
  readonly applyId = input.required<string>();
  readonly serverId = input.required<string>();
  /** True if the user may roll back (role operator or admin). */
  readonly canWrite = input(false);

  /** Emits once with the final apply. */
  readonly finished = output<FirewallApply>();
  readonly closed = output<void>();

  private readonly api = inject(FirewallApi);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(FIREWALL_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.firewall.anwendung;
  protected readonly apply = signal<FirewallApply | undefined>(undefined);
  protected readonly pollError = signal(false);
  protected readonly rollingBack = signal(false);
  protected readonly showJob = signal(false);
  private readonly now = signal(new Date());

  private timer: ReturnType<typeof setTimeout> | undefined;
  private abort: AbortController | undefined;
  private generation = 0;
  private destroyed = false;

  protected readonly stateView = computed(() =>
    applyStateView(this.apply()?.state ?? FirewallApplyState.UNSPECIFIED),
  );

  protected readonly rollbackable = computed(
    () => this.apply()?.state === FirewallApplyState.APPLIED,
  );

  protected readonly countdown = computed(() => {
    const a = this.apply();
    if (!a || a.state !== FirewallApplyState.APPLIED) {
      return '';
    }
    const deadline = toDate(a.rollbackDeadline);
    if (!deadline) {
      return '';
    }
    const left = secondsLeft(deadline, this.now());
    return left > 0 ? this.T.countdown(formatCountdown(left)) : this.T.countdownAbgelaufen;
  });

  protected readonly outcome = computed(
    (): { status: ZAlertStatus; icon: string; title: string; text: string } | undefined => {
      const a = this.apply();
      switch (a?.state) {
        case FirewallApplyState.PLANNED:
          return { status: 'info', icon: 'schedule', title: '', text: this.T.geplantText };
        case FirewallApplyState.APPLIED:
          return { status: 'info', icon: 'sync', title: '', text: this.T.angewendetText };
        case FirewallApplyState.CONFIRMED:
          return {
            status: 'success',
            icon: 'check_circle',
            title: this.T.bestaetigtTitel,
            text: this.T.bestaetigtText,
          };
        case FirewallApplyState.ROLLED_BACK:
          return {
            status: 'warning',
            icon: 'history',
            title: this.T.zurueckTitel,
            text: a.error || this.T.zurueckText,
          };
        case FirewallApplyState.FAILED:
          return { status: 'danger', icon: 'error', title: this.T.fehlerTitel, text: a.error };
        default:
          return undefined;
      }
    },
  );

  protected readonly facts = computed((): ZSpecItem[] => {
    const a = this.apply();
    if (!a) {
      return [];
    }
    const F = this.T.fakten;
    const date = (ts: Parameters<typeof toDate>[0]) => {
      const d = toDate(ts);
      return d ? formatDateTime(d, this.locale) : '';
    };
    const items: ZSpecItem[] = [
      { term: F.vorlage, value: a.templateName || F.eigene },
      { term: F.rollback, value: formatSeconds(a.rollbackAfterSeconds) },
      { term: F.von, value: a.createdBy || '–' },
      { term: F.erstellt, value: date(a.createdAt) || '–' },
    ];
    if (a.appliedAt) {
      items.push({ term: F.angewendet, value: date(a.appliedAt) });
    }
    if (a.finishedAt) {
      items.push({ term: F.beendet, value: date(a.finishedAt) });
    }
    if (a.warnings.length > 0) {
      items.push({ term: F.warnungen, value: String(a.warnings.length) });
    }
    if (a.revertsApplyId) {
      items.push({ term: F.rueckgaengig, value: a.revertsApplyId, mono: true });
    }
    items.push({ term: F.id, value: a.id, mono: true });
    return items;
  });

  constructor() {
    effect(() => {
      const id = this.applyId();
      untracked(() => this.start(id));
    });
    const stopTick = onVisibleInterval(1000, () => this.now.set(new Date()));
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      stopTick();
      this.stop();
    });
  }

  private stop(): void {
    this.generation++;
    clearTimeout(this.timer);
    this.abort?.abort();
  }

  private start(id: string): void {
    this.stop();
    if (this.destroyed) {
      return;
    }
    this.apply.set(undefined);
    this.showJob.set(false);
    void this.poll(id, this.generation, this.settings.statusPollMs);
  }

  private async poll(id: string, generation: number, delay: number): Promise<void> {
    if (this.destroyed || generation !== this.generation) {
      return;
    }
    this.abort = new AbortController();
    let next = this.settings.statusPollMs;
    try {
      const a = await this.api.getApply(id, this.abort.signal);
      if (this.destroyed || generation !== this.generation) {
        return;
      }
      this.apply.set(a);
      this.pollError.set(false);
      if (applyStateView(a.state).final) {
        this.finished.emit(a);
        return;
      }
    } catch {
      if (this.destroyed || generation !== this.generation) {
        return;
      }
      this.pollError.set(true);
      next = Math.min(delay * 2, this.settings.statusPollMaxBackoffMs);
    }
    if (this.destroyed || generation !== this.generation) {
      return;
    }
    this.timer = setTimeout(() => void this.poll(id, generation, next), next);
  }

  /** Asks the agent to restore the previous ruleset of the pending apply now. */
  protected async rollbackNow(): Promise<void> {
    const serverId = this.serverId();
    const applyId = this.applyId();
    const generation = this.generation;
    let restartedGeneration: number | undefined;
    this.rollingBack.set(true);
    try {
      const res = await this.stepUp.run(() => this.api.rollback(serverId, applyId));
      if (this.destroyed || generation !== this.generation || applyId !== this.applyId()) {
        return;
      }
      if (res.apply) {
        this.apply.set(res.apply);
      }
      this.toast.success(this.T.zurueckGestartet);
      this.stop();
      restartedGeneration = this.generation;
      void this.poll(applyId, restartedGeneration, this.settings.statusPollMs);
    } catch (err) {
      if (!this.destroyed && generation === this.generation && applyId === this.applyId()) {
        this.toast.error(firewallError(err).message, { title: this.T.zurueckFehler });
      }
    } finally {
      if (
        !this.destroyed &&
        applyId === this.applyId() &&
        this.generation === (restartedGeneration ?? generation)
      ) {
        this.rollingBack.set(false);
      }
    }
  }
}
