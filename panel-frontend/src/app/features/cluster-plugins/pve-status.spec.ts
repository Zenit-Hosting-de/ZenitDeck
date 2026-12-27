import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { PluginStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { SessionStore } from '../../core/auth/session-store';
import { PvePluginStatus } from './pve-status';
import { cephStatus, pveStatus } from './testing';
import { TEXTE } from '../../i18n/texte';

const L = TEXTE.clusterPlugins.pve;

function setup(status: PluginStatus, role: Role = Role.OPERATOR) {
  TestBed.configureTestingModule({ providers: [provideRouter([])] });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(PvePluginStatus);
  fixture.componentRef.setInput('status', status);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const text = (testId: string) =>
    el.querySelector(`[data-testid="${testId}"]`)?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
  const nodes = () => [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="pve-node"]')];
  return { fixture, el, text, nodes };
}

describe('PvePluginStatus', () => {
  it('renders nothing when detail is not pve', () => {
    const { el } = setup(cephStatus());
    expect(el.querySelector('[data-testid="pve-summary"]')).toBeNull();
    expect(el.querySelector('[data-testid="pve-node"]')).toBeNull();
  });

  it('shows quorate summary, singular failure tolerance, and quorum badge', () => {
    const status = pveStatus({
      detail: {
        case: 'pve',
        value: {
          clusterName: 'pve',
          quorate: true,
          expectedVotes: 3,
          totalVotes: 3,
          quorum: 2,
          toleratedFailures: 1,
          sourceServerId: 'srv-1',
          nodes: [],
        },
      },
    });
    const { text } = setup(status);
    expect(text('pve-quorum')).toBe(L.quorate);
    expect(text('pve-summary')).toContain(L.benoetigt(2));
    expect(text('pve-summary')).toContain(L.stimmenWert(3, 3));
    expect(text('pve-summary')).toContain('1 Node');
    expect(text('pve-summary')).not.toContain('1 Nodes');
  });

  it('shows non-quorate badge and empty state when no nodes are reported', () => {
    const status = pveStatus({
      detail: {
        case: 'pve',
        value: {
          clusterName: 'pve',
          quorate: false,
          expectedVotes: 3,
          totalVotes: 1,
          quorum: 2,
          toleratedFailures: 0,
          sourceServerId: 'srv-1',
          nodes: [],
        },
      },
    });
    const { el, text, nodes } = setup(status);
    expect(text('pve-quorum')).toBe(L.nichtQuorate);
    expect(text('pve-summary')).toContain(L.nichtQuorate);
    expect(text('pve-summary')).toContain('0 Nodes');
    expect(nodes()).toHaveLength(0);
    expect(el.textContent).toContain(L.keineNodes);
    expect(el.querySelector('table')).toBeNull();
  });

  it('sorts offline nodes first and handles missing ip, missing serverId, and server name fallbacks', () => {
    const status = pveStatus({
      members: [
        { serverId: 'srv-1', serverName: 'node-alpha', healthy: true },
        { serverId: 'srv-2', serverName: '', healthy: true },
      ],
      detail: {
        case: 'pve',
        value: {
          clusterName: 'pve',
          quorate: true,
          expectedVotes: 4,
          totalVotes: 3,
          quorum: 3,
          toleratedFailures: 0,
          sourceServerId: 'srv-1',
          nodes: [
            { name: 'pve2', nodeId: 2, online: true, ip: '10.0.0.2', votes: 1, serverId: 'srv-2' },
            { name: 'pve4', nodeId: 4, online: true, ip: '', votes: 1, serverId: '' },
            { name: 'pve1', nodeId: 1, online: true, ip: '10.0.0.1', votes: 1, serverId: 'srv-1' },
            { name: 'pve3', nodeId: 3, online: false, ip: '10.0.0.3', votes: 1, serverId: 'srv-missing' },
          ],
        },
      },
    });
    const { nodes } = setup(status);
    const rows = nodes();
    expect(rows.map((r) => r.cells[0].textContent?.trim())).toEqual(['pve3', 'pve1', 'pve2', 'pve4']);

    // Offline node with serverId absent from members falls back to raw serverId.
    expect(rows[0].cells[2].textContent?.trim()).toBe(L.offline);
    expect(rows[0].cells[5].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-missing');
    expect(rows[0].cells[5].textContent?.trim()).toBe('srv-missing');

    // Member with serverName resolves cleanly.
    expect(rows[1].cells[2].textContent?.trim()).toBe(L.online);
    expect(rows[1].cells[5].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-1');
    expect(rows[1].cells[5].textContent?.trim()).toBe('node-alpha');

    // Member with empty serverName falls back to serverId.
    expect(rows[2].cells[5].textContent?.trim()).toBe('srv-2');

    // Node with empty IP and empty serverId renders dashes and no link.
    expect(rows[3].cells[3].textContent?.trim()).toBe('–');
    expect(rows[3].cells[5].querySelector('a')).toBeNull();
    expect(rows[3].cells[5].textContent?.trim()).toBe('–');
  });

  it.each([Role.READONLY, Role.OPERATOR, Role.ADMIN])(
    'stays read-only without action buttons for role %s',
    (role) => {
      const { el } = setup(pveStatus(), role);
      expect(el.querySelectorAll('button')).toHaveLength(0);
    },
  );
});
