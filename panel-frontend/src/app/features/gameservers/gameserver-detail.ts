import {
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
  untracked,
} from '@angular/core';
import { Router, RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZDialog,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZSkeleton,
  ZSpecList,
  ZTabGroup,
  ZTabPanel,
  ZToast,
  type ZSpecItem,
} from 'zenit-ui';
import type { GameserverInstance } from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { JobProgress } from '../updates/job-progress';
import { DeleteGameserverDialog, type DeleteGameserverChoice } from './delete-dialog';
import { GameserverConsole } from './gameserver-console';
import { GameserversApi, type ControlVerb } from './gameservers-api';
import { gameserversError, gameserversErrorText } from './gameservers-errors';
import {
  controls,
  currentValues,
  isBusy,
  isOperable,
  playersText,
  portsText,
  settingLimits,
  settingsChange,
  stateView,
  statusView,
  validateSettings,
} from './gameservers-model';
import { GAMESERVERS_SETTINGS } from './gameservers-settings';
import { SettingsForm } from './settings-form';
import { UpdateGameDialog, type UpdateGameChoice } from './update-dialog';
import { TEXTE } from '../../i18n/texte';

/**
 * Page of one instance (`/gameservers/:id`, optional `?auftrag=<job id>`):
 * status and facts, start/stop/restart, game update (job with live
 * progress), live console, settings from the template schema and delete
 * with name confirmation. Actions need the operator role.
 */
