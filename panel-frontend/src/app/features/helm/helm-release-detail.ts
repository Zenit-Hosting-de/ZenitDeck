import { ChangeDetectionStrategy, Component, computed, inject, input, output, resource, signal } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZSpecList,
  ZTabGroup,
  ZTabPanel,
  ZTable,
  ZTableContainer,
  ZToast,
  type ZSpecItem,
} from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { GetHelmReleaseResponse } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { SessionStore } from '../../core/auth/session-store';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { HelmApi, type ReleaseRef } from './helm-api';
import { helmError, helmErrorText } from './helm-errors';
import { HelmJobDialog, type HelmJobDialogData } from './helm-job-dialog';
import { isPending, releaseStatusView } from './helm-view';
import {
  RollbackDialog,
  type RollbackDialogData,
  type RollbackDialogResult,
} from './rollback-dialog';
import { UninstallDialog, type UninstallDialogResult } from './uninstall-dialog';
import { HelmUpgradePanel } from './upgrade-panel';
import { TEXTE } from '../../i18n/texte';

/** Facts of a release. */
export function releaseFacts(r: GetHelmReleaseResponse, locale: string): ZSpecItem[] {
  const F = TEXTE.helm.release.fakten;
  const rel = r.release;
  if (!rel) {
    return [];
  }
  const date = (ts: Parameters<typeof toDate>[0]) => {
    const d = toDate(ts);
    return d ? formatDateTime(d, locale) : TEXTE.helm.unbekannt;
  };
  const items: ZSpecItem[] = [
    { term: F.namespace, value: rel.namespace, mono: true },
    { term: F.status, value: releaseStatusView(rel.status).text },
    { term: F.revision, value: String(rel.revision), mono: true },
    { term: F.chart, value: `${rel.chart}-${rel.chartVersion}`, mono: true },
  ];
  if (rel.appVersion) {
    items.push({ term: F.appVersion, value: rel.appVersion, mono: true });
  }
  items.push({ term: F.erstmals, value: date(rel.firstDeployedAt) });
  items.push({ term: F.zuletzt, value: date(rel.lastDeployedAt) });
  if (rel.description) {
    items.push({ term: F.beschreibung, value: rel.description });
  }
  return items;
}

/**
 * Detail of a Helm release (inline in the tab "Helm"): facts and notes,
 * values (key paths always, the YAML only on request, audited), manifest
 * (Secret data redacted by the panel), history with rollback, upgrade and
 * uninstall (typed name). Writes run as jobs with live progress.
 */
