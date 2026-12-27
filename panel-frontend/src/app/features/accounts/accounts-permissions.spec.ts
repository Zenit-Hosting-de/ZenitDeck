import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { accountPermissions } from './accounts-permissions';

describe('accountPermissions', () => {
  it.each([
    { role: undefined, read: false, manageKeys: false, manageUsers: false },
    { role: Role.UNSPECIFIED, read: false, manageKeys: false, manageUsers: false },
    { role: Role.READONLY, read: true, manageKeys: false, manageUsers: false },
    { role: Role.OPERATOR, read: true, manageKeys: false, manageUsers: false },
    { role: Role.ADMIN, read: true, manageKeys: true, manageUsers: true },
  ])('role $role', ({ role, read, manageKeys, manageUsers }) => {
    expect(accountPermissions(role)).toEqual({ read, manageKeys, manageUsers });
  });
});
