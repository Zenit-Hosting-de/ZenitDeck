import { InjectionToken } from '@angular/core';
import defaults from './gameservers-settings.json';

/**
 * Settings of the gameserver pages. Patterns and limits mirror
 * proto/gamecatalog (settings.go) and panel/internal/gameservers (config.go
 * defaults); panel and agent check again. Defaults live in
 * `gameservers-settings.json`.
 */
export interface GameserversSettings {
  /** Instance name (gamecatalog.ValidateInstanceID, without the "--" rule). */
  readonly instanceNamePattern: string;
  /** Game version (gamecatalog.ValidateVersion). */
  readonly versionPattern: string;
  /** Characters no setting value may contain (gamecatalog forbiddenChars). */
  readonly forbiddenValueChars: string;
  readonly minPort: number;
  readonly maxPort: number;
  /** Automatic refresh of the instance list in ms; 0 disables it. */
  readonly listRefreshMs: number;
  /** Automatic refresh of the detail page in ms; 0 disables it. */
  readonly detailRefreshMs: number;
  /** Fallback WebSocket path of the console (the ticket names the real one). */
  readonly consolePath: string;
  /** Journal lines replayed when the console opens (panel max 1000). */
  readonly consoleTailLines: number;
  /** Lines the console keeps in the browser. */
  readonly consoleMaxLines: number;
  /** gameservers.console.max_command_bytes of the panel. */
  readonly maxCommandBytes: number;
}

export const DEFAULT_GAMESERVERS_SETTINGS: GameserversSettings = defaults;

export const GAMESERVERS_SETTINGS = new InjectionToken<GameserversSettings>(
  'GAMESERVERS_SETTINGS',
  { providedIn: 'root', factory: () => DEFAULT_GAMESERVERS_SETTINGS },
);
