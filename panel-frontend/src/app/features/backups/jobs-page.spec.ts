import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  BackupJobSchema,
  BackupService,
  type DeleteBackupJobRequest,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { settle } from '../clusters/spec-helpers';
import { BACKUPS_SETTINGS, DEFAULT_BACKUPS_SETTINGS } from './backups-settings';
import { JobsPage } from './jobs-page';
import { TEXTE } from '../../i18n/texte';

const J = TEXTE.backups.jobs;

async function setup(stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>, listRefreshMs = 0) {
  const deletes: DeleteBackupJobRequest[] = [];
  let listCalls = 0;
  const job = create(BackupJobSchema, {
    id: 'job-1',
    name: 'web-nightly',
    enabled: true,
    targetName: 'primary-s3',
  });
  const transport = createRouterTransport((router) =>
    router.service(BackupService, {
      listJobs: () => {
        listCalls++;
        return { jobs: [job] };
      },
      listTargets: () => ({ targets: [] }),
      deleteJob: (req) => {
        deletes.push(req);
        return {};
      },
    }),
  );
  const dialog = { confirm: vi.fn(() => of(true)), open: vi.fn(() => ({ closed: of(undefined) })) };
  const toast = { success: vi.fn(), error: vi.fn() };
  const stepUp = {
    run: vi.fn(stepUpImpl ?? (<R>(action: () => Promise<R>) => action())),
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      { provide: BACKUPS_SETTINGS, useValue: { ...DEFAULT_BACKUPS_SETTINGS, listRefreshMs } },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: Role.ADMIN }));
  const fixture = TestBed.createComponent(JobsPage);
  await settle(fixture, 6);
  return { fixture, job, deletes, dialog, toast, stepUp, listCalls: () => listCalls };
}

describe('JobsPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('deletes a job through StepUp and shows success', async () => {
    const { fixture, job, deletes, dialog, toast, stepUp } = await setup();
    await fixture.componentInstance.remove(job);
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ requireText: 'web-nightly', danger: true }),
    );
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(deletes).toHaveLength(1);
    expect(deletes[0]).toMatchObject({ id: 'job-1', confirmName: 'web-nightly' });
    expect(toast.success).toHaveBeenCalledWith(J.geloescht('web-nightly'));
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('suppresses the error toast when StepUp is canceled', async () => {
    const { fixture, job, deletes, toast, stepUp } = await setup(() =>
      Promise.reject(new StepUpCanceledError()),
    );
    await fixture.componentInstance.remove(job);
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(deletes).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('shows an error toast when deleting fails for another reason', async () => {
    const { fixture, job, toast } = await setup(() =>
      Promise.reject(new ConnectError('forbidden', Code.PermissionDenied)),
    );
    await fixture.componentInstance.remove(job);
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledTimes(1);
  });

  it('pauses polling while hidden, refreshes on visible, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, listCalls } = await setup(undefined, 5000);
      expect(listCalls()).toBe(1);

      vi.advanceTimersByTime(5000);
      await settle(fixture);
      expect(listCalls()).toBe(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(listCalls()).toBe(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(listCalls()).toBe(3);

      fixture.destroy();
      vi.advanceTimersByTime(10_000);
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(listCalls()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });
});
