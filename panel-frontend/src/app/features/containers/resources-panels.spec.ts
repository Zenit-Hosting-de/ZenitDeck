import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import {
  ContainerNetworkSchema,
  ContainerVolumeSchema,
  type ContainerNetwork,
  type ContainerVolume,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { TEXTE } from '../../i18n/texte';
import { ContainersApi } from './containers-api';
import { ContainerNetworks, ContainerVolumes } from './resources-panels';

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

describe('ContainerVolumes', () => {
  const T = TEXTE.container.volumes;

  function setup(listVolumes: (serverId: string) => Promise<ContainerVolume[]>) {
    const api = { listVolumes: vi.fn(listVolumes) };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerVolumes);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement, api };
  }

  it('shows skeletons while loading, then renders volumes including unknown sizes/refs', async () => {
    const pending = deferred<ContainerVolume[]>();
    const { fixture, el, api } = setup(() => pending.promise);

    expect(api.listVolumes).toHaveBeenCalledWith('srv-1', expect.any(AbortSignal));
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    pending.resolve([
      create(ContainerVolumeSchema, {
        name: 'pgdata',
        driver: 'local',
        mountpoint: '/var/lib/docker/volumes/pgdata/_data',
        sizeBytes: 2048n,
        refCount: 2,
        createdAt: timestampFromDate(new Date('2026-12-01T10:00:00Z')),
      }),
      create(ContainerVolumeSchema, {
        name: 'cache',
        driver: 'local',
        mountpoint: '/var/lib/docker/volumes/cache/_data',
        sizeBytes: -1n,
        refCount: -1,
      }),
    ]);
    await settle(fixture);

    expect(el.querySelectorAll('tbody tr')).toHaveLength(2);
    expect(el.textContent).toContain('cache');
    expect(el.textContent).toContain('pgdata');
    expect(el.textContent).toContain('/var/lib/docker/volumes/pgdata/_data');
    const cacheCells = [...el.querySelectorAll('tbody tr')[0].querySelectorAll('td')].map((td) =>
      td.textContent?.trim(),
    );
    expect(cacheCells[3]).toBe('–');
    expect(cacheCells[4]).toBe('–');
  });

  it('renders empty state when no volumes exist', async () => {
    const { fixture, el } = setup(async () => []);
    await settle(fixture);
    expect(el.textContent).toContain(T.leer);
  });

  it('renders error alert on failure and reloads on refresh click', async () => {
    let calls = 0;
    const { fixture, el, api } = setup(async () => {
      calls++;
      if (calls === 1) {
        throw new ConnectError('offline', Code.Unavailable);
      }
      return [create(ContainerVolumeSchema, { name: 'recovered', driver: 'local' })];
    });
    await settle(fixture);
    expect(el.textContent).toContain(T.ladeFehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.offline);

    const refreshBtn = el.querySelector(
      `button[aria-label="${TEXTE.container.aktualisieren}"]`,
    ) as HTMLButtonElement;
    refreshBtn.click();
    await settle(fixture);

    expect(api.listVolumes).toHaveBeenCalledTimes(2);
    expect(el.textContent).toContain('recovered');
  });
});

describe('ContainerNetworks', () => {
  const T = TEXTE.container.netzwerke;

  function setup(listNetworks: (serverId: string) => Promise<ContainerNetwork[]>) {
    const api = { listNetworks: vi.fn(listNetworks) };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerNetworks);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement, api };
  }

  it('shows skeletons while loading, then renders networks with internal badge and fallbacks', async () => {
    const pending = deferred<ContainerNetwork[]>();
    const { fixture, el, api } = setup(() => pending.promise);

    expect(api.listNetworks).toHaveBeenCalledWith('srv-1', expect.any(AbortSignal));
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    pending.resolve([
      create(ContainerNetworkSchema, {
        id: 'n1',
        name: 'backend',
        driver: 'bridge',
        scope: 'local',
        subnets: ['172.18.0.0/16'],
        containers: 3,
        internal: true,
      }),
      create(ContainerNetworkSchema, {
        id: 'n2',
        name: 'host',
        driver: 'host',
        scope: 'local',
        subnets: [],
        containers: -1,
        internal: false,
      }),
    ]);
    await settle(fixture);

    const rows = el.querySelectorAll('tbody tr');
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain('backend');
    expect(rows[0].textContent).toContain(T.spalten.intern);
    expect(rows[0].textContent).toContain('172.18.0.0/16');
    expect(rows[1].textContent).toContain('host');
    expect(rows[1].querySelector('z-badge')).toBeNull();
    const hostCells = [...rows[1].querySelectorAll('td')].map((td) => td.textContent?.trim());
    expect(hostCells[3]).toBe('–');
    expect(hostCells[4]).toBe('–');
  });

  it('renders empty state when no networks exist', async () => {
    const { fixture, el } = setup(async () => []);
    await settle(fixture);
    expect(el.textContent).toContain(T.leer);
  });

  it('renders error alert on failure and reloads on refresh click', async () => {
    let calls = 0;
    const { fixture, el, api } = setup(async () => {
      calls++;
      if (calls === 1) {
        throw new ConnectError('denied', Code.PermissionDenied);
      }
      return [create(ContainerNetworkSchema, { id: 'n3', name: 'recovered', driver: 'bridge' })];
    });
    await settle(fixture);
    expect(el.textContent).toContain(T.ladeFehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.keineBerechtigung);

    const refreshBtn = el.querySelector(
      `button[aria-label="${TEXTE.container.aktualisieren}"]`,
    ) as HTMLButtonElement;
    refreshBtn.click();
    await settle(fixture);

    expect(api.listNetworks).toHaveBeenCalledTimes(2);
    expect(el.textContent).toContain('recovered');
  });
});
