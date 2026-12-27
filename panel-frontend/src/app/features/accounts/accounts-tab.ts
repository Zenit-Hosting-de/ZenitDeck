import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
} from '@angular/core';
import { FormField, debounce, form, maxLength } from '@angular/forms/signals';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyAction,
  ZEmptyState,
  ZField,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZSortHeader,
  ZTable,
  ZTableContainer,
  ZToast,
  ZToggle,
  ZTooltip,
  type ZSort,
} from 'zenit-ui';
import type { ServerGroup } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerApi } from '../../core/api/server-api';
import { fieldError } from '../../shared/forms';
import { StepUp } from '../../shared/step-up/step-up';
import { AccountsApi } from './accounts-api';
import { accountsError } from './accounts-errors';
import { accountPermissions } from './accounts-permissions';
import { ACCOUNTS_SETTINGS } from './accounts-settings';
import { AuthorizedKeysPanel } from './authorized-keys-panel';
import { DeleteUserDialog, type DeleteUserChoice } from './delete-user-dialog';
import { UserDialog, type UserDialogData, type UserDialogResult } from './user-dialog';
import { filterUserRows, sortUserRows, toUserRows, type UserRow } from './user-rows';
import { TEXTE } from '../../i18n/texte';

/**
 * "Benutzer" tab of the server detail page: the local Linux users of one
 * server (system accounts on demand), with create, edit (shell,
 * description, groups, lock state, sudo right) and delete (typed name,
 * fresh second factor) for admins, and the authorized keys of a user
 * (managed block, foreign entries read-only) below the table.
 *
 * Inputs: `serverId` and `role` of the signed-in user. Hidden actions are a
 * convenience only; the panel enforces the roles anyway.
 */
@Component({
  selector: 'app-accounts-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    AuthorizedKeysPanel,
    FormField,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZField,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZSortHeader,
    ZTable,
    ZTableContainer,
    ZToggle,
    ZTooltip,
  ],
  templateUrl: './accounts-tab.html',
})
export class AccountsTab {
  /** Server whose users are shown. */
  readonly serverId = input.required<string>();
  /** Role of the signed-in user. */
  readonly role = input<Role>(Role.UNSPECIFIED);

