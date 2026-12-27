import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import {
  VeleroBackupSchema,
  VeleroRestoreSchema,
  VeleroService,
  type CreateVeleroBackupRequest,
  type VeleroBackup,
  type VeleroRestore,
  type VeleroRestoreRequest,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import {
  VeleroBackupDialog,
  VeleroRestoreDialog,
  type VeleroDialogData,
} from './velero-dialogs';

const T = TEXTE.backups;
const VD = TEXTE.backups.velero.dialog;
const VR = TEXTE.backups.velero.restore;
const F = TEXTE.backups.fehler;

const FRESH_MFA = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

async function setupBackup(onCreate?: (req: CreateVeleroBackupRequest) => VeleroBackup) {
  const requests: CreateVeleroBackupRequest[] = [];
  const closed: unknown[] = [];
  const transport = createRouterTransport((router) => {
    router.service(VeleroService, {
      createBackup: (req) => {
        requests.push(req);
        return {
          backup: onCreate
            ? onCreate(req)
            : create(VeleroBackupSchema, { name: req.name || 'auto-backup', phase: 'New' }),
        };
      },
    });
  });

  const data: VeleroDialogData = { clusterId: 'k1' };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: { close: (v?: unknown) => closed.push(v) } },
    ],
  });
  const fixture = TestBed.createComponent(VeleroBackupDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  return {
    fixture,
    el,
    requests,
    closed,
    start: () => buttonByText(el, VD.starten),
    cancel: () => buttonByText(el, T.abbrechen),
  };
}

interface RestoreSetupOptions {
  backupName?: string;
  stepUpResult?: boolean | undefined;
  stepUpMock?: { run: ReturnType<typeof vi.fn> };
  onRestore?: (req: VeleroRestoreRequest) => VeleroRestore;
}

async function setupRestore(opts: RestoreSetupOptions = {}) {
  const requests: VeleroRestoreRequest[] = [];
  const closed: unknown[] = [];
  const dialog = { open: vi.fn(() => ({ closed: of(opts.stepUpResult) })) };
  const transport = createRouterTransport((router) => {
    router.service(VeleroService, {
      restore: (req) => {
        requests.push(req);
        return {
          restore: opts.onRestore
            ? opts.onRestore(req)
            : create(VeleroRestoreSchema, { name: req.restoreName || 'restore-1', phase: 'New' }),
        };
      },
    });
  });

  const data: VeleroDialogData = { clusterId: 'k1', backupName: opts.backupName ?? 'nightly-1' };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: { close: (v?: unknown) => closed.push(v) } },
      { provide: ZDialog, useValue: dialog },
      ...(opts.stepUpMock ? [{ provide: StepUp, useValue: opts.stepUpMock }] : []),
    ],
  });
  const fixture = TestBed.createComponent(VeleroRestoreDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  return {
    fixture,
    el,
    requests,
    closed,
    dialog,
    start: () => buttonByText(el, VR.starten),
    cancel: () => buttonByText(el, T.abbrechen),
  };
}

