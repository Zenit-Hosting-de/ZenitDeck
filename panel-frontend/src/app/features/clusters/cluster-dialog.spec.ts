import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  ClusterTypeSchema,
  LogicalClusterService,
  type CreateClusterRequest,
  type UpdateClusterRequest,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { ClusterDialog, type ClusterDialogData } from './cluster-dialog';
import { CLUSTERS_SETTINGS, DEFAULT_CLUSTERS_SETTINGS } from './clusters-settings';
import { buttonByText, settle, typeInto } from './spec-helpers';
import { testCluster } from './testing';

const D = TEXTE.cluster.dialog;
const LIMITS = DEFAULT_CLUSTERS_SETTINGS.limits;

async function setup(
  data: Partial<ClusterDialogData> = {},
  handlers?: {
    create?: (req: CreateClusterRequest) => Promise<{ cluster: ReturnType<typeof testCluster> }> | { cluster: ReturnType<typeof testCluster> };
    update?: (req: UpdateClusterRequest) => Promise<{ cluster: ReturnType<typeof testCluster> }> | { cluster: ReturnType<typeof testCluster> };
  },
) {
  const created: CreateClusterRequest[] = [];
  const updated: UpdateClusterRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(LogicalClusterService, {
      createCluster: async (req) => {
        created.push(req);
        if (handlers?.create) {
          return handlers.create(req);
        }
        return { cluster: testCluster({ id: 'new', name: req.name, type: req.type, description: req.description }) };
      },
      updateCluster: async (req) => {
        updated.push(req);
        if (handlers?.update) {
          return handlers.update(req);
        }
        return { cluster: testCluster({ id: req.clusterId, name: req.name, description: req.description }) };
      },
    }),
  );
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      {
        provide: DIALOG_DATA,
        useValue: {
          types: [
            create(ClusterTypeSchema, { type: 'generic', configSchemaJson: '{}', capabilities: [] }),
            create(ClusterTypeSchema, { type: 'ceph', configSchemaJson: '{}', capabilities: [] }),
          ],
          ...data,
        } satisfies ClusterDialogData,
      },
      { provide: CLUSTERS_SETTINGS, useValue: DEFAULT_CLUSTERS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(ClusterDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, created, updated, ref, submitForm };
}

const errors = (el: HTMLElement) =>
  [...el.querySelectorAll('.z-field__error, [role="alert"]')].map((e) => e.textContent?.trim() ?? '');

describe('ClusterDialog', () => {
  it('creates a cluster with trimmed fields and chosen type', async () => {
    const { el, fixture, created, ref, submitForm } = await setup();
    expect(el.textContent).toContain(D.titelNeu);
    const select = el.querySelector<HTMLSelectElement>('#cluster-type')!;
    expect([...select.options].map((o) => o.value)).toEqual(['generic', 'ceph']);

    typeInto(el.querySelector<HTMLInputElement>('#cluster-name')!, '  prod-ceph  ');
    typeInto(select, 'ceph');
    typeInto(el.querySelector<HTMLTextAreaElement>('#cluster-description')!, '  Storage nodes  ');
    await settle(fixture);
    await submitForm();

    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({
      name: 'prod-ceph',
      type: 'ceph',
      description: 'Storage nodes',
    });
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ id: 'new', name: 'prod-ceph', type: 'ceph' }));
  });

  it('falls back to generic type when none are registered', async () => {
    const { el } = await setup({ types: [] });
    const options = [...el.querySelectorAll<HTMLOptionElement>('#cluster-type option')].map((o) => o.value);
    expect(options).toEqual(['generic']);
  });

  it('edits an existing cluster without type selector and preserves configJson', async () => {
    const existing = testCluster({ id: 'c-42', name: 'web', type: 'ceph', description: 'Old', configJson: '{"pool":"rbd"}' });
    const { el, updated, ref, submitForm } = await setup({ cluster: existing });
    expect(el.textContent).toContain(D.titelBearbeiten('web'));
    expect(el.querySelector('#cluster-type')).toBeNull();
    expect(el.querySelector<HTMLInputElement>('#cluster-name')!.value).toBe('web');
    expect(el.querySelector<HTMLTextAreaElement>('#cluster-description')!.value).toBe('Old');

    typeInto(el.querySelector<HTMLInputElement>('#cluster-name')!, 'web-new');
    typeInto(el.querySelector<HTMLTextAreaElement>('#cluster-description')!, 'New desc');
    await submitForm();

    expect(updated).toHaveLength(1);
    expect(updated[0]).toMatchObject({
      clusterId: 'c-42',
      name: 'web-new',
      description: 'New desc',
      configJson: '{"pool":"rbd"}',
    });
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ id: 'c-42', name: 'web-new' }));
  });

  it.each([
    { label: 'empty name', name: '   ', desc: '', expected: D.nameFehlt },
    { label: 'name too long', name: 'a'.repeat(LIMITS.nameMaxLength + 1), desc: '', expected: D.zuLang(LIMITS.nameMaxLength) },
    { label: 'invalid name format', name: '-bad name', desc: '', expected: D.nameFormat },
    { label: 'description too long', name: 'valid', desc: 'x'.repeat(LIMITS.descriptionMaxLength + 1), expected: D.zuLang(LIMITS.descriptionMaxLength) },
  ])('validates $label without submitting', async ({ name, desc, expected }) => {
    const { el, created, ref, submitForm } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#cluster-name')!, name);
    typeInto(el.querySelector<HTMLTextAreaElement>('#cluster-description')!, desc);
    await submitForm();
    expect(created).toHaveLength(0);
    expect(ref.close).not.toHaveBeenCalled();
    expect(errors(el)).toContain(expected);
  });

  it('shows API error with detail, keeps dialog open, and clears it on retry', async () => {
    let fail = true;
    const { el, ref, submitForm } = await setup(
      {},
      {
        create: (req) => {
          if (fail) {
            throw new ConnectError('name already exists', Code.AlreadyExists);
          }
          return { cluster: testCluster({ name: req.name }) };
        },
      },
    );
    typeInto(el.querySelector<HTMLInputElement>('#cluster-name')!, 'web');
    await submitForm();
    expect(el.textContent).toContain(D.fehlerTitel);
    expect(el.textContent).toContain('name already exists');
    expect(ref.close).not.toHaveBeenCalled();

    fail = false;
    await submitForm();
    expect(el.textContent).not.toContain(D.fehlerTitel);
    expect(ref.close).toHaveBeenCalledTimes(1);
  });

  it('ignores duplicate submits while saving and closes on cancel', async () => {
    let resolveSave!: (value: { cluster: ReturnType<typeof testCluster> }) => void;
    const { el, fixture, created, ref } = await setup(
      {},
      {
        create: () =>
          new Promise((resolve) => {
            resolveSave = resolve;
          }),
      },
    );
    typeInto(el.querySelector<HTMLInputElement>('#cluster-name')!, 'web');
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    expect(created).toHaveLength(1);

    resolveSave({ cluster: testCluster({ name: 'web' }) });
    await settle(fixture);
    expect(ref.close).toHaveBeenCalledTimes(1);

    buttonByText(el, D.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
