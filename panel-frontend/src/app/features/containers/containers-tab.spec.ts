import { create } from '@bufbuild/protobuf';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  ContainerRuntimeInfoSchema,
  ContainerService,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { testServer } from '../../testing/fixtures';
import type { ContainerRow } from './container-rows';
import { CONTAINERS_SETTINGS, DEFAULT_CONTAINERS_SETTINGS } from './containers-settings';
import { ContainersTab, roleFromName } from './containers-tab';
import { testContainer } from './testing';
import { TEXTE } from '../../i18n/texte';

interface Setup {
  role?: Role;
  /** Capability "containers" the agent announced; undefined = no capabilities known. */
  capability?: boolean;
  connected?: boolean;
  kind?: string;
  confirm?: boolean;
  /** Result of the remove dialog. */
  removal?: { confirmName: string; force: boolean; removeVolumes: boolean } | undefined;
  actionError?: ConnectError;
}

async function setup(o: Setup = {}) {
  const calls: Record<string, unknown>[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(o.confirm ?? true)),
    open: vi.fn(() => ({ closed: of(o.removal) })),
  };
  const list = [
    testContainer({ id: 'aaa111aaa111', name: 'web', state: 'running' }),
    testContainer({
      id: 'bbb222bbb222',
      name: 'db',
      image: 'postgres:17',
      state: 'exited',
      ports: [],
    }),
  ];
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: () => ({
        server: testServer(
          o.capability === undefined
            ? { capabilities: undefined }
            : { capabilities: create(CapabilitiesSchema, { containers: o.capability }) },
        ),
      }),
    });
    router.service(ContainerService, {
      getRuntime: () => ({
        connected: o.connected ?? true,
        runtime: create(ContainerRuntimeInfoSchema, {
          kind: o.kind ?? 'docker',
          version: '27.3.1',
          composeAvailable: true,
          composeVersion: '2.30.0',
        }),
      }),
      listContainers: (req) => {
        calls.push({ list: req.serverId, all: req.all });
        return { containers: list };
      },
      stopContainer: (req) => {
        calls.push({ stop: req.containerId });
        if (o.actionError) {
          throw o.actionError;
        }
        return { container: testContainer({ id: req.containerId, name: 'web', state: 'exited' }) };
      },
      startContainer: (req) => {
        calls.push({ start: req.containerId });
        return { container: testContainer({ id: req.containerId, name: 'db', state: 'running' }) };
      },
      removeContainer: (req) => {
        calls.push({
          remove: req.containerId,
          confirm: req.confirmName,
          force: req.force,
          volumes: req.removeVolumes,
        });
        return {};
      },
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: CONTAINERS_SETTINGS,
        useValue: { ...DEFAULT_CONTAINERS_SETTINGS, listRefreshMs: 0 },
      },
    ],
  });
  const fixture = TestBed.createComponent(ContainersTab);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('role', o.role ?? Role.ADMIN);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

function row(fixture: ComponentFixture<ContainersTab>, name: string): ContainerRow {
  const r = (fixture.componentInstance as unknown as { rows: () => ContainerRow[] })
    .rows()
    .find((x) => x.name === name);
  if (!r) {
    throw new Error(`no row ${name}`);
  }
  return r;
}

const rowNames = (el: HTMLElement) =>
  [...el.querySelectorAll('tbody tr td:first-child button')].map((b) => b.textContent?.trim());

describe('roleFromName', () => {
  const cases: [string, Role][] = [
    ['ROLE_ADMIN', Role.ADMIN],
    ['ROLE_OPERATOR', Role.OPERATOR],
    ['READONLY', Role.READONLY],
    ['bogus', Role.ADMIN],
  ];
  for (const [name, role] of cases) {
    it(name, () => expect(roleFromName(name)).toBe(role));
  }
});

