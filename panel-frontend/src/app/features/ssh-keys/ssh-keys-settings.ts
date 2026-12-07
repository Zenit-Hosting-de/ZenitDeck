import { InjectionToken } from '@angular/core';
import defaults from './ssh-keys-settings.json';

/**
 * Settings of the SSH key library page. The defaults in
 * `ssh-keys-settings.json` mirror the panel defaults of the `accounts`
 * configuration section (allowed key types, minimum RSA size); the panel
 * validates every key anyway, these values only give early feedback.
 */
export interface SshKeysSettings {
  /** Automatic reload of keys and assignments, in milliseconds; 0 disables it. */
  readonly refreshMs: number;
  /** A key that expires within this many days gets the "läuft bald ab" badge. */
  readonly expiringSoonDays: number;
  /** Accepted key types (panel `accounts.allowed_key_types`). */
  readonly allowedKeyTypes: readonly string[];
  /** Minimum modulus size of ssh-rsa keys (panel `accounts.min_rsa_bits`). */
  readonly minRsaBits: number;
  /** Upper bound of a pasted public key line, in characters. */
  readonly publicKeyMaxLength: number;
  /** Syntax of a key name (regular expression source). */
  readonly namePattern: string;
  readonly commentMaxLength: number;
  /** Syntax of a unix user name (regular expression source). */
  readonly unixUserPattern: string;
  /** An expiry date may lie at most this many days ahead. */
  readonly maxExpiryDays: number;
}

/** The settings shipped with the build. */
export const DEFAULT_SSH_KEYS_SETTINGS: SshKeysSettings = defaults;

/** Injection token for the active {@link SshKeysSettings}. */
export const SSH_KEYS_SETTINGS = new InjectionToken<SshKeysSettings>('SSH_KEYS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_SSH_KEYS_SETTINGS,
});
