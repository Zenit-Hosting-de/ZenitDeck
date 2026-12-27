import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { EMPTY, of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { RolloutStatus } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { apiErrorText } from './api-errors';
import { ResumeDialog, type ResumeChoice } from './resume-dialog';
import { RolloutActions } from './rollout-actions';
import { RolloutsApi } from './rollouts-api';
import { testRollout } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

interface SetupOptions {
  confirm?: boolean | 'empty';
  resumeChoice?: ResumeChoice | 'empty';
  stepUp?: boolean | 'empty';
}

function setup(options: SetupOptions = {}) {
  const api = {
    pauseRollout: vi.fn(async () => testRollout({ status: RolloutStatus.PAUSED })),
    resumeRollout: vi.fn(async () => testRollout({ status: RolloutStatus.RUNNING })),
    abortRollout: vi.fn(async () => testRollout({ status: RolloutStatus.ABORTED })),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => (options.confirm === 'empty' ? EMPTY : of(options.confirm ?? true))),
    open: vi.fn((component: unknown) => {
      if (component === ResumeDialog) {
        return {
          closed:
            options.resumeChoice === 'empty'
              ? EMPTY
              : of(options.resumeChoice ?? undefined),
        };
      }
      if (component === StepUpDialog) {
        return { closed: options.stepUp === 'empty' ? EMPTY : of(options.stepUp ?? false) };
      }
      throw new Error(`Unexpected dialog component: ${String(component)}`);
    }),
  };

  TestBed.configureTestingModule({
    providers: [
      { provide: RolloutsApi, useValue: api },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });

  return { actions: TestBed.inject(RolloutActions), api, dialog, toast };
}

describe('RolloutActions', () => {
  describe('pause', () => {
    it('cancels without calling the API or showing toasts', async () => {
      const { actions, api, dialog, toast } = setup({ confirm: false });
      const result = await actions.pause(testRollout());
      expect(result).toBeUndefined();
      expect(dialog.confirm).toHaveBeenCalledWith({
        title: T.pausierenTitel,
        body: T.pausierenText,
        confirmLabel: T.pausieren,
        cancelLabel: T.behalten,
      });
      expect(api.pauseRollout).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('treats an empty confirmation stream as canceled', async () => {
      const { actions, api } = setup({ confirm: 'empty' });
      expect(await actions.pause(testRollout())).toBeUndefined();
      expect(api.pauseRollout).not.toHaveBeenCalled();
    });

    it('pauses the rollout and shows a success toast', async () => {
      const { actions, api, toast } = setup();
      const result = await actions.pause(testRollout({ id: 'ro-4' }));
      expect(result?.status).toBe(RolloutStatus.PAUSED);
      expect(api.pauseRollout).toHaveBeenCalledWith('ro-4');
      expect(toast.success).toHaveBeenCalledWith(T.pausiert);
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('retries once after a fresh MFA challenge succeeds', async () => {
      const { actions, api, dialog, toast } = setup({ stepUp: true });
      api.pauseRollout
        .mockRejectedValueOnce(
          new ConnectError(
            'rollouts that may reboot servers require a fresh second factor',
            Code.PermissionDenied,
          ),
        )
        .mockResolvedValueOnce(testRollout({ status: RolloutStatus.PAUSED }));

      const result = await actions.pause(testRollout({ id: 'ro-4' }));
      expect(result?.status).toBe(RolloutStatus.PAUSED);
      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(api.pauseRollout).toHaveBeenCalledTimes(2);
      expect(toast.success).toHaveBeenCalledWith(T.pausiert);
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('suppresses the error toast when step-up MFA is canceled', async () => {
      const { actions, api, dialog, toast } = setup({ stepUp: false });
      api.pauseRollout.mockRejectedValueOnce(
        new ConnectError('fresh second factor required', Code.PermissionDenied),
      );

      const result = await actions.pause(testRollout({ id: 'ro-4' }));
      expect(result).toBeUndefined();
      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(api.pauseRollout).toHaveBeenCalledTimes(1);
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('shows an error toast when the API fails', async () => {
      const err = new ConnectError('expected version mismatch', Code.FailedPrecondition);
      const { actions, api, toast } = setup();
      api.pauseRollout.mockRejectedValueOnce(err);

      const result = await actions.pause(testRollout());
      expect(result).toBeUndefined();
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast.error).toHaveBeenCalledWith(apiErrorText(err), { title: T.aktionFehlerTitel });
    });
  });

  describe('resume', () => {
    it('opens ResumeDialog with name fallback and failedSteps and returns undefined on dismiss', async () => {
      const { actions, api, dialog, toast } = setup({ resumeChoice: 'empty' });
      const result = await actions.resume(testRollout({ id: 'abcdef123456', name: '', stepsFailed: 2 }));
      expect(result).toBeUndefined();
      expect(dialog.open).toHaveBeenCalledWith(ResumeDialog, {
        data: { name: T.ohneName('abcdef123456'), failedSteps: 2 },
      });
      expect(api.resumeRollout).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast.error).not.toHaveBeenCalled();
    });

    it.each([true, false])('resumes with retryFailed=%s', async (retryFailed) => {
      const { actions, api, toast } = setup({ resumeChoice: { retryFailed } });
      const result = await actions.resume(testRollout({ id: 'ro-7', stepsFailed: 2 }));
      expect(result?.status).toBe(RolloutStatus.RUNNING);
      expect(api.resumeRollout).toHaveBeenCalledWith('ro-7', retryFailed);
      expect(toast.success).toHaveBeenCalledWith(T.fortgesetzt);
    });

    it('handles step-up cancel without an error toast', async () => {
      const { actions, api, toast } = setup({
        resumeChoice: { retryFailed: true },
        stepUp: 'empty',
      });
      api.resumeRollout.mockRejectedValueOnce(
        new ConnectError('fresh second factor required', Code.PermissionDenied),
      );

      expect(await actions.resume(testRollout())).toBeUndefined();
      expect(api.resumeRollout).toHaveBeenCalledTimes(1);
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('shows an error toast when resume fails after step-up retry', async () => {
      const retryErr = new ConnectError('still forbidden', Code.PermissionDenied);
      const { actions, api, toast } = setup({
        resumeChoice: { retryFailed: false },
        stepUp: true,
      });
      api.resumeRollout
        .mockRejectedValueOnce(
          new ConnectError('fresh second factor required', Code.PermissionDenied),
        )
        .mockRejectedValueOnce(retryErr);

      expect(await actions.resume(testRollout())).toBeUndefined();
      expect(api.resumeRollout).toHaveBeenCalledTimes(2);
      expect(toast.error).toHaveBeenCalledWith(apiErrorText(retryErr), {
        title: T.aktionFehlerTitel,
      });
    });
  });

  describe('abort', () => {
    it('cancels without calling the API', async () => {
      const { actions, api, dialog, toast } = setup({ confirm: false });
      const result = await actions.abort(testRollout({ name: 'Patchday' }));
      expect(result).toBeUndefined();
      expect(dialog.confirm).toHaveBeenCalledWith({
        title: T.abbrechenTitel('Patchday'),
        body: T.abbrechenText,
        confirmLabel: T.abbrechenBestaetigen,
        cancelLabel: T.behalten,
        danger: true,
      });
      expect(api.abortRollout).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('aborts after step-up retry and reports success', async () => {
      const { actions, api, dialog, toast } = setup({ stepUp: true });
      api.abortRollout
        .mockRejectedValueOnce(
          new ConnectError('fresh second factor required', Code.PermissionDenied),
        )
        .mockResolvedValueOnce(testRollout({ status: RolloutStatus.ABORTED }));

      const result = await actions.abort(testRollout({ id: 'ro-8', name: 'Patchday' }));
      expect(result?.status).toBe(RolloutStatus.ABORTED);
      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(api.abortRollout).toHaveBeenCalledTimes(2);
      expect(toast.success).toHaveBeenCalledWith(T.abgebrochen);
    });

    it('suppresses error toast on step-up cancel and shows toast on other errors', async () => {
      const canceled = setup({ stepUp: false });
      canceled.api.abortRollout.mockRejectedValueOnce(
        new ConnectError('fresh second factor required', Code.PermissionDenied),
      );
      expect(await canceled.actions.abort(testRollout())).toBeUndefined();
      expect(canceled.toast.error).not.toHaveBeenCalled();

      TestBed.resetTestingModule();
      const failed = setup();
      const err = new ConnectError('panel down', Code.Unavailable);
      failed.api.abortRollout.mockRejectedValueOnce(err);
      expect(await failed.actions.abort(testRollout())).toBeUndefined();
      expect(failed.toast.error).toHaveBeenCalledWith(apiErrorText(err), {
        title: T.aktionFehlerTitel,
      });
    });
  });
});