describe('VeleroBackupDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('defaults TTL to settings value and validates name, namespaces, TTL, and location', async () => {
    const { fixture, el, start, requests } = await setupBackup();
    expect(el.querySelector<HTMLInputElement>('#vb-ttl')!.value).toBe('720');
    expect(start().disabled).toBe(false);

    // Invalid backup name.
    typeInto(el.querySelector<HTMLInputElement>('#vb-name')!, 'BAD_NAME');
    await settle(fixture);
    expect(start().disabled).toBe(true);
    expect(el.textContent).toContain(VD.ungueltig);

    // Wildcard allowed in include, forbidden in exclude.
    typeInto(el.querySelector<HTMLInputElement>('#vb-name')!, 'nightly-1');
    typeInto(el.querySelector<HTMLInputElement>('#vb-inc')!, '*, shop');
    await settle(fixture);
    expect(start().disabled).toBe(false);

    typeInto(el.querySelector<HTMLInputElement>('#vb-exc')!, '*');
    await settle(fixture);
    expect(start().disabled).toBe(true);

    // Invalid TTL and storage location.
    typeInto(el.querySelector<HTMLInputElement>('#vb-exc')!, 'kube-system');
    typeInto(el.querySelector<HTMLInputElement>('#vb-ttl')!, '1234567');
    await settle(fixture);
    expect(start().disabled).toBe(true);

    typeInto(el.querySelector<HTMLInputElement>('#vb-ttl')!, '-1');
    await settle(fixture);
    expect(start().disabled).toBe(true);

    typeInto(el.querySelector<HTMLInputElement>('#vb-ttl')!, '');
    typeInto(el.querySelector<HTMLInputElement>('#vb-loc')!, 'INVALID!');
    await settle(fixture);
    expect(start().disabled).toBe(true);
    expect(requests).toEqual([]);
  });

  it('submits parsed backup parameters and closes with the created backup', async () => {
    const { fixture, el, start, requests, closed } = await setupBackup();
    typeInto(el.querySelector<HTMLInputElement>('#vb-name')!, 'manual-snap');
    typeInto(el.querySelector<HTMLInputElement>('#vb-inc')!, 'shop, api ,');
    typeInto(el.querySelector<HTMLInputElement>('#vb-exc')!, 'kube-system');
    typeInto(el.querySelector<HTMLInputElement>('#vb-ttl')!, '48');
    typeInto(el.querySelector<HTMLInputElement>('#vb-loc')!, 's3-default');
    el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
    await settle(fixture);

    start().click();
    await settle(fixture);

    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject({
      clusterId: 'k1',
      name: 'manual-snap',
      includedNamespaces: ['shop', 'api'],
      excludedNamespaces: ['kube-system'],
      ttlHours: 48,
      storageLocation: 's3-default',
      snapshotVolumes: true,
    });
    expect(closed).toHaveLength(1);
  });

  it('treats empty TTL as 0, handles API errors, and closes on cancel', async () => {
    const { fixture, el, start, requests, closed, cancel } = await setupBackup(() => {
      throw new ConnectError('velero missing', Code.FailedPrecondition);
    });
    typeInto(el.querySelector<HTMLInputElement>('#vb-ttl')!, '');
    await settle(fixture);

    start().click();
    await settle(fixture);

    expect(requests[0].ttlHours).toBe(0);
    expect(closed).toEqual([]);
    expect(el.textContent).toContain(F.abgelehnt);
    expect(el.textContent).toContain('velero missing');
    expect(start().disabled).toBe(false);

    cancel().click();
    await settle(fixture);
    expect(closed).toEqual([undefined]);
  });
});

