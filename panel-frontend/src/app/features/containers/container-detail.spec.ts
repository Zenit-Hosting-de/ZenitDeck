import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import {
  ContainerDetailsSchema,
  ContainerMountSchema,
  type ContainerDetails,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { TEXTE } from '../../i18n/texte';
import { ContainerDetail, detailFacts } from './container-detail';
import { ContainersApi } from './containers-api';
import { testContainer } from './testing';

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

function detailsFor(
  id: string,
  name: string,
  image: string,
  overrides: Partial<Omit<ContainerDetails, '$typeName'>> = {},
): ContainerDetails {
  return create(ContainerDetailsSchema, {
    container: testContainer({ id, name, image }),
    envKeys: [],
    mounts: [],
    command: [],
    entrypoint: [],
    networks: [],
    ...overrides,
  });
}

function clickTab(el: HTMLElement, label: string): void {
  const tab = [...el.querySelectorAll('[role="tab"]')].find(
    (b) => b.textContent?.trim() === label,
  ) as HTMLButtonElement | undefined;
  if (!tab) {
    throw new Error(`tab not found: ${label}`);
  }
  tab.click();
}

describe('detailFacts', () => {
  const T = TEXTE.container.detail;

  it('formats populated container details and omits environment values', () => {
    const d = detailsFor('0123456789abcdef', 'web', 'nginx:1.27', {
      health: 'healthy',
      command: ['nginx', '-g', 'daemon off;'],
      entrypoint: ['/docker-entrypoint.sh'],
      restartPolicy: 'unless-stopped',
      startedAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
      finishedAt: timestampFromDate(new Date(0)),
      exitCode: 0,
      user: 'nginx',
      workingDir: '/app',
      hostname: 'web-host',
      networks: ['frontend', 'backend'],
      privileged: true,
      envKeys: ['SECRET_TOKEN'],
      container: testContainer({
        id: '0123456789abcdef',
        name: 'web',
        image: 'nginx:1.27',
        state: 'running',
        restartCount: 3,
      }),
    });
    const facts = Object.fromEntries(detailFacts(d, 'de-DE').map((f) => [f.term, f.value]));
    expect(facts[T.id]).toBe('0123456789ab');
    expect(facts[T.image]).toBe('nginx:1.27');
    expect(facts[T.gesundheit]).toBe('healthy');
    expect(facts[T.befehl]).toBe('nginx -g daemon off;');
    expect(facts[T.entrypoint]).toBe('/docker-entrypoint.sh');
    expect(facts[T.neustartRichtlinie]).toBe('unless-stopped');
    expect(facts[T.neustarts]).toBe('3');
    expect(facts[T.gestartet]).not.toBe(T.leer);
    expect(facts[T.beendet]).toBe(T.leer);
    expect(facts[T.benutzer]).toBe('nginx');
    expect(facts[T.arbeitsverzeichnis]).toBe('/app');
    expect(facts[T.hostname]).toBe('web-host');
    expect(facts[T.netzwerke]).toBe('frontend, backend');
    expect(facts[T.privilegiert]).toBe(TEXTE.container.runtime.ja);
    expect(JSON.stringify(facts)).not.toContain('SECRET_TOKEN');
  });

  it('uses dashes when optional fields and container are missing', () => {
    const d = create(ContainerDetailsSchema, { container: undefined, privileged: false });
    const facts = Object.fromEntries(detailFacts(d, 'de-DE').map((f) => [f.term, f.value]));
    expect(facts[T.id]).toBe(T.leer);
    expect(facts[T.image]).toBe(T.leer);
    expect(facts[T.zustand]).toBe(T.leer);
    expect(facts[T.neustarts]).toBe('0');
    expect(facts[T.privilegiert]).toBe(TEXTE.container.runtime.nein);
  });
});

describe('ContainerDetail', () => {
  const T = TEXTE.container.detail;
  const TT = TEXTE.container.terminal;

  it('ignores stale inspect responses after containerId changes', async () => {
    const first = deferred<ContainerDetails | undefined>();
    const second = deferred<ContainerDetails | undefined>();
    const api = {
      inspect: vi.fn((_serverId: string, containerId: string) =>
        containerId === 'ctr-1' ? first.promise : second.promise,
      ),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'ctr-1');
    fixture.detectChanges();

    fixture.componentRef.setInput('containerId', 'ctr-2');
    fixture.detectChanges();
    second.resolve(detailsFor('ctr-2', 'fresh-container', 'redis:7'));
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain('redis:7');

    first.resolve(detailsFor('ctr-1', 'stale-container', 'nginx:stale'));
    await settle(fixture);
    expect(el.textContent).toContain('redis:7');
    expect(el.textContent).not.toContain('nginx:stale');
    fixture.destroy();
  });

  it('ignores stale inspect responses after serverId changes with the same containerId', async () => {
    const srv1 = deferred<ContainerDetails | undefined>();
    const srv2 = deferred<ContainerDetails | undefined>();
    const api = {
      inspect: vi.fn((serverId: string) =>
        serverId === 'srv-1' ? srv1.promise : srv2.promise,
      ),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'same-id');
    fixture.detectChanges();

    fixture.componentRef.setInput('serverId', 'srv-2');
    fixture.detectChanges();
    srv2.resolve(detailsFor('same-id', 'srv2-app', 'postgres:17'));
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain('postgres:17');

    srv1.resolve(detailsFor('same-id', 'srv1-app', 'mysql:stale'));
    await settle(fixture);
    expect(el.textContent).toContain('postgres:17');
    expect(el.textContent).not.toContain('mysql:stale');
    fixture.destroy();
  });

  it('shows skeleton while loading, fallback name, and emits closed on close button', async () => {
    const pending = deferred<ContainerDetails | undefined>();
    const api = { inspect: vi.fn(() => pending.promise) };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    const closed = vi.fn();
    fixture.componentInstance.closed.subscribe(closed);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'abcdef0123456789');
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('z-skeleton')).not.toBeNull();
    expect(el.textContent).toContain('abcdef012345');

    (el.querySelector(`button[aria-label="${T.schliessen}"]`) as HTMLButtonElement).click();
    expect(closed).toHaveBeenCalledTimes(1);
    pending.resolve(undefined);
    await settle(fixture);
    fixture.destroy();
  });

  it('renders error alert when inspect fails and reloads when revision changes', async () => {
    let calls = 0;
    const api = {
      inspect: vi.fn(async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('gone', Code.NotFound);
        }
        return detailsFor('ctr-1', 'web', 'nginx:1.27');
      }),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'ctr-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain(T.ladeFehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.nichtGefunden);

    fixture.componentRef.setInput('revision', 1);
    await settle(fixture);
    expect(api.inspect).toHaveBeenCalledTimes(2);
    expect(el.textContent).toContain('nginx:1.27');
    fixture.destroy();
  });

  it('renders privileged warning, masked env keys, mounts, and hides terminal tab when canExec is false', async () => {
    const api = {
      inspect: vi.fn(async () =>
        detailsFor('ctr-1', 'web', 'nginx:1.27', {
          privileged: true,
          envKeys: ['API_KEY', 'DB_PASS'],
          mounts: [
            create(ContainerMountSchema, {
              type: 'bind',
              source: '/etc/nginx',
              destination: '/config',
              readOnly: true,
            }),
            create(ContainerMountSchema, {
              type: 'volume',
              source: 'data',
              destination: '/var/data',
              readOnly: false,
            }),
          ],
        }),
      ),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'ctr-1');
    fixture.componentRef.setInput('canExec', false);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.textContent).toContain(T.privilegiertWarnung);
    expect(el.querySelector('app-container-logs')).toBeNull();
    expect(el.textContent).not.toContain(T.tabs.terminal);

    clickTab(el, T.tabs.umgebung);
    fixture.detectChanges();
    expect(el.textContent).toContain('API_KEY');
    expect(el.querySelectorAll('[data-testid="env-masked"]')).toHaveLength(2);

    clickTab(el, T.tabs.mounts);
    fixture.detectChanges();
    expect(el.textContent).toContain('/etc/nginx');
    expect(el.textContent).toContain(T.nurLesen);
    expect(el.textContent).toContain(T.lesenSchreiben);

    // Lazily mounts logs on first visit and keeps them alive across tab switches
    // even when canExec is false.
    clickTab(el, T.tabs.logs);
    fixture.detectChanges();
    const logsEl = el.querySelector('app-container-logs');
    expect(logsEl).not.toBeNull();

    clickTab(el, T.tabs.uebersicht);
    fixture.detectChanges();
    expect(el.querySelector('app-container-logs')).toBe(logsEl);
    fixture.destroy();
  });

  it('resets keepAlive tabs when containerId changes', async () => {
    const api = {
      inspect: vi.fn(async (_serverId: string, containerId: string) =>
        detailsFor(containerId, `app-${containerId}`, 'nginx:1.27'),
      ),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'ctr-1');
    fixture.componentRef.setInput('canExec', false);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    clickTab(el, T.tabs.logs);
    fixture.detectChanges();
    expect(el.querySelector('app-container-logs')).not.toBeNull();

    clickTab(el, T.tabs.uebersicht);
    fixture.detectChanges();
    expect(el.querySelector('app-container-logs')).not.toBeNull();

    fixture.componentRef.setInput('containerId', 'ctr-2');
    await settle(fixture);
    expect(el.textContent).toContain('app-ctr-2');
    expect(el.querySelector('app-container-logs')).toBeNull();
    fixture.destroy();
  });

  it('shows empty messages for env/mounts and gates terminal tab on running state', async () => {
    const api = {
      inspect: vi.fn(async () =>
        detailsFor('ctr-stopped', 'job', 'alpine:3', {
          container: testContainer({ id: 'ctr-stopped', name: 'job', state: 'exited' }),
        }),
      ),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'ctr-stopped');
    fixture.componentRef.setInput('canExec', true);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    clickTab(el, T.tabs.umgebung);
    fixture.detectChanges();
    expect(el.textContent).toContain(T.umgebungLeer);

    clickTab(el, T.tabs.mounts);
    fixture.detectChanges();
    expect(el.textContent).toContain(T.mountsLeer);

    clickTab(el, T.tabs.terminal);
    fixture.detectChanges();
    expect(el.textContent).toContain(TT.nichtLaufend);
    expect(el.querySelector('app-container-exec')).toBeNull();

    // Switching to a running container renders the exec component lazily.
    api.inspect.mockResolvedValue(
      detailsFor('ctr-run', 'web', 'nginx:1.27', {
        container: testContainer({ id: 'ctr-run', name: 'web', state: 'running' }),
      }),
    );
    fixture.componentRef.setInput('containerId', 'ctr-run');
    await settle(fixture);
    expect(el.querySelector('app-container-exec')).not.toBeNull();

    // With canExec=true, switching from logs to overview also keeps logs alive.
    clickTab(el, T.tabs.logs);
    fixture.detectChanges();
    expect(el.querySelector('app-container-logs')).not.toBeNull();
    clickTab(el, T.tabs.uebersicht);
    fixture.detectChanges();
    expect(el.querySelector('app-container-logs')).not.toBeNull();
    fixture.destroy();
  });
});

