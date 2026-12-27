import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import { validateVersion } from './gameservers-model';
import { GAMESERVERS_SETTINGS } from './gameservers-settings';
import { TEXTE } from '../../i18n/texte';

/** What the update dialog needs. */
export interface UpdateGameData {
  readonly name: string;
  /** True for SteamCMD games (offers "validate"). */
  readonly steam: boolean;
}

/** The choice the dialog closes with; `undefined` when dismissed. */
export interface UpdateGameChoice {
  readonly gameVersion: string;
  readonly validate: boolean;
}

/** Confirmation of a game update with optional target version. */
@Component({
  selector: 'app-update-game-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="L.titel(data.name)">
      <form id="update-game-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm">{{ L.text }}</p>
        <z-field
          [label]="L.version"
          for="update-game-version"
          [hint]="L.versionHinweis"
          [error]="error()"
        >
          <input
            zInput
            mono
            id="update-game-version"
            autocomplete="off"
            spellcheck="false"
            [invalid]="!!error()"
            [value]="version()"
            (input)="version.set($any($event.target).value.trim())"
          />
        </z-field>
        @if (data.steam) {
          <z-checkbox [(checked)]="validate">{{ L.pruefen }}</z-checkbox>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ L.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="update-game-form" [disabled]="!!error()">
          {{ L.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class UpdateGameDialog {
  protected readonly ref = inject<DialogRef<UpdateGameChoice>>(DialogRef);
  protected readonly data = inject<UpdateGameData>(DIALOG_DATA);
  private readonly settings = inject(GAMESERVERS_SETTINGS);
  protected readonly L = TEXTE.gameserver.update;

  protected readonly version = signal('');
  protected readonly validate = signal(false);
  protected readonly error = computed(() => validateVersion(this.version(), this.settings));

  protected confirm(event: Event): void {
    event.preventDefault();
    if (this.error()) {
      return;
    }
    this.ref.close({ gameVersion: this.version(), validate: this.validate() });
  }
}
