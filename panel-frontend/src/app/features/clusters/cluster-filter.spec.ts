import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import { LogicalClusterService } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ClusterFilter, filterByMembers } from './cluster-filter';
import { settle, typeInto } from './spec-helpers';
import { testCluster, testMember } from './testing';

describe('filterByMembers', () => {
  const servers = [{ id: 'a' }, { id: 'b' }, { id: 'c' }];
  it.each([
    { members: null, expected: ['a', 'b', 'c'] },
    { members: new Set<string>(), expected: [] },
    { members: new Set(['b', 'x']), expected: ['b'] },
  ])('keeps $expected', ({ members, expected }) => {
    expect(filterByMembers(servers, members).map((s) => s.id)).toEqual(expected);
  });
});

@Component({
  imports: [ClusterFilter],
  template: `<app-cluster-filter [(clusterId)]="cluster" (membersChange)="members.set($event)" />`,
})
class Host {
  readonly cluster = signal('');
  readonly members = signal<ReadonlySet<string> | null | undefined>(undefined);
}

describe('ClusterFilter', () => {
  it('lists clusters and emits the members of the chosen one', async () => {
    const transport = createRouterTransport((router) =>
      router.service(LogicalClusterService, {
        listClusters: () => ({
          clusters: [testCluster({ id: 'z', name: 'zeta' }), testCluster({ id: 'c1', name: 'alpha' })],
        }),
        getCluster: (req) => ({
          cluster: testCluster({ id: req.clusterId }),
          members: [testMember(), testMember({ serverId: 'srv-9' })],
        }),
      }),
    );
    TestBed.configureTestingModule({ providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }] });
    const fixture = TestBed.createComponent(Host);
    await settle(fixture);
    const select = (fixture.nativeElement as HTMLElement).querySelector('select')!;
    expect([...select.options].map((o) => o.textContent?.trim())).toEqual(['Alle Cluster', 'alpha', 'zeta']);
    expect(fixture.componentInstance.members()).toBeNull();

    typeInto(select, 'c1');
    await settle(fixture, 6);
    expect(fixture.componentInstance.cluster()).toBe('c1');
    expect([...(fixture.componentInstance.members() ?? [])].sort()).toEqual(['srv-1', 'srv-9']);

    typeInto(select, '');
    await settle(fixture);
    expect(fixture.componentInstance.members()).toBeNull();
  });
});
