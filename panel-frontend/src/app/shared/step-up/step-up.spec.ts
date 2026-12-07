import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { StepUp, StepUpCanceledError } from './step-up';
import { StepUpDialog } from './step-up-dialog';

const FRESH = new ConnectError('fresh second factor required: verify your TOTP code again', Code.PermissionDenied);

function setup(result: boolean | undefined) {
  const dialog = { open: vi.fn(() => ({ closed: of(result) })) };
  TestBed.configureTestingModule({ providers: [{ provide: ZDialog, useValue: dialog }] });
  return { stepUp: TestBed.inject(StepUp), dialog };
}

describe('StepUp', () => {
  it('passes a successful call through without a prompt', async () => {
    const { stepUp, dialog } = setup(true);
    await expect(stepUp.run(async () => 'ok')).resolves.toBe('ok');
    expect(dialog.open).not.toHaveBeenCalled();
  });

  it.each([
    { name: 'a missing role', err: new ConnectError('requires the admin role', Code.PermissionDenied) },
    { name: 'an unavailable agent', err: new ConnectError('down', Code.Unavailable) },
  ])('passes $name through', async ({ err }) => {
    const { stepUp, dialog } = setup(true);
    await expect(stepUp.run(() => Promise.reject(err))).rejects.toBe(err);
    expect(dialog.open).not.toHaveBeenCalled();
  });

  it('asks for the code and repeats the call once', async () => {
    const { stepUp, dialog } = setup(true);
    const action = vi.fn().mockRejectedValueOnce(FRESH).mockResolvedValueOnce('done');
    await expect(stepUp.run(action)).resolves.toBe('done');
    expect(action).toHaveBeenCalledTimes(2);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
  });

  it('does not loop when the repeated call fails again', async () => {
    const { stepUp, dialog } = setup(true);
    const action = vi.fn().mockRejectedValue(FRESH);
    await expect(stepUp.run(action)).rejects.toBe(FRESH);
    expect(action).toHaveBeenCalledTimes(2);
    expect(dialog.open).toHaveBeenCalledTimes(1);
  });

  it.each([false, undefined])('gives up when the dialog closes with %s', async (result) => {
    const { stepUp } = setup(result);
    const action = vi.fn().mockRejectedValue(FRESH);
    await expect(stepUp.run(action)).rejects.toBeInstanceOf(StepUpCanceledError);
    expect(action).toHaveBeenCalledTimes(1);
  });
});
