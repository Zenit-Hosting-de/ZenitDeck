import { InjectionToken } from '@angular/core';
import defaults from './helm-settings.json';

/** Defaults of install, upgrade and rollback (HelmApplyOptions). */
export interface HelmApplySettings {
  readonly defaultWait: boolean;
  readonly defaultAtomic: boolean;
  /** 0: panel default (`helm.default_timeout`). */
  readonly defaultTimeoutSeconds: number;
  /** Upper bound the form accepts; the panel caps at `helm.max_timeout`. */
  readonly timeoutMaxSeconds: number;
}

/**
 * Settings of the Helm feature (repositories, catalog, releases). The
 * defaults live in `helm-settings.json`, so nothing is hard-wired in the
 * components; tests and a later runtime configuration override them
 * through {@link HELM_SETTINGS}. The panel validates every value again.
 */
export interface HelmSettings {
  /** Repository names (DNS label). */
  readonly repositoryNamePattern: string;
  /** Repository URLs; whether http:// and oci:// are allowed comes from the panel. */
  readonly repositoryUrlPattern: string;
  readonly repositoryUsernameMaxLength: number;
  /** Release names (DNS label, at most 53 characters). */
  readonly releaseNamePattern: string;
  readonly namespacePattern: string;
  /** Chart names in routes and OCI lookups. */
  readonly chartNamePattern: string;
  /** Chart versions (SemVer, optionally with "v"). */
  readonly versionPattern: string;
  /** Namespace preselected by the install wizard. */
  readonly defaultNamespace: string;
  /** Charts per search (the panel allows 1..500). */
  readonly searchLimit: number;
  readonly searchDebounceMs: number;
  /** Upper bound of the values YAML, in bytes. */
  readonly maxValuesBytes: number;
  readonly valuesEditorRows: number;
  /** Automatic reload of the release list in milliseconds; 0 disables it. */
  readonly releasesRefreshMs: number;
  readonly apply: HelmApplySettings;
  readonly uninstall: { readonly defaultKeepHistory: boolean };
}

/** The settings shipped with the build. */
export const DEFAULT_HELM_SETTINGS: HelmSettings = defaults;

/** Injection token for the active {@link HelmSettings}. */
export const HELM_SETTINGS = new InjectionToken<HelmSettings>('HELM_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_HELM_SETTINGS,
});
