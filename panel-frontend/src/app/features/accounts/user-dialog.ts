import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZOptionGroup,
  ZSelect,
  ZToggle,
  type ZOption,
} from 'zenit-ui';
import type { ServerGroup, ServerUser, SudoMode } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { fieldError } from '../../shared/forms';
import type { CreateUserParams, ModifyUserParams } from './accounts-api';
import { ACCOUNTS_SETTINGS, type AccountsSettings } from './accounts-settings';
import {
  commentError,
  groupChanges,
  sudoToValue,
  uidError,
  valueToSudo,
  type SudoValue,
} from './user-rows';
import { TEXTE } from '../../i18n/texte';

/** What the create/edit dialog needs. */
export interface UserDialogData {
  readonly mode: 'create' | 'edit';
  readonly serverName: string;
  /** The user to edit (mode `edit`). */
  readonly user?: ServerUser;
  /** Groups of the server; `undefined` if they could not be loaded. */
  readonly groups: readonly ServerGroup[] | undefined;
}

/** Form model of the dialog. */
export interface UserModel {
  name: string;
  /** Fixed uid as text; empty = automatic. */
  uid: string;
  comment: string;
  /** Empty = system default (create only). */
  shell: string;
  groups: string[];
  createHome: boolean;
  sudo: SudoValue;
  locked: boolean;
}

/** What the dialog closes with; `undefined` when it was dismissed. */
export type UserDialogResult =
  | { readonly kind: 'create'; readonly params: CreateUserParams }
  | {
      readonly kind: 'edit';
      /** Changes for ModifyServerUser; `undefined` when nothing but sudo changed. */
      readonly modify?: ModifyUserParams;
      /** New sudo mode; `undefined` when unchanged. */
      readonly sudo?: SudoMode;
    };

/** Initial model for `data`. */
export function initialUserModel(data: UserDialogData): UserModel {
  const u = data.user;
  return {
    name: u?.name ?? '',
    uid: '',
    comment: u?.comment ?? '',
    shell: u?.shell ?? '',
    groups: [...(u?.groups ?? [])],
    createHome: true,
    sudo: u ? sudoToValue(u.sudo) : 'none',
    locked: u?.locked ?? false,
  };
}

/**
 * Converts the form model into the result. For `edit` only changed fields
 * are sent; group changes are left out when the groups could not be loaded.
 * Returns `undefined` when an edit changes nothing.
 */
export function toUserDialogResult(
  model: UserModel,
  data: UserDialogData,
): UserDialogResult | undefined {
  if (data.mode === 'create' || !data.user) {
    const uid = model.uid.trim();
    return {
      kind: 'create',
      params: {
        name: model.name.trim(),
        uid: uid ? Number(uid) : undefined,
        shell: model.shell,
        comment: model.comment,
        groups: [...model.groups].sort(),
        createHome: model.createHome,
        sudo: valueToSudo(model.sudo),
      },
    };
  }
  const u = data.user;
  const changes =
    data.groups === undefined ? { add: [], remove: [] } : groupChanges(u.groups, model.groups);
  const modify: ModifyUserParams = {
    name: u.name,
    shell: model.shell !== u.shell ? model.shell : undefined,
    comment: model.comment !== u.comment ? model.comment : undefined,
    locked: model.locked !== u.locked ? model.locked : undefined,
    addGroups: changes.add,
    removeGroups: changes.remove,
  };
  const modified =
    modify.shell !== undefined ||
    modify.comment !== undefined ||
    modify.locked !== undefined ||
    modify.addGroups.length > 0 ||
    modify.removeGroups.length > 0;
  const sudo = valueToSudo(model.sudo);
  const sudoChanged = sudo !== u.sudo;
  if (!modified && !sudoChanged) {
    return undefined;
  }
  return {
    kind: 'edit',
    modify: modified ? modify : undefined,
    sudo: sudoChanged ? sudo : undefined,
  };
}

