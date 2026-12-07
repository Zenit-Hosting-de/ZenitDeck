import { InjectionToken } from '@angular/core';
import defaults from './containers-settings.json';

/** Settings of the log and exec streams (WebSocket, see containers.proto). */
export interface ContainerStreamSettings {
  /** Fallback WebSocket paths when the ticket names none. */
  readonly logsPath: string;
  readonly execPath: string;
  /** Lines before following offered in the log viewer. */
  readonly tailOptions: readonly number[];
  readonly defaultTail: number;
  /** Maximum lines kept in the browser; older ones are dropped. */
  readonly maxLines: number;
  /** Ask the runtime for timestamps (split off into the time column). */
  readonly timestamps: boolean;
}

/** Settings of the exec terminal. */
export interface ContainerExecSettings {
  readonly commandOptions: readonly string[];
  readonly defaultCommand: string;
  /** Every argument of the command must match (argument array, no shell). */
  readonly argumentPattern: string;
  readonly maxArguments: number;
  /** User or uid[:gid], as the panel checks it. */
  readonly userPattern: string;
}

/** Validation patterns mirrored from panel/internal/containers/validate.go. */
export interface ContainerPatterns {
  readonly containerRef: string;
  readonly imageRef: string;
  readonly imageRefMaxLength: number;
}

/**
 * Settings of the "Container" tab. Defaults live in
 * `containers-settings.json`; tests and a later runtime configuration
 * override them through {@link CONTAINERS_SETTINGS}.
 */
export interface ContainersSettings {
  /** Automatic refresh of the container list in ms; 0 disables it. */
  readonly listRefreshMs: number;
  readonly searchMaxLength: number;
  /** Timeout sent with stop/restart (0 = runtime default). */
  readonly stopTimeoutSeconds: number;
  /** Minimum role (enum name of zenitdeck.api.v1.Role) that sees the exec terminal; mirrors `containers.exec_min_role` of the panel. */
  readonly execMinRole: string;
  readonly streams: ContainerStreamSettings;
  readonly exec: ContainerExecSettings;
  readonly patterns: ContainerPatterns;
}

/** The settings shipped with the build. */
export const DEFAULT_CONTAINERS_SETTINGS: ContainersSettings = defaults;

/** Injection token for the active {@link ContainersSettings}. */
export const CONTAINERS_SETTINGS = new InjectionToken<ContainersSettings>('CONTAINERS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_CONTAINERS_SETTINGS,
});