  private readonly api = inject(AccountsApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(ACCOUNTS_SETTINGS);

  protected readonly T = TEXTE.accounts;
  protected readonly fieldError = fieldError;
  protected readonly skeletonRows = [0, 1, 2];
  protected readonly can = computed(() => accountPermissions(this.role()));

  protected readonly includeSystem = signal(false);
  protected readonly sort = signal<ZSort | null>(null);
  protected readonly searchModel = signal({ search: '' });
  protected readonly searchForm = form(this.searchModel, (p) => {
    debounce(p.search, 200);
    maxLength(p.search, this.settings.searchMaxLength, {
      message: TEXTE.accounts.sucheZuLang(this.settings.searchMaxLength),
    });
  });

  /** User whose keys are shown below the table. */
  protected readonly keysUser = linkedSignal<string, string | undefined>({
    source: this.serverId,
    computation: () => undefined,
  });
  /** Name of the user an action is running for. */
  protected readonly busyUser = linkedSignal<string, string | undefined>({
    source: this.serverId,
    computation: () => undefined,
  });
  protected readonly creating = linkedSignal<string, boolean>({
    source: this.serverId,
    computation: () => false,
  });

  protected readonly users = resource({
    params: () => ({ serverId: this.serverId(), includeSystem: this.includeSystem() }),
    loader: ({ params, abortSignal }) =>
      this.api.listUsers(params.serverId, params.includeSystem, abortSignal),
  });

  /** The server itself, for its name in dialog titles; failures are tolerated. */
  private readonly server = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.serverApi.getServer(params.serverId, abortSignal),
  });

  protected readonly serverName = computed(() =>
    this.server.hasValue() ? this.server.value().name : this.serverId(),
  );

  private readonly allRows = computed(() =>
    this.users.hasValue() ? toUserRows(this.users.value()) : [],
  );

  protected readonly rows = computed(() => {
    const search = this.searchModel().search;
    const valid = search.length <= this.settings.searchMaxLength;
    return sortUserRows(filterUserRows(this.allRows(), valid ? search : ''), this.sort());
  });

  protected readonly totalCount = computed(() => this.allRows().length);

  protected readonly countText = computed(() =>
    TEXTE.accounts.anzahl(this.rows().length, this.allRows().length),
  );

  protected readonly loadError = computed(() => {
    const err = this.users.error();
    return err ? accountsError(err) : undefined;
  });

  constructor() {
    if (this.settings.tabRefreshMs > 0) {
      const timer = setInterval(() => this.reload(), this.settings.tabRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  protected reload(): void {
    if (!this.users.isLoading()) {
      this.users.reload();
    }
  }

  protected resetSearch(): void {
    this.searchForm().reset({ search: '' });
    this.searchModel.set({ search: '' });
  }

  protected showKeys(row: UserRow): void {
    this.keysUser.set(this.keysUser() === row.name ? undefined : row.name);
  }

  /** Opens the create dialog and creates the user. */
  async create(): Promise<void> {
    const serverId = this.serverId();
    this.creating.set(true);
    const groups = await this.loadGroups(serverId);
    if (serverId !== this.serverId()) {
      return;
    }
    this.creating.set(false);
    const result = await this.openUserDialog({
      mode: 'create',
      serverName: this.serverName(),
      groups,
    });
    if (result?.kind !== 'create' || serverId !== this.serverId()) {
      return;
    }
    const params = result.params;
    this.creating.set(true);
    try {
      await this.stepUp.run(() => this.api.createUser(serverId, params));
      if (serverId !== this.serverId()) {
        return;
      }
      this.toast.success(TEXTE.accounts.angelegt(params.name));
      this.users.reload();
    } catch (err) {
      if (serverId === this.serverId()) {
        this.toast.error(accountsError(err).message, { title: TEXTE.accounts.anlegenFehler });
      }
    } finally {
      if (serverId === this.serverId()) {
        this.creating.set(false);
      }
    }
  }

  /** Opens the edit dialog and sends the changes (modify, then sudo). */
  async edit(row: UserRow): Promise<void> {
    const serverId = this.serverId();
    this.busyUser.set(row.name);
    let reload = false;
    try {
      const groups = await this.loadGroups(serverId);
      if (serverId !== this.serverId()) {
        return;
      }
      const result = await this.openUserDialog({
        mode: 'edit',
        serverName: this.serverName(),
        user: row.user,
        groups,
      });
      if (serverId !== this.serverId()) {
        return;
      }
      if (result === null) {
        this.toast.info(TEXTE.accounts.keineAenderung);
        return;
      }
      if (result?.kind !== 'edit') {
        return;
      }
      reload = true;
      const modify = result.modify;
      if (modify) {
        try {
          await this.stepUp.run(() => this.api.modifyUser(serverId, modify));
        } catch (err) {
          if (serverId === this.serverId()) {
            this.toast.error(accountsError(err).message, { title: TEXTE.accounts.speichernFehler });
          }
          return;
        }
      }
      if (serverId !== this.serverId()) {
        return;
      }
      const sudo = result.sudo;
      if (sudo !== undefined) {
        try {
          await this.stepUp.run(() => this.api.setSudo(serverId, row.name, sudo));
        } catch (err) {
          if (serverId === this.serverId()) {
            this.toast.error(accountsError(err).message, { title: TEXTE.accounts.sudoFehler });
          }
          return;
        }
      }
      if (serverId === this.serverId()) {
        this.toast.success(TEXTE.accounts.gespeichert(row.name));
      }
    } finally {
      if (serverId === this.serverId()) {
        this.busyUser.set(undefined);
        if (reload) {
          this.users.reload();
        }
      }
    }
  }

  /** Asks for the typed name and deletes the user (fresh second factor). */
  async remove(row: UserRow): Promise<void> {
    const serverId = this.serverId();
    const ref = this.dialog.open<DeleteUserChoice>(DeleteUserDialog, { data: { name: row.name } });
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice || serverId !== this.serverId()) {
      return;
    }
    this.busyUser.set(row.name);
    try {
      await this.stepUp.run(() =>
        this.api.deleteUser(serverId, row.name, choice.confirmName, choice.removeHome),
      );
      if (serverId !== this.serverId()) {
        return;
      }
      this.toast.success(TEXTE.accounts.geloescht(row.name));
      if (this.keysUser() === row.name) {
        this.keysUser.set(undefined);
      }
      this.users.reload();
    } catch (err) {
      if (serverId === this.serverId()) {
        this.toast.error(accountsError(err).message, { title: TEXTE.accounts.loeschenFehler });
      }
    } finally {
      if (serverId === this.serverId()) {
        this.busyUser.set(undefined);
      }
    }
  }

  /** The key count of a user changed: reload the list quietly. */
  protected keysChanged(): void {
    this.reload();
  }

  private async openUserDialog(data: UserDialogData): Promise<UserDialogResult | null | undefined> {
    const ref = this.dialog.open<UserDialogResult | null>(UserDialog, { data });
    return firstValueFrom(ref.closed, { defaultValue: undefined });
  }

  /** All groups of the server (system groups included: sudo, docker, adm …); `undefined` on failure. */
  private async loadGroups(serverId: string): Promise<ServerGroup[] | undefined> {
    try {
      return await this.api.listGroups(serverId, true);
    } catch {
      return undefined;
    }
  }
}