/** Shell options: the allowed shells, plus the current shell if it is not among them. */
export function shellOptions(settings: AccountsSettings, current: string): string[] {
  const shells = [...settings.allowedShells];
  if (current && !shells.includes(current)) {
    shells.unshift(current);
  }
  return shells;
}

/**
 * Dialog "Benutzer anlegen" / "Benutzer bearbeiten": name, uid and home
 * directory (create only), description, login shell, supplementary groups
 * (filterable checkbox list), managed sudo right and lock state (edit only).
 * Closes with a {@link UserDialogResult}; the caller sends the requests.
 */
@Component({
  selector: 'app-user-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZOptionGroup,
    ZSelect,
    ZToggle,
  ],
  template: `
    <z-dialog [title]="title">
      <form id="user-form" class="z-stack" novalidate (submit)="confirm($event)">
        @if (isCreate) {
          <z-field
            [label]="D.name"
            for="user-name"
            [hint]="D.nameHinweis"
            [error]="fieldError(userForm.name())"
          >
            <input
              zInput
              mono
              id="user-name"
              autocomplete="off"
              spellcheck="false"
              [formField]="userForm.name"
            />
          </z-field>
          <z-field
            [label]="D.uid"
            for="user-uid"
            [hint]="D.uidHinweis(settings.minUid, settings.maxUid)"
            [error]="fieldError(userForm.uid())"
          >
            <input
              zInput
              mono
              id="user-uid"
              inputmode="numeric"
              autocomplete="off"
              [formField]="userForm.uid"
            />
          </z-field>
        }
        <z-field
          [label]="D.kommentar"
          for="user-comment"
          [hint]="D.kommentarHinweis"
          [error]="fieldError(userForm.comment())"
        >
          <input zInput id="user-comment" autocomplete="off" [formField]="userForm.comment" />
        </z-field>
        <z-field [label]="D.shell" for="user-shell" [hint]="D.shellHinweis">
          <z-select>
            <select id="user-shell" [formField]="userForm.shell">
              @if (isCreate) {
                <option value="">{{ D.shellStandard }}</option>
              }
              @for (shell of shells; track shell) {
                <option [value]="shell">{{ shell }}</option>
              }
            </select>
          </z-select>
        </z-field>
        @if (isCreate) {
          <z-checkbox [formField]="userForm.createHome">{{ D.homeAnlegen }}</z-checkbox>
        }

        <fieldset class="z-stack" aria-describedby="user-groups-error">
          <legend class="title-sm">{{ D.gruppen }}</legend>
          @if (data.groups === undefined) {
            <z-alert status="warning" icon="warning">{{ D.gruppenFehler }}</z-alert>
          } @else if (data.groups.length === 0) {
            <p class="body-sm z-muted">{{ D.gruppenLeer }}</p>
          } @else {
            <z-field [label]="D.gruppenFilter" for="user-group-filter">
              <input
                zInput
                size="sm"
                mono
                id="user-group-filter"
                type="search"
                autocomplete="off"
                spellcheck="false"
                [value]="groupFilter()"
                (input)="groupFilter.set($any($event.target).value)"
              />
            </z-field>
            <span class="caption z-subtle" data-testid="groups-selected">{{
              D.gruppenGewaehlt(model().groups.length)
            }}</span>
            @for (group of visibleGroups(); track group) {
              <z-checkbox
                [checked]="model().groups.includes(group)"
                (checkedChange)="toggleGroup(group, $event)"
                >{{ group }}</z-checkbox
              >
            } @empty {
              <p class="body-sm z-muted">{{ D.gruppenKeinTreffer }}</p>
            }
          }
          @if (groupsError(); as message) {
            <span class="z-field__error" id="user-groups-error" role="alert">{{ message }}</span>
          }
        </fieldset>

        <z-option-group
          [legend]="D.sudo"
          [hint]="D.sudoHinweis"
          [options]="sudoOptions"
          [formField]="userForm.sudo"
        />
        @if (model().sudo === 'nopasswd') {
          <z-alert status="warning" icon="warning">{{ D.sudoWarnung }}</z-alert>
        }

        @if (!isCreate) {
          <div class="z-cluster">
            <z-toggle
              [formField]="userForm.locked"
              ariaLabelledby="user-locked-label"
              ariaDescribedby="user-locked-hint"
            />
            <div>
              <span id="user-locked-label" class="body">{{ D.gesperrt }}</span>
              <p id="user-locked-hint" class="caption z-subtle">{{ D.gesperrtHinweis }}</p>
            </div>
          </div>
        }
        <p class="caption z-subtle">{{ D.zweiterFaktor }}</p>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ D.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="user-form">
          {{ isCreate ? D.anlegen : D.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class UserDialog {
  protected readonly ref = inject<DialogRef<UserDialogResult | null>>(DialogRef);
  protected readonly data = inject<UserDialogData>(DIALOG_DATA);
  protected readonly settings = inject(ACCOUNTS_SETTINGS);

  protected readonly D = TEXTE.accounts.dialog;
  protected readonly fieldError = fieldError;
  protected readonly isCreate = this.data.mode === 'create';
  protected readonly title = this.isCreate
    ? this.D.titelAnlegen(this.data.serverName)
    : this.D.titelBearbeiten(this.data.user?.name ?? '');
  protected readonly shells = shellOptions(this.settings, this.data.user?.shell ?? '');
  protected readonly sudoOptions: ZOption<SudoValue>[] = (
    ['none', 'password', 'nopasswd'] as const
  ).map((value) => ({
    value,
    title: TEXTE.accounts.sudo[value],
    description: this.D.sudoBeschreibung[value],
  }));

  private readonly namePattern = new RegExp(this.settings.userNamePattern);
  protected readonly groupFilter = signal('');
  protected readonly model = signal<UserModel>(initialUserModel(this.data));

  protected readonly userForm = form(this.model, (p) => {
    validate(p.name, ({ value }) => {
      if (!this.isCreate) {
        return undefined;
      }
      const name = value().trim();
      if (!name) {
        return { kind: 'required', message: TEXTE.accounts.validierung.nameFehlt };
      }
      return this.namePattern.test(name)
        ? undefined
        : { kind: 'pattern', message: TEXTE.accounts.validierung.nameFormat };
    });
    validate(p.uid, ({ value }) => {
      const message = this.isCreate
        ? uidError(value(), this.settings.minUid, this.settings.maxUid)
        : '';
      return message ? { kind: 'uid', message } : undefined;
    });
    validate(p.comment, ({ value }) => {
      const message = commentError(value(), this.settings.commentMaxBytes);
      return message ? { kind: 'comment', message } : undefined;
    });
  });

  /** All group names, sorted, filtered by the filter text. */
  protected readonly visibleGroups = computed(() => {
    const q = this.groupFilter().trim().toLowerCase();
    return (this.data.groups ?? [])
      .map((g) => g.name)
      .sort((a, b) => a.localeCompare(b))
      .filter((name) => !q || name.includes(q));
  });

  protected readonly groupsError = computed(() =>
    this.model().groups.length > this.settings.maxGroupsPerUser
      ? this.D.gruppenZuViele(this.settings.maxGroupsPerUser)
      : '',
  );

  protected toggleGroup(group: string, checked: boolean): void {
    this.model.update((m) => {
      const groups = m.groups.filter((g) => g !== group);
      if (checked) {
        groups.push(group);
      }
      return { ...m, groups };
    });
  }

  protected confirm(event: Event): void {
    event.preventDefault();
    if (this.groupsError()) {
      return;
    }
    void submit(this.userForm, async () => {
      this.ref.close(toUserDialogResult(this.model(), this.data) ?? null);
    });
  }
}
