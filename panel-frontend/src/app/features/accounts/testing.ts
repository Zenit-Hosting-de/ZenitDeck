import { create } from '@bufbuild/protobuf';
import {
  AuthorizedKeySchema,
  DesiredKeySchema,
  KeySource,
  ListAuthorizedKeysResponseSchema,
  ServerGroupSchema,
  ServerUserSchema,
  SudoMode,
  type AuthorizedKey,
  type DesiredKey,
  type ListAuthorizedKeysResponse,
  type ServerGroup,
  type ServerUser,
} from '../../../gen/zenitdeck/api/v1/accounts_pb';

type Fields<T> = Partial<Omit<T, '$typeName'>>;

/** A Linux user for tests. */
export function testUser(overrides: Fields<ServerUser> = {}): ServerUser {
  return create(ServerUserSchema, {
    name: 'deploy',
    uid: 1001,
    gid: 1001,
    primaryGroup: 'deploy',
    groups: ['docker'],
    home: '/home/deploy',
    shell: '/bin/bash',
    comment: 'Deploy user',
    locked: false,
    system: false,
    sudo: SudoMode.NONE,
    managedKeyCount: 1,
    protected: false,
    ...overrides,
  });
}

/** A group for tests. */
export function testGroup(name: string, gid = 100, system = true): ServerGroup {
  return create(ServerGroupSchema, { name, gid, system, members: [] });
}

/** An authorized key for tests. */
export function testAuthorizedKey(overrides: Fields<AuthorizedKey> = {}): AuthorizedKey {
  return create(AuthorizedKeySchema, {
    fingerprint: 'SHA256:aaa',
    type: 'ssh-ed25519',
    comment: 'ada@laptop',
    publicKey: 'ssh-ed25519 AAAA ada@laptop',
    keyId: 'key-1',
    keyName: 'ada-laptop',
    ...overrides,
  });
}

/** A desired key for tests. */
export function testDesired(
  key: AuthorizedKey,
  sources: KeySource[] = [KeySource.SERVER],
  clusterIds: string[] = [],
): DesiredKey {
  return create(DesiredKeySchema, { key, sources, clusterIds });
}

/** A ListAuthorizedKeys answer for tests. */
export function testKeysResponse(
  overrides: Fields<ListAuthorizedKeysResponse> = {},
): ListAuthorizedKeysResponse {
  return create(ListAuthorizedKeysResponseSchema, {
    managed: [],
    foreign: [],
    desired: [],
    inSync: true,
    ...overrides,
  });
}
