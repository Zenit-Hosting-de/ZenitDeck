import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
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
  ZToggle,
  ZTooltip,
} from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { apiError, apiErrorText } from '../rollouts/api-errors';
import { toTokenRows, type TokenRow } from './k8s-view';
import { KubernetesApi } from './kubernetes-api';
import { TEXTE } from '../../i18n/texte';

let nextId = 0;

/**
 * Panel "Meine kubeconfig-Tokens": the caller's kubeconfig tokens (of one
 * cluster when `clusterId` is set) with state, expiry, last use and a revoke
 * action behind a confirmation. Admins can switch to the tokens of all
 * users; everybody can show revoked and expired tokens. Every change of
 * `reloadKey` loads the list again.
 */
@Component({
  selector: 'app-k8s-kubeconfig-tokens',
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
    ZToggle,
    ZTooltip,
  ],
  template: `
    <z-panel [title]="title()" headingLevel="2" flush [busy]="tokens.isLoading()">
      <ng-container zPanelActions>
        @if (isAdmin()) {
          <div class="z-cluster">
            <z-toggle [ariaLabelledby]="id + '-all'" [(checked)]="allUsers" />
            <span [id]="id + '-all'" class="body-sm">{{ T.alleBenutzer }}</span>
          </div>
        }
        <div class="z-cluster">
          <z-toggle [ariaLabelledby]="id + '-ended'" [(checked)]="includeEnded" />
          <span [id]="id + '-ended'" class="body-sm">{{ T.beendeteZeigen }}</span>
        </div>
        <button
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="K.neuLaden"
          [zTooltip]="K.neuLaden"
          (click)="tokens.reload()"
        >
          <z-icon name="refresh" />
        </button>
      </ng-container>

      @if (tokens.error(); as err) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="tokens.reload()">
            {{ K.erneutLaden }}
          </button>
        </z-alert>
      } @else if (tokens.isLoading() && !tokens.hasValue()) {
        <div class="z-stack" style="padding: var(--space-4)" [attr.aria-label]="T.laedt">
          <z-skeleton width="60%" />
          <z-skeleton width="40%" />
        </div>
      } @else if (rows().length === 0) {
        <z-empty-state [title]="T.leerTitel">{{ T.leerText }}</z-empty-state>
      } @else {
        <z-table-container [ariaLabel]="T.region">
          <table zTable>
            <thead>
              <tr>
                <th>{{ T.spalten.name }}</th>
                @if (showUser()) {
                  <th>{{ T.spalten.benutzer }}</th>
                }
                @if (!clusterId()) {
                  <th>{{ T.spalten.cluster }}</th>
                }
                <th>{{ T.spalten.status }}</th>
                <th zNum>{{ T.spalten.erstellt }}</th>
                <th zNum>{{ T.spalten.ablauf }}</th>
                <th>{{ T.spalten.genutzt }}</th>
                <th>
                  <span class="z-visually-hidden">{{ T.spalten.aktionen }}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              @for (row of rows(); track row.id) {
                <tr data-testid="token-row">
                  <td>{{ row.name }}</td>
                  @if (showUser()) {
                    <td class="mono-sm">{{ row.username }}</td>
                  }
                  @if (!clusterId()) {
                    <td>
                      <a [routerLink]="['/kubernetes', row.clusterId]">{{ row.clusterName }}</a>
                    </td>
                  }
                  <td>
                    <z-badge [status]="row.status.badge" dot>{{ row.status.text }}</z-badge>
                  </td>
                  <td zNum>{{ row.created }}</td>
                  <td zNum [zTooltip]="row.expiresRelative">{{ row.expires }}</td>
                  <td>{{ row.lastUsed }}</td>
                  <td>
                    @if (row.revocable) {
                      <button
                        zBtn="ghost"
                        size="sm"
                        type="button"
                        [attr.aria-label]="T.widerrufenLabel(row.name)"
                        (click)="revoke(row)"
                      >
                        {{ T.widerrufen }}
                      </button>
                    }
                  </td>
                </tr>
              }
            </tbody>
          </table>
        </z-table-container>
      }
    </z-panel>
  `,
})
export class KubeconfigTokens {
  /** Only tokens of this cluster; empty: all clusters. */
  readonly clusterId = input('');
  /** Changing the value loads the list again (e.g. after a new kubeconfig). */
  readonly reloadKey = input(0);

  private readonly api = inject(KubernetesApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly isAdmin = inject(Session).isAdmin;

  protected readonly K = TEXTE.kubernetes;
  protected readonly T = TEXTE.kubernetes.tokens;
  protected readonly id = `k8s-tokens-${nextId++}`;
  protected readonly allUsers = signal(false);
  protected readonly includeEnded = signal(false);
  protected readonly showUser = computed(() => this.isAdmin() && this.allUsers());
  protected readonly title = computed(() => (this.showUser() ? this.T.titelAlle : this.T.titel));

  protected readonly tokens = resource({
    params: () => ({
      clusterId: this.clusterId(),
      allUsers: this.showUser(),
      includeEnded: this.includeEnded(),
      key: this.reloadKey(),
    }),
    loader: ({ params, abortSignal }) => this.api.listTokens(params, abortSignal),
  });

  protected readonly rows = computed(() =>
    toTokenRows(this.tokens.hasValue() ? this.tokens.value() : [], new Date(), this.locale),
  );

  protected errorText(err: unknown): string {
    return apiError(err).message;
  }

  protected async revoke(row: TokenRow): Promise<void> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.widerrufenTitel(row.name),
        body: this.T.widerrufenText,
        confirmLabel: this.T.widerrufenBestaetigen,
        cancelLabel: TEXTE.kubernetes.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    try {
      await this.api.revokeToken(row.id);
      this.toast.success(this.T.widerrufenOk(row.name));
      this.tokens.reload();
    } catch (err) {
      this.toast.error(apiErrorText(err), { title: this.T.widerrufenFehler });
    }
  }
}
