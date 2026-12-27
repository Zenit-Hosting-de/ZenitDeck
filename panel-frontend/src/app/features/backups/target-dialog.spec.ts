import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  BackupService,
  BackupTargetSchema,
  type BackupTarget,
  type CreateBackupTargetRequest,
  type UpdateBackupTargetRequest,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import { TargetDialog, type TargetDialogData } from './target-dialog';

const T = TEXTE.backups;
const D = TEXTE.backups.zielDialog;
const F = TEXTE.backups.fehler;

const EXISTING = create(BackupTargetSchema, {
  id: 'tgt-1',
  version: 2,
  name: 'primary-s3',
  endpoint: 'https://s3.example.com',
  bucket: 'zenit-backups',
  prefix: 'prod',
  region: 'eu-central-1',
  pathStyle: true,
  accessKeyHint: 'AKIA…1234',
});

interface SetupOptions {
  target?: BackupTarget;
  omitData?: boolean;
  onCreate?: (req: CreateBackupTargetRequest) => BackupTarget;
  onUpdate?: (req: UpdateBackupTargetRequest) => BackupTarget;
}

async function setup(opts: SetupOptions = {}) {
  const creates: CreateBackupTargetRequest[] = [];
  const updates: UpdateBackupTargetRequest[] = [];
  const closed: unknown[] = [];

  const transport = createRouterTransport((router) => {
    router.service(BackupService, {
      createTarget: (req) => {
        creates.push(req);
        return opts.onCreate
          ? opts.onCreate(req)
          : create(BackupTargetSchema, { id: 'tgt-new', name: req.name });
      },
      updateTarget: (req) => {
        updates.push(req);
        return opts.onUpdate
          ? opts.onUpdate(req)
          : create(BackupTargetSchema, { id: req.id, version: req.version + 1, name: req.name });
      },
    });
  });

  const data: TargetDialogData = { target: opts.target };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      ...(opts.omitData ? [] : [{ provide: DIALOG_DATA, useValue: data }]),
      { provide: DialogRef, useValue: { close: (v?: unknown) => closed.push(v) } },
    ],
  });

  const fixture = TestBed.createComponent(TargetDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const save = () => buttonByText(el, T.speichern);
  const cancel = () => buttonByText(el, T.abbrechen);
  return { fixture, el, creates, updates, closed, save, cancel };
}

function fillCreateForm(el: HTMLElement): void {
  typeInto(el.querySelector<HTMLInputElement>('#bt-name')!, 'offsite-s3');
  typeInto(el.querySelector<HTMLInputElement>('#bt-endpoint')!, 'https://s3.example.com/');
  typeInto(el.querySelector<HTMLInputElement>('#bt-bucket')!, 'zenit-offsite');
  typeInto(el.querySelector<HTMLInputElement>('#bt-prefix')!, 'cluster/prod');
  typeInto(el.querySelector<HTMLInputElement>('#bt-region')!, 'eu-central-1');
  typeInto(el.querySelector<HTMLInputElement>('#bt-access')!, 'AKIAIOSFODNN7EXAMPLE');
  typeInto(el.querySelector<HTMLInputElement>('#bt-secret')!, 'wJalrXUtnFEMI/K7MDENG/bPxRfiCY');
}

