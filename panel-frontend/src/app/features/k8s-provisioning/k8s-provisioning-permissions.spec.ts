import { create } from '@bufbuild/protobuf';
import { TestBed } from '@angular/core/testing';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';
import {
  injectProvisioningPermissions,
  provisioningPermissions,
} from './k8s-provisioning-permissions';

describe('provisioningPermissions', () => {
  it.each([
    { role: undefined, operate: false, administer: false },
    { role: Role.UNSPECIFIED, operate: false, administer: false },
    { role: Role.READONLY, operate: false, administer: false },
    { role: Role.OPERATOR, operate: true, administer: false },
    { role: Role.ADMIN, operate: true, administer: true },
  ])('maps role $role', ({ role, operate, administer }) => {
    expect(provisioningPermissions(role)).toEqual({ operate, administer });
  });

  it('reacts to session user role changes', () => {
    TestBed.configureTestingModule({});
    const store = TestBed.inject(SessionStore);
    const perms = TestBed.runInInjectionContext(() => injectProvisioningPermissions());
    expect(perms()).toEqual({ operate: false, administer: false });

    store.set(create(UserSchema, { id: 'u1', username: 'ro', role: Role.READONLY }));
    expect(perms()).toEqual({ operate: false, administer: false });

    store.set(create(UserSchema, { id: 'u2', username: 'op', role: Role.OPERATOR }));
    expect(perms()).toEqual({ operate: true, administer: false });

    store.set(create(UserSchema, { id: 'u3', username: 'ad', role: Role.ADMIN }));
    expect(perms()).toEqual({ operate: true, administer: true });
  });
});
