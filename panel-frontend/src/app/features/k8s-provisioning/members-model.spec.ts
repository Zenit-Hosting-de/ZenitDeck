import { create } from '@bufbuild/protobuf';
import { InventorySchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { ServerSchema, ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import {
  checkSelection,
  nextDefaultRole,
  roleText,
  setMemberRole,
  toServerPickRows,
  toggleMember,
  type MemberSelection,
} from './members-model';

function server(id: string, name: string, online = true) {
  return create(ServerSchema, {
    id,
    name,
    status: online ? ServerStatus.ONLINE : ServerStatus.OFFLINE,
    inventory: create(InventorySchema, {
      osName: 'Ubuntu',
      osVersion: '24.04',
      arch: 'amd64',
      cpuCount: 4,
      memoryTotalBytes: 8n * 1024n * 1024n * 1024n,
    }),
  });
}

describe('members model', () => {
  it('builds picker rows sorted by name, without excluded servers', () => {
    const rows = toServerPickRows(
      [
        server('2', 'node-b', false),
        server('1', 'node-a'),
        server('3', 'Bad_Name'),
        server('4', 'member'),
      ],
      new Set(['4']),
      'de-DE',
    );
    expect(rows.map((r) => r.name)).toEqual(['Bad_Name', 'node-a', 'node-b']);
    expect(rows[1]).toEqual({
      id: '1',
      name: 'node-a',
      online: true,
      system: 'Ubuntu 24.04 amd64',
      resources: '4 CPU, 8 GiB',
      disabledReason: '',
      note: '',
    });
    expect(rows[0].disabledReason).toContain('Knotenname');
    expect(rows[2].note).toBe('Agent nicht verbunden');
  });

  const cp = (id: string): MemberSelection => ({ serverId: id, role: 'control-plane' });
  const w = (id: string): MemberSelection => ({ serverId: id, role: 'worker' });

  it.each([
    { name: 'empty', members: [], errors: 1, warnings: 0 },
    { name: 'workers only', members: [w('1')], errors: 1, warnings: 0 },
    { name: 'one control plane', members: [cp('1'), w('2')], errors: 0, warnings: 0 },
    { name: 'two control planes', members: [cp('1'), cp('2')], errors: 0, warnings: 1 },
    { name: 'three control planes', members: [cp('1'), cp('2'), cp('3')], errors: 0, warnings: 0 },
    { name: 'too many', members: [cp('1'), w('2'), w('3'), w('4')], errors: 1, warnings: 0 },
  ])('checkSelection: $name', ({ members, errors, warnings }) => {
    const res = checkSelection(members, 3);
    expect(res.errors.length).toBe(errors);
    expect(res.warnings.length).toBe(warnings);
  });

  it('allows workers only when joining an existing cluster', () => {
    expect(checkSelection([w('1')], 10, false).errors).toEqual([]);
  });

  it('toggles members and roles', () => {
    let m = toggleMember([], '1', true, nextDefaultRole([]));
    expect(m).toEqual([cp('1')]);
    m = toggleMember(m, '2', true, nextDefaultRole(m));
    expect(m).toEqual([cp('1'), w('2')]);
    m = setMemberRole(m, '2', 'control-plane');
    expect(m).toEqual([cp('1'), cp('2')]);
    m = toggleMember(m, '1', false, 'worker');
    expect(m).toEqual([cp('2')]);
  });

  it('names roles in German', () => {
    expect(roleText('control-plane')).toBe('Control Plane');
    expect(roleText('etcd')).toBe('etcd');
  });
});