describe('TargetDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('defaults to create mode when DIALOG_DATA is omitted', async () => {
    const { el } = await setup({ omitData: true });
    expect(el.textContent).toContain(D.neuTitel);
    expect(el.textContent).toContain(D.geheimHinweisNeu);
    expect(el.querySelector<HTMLInputElement>('#bt-endpoint')!.value).toBe('https://');
  });

  it('validates S3 fields including bucket dots, prefix traversal, region, and credentials', async () => {
    const { fixture, el, creates, save } = await setup();

    typeInto(el.querySelector<HTMLInputElement>('#bt-name')!, 'bad name');
    typeInto(el.querySelector<HTMLInputElement>('#bt-endpoint')!, 'ftp://s3.example.com/path');
    typeInto(el.querySelector<HTMLInputElement>('#bt-bucket')!, 'bad..bucket');
    typeInto(el.querySelector<HTMLInputElement>('#bt-prefix')!, 'prod/../secrets');
    typeInto(el.querySelector<HTMLInputElement>('#bt-region')!, 'EU_CENTRAL_1');
    typeInto(el.querySelector<HTMLInputElement>('#bt-access')!, 'ONLY_ACCESS');
    await settle(fixture);

    save().click();
    await settle(fixture);

    expect(creates).toEqual([]);
    expect(el.textContent).toContain(D.ungueltig.name);
    expect(el.textContent).toContain(D.ungueltig.endpunkt);
    expect(el.textContent).toContain(D.ungueltig.bucket);
    expect(el.textContent).toContain(D.ungueltig.praefix);
    expect(el.textContent).toContain(D.ungueltig.region);
    expect(el.textContent).toContain(D.beideNoetig);
  });

  it('creates a target, strips trailing slash from endpoint, and clears the secret field', async () => {
    const { fixture, el, creates, closed, save } = await setup();
    fillCreateForm(el);
    el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
    await settle(fixture);

    save().click();
    await settle(fixture);

    expect(creates).toHaveLength(1);
    expect(creates[0]).toMatchObject({
      name: 'offsite-s3',
      endpoint: 'https://s3.example.com',
      bucket: 'zenit-offsite',
      prefix: 'cluster/prod',
      region: 'eu-central-1',
      pathStyle: true,
      accessKeyId: 'AKIAIOSFODNN7EXAMPLE',
      secretAccessKey: 'wJalrXUtnFEMI/K7MDENG/bPxRfiCY',
    });
    expect(el.querySelector<HTMLInputElement>('#bt-secret')!.value).toBe('');
    expect(closed).toHaveLength(1);
  });

  it('allows editing with empty credentials to keep stored secret, and requires both if rotating', async () => {
    const { fixture, el, updates, closed, save } = await setup({ target: EXISTING });
    expect(el.textContent).toContain(D.bearbeitenTitel('primary-s3'));
    expect(el.textContent).toContain(D.geheimHinweisBearbeiten('AKIA…1234'));
    expect(el.querySelector<HTMLInputElement>('#bt-access')!.value).toBe('');
    expect(el.querySelector<HTMLInputElement>('#bt-secret')!.value).toBe('');

    // Half-filled credentials must be rejected on edit.
    typeInto(el.querySelector<HTMLInputElement>('#bt-secret')!, 'new-secret-only');
    await settle(fixture);
    save().click();
    await settle(fixture);
    expect(updates).toEqual([]);
    expect(el.textContent).toContain(D.beideNoetig);

    // Clearing both keeps stored credentials and submits update.
    typeInto(el.querySelector<HTMLInputElement>('#bt-secret')!, '');
    typeInto(el.querySelector<HTMLInputElement>('#bt-prefix')!, 'prod/v2');
    await settle(fixture);
    save().click();
    await settle(fixture);

    expect(updates).toHaveLength(1);
    expect(updates[0]).toMatchObject({
      id: 'tgt-1',
      version: 2,
      name: 'primary-s3',
      prefix: 'prod/v2',
      accessKeyId: '',
      secretAccessKey: '',
    });
    expect(closed).toHaveLength(1);
  });

  it('rotates credentials when both access key and secret are entered on edit', async () => {
    const { fixture, el, updates, save } = await setup({ target: EXISTING });
    typeInto(el.querySelector<HTMLInputElement>('#bt-access')!, 'NEWKEY');
    typeInto(el.querySelector<HTMLInputElement>('#bt-secret')!, 'NEWSECRET');
    await settle(fixture);

    save().click();
    await settle(fixture);

    expect(updates).toHaveLength(1);
    expect(updates[0]).toMatchObject({
      id: 'tgt-1',
      version: 2,
      accessKeyId: 'NEWKEY',
      secretAccessKey: 'NEWSECRET',
    });
    expect(el.querySelector<HTMLInputElement>('#bt-secret')!.value).toBe('');
  });

  it('displays API errors inline, keeps dialog open, and re-enables save', async () => {
    const { fixture, el, closed, save } = await setup({
      onCreate: () => {
        throw new ConnectError('bucket unreachable', Code.FailedPrecondition);
      },
    });
    fillCreateForm(el);
    await settle(fixture);

    save().click();
    await settle(fixture);

    expect(closed).toEqual([]);
    expect(el.textContent).toContain(D.fehler);
    expect(el.textContent).toContain(F.abgelehnt);
    expect(el.textContent).toContain('bucket unreachable');
    expect(save().disabled).toBe(false);
  });

  it('shows PermissionDenied error cleanly and closes without calling API on cancel', async () => {
    const { fixture, el, closed, save, cancel } = await setup({
      target: EXISTING,
      onUpdate: () => {
        throw new ConnectError('admin only', Code.PermissionDenied);
      },
    });

    save().click();
    await settle(fixture);
    expect(el.textContent).toContain(F.keineBerechtigung);
    expect(el.textContent).toContain('admin only');

    cancel().click();
    await settle(fixture);
    expect(closed).toEqual([undefined]);
  });
});
