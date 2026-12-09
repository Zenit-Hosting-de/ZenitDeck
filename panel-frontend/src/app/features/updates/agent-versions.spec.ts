import { create } from '@bufbuild/protobuf';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { ServerSchema, ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import {
  agentFreshness,
  agentInfoById,
  compareAgentVersions,
  isAgentDowngrade,
  isValidAgentVersion,
  newestAgentVersion,
  parseSemVer,
} from './agent-versions';

describe('agent versions', () => {
  it.each([
    ['0.1.0', { major: 0, minor: 1, patch: 0, pre: [] }],
    ['v1.2.3', { major: 1, minor: 2, patch: 3, pre: [] }],
    ['1.2.3-rc.1+abc', { major: 1, minor: 2, patch: 3, pre: ['rc', '1'] }],
  ])('parses %s', (v, want) => {
    expect(parseSemVer(v)).toEqual(want);
  });

  it.each(['dev', '', '1.2', '01.2.3', 'abc123', '1.2.3.4'])('rejects %j', (v) => {
    expect(parseSemVer(v)).toBeUndefined();
  });

  it.each([
    ['0.1.0', '0.2.0', -1],
    ['0.10.0', '0.9.9', 1],
    ['v1.0.0', '1.0.0', 0],
    ['1.0.0-rc.1', '1.0.0', -1],
    ['1.0.0-rc.2', '1.0.0-rc.10', -1],
    ['1.0.0-alpha', '1.0.0-1', 1],
    ['1.0.0-alpha', '1.0.0-alpha.1', -1],
    ['1.0.0+a', '1.0.0+b', 0],
  ])('compares %s with %s', (a, b, want) => {
    expect(compareAgentVersions(a, b)).toBe(want);
  });

  it('has no order for development builds', () => {
    expect(compareAgentVersions('dev', '1.0.0')).toBeUndefined();
  });

  it.each([
    ['0.2.0', '0.1.0', true],
    ['0.1.0', '0.2.0', false],
    ['0.1.0', '0.1.0', false],
    ['dev', '0.1.0', false],
    ['', '0.1.0', false],
    ['0.2.0', 'nightly', true],
  ])('downgrade from %j to %j: %s', (current, target, want) => {
    expect(isAgentDowngrade(current, target)).toBe(want);
  });

  it.each([
    ['', false],
    ['latest', false],
    ['0.4.2', true],
    ['v0.4.2-rc.1+build.7', true],
    ['-1', false],
    ['1 2', false],
    ['a'.repeat(65), false],
  ])('validates the target %j', (v, want) => {
    expect(isValidAgentVersion(v)).toBe(want);
  });

  it('finds the newest release and skips development builds', () => {
    expect(newestAgentVersion(['0.1.0', 'dev', 'v0.3.0', '0.2.9', ''])).toBe('v0.3.0');
    expect(newestAgentVersion(['dev', ''])).toBeUndefined();
  });

  it.each([
    ['0.1.0', '0.2.0', 'newer'],
    ['0.2.0', '0.2.0', 'current'],
    ['dev', '0.2.0', 'unknown'],
    ['', '0.2.0', 'unknown'],
    ['0.1.0', undefined, 'unknown'],
  ] as const)('freshness of %j against %j is %s', (v, newest, want) => {
    expect(agentFreshness(v, newest)).toBe(want);
  });

  it('builds agent information per server', () => {
    const map = agentInfoById([
      create(ServerSchema, {
        id: 'a',
        name: 'web-01',
        agentVersion: '0.1.0',
        status: ServerStatus.ONLINE,
        capabilities: create(CapabilitiesSchema, { selfUpdate: true }),
      }),
      create(ServerSchema, {
        id: 'b',
        name: '',
        agentVersion: '0.2.0',
        status: ServerStatus.OFFLINE,
        capabilities: create(CapabilitiesSchema, { selfUpdate: false }),
      }),
      create(ServerSchema, { id: 'c', name: 'new', agentVersion: '' }),
    ]);
    expect(map.get('a')).toEqual({
      serverId: 'a',
      name: 'web-01',
      version: '0.1.0',
      online: true,
      selfUpdate: true,
      freshness: 'newer',
    });
    expect(map.get('b')).toMatchObject({
      name: 'b',
      online: false,
      selfUpdate: false,
      freshness: 'current',
    });
    // Unknown capabilities leave the decision to the panel.
    expect(map.get('c')).toMatchObject({ selfUpdate: true, freshness: 'unknown' });
  });
});
