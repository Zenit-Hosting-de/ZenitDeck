import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import {
  BackupJobSchema,
  BackupRunSchema,
  BackupService,
  BackupSnapshotInfoSchema,
  BackupDatabaseType,
  type RestoreBackupRequest,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { RestoreDialog, type RestoreDialogData } from './restore-dialog';
import { TEXTE } from '../../i18n/texte';

const R = TEXTE.backups.restore;

const JOB = create(BackupJobSchema, {
  id: 'job-1',
  name: 'web-nightly',
  sources: [
    { label: 'dir:/srv/app', source: { case: 'directory', value: { path: '/srv/app' } } },
    {
      label: 'postgres:app',
      source: {
        case: 'database',
        value: { type: BackupDatabaseType.POSTGRES, name: 'app', hasPassword: true },
      },
    },
  ],
});
const SNAP = create(BackupSnapshotInfoSchema, {
  id: '0193c6a0-aaaa-7000-8000-000000000001',
  sourceLabels: ['dir:/srv/app', 'postgres:app'],
});

async function setup(stepUp: (fn: () => Promise<unknown>) => Promise<unknown> = (fn) => fn()) {
  const requests: RestoreBackupRequest[] = [];
  const closed: unknown[] = [];
  const transport = createRouterTransport((router) => {
    router.service(BackupService, {
      restore: (req) => {
        requests.push(req);
        return { run: create(BackupRunSchema, { id: 'run-1', jobId: req.jobId }) };
      },
    });
  });
  const data: RestoreDialogData = { job: JOB, serverId: 'srv-1', snapshot: SNAP };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: { close: (v: unknown) => closed.push(v) } },
      { provide: StepUp, useValue: { run: stepUp } },
    ],
  });
  const fixture = TestBed.createComponent(RestoreDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const start = () => buttonByText(el, R.starten);
  return { fixture, el, requests, closed, start };
}

describe('RestoreDialog', () => {
  it('requires the job name before starting', async () => {
    const { fixture, el, start, requests } = await setup();
    expect(start().disabled).toBe(true);
    typeInto(el.querySelector<HTMLInputElement>('#br-confirm')!, 'web-nightl');
    await settle(fixture);
    expect(start().disabled).toBe(true);
    expect(el.textContent).toContain(R.bestaetigungFalsch);
    typeInto(el.querySelector<HTMLInputElement>('#br-confirm')!, 'web-nightly');
    await settle(fixture);
    expect(start().disabled).toBe(false);
    expect(requests).toEqual([]);
  });

  it('rejects a traversal target path', async () => {
    const { fixture, el, start } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#br-confirm')!, 'web-nightly');
    typeInto(el.querySelector<HTMLInputElement>('#br-target')!, '/var/restore/../../etc');
    await settle(fixture);
    expect(el.textContent).toContain(R.pfadUngueltig);
    expect(start().disabled).toBe(true);
  });

  it('sends the restore through StepUp with confirm_name', async () => {
    let stepped = 0;
    const { fixture, el, start, requests, closed } = await setup((fn) => {
      stepped++;
      return fn();
    });
    typeInto(el.querySelector<HTMLInputElement>('#br-confirm')!, 'web-nightly');
    await settle(fixture);
    start().click();
    await settle(fixture);
    expect(stepped).toBe(1);
    expect(requests).toHaveLength(1);
    expect(requests[0].confirmName).toBe('web-nightly');
    expect(requests[0].jobId).toBe('job-1');
    expect(requests[0].serverId).toBe('srv-1');
    expect(requests[0].snapshotId).toBe(SNAP.id);
    expect(requests[0].targetPath).toMatch(/web-nightly-0193c6a0$/);
    expect(requests[0].databases).toEqual([]);
    expect(closed).toHaveLength(1);
  });

  it('stays open without error when the second factor is canceled', async () => {
    const { fixture, el, start, closed } = await setup(() =>
      Promise.reject(new StepUpCanceledError()),
    );
    typeInto(el.querySelector<HTMLInputElement>('#br-confirm')!, 'web-nightly');
    await settle(fixture);
    start().click();
    await settle(fixture);
    expect(closed).toEqual([]);
    expect(el.textContent).not.toContain(R.fehler);
  });
});
