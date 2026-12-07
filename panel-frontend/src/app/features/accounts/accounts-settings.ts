import { InjectionToken } from '@angular/core';
import defaults from './accounts-settings.json';

/**
 * Settings of the accounts feature (server tab "Benutzer"). The defaults in
 * `accounts-settings.json` mirror the panel defaults of the `accounts`
 * configuration section; the panel validates every request anyway, these
 * values only give early feedback in the forms.
 */
export interface AccountsSettings {
  /** Automatic reload of the user list, in milliseconds; 0 disables it. */
  readonly tabRefreshMs: number;
  /** Login shells offered in the dialog (panel `accounts.allowed_shells`). */
  readonly allowedShells: readonly string[];
  /** Bounds of a fixed uid (panel `accounts.min_uid` / `max_uid`). */
  readonly minUid: number;
  readonly maxUid: number;
  /** Upper bound of supplementary groups (panel `accounts.max_groups_per_user`). */
  readonly maxGroupsPerUser: number;
  /** Upper bound of inline keys per user (panel `accounts.max_inline_keys`). */
  readonly maxInlineKeys: number;
  /** Linux user name syntax (regular expression source). */
  readonly userNamePattern: string;
  /** Maximum length of the GECOS comment in bytes. */
  readonly commentMaxBytes: number;
  /** Maximum length of the user search. */
  readonly searchMaxLength: number;
}

/** The settings shipped with the build. */
export const DEFAULT_ACCOUNTS_SETTINGS: AccountsSettings = defaults;

/** Injection token for the active {@link AccountsSettings}. */
export const ACCOUNTS_SETTINGS = new InjectionToken<AccountsSettings>('ACCOUNTS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_ACCOUNTS_SETTINGS,
});
