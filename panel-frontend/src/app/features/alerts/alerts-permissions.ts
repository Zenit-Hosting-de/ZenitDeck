import { computed, inject, type Signal } from '@angular/core';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';

/** What the signed-in user may do in the "Alarme" area. */
export interface AlertPermissions {
  /** Acknowledge, silence, end silences, test channels (operator and admin). */
  readonly operate: boolean;
  /** Create, edit and delete rules and channels (admin only). */
  readonly administer: boolean;
}

/** Permissions of a role, as the panel's policy grants them (see alerts.proto). */
export function alertPermissions(role: Role | undefined): AlertPermissions {
  const r = role ?? Role.UNSPECIFIED;
  return { operate: r >= Role.OPERATOR, administer: r >= Role.ADMIN };
}

/**
 * Permissions of the current user as a signal. Must run in an injection
 * context. The UI only hides what the role may not do; the panel enforces it.
 */
export function injectAlertPermissions(): Signal<AlertPermissions> {
  const store = inject(SessionStore);
  return computed(() => alertPermissions(store.user()?.role));
}
