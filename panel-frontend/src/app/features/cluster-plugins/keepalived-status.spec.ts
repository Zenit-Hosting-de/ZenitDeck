import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { PluginStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { SessionStore } from '../../core/auth/session-store';
import { KeepalivedPluginStatus } from './keepalived-status';
import { keepalivedStatus, pveStatus } from './testing';
import { TEXTE } from '../../i18n/texte';

const L = TEXTE.clusterPlugins.keepalived;

function setup(status: PluginStatus, role: Role = Role.OPERATOR) {
  TestBed.configureTestingModule({ providers: [provideRouter([])] });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(KeepalivedPluginStatus);
  fixture.componentRef.setInput('status', status);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const vips = () => [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="keepalived-vip"]')];
  const members = () => [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="keepalived-member"]')];
  return { fixture, el, vips, members };
}

describe('KeepalivedPluginStatus', () => {
  it('renders nothing when detail is not keepalived', () => {
    const { el, vips, members } = setup(pveStatus());
    expect(vips()).toHaveLength(0);
    expect(members()).toHaveLength(0);
    expect(el.textContent?.trim()).toBe('');
  });

  it('shows empty state when no VIPs are configured', () => {
    const status = keepalivedStatus({
      detail: {
        case: 'keepalived',
        value: { vips: [], members: [] },
      },
    });
    const { el, vips } = setup(status);
    expect(vips()).toHaveLength(0);
    expect(el.textContent).toContain(L.keineVips);
  });

  it('renders healthy, unheld, and split-brain VIPs with member name resolution fallbacks', () => {
    const status = keepalivedStatus({
      members: [
        { serverId: 'srv-1', serverName: 'member-fallback-1', healthy: true },
        { serverId: 'srv-2', serverName: 'member-only-2', healthy: true },
      ],
      detail: {
        case: 'keepalived',
        value: {
          vips: [
            { instance: 'VI_1', virtualRouterId: 51, interface: 'eth0', address: '10.0.0.100/24', holderServerIds: ['srv-1'] },
            { instance: 'VI_2', virtualRouterId: 52, interface: 'eth0', address: '10.0.0.101/24', holderServerIds: [] },
            {
              instance: 'VI_3',
              virtualRouterId: 53,
              interface: 'eth1',
              address: '10.0.0.102/24',
              holderServerIds: ['srv-1', 'srv-2', 'srv-unknown'],
            },
          ],
          members: [
            {
              serverId: 'srv-2',
              serverName: '',
              reachable: false,
              serviceActive: false,
              priority: 100,
              heldVips: [],
              error: 'agent disconnected',
            },
            {
              serverId: 'srv-1',
              serverName: 'lb-override-1',
              reachable: true,
              serviceActive: true,
              priority: 150,
              heldVips: ['10.0.0.100/24', '10.0.0.102/24'],
            },
          ],
        },
      },
    });

    const { vips, members } = setup(status);
    const vipRows = vips();
    expect(vipRows).toHaveLength(3);

    // Single holder uses keepalived member serverName override, no problem caption.
    expect(vipRows[0].cells[4].textContent?.replace(/\s+/g, ' ').trim()).toBe('lb-override-1');

    // No holder shows "Niemand" once (not duplicated as caption).
    expect(vipRows[1].cells[4].textContent?.replace(/\s+/g, ' ').trim()).toBe(L.keinHalter);

    // Split-brain resolves keepalived override, status.members fallback, and raw serverId, plus Split-Brain caption.
    const splitText = vipRows[2].cells[4].textContent?.replace(/\s+/g, ' ').trim();
    expect(splitText).toBe(`lb-override-1, member-only-2, srv-unknown ${L.splitBrain}`);

    // Members sorted by descending priority.
    const memberRows = members();
    expect(memberRows).toHaveLength(2);
    expect(memberRows[0].cells[0].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-1');
    expect(memberRows[0].cells[0].textContent?.trim()).toBe('lb-override-1');
    expect(memberRows[0].cells[1].textContent?.trim()).toBe(L.erreichbar);
    expect(memberRows[0].cells[2].textContent?.trim()).toBe(L.aktiv);
    expect(memberRows[0].cells[3].textContent?.trim()).toBe('150');
    expect(memberRows[0].cells[4].textContent?.trim()).toBe('10.0.0.100/24, 10.0.0.102/24');

    expect(memberRows[1].cells[0].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-2');
    expect(memberRows[1].cells[0].textContent).toContain('srv-2');
    expect(memberRows[1].cells[0].textContent).toContain('agent disconnected');
    expect(memberRows[1].cells[1].textContent?.trim()).toBe(L.nichtErreichbar);
    expect(memberRows[1].cells[2].textContent?.trim()).toBe(L.inaktiv);
    expect(memberRows[1].cells[3].textContent?.trim()).toBe('100');
    expect(memberRows[1].cells[4].textContent?.trim()).toBe(L.keine);
  });

  it.each([Role.READONLY, Role.OPERATOR, Role.ADMIN])(
    'stays read-only without action buttons for role %s',
    (role) => {
      const { el } = setup(keepalivedStatus(), role);
      expect(el.querySelectorAll('button')).toHaveLength(0);
    },
  );
});
