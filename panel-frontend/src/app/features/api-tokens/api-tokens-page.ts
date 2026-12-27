import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, resource, signal } from '@angular/core';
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
  ZPageHeader,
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
import { onVisibleInterval } from '../../core/visibility';
import { TEXTE } from '../../i18n/texte';
import { apiErrorText } from '../rollouts/api-errors';
import { ApiTokensApi } from './api-tokens-api';
import { API_TOKENS_SETTINGS } from './api-tokens-settings';
import { CreateTokenDialog } from './create-token-dialog';
import { toTokenRows, type TokenRow } from './token-model';

/**
 * Page "API-Tokens" (`/api-tokens`, ARCHITECTURE.md 2.6, SECURITY.md 4.5):
 * the personal tokens of the signed-in user (admins can switch to the tokens
 * of all users), with role, "dangerous" badge, expiry and last use. Every
 * role may create and revoke its own tokens; revoking needs a confirmation.
 */
@Component({
  selector: 'app-api-tokens-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZToggle,
    ZTooltip,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="T.seitenUntertitel">
        <button zBtn="primary" type="button" data-testid="api-token-create" (click)="create()">
          <z-icon name="add" />{{ T.anlegen }}
        </button>
      </z-page-header>

      @if (loadError(); as error) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehlerTitel">
          {{ error }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="reload()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }

      <z-panel
        [title]="T.panelTitel"
        headingLevel="2"
        [flush]="rows().length > 0"
        [busy]="tokens.isLoading()"
        [attr.aria-label]="tokens.isLoading() ? T.laedt : null"
      >
        <ng-container zPanelActions>
          @if (isAdmin()) {
            <div class="z-cluster">
              <z-toggle ariaLabelledby="api-tokens-all-label" [(checked)]="allUsers" />
              <span id="api-tokens-all-label" class="body-sm">{{ T.alleBenutzer }}</span>
            </div>
          }
          <div class="z-cluster">
            <z-toggle ariaLabelledby="api-tokens-ended-label" [(checked)]="includeEnded" />
            <span id="api-tokens-ended-label" class="body-sm">{{ T.beendeteZeigen }}</span>
          </div>
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="T.neuLaden"
            [zTooltip]="T.neuLaden"
            (click)="reload()"
          >
            <z-icon name="refresh" />
          </button>
        </ng-container>

        @if (tokens.isLoading() && !tokens.hasValue()) {
          <div class="z-stack" style="padding: var(--space-4)">
            <z-skeleton width="60%" />
            <z-skeleton width="40%" />
          </div>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="T.tabelleRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ T.spalten.name }}</th>
                  @if (allUsers() && isAdmin()) {
                    <th>{{ T.spalten.benutzer }}</th>
                  }
                  <th>{{ T.spalten.rolle }}</th>
                  <th>{{ T.spalten.zustand }}</th>
                  <th>{{ T.spalten.ablauf }}</th>
                  <th>{{ T.spalten.zuletzt }}</th>
                  <th>
                    <span class="z-visually-hidden">{{ T.spalten.aktionen }}</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.id) {
                  <tr data-testid="api-token-row">
                    <td>
                      <span data-testid="api-token-name">{{ row.name }}</span>
                      <span class="caption z-subtle z-mono"> · {{ row.prefix }}…</span>
                    </td>
                    @if (allUsers() && isAdmin()) {
                      <td>{{ row.username }}</td>
                    }
                    <td>
                      <div class="z-cluster">
                        {{ row.role }}
                        @if (row.dangerous) {
                          <z-badge
                            status="warning"
                            data-testid="api-token-dangerous-badge"
                            [zTooltip]="T.gefaehrlichTooltip"
                            >{{ T.gefaehrlich }}</z-badge
                          >
                        }
                      </div>
                    </td>
                    <td>
                      <z-badge [status]="row.stateStatus" dot data-testid="api-token-state">{{
                        row.stateText
                      }}</z-badge>
                    </td>
                    <td>{{ row.expires }}</td>
                    <td>{{ row.lastUsed }}</td>
                    <td>
                      @if (row.revocable) {
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="T.widerrufenAktion(row.name)"
                          [zTooltip]="T.widerrufenAktion(row.name)"
                          [loading]="busy() === row.id"
                          (click)="revoke(row)"
                        >
                          <z-icon name="block" />
                        </button>
                      }
                    </td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        } @else if (tokens.hasValue()) {
          <z-empty-state icon="key" [title]="T.leerTitel">
            {{ T.leerText }}
            <button zEmptyAction zBtn="secondary" type="button" (click)="create()">
              {{ T.leerAnlegen }}
            </button>
          </z-empty-state>
        }
      </z-panel>
    </div>
  `,
})
export class ApiTokensPage {
  private readonly api = inject(ApiTokensApi);
  private readonly session = inject(Session);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(API_TOKENS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.apiTokens;
  protected readonly isAdmin = this.session.isAdmin;
  protected readonly includeEnded = signal(false);
  protected readonly allUsers = signal(false);
  /** Id of the token a revoke is running for. */
  protected readonly busy = signal<string | undefined>(undefined);
  private readonly now = signal(new Date());

  protected readonly tokens = resource({
    params: () => ({
      includeEnded: this.includeEnded(),
      allUsers: this.allUsers() && this.isAdmin(),
    }),
    loader: ({ params, abortSignal }) => this.api.list(params, abortSignal),
  });

  protected readonly rows = computed<TokenRow[]>(() =>
    this.tokens.hasValue()
      ? toTokenRows(this.tokens.value(), this.now(), this.settings, this.locale)
      : [],
  );
  protected readonly loadError = computed(() => {
    const err = this.tokens.error();
    return err ? apiErrorText(err) : '';
  });

  constructor() {
    onVisibleInterval(this.settings.refreshMs, () => this.reload(), {
      destroyRef: inject(DestroyRef),
    });
  }

  protected reload(): void {
    this.now.set(new Date());
    if (!this.tokens.isLoading()) {
      this.tokens.reload();
    }
  }

  /** Opens the create dialog; reloads once a token was created. */
  protected async create(): Promise<void> {
    const ref = this.dialog.open<boolean>(CreateTokenDialog);
    const created = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (created) {
      this.reload();
    }
  }

  /** Revokes a token after a confirmation. */
  protected async revoke(row: TokenRow): Promise<void> {
    const W = this.T.widerrufen;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: W.titel(row.name),
        body: W.text,
        confirmLabel: W.bestaetigen,
        cancelLabel: W.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.busy.set(row.id);
    try {
      await this.api.revoke(row.id);
      this.toast.success(W.erfolg(row.name));
      this.reload();
    } catch (err) {
      this.toast.error(apiErrorText(err), { title: W.fehler });
    } finally {
      this.busy.set(undefined);
    }
  }
}
