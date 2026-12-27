import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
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

async function setup(
  memberIds: string[] = ['srv-1'],
  opts: { failList?: boolean; failAdd?: boolean; servers?: typeof SERVERS } = {},
) {
  const filters: Record<string, string>[] = [];
  const requests: AddMembersRequest[] = [];
  const pool = opts.servers ?? SERVERS;
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      listServers: (req) => {
        if (opts.failList) {
          throw new ConnectError('servers down', Code.Unavailable);
        }
        filters.push({ ...req.labels });
        return {
          servers: pool.filter((s) =>
            Object.entries(req.labels).every(([k, v]) => (s.labels as Record<string, string>)[k] === v),
          ),
        };
      },
    });
    router.service(LogicalClusterService, {
      addMembers: (req) => {
        requests.push(req);
        if (opts.failAdd) {
          throw new ConnectError('quota exceeded', Code.ResourceExhausted);
        }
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

  it('tells when every matching server is a member or none match', async () => {
    const allMembers = await setup(['srv-1', 'srv-2', 'srv-3']);
    expect(allMembers.el.querySelector('[data-testid="no-candidates"]')?.textContent?.trim()).toBe(H.alleMitglied);

    TestBed.resetTestingModule();
    const none = await setup([], { servers: [] });
    expect(none.el.querySelector('[data-testid="no-candidates"]')?.textContent?.trim()).toBe(H.keineServer);
  });

  it('shows server load error alert when listServers fails', async () => {
    const { el } = await setup([], { failList: true });
    expect(el.querySelector('[role="alert"]')?.textContent?.trim()).toBe(H.ladeFehler);
  });

  it('toggles all candidates with indeterminate state', async () => {
    const { el, fixture, check } = await setup();
    const allCheckbox = [...el.querySelectorAll('z-checkbox')]
      .find((c) => label(c).includes(H.alleAuswaehlen))!
      .querySelector<HTMLInputElement>('input[type="checkbox"]')!;
    expect(allCheckbox.checked).toBe(false);
    expect(allCheckbox.indeterminate).toBe(false);

    await check('db-01');
    expect(allCheckbox.indeterminate).toBe(true);

    allCheckbox.click();
    await settle(fixture);
    expect(allCheckbox.checked).toBe(true);
    expect(el.textContent).toContain(H.ausgewaehlt(2));

    allCheckbox.click();
    await settle(fixture);
    expect(allCheckbox.checked).toBe(false);
    expect(el.textContent).toContain(H.ausgewaehlt(0));
  });

  it('requires a selection and validates filter and roles', async () => {
    const { el, fixture, filters, check, submitForm, requests } = await setup();
    await submitForm();
    expect(requests).toHaveLength(0);
    expect([...el.querySelectorAll('[role="alert"]')].map((e) => e.textContent?.trim())).toContain(H.keineAuswahl);

    const beforeFilters = filters.length;
    typeInto(el.querySelector<HTMLInputElement>('#add-members-filter')!, 'invalid-entry');
    await new Promise((r) => setTimeout(r, 350));
    await settle(fixture);
    expect(filters).toHaveLength(beforeFilters);
    expect(el.textContent).toContain(H.filterUngueltig('invalid-entry'));

    await check('web-03');
    typeInto(el.querySelector<HTMLInputElement>('#add-members-roles')!, 'BadRole');
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(el.textContent).toContain(TEXTE.cluster.rolleUngueltig('BadRole'));
  });

  it('adds the chosen servers with roles and handles API error and cancel', async () => {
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

    TestBed.resetTestingModule();
    const errored = await setup(['srv-1'], { failAdd: true });
    await errored.check('web-03');
    await errored.submitForm();
    expect(errored.el.textContent).toContain(TEXTE.cluster.mitglieder.fehlerTitel);
    expect(errored.ref.close).not.toHaveBeenCalled();

    buttonByText(errored.el, H.abbrechen).click();
    expect(errored.ref.close).toHaveBeenCalledWith();
  });
});
