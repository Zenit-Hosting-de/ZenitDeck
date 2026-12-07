import { InjectionToken } from '@angular/core';
import defaults from './compose-settings.json';

/**
 * Settings of the Compose stacks pages. Limits and patterns mirror
 * panel/internal/containers (validate.go, config.go defaults); the panel
 * checks again. Defaults live in `compose-settings.json`.
 */
export interface ComposeSettings {
  readonly stackNamePattern: string;
  readonly envKeyPattern: string;
  readonly maxEnvVars: number;
  readonly maxEnvValueBytes: number;
  readonly maxComposeBytes: number;
  readonly maxDescriptionLength: number;
  /** Visible rows of the YAML editor. */
  readonly editorRows: number;
  /** Interval of the deployment progress polling in the deploy dialog, in ms. */
  readonly deployPollMs: number;
  /** The dialog stops polling after this time (jobs keep running), in ms. */
  readonly deployPollTimeoutMs: number;
  /** Automatic refresh of the deployments list in ms; 0 disables it. */
  readonly listRefreshMs: number;
}

export const DEFAULT_COMPOSE_SETTINGS: ComposeSettings = defaults;

export const COMPOSE_SETTINGS = new InjectionToken<ComposeSettings>('COMPOSE_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_COMPOSE_SETTINGS,
});
