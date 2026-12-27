import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  LogicalClusterService,
  type PutConfigItemRequest,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { CLUSTERS_SETTINGS, DEFAULT_CLUSTERS_SETTINGS } from './clusters-settings';
import { ConfigItemDialog, type ConfigItemDialogData } from './config-item-dialog';
import { buttonByText, settle, typeInto } from './spec-helpers';
import { testItem } from './testing';
import { TEXTE } from '../../i18n/texte';

const E = TEXTE.cluster.elementDialog;
const KINDS = [
  { kind: 'sysctl', description: 'Kernel', schemaJson: '{}' },
  { kind: 'ntp', description: 'Zeit', schemaJson: '{}' },
  { kind: 'packages', description: 'Pakete', schemaJson: '{}' },
  { kind: 'ssh_keys', description: 'SSH', schemaJson: '{}' },
];

async function setup(
  data: Partial<ConfigItemDialogData> = {},
  putHandler?: (req: PutConfigItemRequest) => Promise<{ item: ReturnType<typeof testItem> }> | { item: ReturnType<typeof testItem> },
) {
  const requests: PutConfigItemRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(LogicalClusterService, {
      putConfigItem: async (req) => {
        requests.push(req);
        if (putHandler) {
          return putHandler(req);
        }
        return { item: testItem({ id: req.itemId || 'new', name: req.name, kind: req.kind }) };
      },
    }),
  );
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { clusterId: 'c1', kinds: KINDS, ...data } },
      { provide: CLUSTERS_SETTINGS, useValue: DEFAULT_CLUSTERS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(ConfigItemDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const input = (id: string) => el.querySelector<HTMLInputElement>(`#${id}`)!;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  const choose = async (kind: string) => {
    typeInto(el.querySelector<HTMLSelectElement>('#item-kind')!, kind);
    await settle(fixture);
  };
  return { fixture, el, input, submitForm, choose, requests, ref };
}

const errors = (el: HTMLElement) =>
  [...el.querySelectorAll('.z-field__error, [role="alert"]')].map((e) => e.textContent?.trim() ?? '');

describe('ConfigItemDialog', () => {
  it('offers editor kinds first and raw JSON for unknown kinds', async () => {
    const { el, choose } = await setup();
    const options = [...el.querySelectorAll('#item-kind option')].map((o) => (o as HTMLOptionElement).value);
    expect(options).toEqual(['sysctl', 'ntp', 'packages', 'ssh_keys']);
    expect(el.querySelector('[data-testid="sysctl-editor"]')).not.toBeNull();
    await choose('ntp');
    expect(el.querySelector('[data-testid="ntp-editor"]')).not.toBeNull();
    await choose('packages');
    expect(el.querySelector('[data-testid="packages-editor"]')).not.toBeNull();
    await choose('ssh_keys');
    expect(el.querySelector('#item-raw')).not.toBeNull();
  });

  it('saves a sysctl table', async () => {
    const { el, fixture, input, submitForm, requests, ref } = await setup();
    typeInto(input('item-name'), 'kernel-netz');
    typeInto(input('item-roles'), 'web, db');
    typeInto(input('sysctl-key-0'), ' net.ipv4.ip_forward ');
    typeInto(input('sysctl-value-0'), '1');
    buttonByText(el, E.parameterHinzufuegen).click();
    await settle(fixture);
    typeInto(input('sysctl-key-1'), 'vm.swappiness');
    typeInto(input('sysctl-value-1'), '10');
    await submitForm();
    expect(requests).toHaveLength(1);
    expect(requests[0].clusterId).toBe('c1');
    expect(requests[0].name).toBe('kernel-netz');
    expect(requests[0].kind).toBe('sysctl');
    expect(requests[0].roles).toEqual(['db', 'web']);
    expect(JSON.parse(requests[0].specJson)).toEqual({
      values: { 'net.ipv4.ip_forward': '1', 'vm.swappiness': '10' },
    });
    expect(requests[0].expectedVersion).toBe(0);
    expect(ref.close).toHaveBeenCalled();
  });

  it.each([
    { name: 'duplicate key', keys: ['vm.swappiness', 'vm.swappiness'], error: E.schluesselDoppelt('vm.swappiness') },
    { name: 'bad key', keys: ['VM Swap'], error: E.schluesselFormat },
    { name: 'missing key', keys: [''], error: E.schluesselFehlt },
  ])('rejects a sysctl table with $name', async ({ keys, error }) => {
    const { el, fixture, input, submitForm, requests } = await setup();
    typeInto(input('item-name'), 'kernel');
    for (let i = 0; i < keys.length; i++) {
      if (i > 0) {
        buttonByText(el, E.parameterHinzufuegen).click();
        await settle(fixture);
      }
      typeInto(input(`sysctl-key-${i}`), keys[i]);
      typeInto(input(`sysctl-value-${i}`), '1');
    }
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(errors(el)).toContain(error);
  });

  it('saves time servers', async () => {
    const { input, submitForm, choose, requests } = await setup();
    await choose('ntp');
    typeInto(input('item-name'), 'zeit');
    typeInto(input('ntp-host-0'), '0.pool.ntp.org');
    typeInto(input('ntp-offset'), '0,5');
    await submitForm();
    expect(JSON.parse(requests[0].specJson)).toEqual({
      servers: ['0.pool.ntp.org'],
      require_synchronized: true,
      max_offset_seconds: 0.5,
    });
  });

  it('rejects an invalid time server', async () => {
    const { el, input, submitForm, choose, requests } = await setup();
    await choose('ntp');
    typeInto(input('item-name'), 'zeit');
    typeInto(input('ntp-host-0'), 'not a host!');
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(errors(el)).toContain(E.serverUngueltig);
  });

  it('saves package lists', async () => {
    const { el, input, submitForm, choose, requests } = await setup();
    await choose('packages');
    typeInto(input('item-name'), 'pakete');
    typeInto(el.querySelector<HTMLTextAreaElement>('#packages-installed')!, 'nginx\ncurl');
    typeInto(el.querySelector<HTMLTextAreaElement>('#packages-absent')!, 'telnet');
    await submitForm();
    expect(JSON.parse(requests[0].specJson)).toEqual({ installed: ['nginx', 'curl'], absent: ['telnet'] });
  });

  it('rejects empty package lists', async () => {
    const { el, input, submitForm, choose, requests } = await setup();
    await choose('packages');
    typeInto(input('item-name'), 'pakete');
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(errors(el)).toContain(E.paketeLeer);
  });

  it('edits an existing item with its version', async () => {
    const { el, input, submitForm, requests } = await setup({ item: testItem() });
    expect(input('item-name').value).toBe('kernel');
    expect(input('sysctl-key-0').value).not.toBe('');
    expect([...el.querySelectorAll('#item-kind option')].map((o) => (o as HTMLOptionElement).value)).toEqual([
      'sysctl',
    ]);
    await submitForm();
    expect(requests[0].itemId).toBe('i1');
    expect(requests[0].expectedVersion).toBe(3);
  });

  it('falls back to editor kinds when panel returns none and supports removing rows', async () => {
    const { el, fixture, input } = await setup({ kinds: [] });
    const options = [...el.querySelectorAll('#item-kind option')].map((o) => (o as HTMLOptionElement).value);
    expect(options).toEqual(['sysctl', 'ntp', 'packages']);

    el.querySelector<HTMLButtonElement>(`[aria-label="${E.parameterEntfernen('')}"]`)!.click();
    await settle(fixture);
    expect(el.textContent).toContain(E.keineParameter);

    typeInto(el.querySelector<HTMLSelectElement>('#item-kind')!, 'ntp');
    await settle(fixture);
    expect(input('ntp-host-0')).not.toBeNull();
    buttonByText(el, E.serverHinzufuegen).click();
    await settle(fixture);
    expect(input('ntp-host-1')).not.toBeNull();
    el.querySelector<HTMLButtonElement>(`[aria-label="${E.serverEntfernen('')}"]`)!.click();
    await settle(fixture);
    expect(el.querySelector('#ntp-host-1')).toBeNull();
  });

  it('validates and saves raw JSON for unknown kinds', async () => {
    const { el, input, choose, submitForm, requests } = await setup();
    await choose('ssh_keys');
    typeInto(input('item-name'), 'keys');
    typeInto(el.querySelector<HTMLTextAreaElement>('#item-raw')!, '[]');
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(errors(el)).toContain(E.jsonUngueltig);

    typeInto(el.querySelector<HTMLTextAreaElement>('#item-raw')!, '{"keys":["ssh-ed25519 abc"]}');
    await submitForm();
    expect(JSON.parse(requests[0].specJson)).toEqual({ keys: ['ssh-ed25519 abc'] });
  });

  it('shows API error detail, prevents duplicate submits, and closes on cancel', async () => {
    let resolveSave!: (value: { item: ReturnType<typeof testItem> }) => void;
    let first = true;
    const { el, fixture, input, submitForm, requests, ref } = await setup({}, (req) => {
      if (first) {
        first = false;
        throw new ConnectError('version conflict', Code.Aborted);
      }
      return new Promise((resolve) => {
        resolveSave = resolve;
        void req;
      });
    });
    typeInto(input('item-name'), 'kernel');
    typeInto(input('sysctl-key-0'), 'vm.swappiness');
    typeInto(input('sysctl-value-0'), '10');
    await submitForm();
    expect(el.textContent).toContain(TEXTE.cluster.konfiguration.fehlerTitel);
    expect(el.textContent).toContain('version conflict');
    expect(ref.close).not.toHaveBeenCalled();

    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    expect(requests).toHaveLength(2);

    resolveSave({ item: testItem({ name: 'kernel' }) });
    await settle(fixture);
    expect(ref.close).toHaveBeenCalledTimes(1);

    buttonByText(el, E.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
