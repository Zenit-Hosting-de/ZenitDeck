import { computed, inject, type Signal } from '@angular/core';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';

/** What the signed-in user may do with provisioned clusters (provisioning.proto). */
export interface ProvisioningPermissions {
  /** Upgrades and etcd snapshots (operator and admin). */
  readonly operate: boolean;
  /** Create clusters, add and remove nodes, restore snapshots (admin only). */
  readonly administer: boolean;
}

/** Permissions of a role, as the panel's policy grants them. */
export function provisioningPermissions(role: Role | undefined): ProvisioningPermissions {
  const r = role ?? Role.UNSPECIFIED;
  return { operate: r >= Role.OPERATOR, administer: r >= Role.ADMIN };
}

/**
 * Permissions of the current user as a signal. Must run in an injection
 * context. The UI only hides what the role may not do; the panel enforces it.
 */
export function injectProvisioningPermissions(): Signal<ProvisioningPermissions> {
  const store = inject(SessionStore);
  return computed(() => provisioningPermissions(store.user()?.role));
}