describe('ContainersTab', () => {
  const runtimeCases: { name: string; setup: Setup; lists: boolean; text: string }[] = [
    { name: 'docker found', setup: {}, lists: true, text: 'Docker' },
    { name: 'capability on', setup: { capability: true }, lists: true, text: 'Docker' },
    {
      name: 'capability off by agent policy',
      setup: { capability: false },
      lists: false,
      text: TEXTE.container.runtime.deaktiviertTitel,
    },
    {
      name: 'no runtime',
      setup: { kind: '' },
      lists: false,
      text: TEXTE.container.runtime.keineTitel,
    },
    {
      name: 'agent offline',
      setup: { connected: false },
      lists: false,
      text: TEXTE.container.runtime.offlineTitel,
    },
  ];
  for (const c of runtimeCases) {
    it(`runtime: ${c.name}`, async () => {
      const { el, calls } = await setup(c.setup);
      expect(el.textContent).toContain(c.text);
      expect(calls.some((x) => 'list' in x)).toBe(c.lists);
    });
  }

  it('lists containers including stopped ones', async () => {
    const { el, calls } = await setup();
    expect(calls[0]).toEqual({ list: 'srv-1', all: true });
    expect(rowNames(el)).toEqual(['db', 'web']);
    expect(el.textContent).toContain('0.0.0.0:8080→80/tcp');
    expect(el.querySelector('[data-testid="containers-count"]')?.textContent).toContain(
      '2 Container',
    );
  });

  const roleCases: [string, Role, boolean][] = [
    ['readonly sees no actions', Role.READONLY, false],
    ['operator sees actions', Role.OPERATOR, true],
  ];
  for (const [name, role, actions] of roleCases) {
    it(name, async () => {
      const { el } = await setup({ role });
      const btn = el.querySelector(`[aria-label="${TEXTE.container.aktionenFuer('web')}"]`);
      expect(btn !== null).toBe(actions);
    });
  }

  it('stops after confirmation and reports errors', async () => {
    const ok = await setup();
    await ok.fixture.componentInstance.run(row(ok.fixture, 'web'), 'stop');
    expect(ok.dialog.confirm).toHaveBeenCalled();
    expect(ok.calls).toContainEqual({ stop: 'aaa111aaa111' });
    expect(ok.toast.success).toHaveBeenCalledWith(TEXTE.container.erfolg.stop('web'));
    TestBed.resetTestingModule();

    const cancel = await setup({ confirm: false });
    await cancel.fixture.componentInstance.run(row(cancel.fixture, 'web'), 'stop');
    expect(cancel.calls.some((c) => 'stop' in c)).toBe(false);
    TestBed.resetTestingModule();

    const fail = await setup({ actionError: new ConnectError('policy', Code.FailedPrecondition) });
    await fail.fixture.componentInstance.run(row(fail.fixture, 'web'), 'stop');
    expect(fail.toast.error).toHaveBeenCalledWith(`${TEXTE.container.fehler.abgelehnt} (policy)`, {
      title: TEXTE.container.fehlerTitel.stop('web'),
    });
  });

  it('starts without confirmation', async () => {
    const { fixture, calls, dialog } = await setup();
    await fixture.componentInstance.run(row(fixture, 'db'), 'start');
    expect(dialog.confirm).not.toHaveBeenCalled();
    expect(calls).toContainEqual({ start: 'bbb222bbb222' });
  });

  it('removes only after the name dialog', async () => {
    const dismissed = await setup({ removal: undefined });
    await dismissed.fixture.componentInstance.run(row(dismissed.fixture, 'db'), 'remove');
    expect(dismissed.calls.some((c) => 'remove' in c)).toBe(false);
    TestBed.resetTestingModule();

    const { fixture, calls, el } = await setup({
      removal: { confirmName: 'db', force: false, removeVolumes: true },
    });
    await fixture.componentInstance.run(row(fixture, 'db'), 'remove');
    await settle(fixture);
    expect(calls).toContainEqual({
      remove: 'bbb222bbb222',
      confirm: 'db',
      force: false,
      volumes: true,
    });
    expect(rowNames(el)).toEqual(['web']);
  });
});