describe('VeleroRestoreDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('requires exact backup name confirmation and validates restore name, namespaces, and mapping', async () => {
    const { fixture, el, start, requests } = await setupRestore();
    expect(start().disabled).toBe(true);

    typeInto(el.querySelector<HTMLInputElement>('#vr-confirm')!, 'nightly-1');
    await settle(fixture);
    expect(start().disabled).toBe(false);

    // Invalid restore name.
    typeInto(el.querySelector<HTMLInputElement>('#vr-name')!, 'BAD');
    await settle(fixture);
    expect(start().disabled).toBe(true);
    expect(el.textContent).toContain(VR.ungueltig);

    // Wildcard namespace allowed; invalid namespace rejected.
    typeInto(el.querySelector<HTMLInputElement>('#vr-name')!, 'restore-a');
    typeInto(el.querySelector<HTMLInputElement>('#vr-ns')!, '*, shop');
    await settle(fixture);
    expect(start().disabled).toBe(false);

    typeInto(el.querySelector<HTMLInputElement>('#vr-ns')!, 'BAD_NS');
    await settle(fixture);
    expect(start().disabled).toBe(true);

    // Malformed mapping and invalid mapping namespace rejected.
    typeInto(el.querySelector<HTMLInputElement>('#vr-ns')!, 'shop');
    typeInto(el.querySelector<HTMLInputElement>('#vr-map')!, 'not-a-pair');
    await settle(fixture);
    expect(start().disabled).toBe(true);

    typeInto(el.querySelector<HTMLInputElement>('#vr-map')!, 'prod=BAD_TARGET');
    await settle(fixture);
    expect(start().disabled).toBe(true);

    typeInto(el.querySelector<HTMLInputElement>('#vr-map')!, 'prod=restore-ns');
    await settle(fixture);
    expect(start().disabled).toBe(false);
    expect(requests).toEqual([]);
  });

  it('retries veleroRestore once after a fresh MFA challenge succeeds', async () => {
    let attempt = 0;
    const { fixture, el, start, requests, closed, dialog } = await setupRestore({
      stepUpResult: true,
      onRestore: (req) => {
        attempt++;
        if (attempt === 1) {
          throw FRESH_MFA;
        }
        return create(VeleroRestoreSchema, { name: req.restoreName || 'r-1', phase: 'New' });
      },
    });

    typeInto(el.querySelector<HTMLInputElement>('#vr-name')!, 'restore-prod');
    typeInto(el.querySelector<HTMLInputElement>('#vr-ns')!, 'prod');
    typeInto(el.querySelector<HTMLInputElement>('#vr-map')!, 'prod=staging');
    typeInto(el.querySelector<HTMLInputElement>('#vr-confirm')!, 'nightly-1');
    await settle(fixture);

    start().click();
    await settle(fixture, 6);

    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toHaveLength(2);
    expect(requests[1]).toMatchObject({
      clusterId: 'k1',
      confirmName: 'nightly-1',
      backupName: 'nightly-1',
      restoreName: 'restore-prod',
      includedNamespaces: ['prod'],
      namespaceMapping: { prod: 'staging' },
    });
    expect(closed).toHaveLength(1);
  });

  it.each([undefined, false])(
    'suppresses error display and keeps dialog open when StepUp closes with %s',
    async (stepUpResult) => {
      const { fixture, el, start, requests, closed, dialog } = await setupRestore({
        stepUpResult,
        onRestore: () => {
          throw FRESH_MFA;
        },
      });
      typeInto(el.querySelector<HTMLInputElement>('#vr-confirm')!, 'nightly-1');
      await settle(fixture);

      start().click();
      await settle(fixture, 6);

      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(requests).toHaveLength(1);
      expect(closed).toEqual([]);
      expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    },
  );

  it('suppresses error alert on StepUpCanceledError from mocked StepUp', async () => {
    const stepUpMock = { run: vi.fn(() => Promise.reject(new StepUpCanceledError())) };
    const { fixture, el, start, requests, closed } = await setupRestore({ stepUpMock });
    typeInto(el.querySelector<HTMLInputElement>('#vr-confirm')!, 'nightly-1');
    await settle(fixture);

    start().click();
    await settle(fixture, 6);

    expect(stepUpMock.run).toHaveBeenCalledTimes(1);
    expect(requests).toEqual([]);
    expect(closed).toEqual([]);
    expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
  });

  it('shows non-MFA errors without opening StepUp and closes on cancel', async () => {
    const { fixture, el, start, closed, dialog, cancel } = await setupRestore({
      onRestore: () => {
        throw new ConnectError('requires admin', Code.PermissionDenied);
      },
    });
    typeInto(el.querySelector<HTMLInputElement>('#vr-confirm')!, 'nightly-1');
    await settle(fixture);

    start().click();
    await settle(fixture, 6);

    expect(dialog.open).not.toHaveBeenCalled();
    expect(closed).toEqual([]);
    expect(el.textContent).toContain(F.keineBerechtigung);
    expect(el.textContent).toContain('requires admin');

    cancel().click();
    await settle(fixture);
    expect(closed).toEqual([undefined]);
  });
});
