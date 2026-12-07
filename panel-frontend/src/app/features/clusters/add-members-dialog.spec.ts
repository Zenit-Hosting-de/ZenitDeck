import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import { LogicalClusterService, type AddMembersRequest } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerService, ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AddMembersDialog } from './add-members-dialog';
import { CLUSTERS_SETTINGS, DEFAULT_CLUSTERS_SETTINGS } from './clusters-settings';
import { buttonByText, label, settle, typeInto } from './spec-helpers';
import { TEXTE } from '../../i18n/texte';

const H = TEXTE.cluster.hinzufuegenDialog;

const SERVERS = [
  { id: 'srv-1', name: 'web-01', status: ServerStatus.ONLINE, labels: { env: 'prod' } },
  { id: 'srv-3', name: 'web-03', status: ServerStatus.ONLINE, labels: { env: 'prod' } },
  { id: 'srv-2', name: 'db-01', status: ServerStatus.OFFLINE, labels: { env: 'dev' } },
];

async function setup(memberIds: string[] = ['srv-1']) {
  const filters: Record<string, string>[] = [];
  const requests: AddMembersRequest[] = [];
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      listServers: (req) => {
        filters.push({ ...req.labels });
        return {
          servers: SERVERS.filter((s) =>
            Object.entries(req.labels).every(([k, v]) => (s.labels as Record<string, string>)[k] === v),
          ),
        };
      },
    });
    router.service(LogicalClusterService, {
      addMembers: (req) => {
        requests.push(req);
        return { members: [] };
      },
    });
  });
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { clusterId: 'c1', memberIds } },
      { provide: CLUSTERS_SETTINGS, useValue: DEFAULT_CLUSTERS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(AddMembersDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const candidates = () => [...el.querySelectorAll('[data-testid="candidate"]')].map(label);
  const check = async (name: string) => {
    const row = [...el.querySelectorAll('[data-testid="candidate"]')].find((r) => label(r).includes(name))!;
    row.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click();
    await settle(fixture);
  };
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, filters, requests, ref, candidates, check, submitForm };
}

describe('AddMembersDialog', () => {
  it('offers servers that are not yet members, sorted by name', async () => {
    const { candidates } = await setup();
    const rows = candidates();
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('db-01');
    expect(rows[1]).toContain('web-03');
  });

  it('sends the label filter to the panel', async () => {
    const { el, fixture, filters, candidates } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#add-members-filter')!, 'env=prod');
    await new Promise((r) => setTimeout(r, 350));
    await settle(fixture);
    expect(filters.at(-1)).toEqual({ env: 'prod' });
    expect(candidates().map((c) => c.split(' ')[0])).toEqual(['web-03']);
  });

  it('tells when every matching server is a member', async () => {
    const { el } = await setup(['srv-1', 'srv-2', 'srv-3']);
    expect(el.querySelector('[data-testid="no-candidates"]')?.textContent?.trim()).toBe(H.alleMitglied);
  });

  it('requires a selection', async () => {
    const { el, submitForm, requests } = await setup();
    await submitForm();
    expect(requests).toHaveLength(0);
    expect([...el.querySelectorAll('[role="alert"]')].map((e) => e.textContent?.trim())).toContain(H.keineAuswahl);
  });

  it('adds the chosen servers with roles', async () => {
    const { el, fixture, check, submitForm, requests, ref } = await setup();
    await check('web-03');
    typeInto(el.querySelector<HTMLInputElement>('#add-members-roles')!, 'web');
    await settle(fixture);
    expect(buttonByText(el, H.hinzufuegen(1))).toBeTruthy();
    await submitForm();
    expect(requests).toHaveLength(1);
    expect(requests[0].clusterId).toBe('c1');
    expect(requests[0].members.map((m) => [m.serverId, m.roles])).toEqual([['srv-3', ['web']]]);
    expect(ref.close).toHaveBeenCalledWith(1);
  });
});