@Component({
  selector: 'app-helm-release-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    HelmUpgradePanel,
    PhCodeEditor,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZSpecList,
    ZTabGroup,
    ZTabPanel,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      <div class="z-cluster">
        <button zBtn="ghost" size="sm" type="button" (click)="back.emit()">
          <z-icon name="arrow_back" />{{ T.zurueck }}
        </button>
      </div>
      @if (loadError(); as e) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="info.reload()">
            {{ TH.erneutLaden }}
          </button>
        </z-alert>
      }
      @if (pending()) {
        <z-alert status="info" icon="hourglass_empty">{{ T.laeuft }}</z-alert>
      }
      <z-panel [title]="name()" titleMono headingLevel="3" [busy]="info.isLoading()">
        <ng-container zPanelActions>
          @if (status(); as s) {
            <z-badge [status]="s.badge" dot data-testid="helm-release-status">{{ s.text }}</z-badge>
          }
          @if (canChange() && info.hasValue()) {
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              [disabled]="pending()"
              (click)="upgrading.set(true)"
            >
              <z-icon name="upgrade" />{{ T.upgrade }}
            </button>
            <button
              zBtn="danger"
              size="sm"
              type="button"
              [disabled]="pending()"
              (click)="uninstall()"
            >
              <z-icon name="delete" />{{ T.deinstallieren }}
            </button>
          }
        </ng-container>
        @if (info.hasValue()) {
          <z-spec-list [items]="facts()" />
        } @else if (info.isLoading()) {
          <z-skeleton width="50%" />
        }
      </z-panel>

      @if (upgrading() && info.hasValue() && info.value().release; as rel) {
        <app-helm-upgrade-panel
          [release]="ref()"
          [chart]="rel.chart"
          [currentVersion]="rel.chartVersion"
          [repositoryId]="info.value().repositoryId"
          (started)="afterUpgrade($event)"
          (canceled)="upgrading.set(false)"
        />
      }

      @if (info.hasValue()) {
        @let r = info.value();
        <z-tab-group [ariaLabel]="T.ansichten" [(value)]="tab">
          <z-tab-panel value="overview" [label]="T.tabs.uebersicht">
            <app-ph-code-editor
              readonly
              language="text"
              [label]="T.hinweise"
              [value]="r.notes"
              [emptyText]="T.hinweiseLeer"
            />
          </z-tab-panel>
          <z-tab-panel value="values" [label]="T.tabs.werte">
            <div class="z-stack">
              @if (r.valuesKeys.length === 0) {
                <p class="body-sm z-muted">{{ T.werteKeine }}</p>
              } @else {
                <div class="z-stack">
                  <span class="title-sm">{{ T.werteSchluessel }}</span>
                  <p class="mono-sm" data-testid="helm-values-keys">
                    {{ r.valuesKeys.join(', ') }}
                  </p>
                </div>
                @if (values() === undefined) {
                  @if (canReadValues()) {
                    <div class="z-cluster">
                      <button
                        zBtn="secondary"
                        size="sm"
                        type="button"
                        [loading]="loadingValues()"
                        (click)="showValues()"
                      >
                        <z-icon name="visibility" />{{ T.werteLaden }}
                      </button>
                      <span class="caption z-subtle">{{ T.werteHinweis }}</span>
                    </div>
                  }
                } @else {
                  <app-ph-code-editor readonly [label]="T.werte(name())" [value]="values() ?? ''" />
                }
              }
            </div>
          </z-tab-panel>
          <z-tab-panel value="manifest" [label]="T.tabs.manifest">
            @if (r.manifestTruncated) {
              <p class="caption z-subtle">{{ T.manifestGekuerzt }}</p>
            }
            <app-ph-code-editor
              readonly
              [label]="T.manifest(name())"
              [value]="r.manifest"
              [emptyText]="T.manifestLeer"
            />
          </z-tab-panel>
          <z-tab-panel value="history" [label]="T.tabs.verlauf">
            <z-table-container [ariaLabel]="T.verlaufRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ T.verlaufSpalten.revision }}</th>
                    <th>{{ T.verlaufSpalten.status }}</th>
                    <th>{{ T.verlaufSpalten.chart }}</th>
                    <th>{{ T.verlaufSpalten.appVersion }}</th>
                    <th>{{ T.verlaufSpalten.zeit }}</th>
                    <th>{{ T.verlaufSpalten.beschreibung }}</th>
                    <th>
                      <span class="z-visually-hidden">{{ TR.spalten.status }}</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  @for (h of history(); track h.revision) {
                    <tr data-testid="helm-history-row">
                      <td class="mono-sm">{{ h.revision }}</td>
                      <td>
                        <z-badge [status]="h.status.badge" dot>{{ h.status.text }}</z-badge>
                      </td>
                      <td class="mono-sm">{{ h.chart }}</td>
                      <td class="mono-sm">{{ h.appVersion }}</td>
                      <td>{{ h.time }}</td>
                      <td>{{ h.description }}</td>
                      <td>
                        @if (h.current) {
                          <z-badge>{{ T.aktuell }}</z-badge>
                        } @else if (canChange() && !pending()) {
                          <button
                            zBtn="secondary"
                            size="sm"
                            type="button"
                            [attr.aria-label]="T.rollbackLabel(h.revision)"
                            (click)="rollback(h.revision)"
                          >
                            <z-icon name="history" />{{ T.rollback }}
                          </button>
                        }
                      </td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          </z-tab-panel>
        </z-tab-group>
      }
    </div>
  `,
})
export class HelmReleaseDetail {
  readonly clusterId = input.required<string>();
  readonly namespace = input.required<string>();
  readonly name = input.required<string>();
  /** True if the user may change releases (operator, cluster not readonly). */
  readonly canChange = input(false);
  /** Back to the list (also after an uninstall). */
  readonly back = output<void>();

  private readonly api = inject(HelmApi);
  private readonly dialog = inject(ZDialog);
  private readonly session = inject(SessionStore);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly canReadValues = computed(
    () => (this.session.user()?.role ?? Role.UNSPECIFIED) >= Role.ADMIN,
  );

  protected readonly T = TEXTE.helm.release;
  protected readonly TR = TEXTE.helm.releases;
  protected readonly TH = TEXTE.helm;
  protected readonly tab = signal('overview');
  protected readonly upgrading = signal(false);
  protected readonly values = signal<string | undefined>(undefined);
  protected readonly loadingValues = signal(false);

  protected readonly ref = computed<ReleaseRef>(() => ({
    clusterId: this.clusterId(),
    namespace: this.namespace(),
    name: this.name(),
  }));
  protected readonly info = resource({
    params: () => this.ref(),
    loader: ({ params, abortSignal }) => this.api.getRelease(params, 0, false, abortSignal),
  });

  protected readonly facts = computed(() =>
    this.info.hasValue() ? releaseFacts(this.info.value(), this.locale) : [],
  );
  protected readonly status = computed(() => {
    const rel = this.info.hasValue() ? this.info.value().release : undefined;
    return rel ? releaseStatusView(rel.status) : undefined;
  });
  protected readonly pending = computed(() => {
    const rel = this.info.hasValue() ? this.info.value().release : undefined;
    return rel ? isPending(rel.status) : false;
  });
  protected readonly history = computed(() => {
    if (!this.info.hasValue()) {
      return [];
    }
    const current = this.info.value().release?.revision ?? 0;
    return this.info.value().history.map((h) => {
      const time = toDate(h.updatedAt);
      return {
        revision: h.revision,
        status: releaseStatusView(h.status),
        chart: `${h.chart}-${h.chartVersion}`,
        appVersion: h.appVersion,
        time: time ? formatDateTime(time, this.locale) : TEXTE.helm.unbekannt,
        description: h.description,
        current: h.revision === current,
      };
    });
  });
  protected readonly loadError = computed(() => {
    const err = this.info.error();
    return err ? helmError(err) : undefined;
  });

  async showValues(): Promise<void> {
    if (!this.canReadValues()) {
      return;
    }
    this.loadingValues.set(true);
    try {
      const res = await this.stepUp.run(() => this.api.getRelease(this.ref(), 0, true));
      this.values.set(res.valuesYaml);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(helmErrorText(err), { title: this.T.werteFehler });
      }
    } finally {
      this.loadingValues.set(false);
    }
  }

  async rollback(revision: number): Promise<void> {
    const ref = this.dialog.open<RollbackDialogResult, RollbackDialogData>(RollbackDialog, {
      data: { release: this.ref(), revision },
    });
    const jobId = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (jobId) {
      this.toast.success(TEXTE.helm.rollback.gestartet(this.name()));
      await this.watch('helm.rollback', jobId);
      this.info.reload();
    }
  }

  async uninstall(): Promise<void> {
    const ref = this.dialog.open<UninstallDialogResult, ReleaseRef>(UninstallDialog, {
      data: this.ref(),
    });
    const jobId = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (jobId) {
      this.toast.success(TEXTE.helm.uninstall.gestartet(this.name()));
      await this.watch('helm.uninstall', jobId);
      this.back.emit();
    }
  }

  async afterUpgrade(jobId: string): Promise<void> {
    this.upgrading.set(false);
    await this.watch('helm.upgrade', jobId);
    this.values.set(undefined);
    this.info.reload();
  }

  private async watch(kind: string, jobId: string): Promise<void> {
    const ref = this.dialog.open<unknown, HelmJobDialogData>(HelmJobDialog, {
      data: { title: TEXTE.updates.auftragArten[kind] ?? kind, jobId },
    });
    await firstValueFrom(ref.closed, { defaultValue: undefined });
  }
}
