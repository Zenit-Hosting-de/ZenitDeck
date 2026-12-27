import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZOptionGroup,
  ZToast,
  type ZOption,
} from 'zenit-ui';
import type { HelmRepository } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { HelmApi, type Credentials } from './helm-api';
import { helmError, type HelmErrorView } from './helm-errors';
import { HELM_SETTINGS } from './helm-settings';
import { repositoryUrlProblem } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link RepositoryDialog}. */
export interface RepositoryDialogData {
  /** Set: edit this repository; unset: add one. */
  readonly repository?: HelmRepository;
  readonly ociEnabled: boolean;
  readonly httpAllowed: boolean;
}

/** Result: the saved repository, or undefined when cancelled. */
export type RepositoryDialogResult = HelmRepository | undefined;

/**
 * Dialog "Repository hinzufügen" / "Repository bearbeiten" (admins): name,
 * kind (HTTP index or OCI registry), URL and optional basic auth
 * credentials. Credentials are write-only: editing shows only the user name
 * and keeps the stored password unless a new one is given or "remove" is
 * chosen. Everything is validated here and again by the panel.
 */
@Component({
  selector: 'app-helm-repository-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZOptionGroup,
  ],
  template: `
    <z-dialog [title]="title">
      <form id="helm-repo-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <z-field
          [label]="T.name"
          for="helm-repo-name"
          [hint]="T.nameHinweis"
          [error]="touched() && !nameValid() ? T.nameUngueltig : ''"
        >
          <input
            zInput
            mono
            id="helm-repo-name"
            autocomplete="off"
            spellcheck="false"
            [value]="name()"
            (input)="name.set($any($event.target).value)"
          />
        </z-field>
        @if (!editing) {
          <z-option-group [legend]="T.art" [options]="kinds" [(value)]="kind" />
        }
        <z-field
          [label]="T.url"
          for="helm-repo-url"
          [hint]="kind() === 'oci' ? T.urlHinweisOci : T.urlHinweisHttp"
          [error]="touched() ? urlProblem() : ''"
        >
          <input
            zInput
            mono
            id="helm-repo-url"
            type="url"
            autocomplete="off"
            spellcheck="false"
            [value]="url()"
            (input)="url.set($any($event.target).value)"
          />
        </z-field>
        @if (editing) {
          <p class="caption z-subtle">{{ T.urlWechselHinweis }}</p>
        }
        <fieldset class="z-stack">
          <legend class="title-sm">{{ T.zugang }}</legend>
          <z-field [label]="T.benutzer" for="helm-repo-user">
            <input
              zInput
              id="helm-repo-user"
              autocomplete="off"
              [attr.maxlength]="settings.repositoryUsernameMaxLength"
              [disabled]="clearCredentials()"
              [value]="username()"
              (input)="username.set($any($event.target).value)"
            />
          </z-field>
          <z-field
            [label]="T.passwort"
            for="helm-repo-password"
            [hint]="editing ? T.passwortHinweisBearbeiten : T.passwortHinweisNeu"
            [error]="touched() && credentialsIncomplete() ? T.zugangUnvollstaendig : ''"
          >
            <input
              zInput
              id="helm-repo-password"
              type="password"
              autocomplete="new-password"
              [disabled]="clearCredentials()"
              [value]="password()"
              (input)="password.set($any($event.target).value)"
            />
          </z-field>
          @if (editing && data.repository?.hasCredentials) {
            <z-checkbox [(checked)]="clearCredentials">{{ T.zugangEntfernen }}</z-checkbox>
          }
        </fieldset>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ TH.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="helm-repo-form" [loading]="busy()">
          {{ editing ? T.speichern : T.hinzufuegen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class RepositoryDialog {
  protected readonly data = inject<RepositoryDialogData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<RepositoryDialogResult>>(DialogRef);
  private readonly api = inject(HelmApi);
  private readonly toast = inject(ZToast);
  protected readonly settings = inject(HELM_SETTINGS);

  protected readonly T = TEXTE.helm.repositoryDialog;
  protected readonly TH = TEXTE.helm;
  protected readonly editing = this.data.repository !== undefined;
  protected readonly title = this.data.repository
    ? this.T.titelBearbeiten(this.data.repository.name)
    : this.T.titelNeu;
  protected readonly kinds: readonly ZOption[] = [
    { value: 'http', title: this.T.artHttp },
    {
      value: 'oci',
      title: this.T.artOci,
      disabled: !this.data.ociEnabled,
      disabledReason: this.data.ociEnabled ? undefined : this.T.ociAus,
    },
  ];
  private readonly namePattern = new RegExp(this.settings.repositoryNamePattern);
  private readonly urlPattern = new RegExp(this.settings.repositoryUrlPattern);

  protected readonly name = signal(this.data.repository?.name ?? '');
  protected readonly url = signal(this.data.repository?.url ?? '');
  protected readonly kind = signal<string>(this.data.repository?.oci ? 'oci' : 'http');
  protected readonly username = signal(this.data.repository?.username ?? '');
  protected readonly password = signal('');
  protected readonly clearCredentials = signal(false);
  protected readonly touched = signal(false);
  protected readonly busy = signal(false);
  protected readonly error = signal<HelmErrorView | undefined>(undefined);

  protected readonly nameValid = computed(() => this.namePattern.test(this.name().trim()));
  protected readonly urlProblem = computed(() =>
    repositoryUrlProblem(this.url(), this.kind() === 'oci', this.urlPattern, {
      ociEnabled: this.data.ociEnabled,
      httpAllowed: this.data.httpAllowed,
    }),
  );
  /** A password without user (or a new user without password when adding). */
  protected readonly credentialsIncomplete = computed(() => {
    if (this.clearCredentials()) {
      return false;
    }
    const user = this.username().trim();
    const pass = this.password();
    if (this.editing) {
      return pass !== '' && user === '';
    }
    return (user === '') !== (pass === '');
  });

  /** Credentials to send: new ones only when a password was typed. */
  protected credentials(): Credentials | undefined {
    if (this.clearCredentials() || this.password() === '') {
      return undefined;
    }
    return { username: this.username().trim(), password: this.password() };
  }

  async save(event: Event): Promise<void> {
    event.preventDefault();
    this.touched.set(true);
    if (!this.nameValid() || this.urlProblem() || this.credentialsIncomplete()) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    const name = this.name().trim();
    const url = this.url().trim();
    try {
      const repo = this.data.repository;
      if (repo) {
        const res = await this.api.updateRepository(
          repo.id,
          name,
          url,
          this.credentials(),
          this.clearCredentials(),
        );
        this.toast.success(this.T.gespeichert(name));
        if (res.credentialsDropped) {
          this.toast.info(this.T.zugangVerworfen);
        }
        this.ref.close(res.repository);
      } else {
        const res = await this.api.addRepository(
          name,
          url,
          this.kind() === 'oci',
          this.credentials(),
        );
        this.toast.success(this.T.hinzugefuegt(name));
        this.ref.close(res.repository);
      }
    } catch (err) {
      this.error.set(helmError(err));
    } finally {
      this.busy.set(false);
    }
  }
}
