import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { APITokenSchema, type APIToken } from '../../../gen/zenitdeck/api/v1/tokens_pb';

/** An active token for tests, valid for 30 days from `now`. */
export function testToken(
  overrides: Partial<Omit<APIToken, '$typeName'>> = {},
  now = new Date(),
): APIToken {
  return create(APITokenSchema, {
    id: 'tok-1',
    userId: 'u1',
    username: 'admin',
    name: 'laptop',
    role: Role.OPERATOR,
    prefix: 'zdp_AbCd',
    createdAt: timestampFromDate(new Date(now.getTime() - 86_400_000)),
    expiresAt: timestampFromDate(new Date(now.getTime() + 30 * 86_400_000)),
    ...overrides,
  });
}