@Component({
  selector: 'app-gameserver-detail',
  imports: [
    GameserverConsole,
    JobProgress,
    RouterLink,
    SettingsForm,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZSpecList,
    ZTabGroup,
    ZTabPanel,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="inst()?.name ?? T.seitenTitel" [sub]="subtitle()" />
      <div class="z-cluster">
        <a zBtn="ghost" size="sm" routerLink="/gameserver"
          ><z-icon name="arrow_back" />{{ D.zurueck }}</a
        >
      </div>

      @if (instance.error(); as err) {
        <z-alert status="danger" icon="error" [title]="D.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="instance.reload()">
            {{ T.liste.erneutLaden }}
          </button>
        </z-alert>
      }

      @if (jobId(); as job) {
        <app-job-progress
          [jobId]="job"
          [canWrite]="canOperate()"
          (finished)="jobFinished($event)"
          (closed)="jobId.set('')"
        />
      }

      @if (inst(); as i) {
        <div class="z-cluster" data-testid="gameserver-actions">
          <z-badge [status]="state().badge" dot data-testid="gameserver-state">{{
            state().text
          }}</z-badge>
          <z-badge [status]="status().badge" dot data-testid="gameserver-status">{{
            status().text
          }}</z-badge>
          @if (canOperate()) {
            @if (ctl().start) {
              <button
                zBtn="primary"
                size="sm"
                type="button"
                [loading]="acting() === 'start'"
                [disabled]="!!acting()"
                (click)="control('start')"
              >
                <z-icon name="play_arrow" />{{ D.starten }}
              </button>
            }
            @if (ctl().stop) {
              <button
                zBtn="secondary"
                size="sm"
                type="button"
                [loading]="acting() === 'stop'"
                [disabled]="!!acting()"
                (click)="control('stop')"
              >
                <z-icon name="stop" />{{ D.stoppen }}
              </button>
            }
            @if (ctl().restart) {
              <button
                zBtn="secondary"
                size="sm"
                type="button"
                [loading]="acting() === 'restart'"
                [disabled]="!!acting()"
                (click)="control('restart')"
              >
                <z-icon name="restart_alt" />{{ D.neustarten }}
              </button>
            }
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              [disabled]="!operable() || !i.serverConnected"
              (click)="updateGame(i)"
            >
              <z-icon name="system_update" />{{ D.aktualisieren }}
            </button>
            <button zBtn="danger" size="sm" type="button" [disabled]="busy()" (click)="remove(i)">
              <z-icon name="delete" />{{ D.loeschen }}
            </button>
          }
        </div>

        @if (!i.serverConnected) {
          <z-alert status="danger" icon="link_off" [title]="D.offlineTitel">{{
            D.offlineText
          }}</z-alert>
        }
        @if (i.error) {
          <z-alert
            status="danger"
            icon="error"
            [title]="D.fehlerTitel"
            data-testid="gameserver-error"
            >{{ i.error }}</z-alert
          >
        }
        @if (i.updateAvailable && operable()) {
          <z-alert status="info" icon="system_update" [title]="D.updateTitel(i.latestBuild)">{{
            D.updateText
          }}</z-alert>
        }
        <z-tab-group [ariaLabel]="D.ansichten" [(value)]="view" keepAlive>
          <z-tab-panel value="uebersicht" [label]="D.uebersicht">
            <z-panel [title]="D.uebersicht" headingLevel="3">
              <z-spec-list [items]="facts()" data-testid="gameserver-facts" />
            </z-panel>
          </z-tab-panel>
          <z-tab-panel value="konsole" [label]="D.konsole">
            <app-gameserver-console
              [instanceId]="i.id"
              [enabled]="canOperate() && operable() && i.serverConnected"
              [interactive]="interactive()"
            />
          </z-tab-panel>
          <z-tab-panel value="einstellungen" [label]="D.einstellungen">
            <z-panel [title]="E.titel" headingLevel="3">
              @if (template(); as t) {
                <form class="z-stack" novalidate (submit)="save($event)">
                  <app-gameserver-settings-form
                    mode="edit"
                    idPrefix="gs-edit"
                    [template]="t"
                    [values]="values()"
                    [errors]="errors()"
                    [storedSecrets]="i.secretKeys"
                    [resetKeys]="resetKeys()"
                    (valuesChange)="values.set($event)"
                    (toggleReset)="toggleReset($event)"
                  />
                  <z-checkbox [(checked)]="restartAfter">{{ E.neustart }}</z-checkbox>
                  <p class="body-sm z-muted">{{ E.neustartHinweis }}</p>
                  @if (canOperate()) {
                    <div class="z-cluster">
                      <button
                        zBtn="primary"
                        type="submit"
                        [loading]="saving()"
                        [disabled]="!operable() || !i.serverConnected"
                      >
                        {{ E.speichern }}
                      </button>
                    </div>
                  }
                </form>
              } @else {
                <z-skeleton width="60%" />
              }
            </z-panel>
          </z-tab-panel>
        </z-tab-group>
      } @else if (instance.isLoading()) {
        <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
      }
    </div>
  `,
})
export class GameserverDetail {
  /** Route parameter `:id`. */
  readonly id = input('');
  /** Query parameter `auftrag`: job to show (e.g. the install job after create). */
  readonly auftrag = input('');

  private readonly api = inject(GameserversApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly settings = inject(GAMESERVERS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly canOperate = inject(Session).canOperate;

  protected readonly T = TEXTE.gameserver;
  protected readonly D = TEXTE.gameserver.detail;
  protected readonly E = TEXTE.gameserver.einstellungen;

  protected readonly view = signal('uebersicht');
  protected readonly acting = signal<ControlVerb | ''>('');
  protected readonly saving = signal(false);
  protected readonly restartAfter = signal(true);
  protected readonly jobId = linkedSignal(() => this.auftrag());
  private deleting = false;

  protected readonly instance = resource({
    params: () => this.id() || undefined,
    loader: ({ params, abortSignal }) => this.api.getInstance(params, abortSignal),
  });
  private readonly templates = resource({
    loader: ({ abortSignal }) => this.api.listTemplates(abortSignal),
  });

  protected readonly inst = computed(() =>
    this.instance.hasValue() ? this.instance.value() : undefined,
  );
  protected readonly template = computed(() => {
    const i = this.inst();
    return i && this.templates.hasValue()
      ? this.templates.value().find((t) => t.id === i.templateId)
      : undefined;
  });
  protected readonly interactive = computed(() => (this.template()?.console ?? 'none') !== 'none');
  protected readonly state = computed(() => stateView(this.inst()?.state ?? 0));
  protected readonly status = computed(() => statusView(this.inst()?.status ?? 0));
  protected readonly operable = computed(() => {
    const i = this.inst();
    return !!i && isOperable(i);
  });
  protected readonly busy = computed(() => {
    const i = this.inst();
    return !i || isBusy(i);
  });
  protected readonly ctl = computed(() => {
    const i = this.inst();
    return i ? controls(i) : { start: false, stop: false, restart: false };
  });
  protected readonly subtitle = computed(() => {
    const i = this.inst();
    return i ? `${i.templateName || i.templateId} · ${i.serverName || i.serverId}` : '';
  });

  /** Stored values of the instance (secrets empty), reset when it reloads with a new version. */
  private readonly baseline = computed(() => {
    const i = this.inst();
    const t = this.template();
    return i && t ? currentValues(t, i) : {};
  });
  protected readonly values = linkedSignal(() => this.baseline());
  protected readonly resetKeys = linkedSignal<Record<string, string>, ReadonlySet<string>>({
    source: () => this.baseline(),
    computation: () => new Set<string>(),
  });
  protected readonly errors = computed(() => {
    const t = this.template();
    return t ? validateSettings(t.settings, this.values(), settingLimits(this.settings)) : {};
  });

  protected readonly facts = computed<ZSpecItem[]>(() => {
    const i = this.inst();
    if (!i) {
      return [];
    }
    const F = this.D.fakten;
    const date = (d: Date | undefined) => (d ? formatDateTime(d, this.locale) : this.T.keineAngabe);
    const items: ZSpecItem[] = [
      { term: F.spiel, value: i.templateName || i.templateId },
      { term: F.server, value: i.serverName || i.serverId },
      { term: F.zustand, value: this.state().text },
      { term: F.status, value: this.status().text },
      { term: F.spieler, value: playersText(i), mono: true },
      { term: F.version, value: i.gameVersion || this.T.keineAngabe, mono: true },
      { term: F.build, value: i.installedBuild || this.T.keineAngabe, mono: true },
      { term: F.neuesterBuild, value: i.latestBuild || this.T.keineAngabe, mono: true },
      { term: F.geprueft, value: date(toDate(i.updateCheckedAt)) },
      { term: F.ports, value: portsText(i.ports) || this.T.keineAngabe, mono: true },
      { term: F.angelegt, value: date(toDate(i.createdAt)) },
      { term: F.von, value: i.createdBy || this.T.keineAngabe },
    ];
    return items;
  });

  constructor() {
    if (this.settings.detailRefreshMs > 0) {
      const timer = setInterval(() => {
        if (!this.instance.isLoading() && !this.saving()) {
          this.instance.reload();
        }
      }, this.settings.detailRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
    // A job running for the instance (e.g. after a reload of the page) is shown.
    effect(() => {
      const i = this.inst();
      if (i && isBusy(i) && i.jobId && untracked(() => this.jobId()) === '') {
        untracked(() => this.jobId.set(i.jobId));
      }
    });
  }

  protected errorText(err: unknown): string {
    return gameserversError(err).message;
  }

  private apply(i: GameserverInstance | undefined): void {
    if (i) {
      this.instance.set(i);
    }
  }

  async control(verb: ControlVerb): Promise<void> {
    const i = this.inst();
    if (!i) {
      return;
    }
    this.acting.set(verb);
    try {
      this.apply(await this.api.control(i.id, verb));
      const msg =
        verb === 'start'
          ? this.D.gestartet
          : verb === 'stop'
            ? this.D.gestoppt
            : this.D.neugestartet;
      this.toast.success(msg(i.name));
    } catch (err) {
      this.toast.error(gameserversErrorText(err), { title: this.D.aktionFehler(i.name) });
    } finally {
      this.acting.set('');
    }
  }

  async updateGame(i: GameserverInstance): Promise<void> {
    const ref = this.dialog.open<UpdateGameChoice>(UpdateGameDialog, {
      data: { name: i.name, steam: (this.template()?.steamAppId ?? 0) > 0 },
    });
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice) {
      return;
    }
    try {
      this.jobId.set(await this.api.updateGame(i.id, choice.gameVersion, choice.validate));
      this.toast.success(this.T.update.gestartet(i.name));
      this.instance.reload();
    } catch (err) {
      this.toast.error(gameserversErrorText(err), { title: this.T.update.fehler });
    }
  }

  async remove(i: GameserverInstance): Promise<void> {
    const ref = this.dialog.open<DeleteGameserverChoice>(DeleteGameserverDialog, {
      data: { name: i.name },
    });
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice) {
      return;
    }
    try {
      this.jobId.set(await this.api.remove(i.id, choice.confirmName, choice.removeData));
      this.deleting = true;
      this.toast.success(this.T.loeschen.gestartet(i.name));
      this.instance.reload();
    } catch (err) {
      this.toast.error(gameserversErrorText(err), { title: this.T.loeschen.fehler });
    }
  }

  protected jobFinished(state: JobState): void {
    if (this.deleting && state === JobState.SUCCEEDED) {
      void this.router.navigate(['/gameservers']);
      return;
    }
    this.deleting = false;
    this.instance.reload();
  }

  protected toggleReset(key: string): void {
    this.resetKeys.update((old) => {
      const next = new Set(old);
      if (!next.delete(key)) {
        next.add(key);
      }
      return next;
    });
  }

  async save(event: Event): Promise<void> {
    event.preventDefault();
    const i = this.inst();
    const t = this.template();
    if (!i || !t || Object.keys(this.errors()).length > 0) {
      return;
    }
    const change = settingsChange(t, this.baseline(), this.values(), this.resetKeys());
    if (Object.keys(change.settings).length === 0 && change.resetKeys.length === 0) {
      this.toast.info(this.E.keineAenderung);
      return;
    }
    this.saving.set(true);
    try {
      this.apply(
        await this.api.update({
          id: i.id,
          expectedVersion: i.version,
          settings: change.settings,
          resetKeys: change.resetKeys,
          restart: this.restartAfter(),
        }),
      );
      this.toast.success(this.E.gespeichert);
    } catch (err) {
      this.toast.error(gameserversErrorText(err), { title: this.E.fehler });
    } finally {
      this.saving.set(false);
    }
  }
}
