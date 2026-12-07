import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { alertPermissions } from './alerts-permissions';

describe('alertPermissions', () => {
  it.each([
    [undefined, false, false],
    [Role.UNSPECIFIED, false, false],
    [Role.READONLY, false, false],
    [Role.OPERATOR, true, false],
    [Role.ADMIN, true, true],
  ])('%s -> operate %s, administer %s', (role, operate, administer) => {
    expect(alertPermissions(role)).toEqual({ operate, administer });
  });
});
