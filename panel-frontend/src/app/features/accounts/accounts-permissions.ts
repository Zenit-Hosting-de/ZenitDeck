import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';

/**
 * What a role may do with accounts and SSH keys, as the panel policy grants
 * it (accounts.proto): reading for everybody signed in, keys for operators,
 * users, groups and sudo for admins. The UI only hides actions; the panel
 * enforces the roles anyway.
 */
export interface AccountPermissions {
  /** List users, groups and keys (readonly and higher). */
  readonly read: boolean;
  /** Assign keys, edit the library, start syncs (operator and admin). */
  readonly manageKeys: boolean;
  /** Create, modify, lock and delete users, change sudo rights (admin). */
  readonly manageUsers: boolean;
}

/** Permissions of `role`. */
export function accountPermissions(role: Role | undefined): AccountPermissions {
  const r = role ?? Role.UNSPECIFIED;
  return {
    read: r >= Role.READONLY,
    manageKeys: r >= Role.OPERATOR,
    manageUsers: r >= Role.ADMIN,
  };
}
