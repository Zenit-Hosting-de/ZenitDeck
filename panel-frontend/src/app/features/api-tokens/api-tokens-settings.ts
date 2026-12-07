import { InjectionToken } from '@angular/core';
import defaults from './api-tokens-settings.json';

/**
 * Settings of the API tokens page. Defaults live in
 * `api-tokens-settings.json`; the lifetimes mirror the panel section
 * `api_tokens` (`max_ttl` 1 year, `dangerous_max_ttl` 24 h), which checks
 * them again.
 */
export interface ApiTokensSettings {
  /** Automatic refresh of the list in ms; 0 disables it. */
  readonly refreshMs: number;
  /** Mirrors the name rule of panel/internal/apitokens (nameRE). */
  readonly nameMaxLength: number;
  /** Unicode pattern of a token name (flag `u`). */
  readonly namePattern: string;
  /** Lifetimes offered for normal tokens, in hours. */
  readonly ttlHours: readonly number[];
  readonly defaultTtlHours: number;
  /** Lifetimes offered for dangerous tokens, in hours (at most `api_tokens.dangerous_max_ttl`). */
  readonly dangerousTtlHours: readonly number[];
  readonly defaultDangerousTtlHours: number;
  /** Tokens that expire within this many days are marked. */
  readonly expiringSoonDays: number;
}

/** The settings shipped with the build. */
export const DEFAULT_API_TOKENS_SETTINGS: ApiTokensSettings = defaults;

/** Injection token for the active {@link ApiTokensSettings}. */
export const API_TOKENS_SETTINGS = new InjectionToken<ApiTokensSettings>('API_TOKENS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_API_TOKENS_SETTINGS,
});
