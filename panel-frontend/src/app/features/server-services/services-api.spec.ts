import { TestBed } from '@angular/core/testing';
import { timestampDate } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import { UnitOperation } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { ServiceUnitService } from '../../../gen/zenitdeck/api/v1/services_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ServicesApi } from './services-api';
import { testEntry, testUnit } from './testing';

describe('ServicesApi', () => {
  const calls: unknown[] = [];

  beforeEach(() => {
    calls.length = 0;
    const transport = createRouterTransport((router) =>
      router.service(ServiceUnitService, {
        listUnits: (req) => {
          calls.push({ list: req.serverId, patterns: req.patterns, states: req.states });
          return { units: [testUnit()] };
        },
        getUnit: (req) => {
          calls.push({ get: req.unit });
          return { unit: testUnit({ name: req.unit, restarts: 2 }) };
        },
        controlUnit: (req) => {
          calls.push({ control: req.unit, op: req.op });
          return { unit: testUnit({ name: req.unit, activeState: 'inactive' }) };
        },
        queryJournal: (req) => {
          calls.push({
            unit: req.unit,
            since: req.since && timestampDate(req.since).toISOString(),
            until: req.until && timestampDate(req.until).toISOString(),
            limit: req.limit,
            maxPriority: req.maxPriority,
            grep: req.grep,
            cursor: req.cursor,
            boot: req.bootCurrent,
          });
          return { entries: [testEntry(1), testEntry(2)], nextCursor: 'c2', truncated: true };
        },
        async *followJournal(req) {
          calls.push({ follow: req.unit, backlog: req.backlog, maxPriority: req.maxPriority, grep: req.grep });
          yield { entries: [testEntry(3)], dropped: 0n };
          yield { entries: [testEntry(4)], dropped: 5n };
        },
      }),
    );
    TestBed.configureTestingModule({ providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }] });
  });

  it('lists units with filters', async () => {
    const units = await TestBed.inject(ServicesApi).listUnits('srv-1', { patterns: ['nginx*'], states: ['failed'] });
    expect(units.map((u) => u.name)).toEqual(['nginx.service']);
    expect(calls).toEqual([{ list: 'srv-1', patterns: ['nginx*'], states: ['failed'] }]);
  });

  it('gets and controls a unit', async () => {
    const api = TestBed.inject(ServicesApi);
    expect((await api.getUnit('srv-1', 'ssh.service'))?.restarts).toBe(2);
    expect((await api.controlUnit('srv-1', 'ssh.service', UnitOperation.STOP))?.activeState).toBe('inactive');
    expect(calls).toEqual([{ get: 'ssh.service' }, { control: 'ssh.service', op: UnitOperation.STOP }]);
  });

  it.each([
    {
      name: 'newest entries without bounds',
      params: { serverId: 's', unit: '', grep: '', limit: 0 },
      want: { unit: '', since: undefined, until: undefined, limit: 0, maxPriority: undefined, grep: '', cursor: '', boot: false },
    },
    {
      name: 'all filters',
      params: {
        serverId: 's',
        unit: 'nginx.service',
        grep: 'error',
        maxPriority: 3,
        limit: 200,
        since: new Date('2026-12-07T11:00:00Z'),
        until: new Date('2026-12-07T12:00:00Z'),
        cursor: 'abc',
        bootCurrent: true,
      },
      want: {
        unit: 'nginx.service',
        since: '2026-12-07T11:00:00.000Z',
        until: '2026-12-07T12:00:00.000Z',
        limit: 200,
        maxPriority: 3,
        grep: 'error',
        cursor: 'abc',
        boot: true,
      },
    },
  ])('queries the journal: $name', async ({ params, want }) => {
    const page = await TestBed.inject(ServicesApi).queryJournal(params);
    expect(page.entries.map((e) => e.cursor)).toEqual(['c1', 'c2']);
    expect(page.nextCursor).toBe('c2');
    expect(page.truncated).toBe(true);
    expect(calls).toEqual([want]);
  });

  it('follows the journal and reports the open stream', async () => {
    const onOpen = vi.fn();
    const cursors: string[] = [];
    let dropped = 0n;
    const stream = TestBed.inject(ServicesApi).followJournal(
      { serverId: 's', unit: 'nginx.service', grep: 'x', maxPriority: 4 },
      50,
      { onOpen },
    );
    for await (const msg of stream) {
      cursors.push(...msg.entries.map((e) => e.cursor));
      dropped += msg.dropped;
    }
    expect(cursors).toEqual(['c3', 'c4']);
    expect(dropped).toBe(5n);
    expect(onOpen).toHaveBeenCalled();
    expect(calls).toEqual([{ follow: 'nginx.service', backlog: 50, maxPriority: 4, grep: 'x' }]);
  });

  it('uses empty defaults for listUnits filter and followJournal options', async () => {
    const api = TestBed.inject(ServicesApi);
    const controller = new AbortController();
    await api.listUnits('srv-2', undefined, controller.signal);
    const stream = api.followJournal({ serverId: 'srv-2', unit: '', grep: '' }, 10);
    const received: string[] = [];
    for await (const msg of stream) {
      received.push(...msg.entries.map((e) => e.cursor));
    }
    expect(received).toEqual(['c3', 'c4']);
    expect(calls).toEqual([
      { list: 'srv-2', patterns: [], states: [] },
      { follow: '', backlog: 10, maxPriority: undefined, grep: '' },
    ]);
  });
});
