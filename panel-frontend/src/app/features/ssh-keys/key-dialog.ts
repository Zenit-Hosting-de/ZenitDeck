import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, resource, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSpecList,
  type ZSpecItem,
} from 'zenit-ui';
import { formatNumber } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { fieldError } from '../../shared/forms';
import { expiryError, fingerprint, fromDateInputValue, parsePublicKey } from './key-model';
import type { CreateKeyParams } from './ssh-keys-api';
import { SSH_KEYS_SETTINGS, type SshKeysSettings } from './ssh-keys-settings';
import { TEXTE } from '../../i18n/texte';

/** What the dialog needs. */
export interface KeyDialogData {
  /** Id of the signed-in ZenitDeck user, offered as owner. */
  readonly currentUserId: string;
}

/** Form model of the dialog. */
export interface KeyModel {
  name: string;
  publicKey: string;
  comment: string;
  /** Value of the date input ("2026-12-31"); empty = no expiry. */
  expires: string;
  ownedByMe: boolean;
}

/** Converts the form model into the request parameters. */
export function toCreateKeyParams(model: KeyModel, data: KeyDialogData): CreateKeyParams {
  return {
    name: model.name.trim(),
    ownerUserId: model.ownedByMe ? data.currentUserId : '',
    publicKey: model.publicKey.trim(),
    comment: model.comment.trim(),
    expiresAt: model.expires ? fromDateInputValue(model.expires) : undefined,
  };
}

/** Checks the optional comment override; returns the German error or ''. */
export function keyCommentError(comment: string, settings: SshKeysSettings): string {
  const V = TEXTE.sshKeys.validierung;
  if (comment.length > settings.commentMaxLength) {
    return V.kommentarZuLang(settings.commentMaxLength);
  }
  // eslint-disable-next-line no-control-regex
  return /[\u0000-\u001f\u007f]/.test(comment) ? V.kommentarZeichen : '';
}

/**
 * Dialog "Schlüssel hinzufügen": name, the pasted public key line with live
 * feedback (type, size and SHA256 fingerprint once it parses, the reason
 * otherwise), an optional comment override, an optional expiry date and
 * "mir zuordnen". Closes with {@link CreateKeyParams}; the panel validates
 * the key again.
 */
@Component({
  selector: 'app-key-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSpecList,
  ],
  template: `
    <z-dialog [title]="D.titel">
      <form id="key-form" class="z-stack" novalidate (submit)="confirm($event)">
        <z-field
          [label]="D.name"
          for="key-name"
          [hint]="D.nameHinweis"
          [error]="fieldError(keyForm.name())"
        >
          <input zInput id="key-name" autocomplete="off" [formField]="keyForm.name" />
        </z-field>
        <z-field
          [label]="D.schluessel"
          for="key-public"
          [hint]="D.schluesselHinweis"
          [error]="fieldError(keyForm.publicKey())"
        >
          <textarea
            zInput
            mono
            id="key-public"
            rows="4"
            autocomplete="off"
            spellcheck="false"
            placeholder="ssh-ed25519 AAAAC3Nza… ada@laptop"
            [formField]="keyForm.publicKey"
          ></textarea>
        </z-field>
        @if (detected().length > 0) {
          <div data-testid="key-detected">
            <p class="title-sm">{{ D.erkannt }}</p>
            <z-spec-list [items]="detected()" />
          </div>
        }
        <z-field
          [label]="D.kommentar"
          for="key-comment"
          [hint]="D.kommentarHinweis"
          [error]="fieldError(keyForm.comment())"
        >
          <input zInput id="key-comment" autocomplete="off" [formField]="keyForm.comment" />
        </z-field>
        <z-field
          [label]="D.ablauf"
          for="key-expires"
          [hint]="D.ablaufHinweis"
          [error]="fieldError(keyForm.expires())"
        >
          <input zInput mono id="key-expires" type="date" [formField]="keyForm.expires" />
        </z-field>
        @if (data.currentUserId) {
          <z-checkbox [formField]="keyForm.ownedByMe">{{ D.besitzer }}</z-checkbox>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ D.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="key-form">{{ D.speichern }}</button>
      </ng-container>
    </z-dialog>
  `,
})
export class KeyDialog {
  protected readonly ref = inject<DialogRef<CreateKeyParams>>(DialogRef);
  protected readonly data = inject<KeyDialogData>(DIALOG_DATA);
  private readonly settings = inject(SSH_KEYS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly D = TEXTE.sshKeys.dialog;
  protected readonly fieldError = fieldError;
  private readonly namePattern = new RegExp(this.settings.namePattern);

  protected readonly model = signal<KeyModel>({
    name: '',
    publicKey: '',
    comment: '',
    expires: '',
    ownedByMe: !!this.data.currentUserId,
  });

  private readonly parsed = computed(() => parsePublicKey(this.model().publicKey, this.settings));

  protected readonly keyForm = form(this.model, (p) => {
    validate(p.name, ({ value }) => {
      const V = TEXTE.sshKeys.validierung;
      const name = value().trim();
      if (!name) {
        return { kind: 'required', message: V.nameFehlt };
      }
      return this.namePattern.test(name) ? undefined : { kind: 'pattern', message: V.nameFormat };
    });
    validate(p.publicKey, () => {
      const result = this.parsed();
      return result.ok ? undefined : { kind: 'key', message: result.error };
    });
    validate(p.comment, ({ value }) => {
      const message = keyCommentError(value(), this.settings);
      return message ? { kind: 'comment', message } : undefined;
    });
    validate(p.expires, ({ value }) => {
      const message = expiryError(value(), new Date(), this.settings.maxExpiryDays);
      return message ? { kind: 'expiry', message } : undefined;
    });
  });

  private readonly fp = resource({
    params: () => {
      const result = this.parsed();
      return result.ok ? { blob: result.key.blob } : undefined;
    },
    loader: ({ params }) => fingerprint(params.blob),
  });

  /** Facts of the parsed key, empty while the line does not parse. */
  protected readonly detected = computed<ZSpecItem[]>(() => {
    const result = this.parsed();
    if (!result.ok) {
      return [];
    }
    const key = result.key;
    const items: ZSpecItem[] = [
      { term: this.D.typ, value: key.type, mono: true },
      { term: this.D.bits, value: this.D.bitsWert(formatNumber(key.bits, this.locale)) },
    ];
    if (this.fp.hasValue()) {
      items.push({ term: this.D.fingerabdruck, value: this.fp.value(), mono: true });
    }
    if (key.comment) {
      items.push({ term: this.D.kommentarZeile, value: key.comment });
    }
    return items;
  });

  protected confirm(event: Event): void {
    event.preventDefault();
    void submit(this.keyForm, async () => {
      this.ref.close(toCreateKeyParams(this.model(), this.data));
    });
  }
}
