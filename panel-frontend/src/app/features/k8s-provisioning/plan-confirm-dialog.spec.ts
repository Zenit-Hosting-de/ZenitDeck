import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { StepUp } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { PlanConfirmDialog, type PlanConfirmData } from './plan-confirm-dialog';
import { buttonByText, find, settle, typeInto } from './spec-helpers';
import { testPlan, testRun } from './testing';

interface Options {
  destructive?: boolean;
  confirmError?: ConnectError;
  confirmImpl?: (confirmName: string) => Promise<ReturnType<typeof testRun>>;
  totpError?: ConnectError;
  totpImpl?: (code: string) => Promise<void>;
  stepUpResults?: (boolean | undefined)[];
}

async function setup(options: Options = {}) {
  const ref = { close: vi.fn() };
  const redirect = { sessionExpired: vi.fn() };
  const stepUpQueue = [...(options.stepUpResults ?? [true])];
  const dialog = {
    open: vi.fn(() => ({ closed: of(stepUpQueue.length > 0 ? stepUpQueue.shift() : undefined) })),
  };
  const confirm = vi.fn(async (confirmName: string) => {
    if (options.confirmImpl) {
      return options.confirmImpl(confirmName);
    }
    if (options.confirmError) {
      throw options.confirmError;
    }
    return testRun();
  });
  const session = {
    verifyTotp: vi.fn(async (code: string) => {
      if (options.totpImpl) {
        await options.totpImpl(code);
        return;
      }
      if (options.totpError) {
        throw options.totpError;
      }
    }),
  };
  const data: PlanConfirmData = {
    title: 'Knoten entfernen',
    plan: testPlan({
      operation: 'remove',
      destructive: options.destructive ?? false,
      warnings: ['nodes are not drained'],
    }),
    clusterName: 'prod',
    serverNames: new Map([['srv-1', 'cp-1']]),
    confirmLabel: 'Knoten entfernen',
    note: 'Entfernen leert die Knoten nicht.',
    confirm,
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
      { provide: Session, useValue: session },
      { provide: AuthRedirect, useValue: redirect },
      { provide: ZDialog, useValue: dialog },
      StepUp,
    ],
  });
  const fixture = TestBed.createComponent(PlanConfirmDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    find<HTMLButtonElement>(el, '[data-testid="plan-confirm"]').click();
    await settle(fixture);
  };
  const fillDestructive = async (cluster: string, totp: string) => {
    const [name, code] = [...el.querySelectorAll('input')];
    typeInto(name, cluster);
    typeInto(code, totp);
    await settle(fixture);
  };
  return { fixture, el, ref, redirect, confirm, session, dialog, submit, fillDestructive };
}

describe('PlanConfirmDialog', () => {
  it('shows the plan with warnings and confirms a non-destructive plan directly', async () => {
    const { el, ref, confirm, session, submit } = await setup();
    expect(el.querySelector('[data-testid="plan-warnings"]')?.textContent).toContain(
      'nodes are not drained',
    );
    expect(el.querySelectorAll('[data-testid="plan-step"]').length).toBe(4);
    expect(el.querySelector('[data-testid="plan-destructive"]')).toBeNull();
    expect(el.querySelector('input')).toBeNull();
    await submit();
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(confirm).toHaveBeenCalledWith('');
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ jobId: '' }));
  });

  it('closes without calling verifyTotp or confirm when canceled', async () => {
    const { el, ref, confirm, session } = await setup({ destructive: true });
    buttonByText(el, 'Abbrechen').click();
    expect(ref.close).toHaveBeenCalledWith();
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(confirm).not.toHaveBeenCalled();
  });

  it('requires the cluster name and a fresh TOTP code for destructive plans', async () => {
    const { el, ref, confirm, session, submit, fillDestructive } = await setup({
      destructive: true,
    });
    expect(el.querySelector('[data-testid="plan-destructive"]')?.textContent).toContain(
      'Destruktiv',
    );
    await submit();
    expect(confirm).not.toHaveBeenCalled();
    expect(el.textContent).toContain('Gib den Clusternamen ein.');

    await fillDestructive('  prod  ', ' 123456 ');
    await submit();
    expect(session.verifyTotp).toHaveBeenCalledWith('123456');
    expect(confirm).toHaveBeenCalledWith('prod');
    expect(ref.close).toHaveBeenCalled();
  });

  it('blocks submission for mismatched cluster name or malformed TOTP code', async () => {
    const { el, confirm, session, submit, fillDestructive } = await setup({ destructive: true });
    await fillDestructive('staging', '12ab');
    await submit();
    expect(el.textContent).toContain('Der Name stimmt nicht mit dem Clusternamen überein.');
    expect(el.textContent).toContain('Der Einmalcode besteht aus 6 bis 8 Ziffern.');
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(confirm).not.toHaveBeenCalled();
  });

  it.each([
    { code: Code.Unauthenticated, message: 'invalid code' },
    { code: Code.InvalidArgument, message: 'bad totp' },
  ])('keeps the dialog open when the TOTP code is rejected ($code)', async ({ code, message }) => {
    let attempts = 0;
    const { el, ref, redirect, confirm, session, submit, fillDestructive } = await setup({
      destructive: true,
      totpImpl: async () => {
        attempts++;
        if (attempts === 1) {
          throw new ConnectError(message, code);
        }
      },
    });
    await fillDestructive('prod', '111111');
    await submit();
    expect(confirm).not.toHaveBeenCalled();
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(el.textContent).toContain('Der Einmalcode ist falsch');

    await fillDestructive('prod', '222222');
    expect(el.textContent).not.toContain('Der Einmalcode ist falsch');
    await submit();
    expect(session.verifyTotp).toHaveBeenLastCalledWith('222222');
    expect(confirm).toHaveBeenCalledWith('prod');
    expect(ref.close).toHaveBeenCalled();
  });

  it('shows a generic error without redirecting when verifyTotp fails with Unavailable', async () => {
    const { el, ref, redirect, confirm, submit, fillDestructive } = await setup({
      destructive: true,
      totpError: new ConnectError('panel down', Code.Unavailable),
    });
    await fillDestructive('prod', '123456');
    await submit();
    expect(confirm).not.toHaveBeenCalled();
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="confirm-error"]').textContent).not.toContain('panel down');
  });

  it.each([
    'not authenticated',
    'second factor required',
    'session expired',
    'Session Expired',
    '',
  ])('closes and redirects to login when the session expired (%s)', async (message) => {
    const { el, ref, redirect, confirm, submit, fillDestructive } = await setup({
      destructive: true,
      totpError: new ConnectError(message, Code.Unauthenticated),
    });
    await fillDestructive('prod', '111111');
    await submit();
    expect(confirm).not.toHaveBeenCalled();
    expect(ref.close).toHaveBeenCalledWith();
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    expect(el.textContent).not.toContain('Der Einmalcode ist falsch');
  });

  it('retries confirm once after StepUp MFA verification succeeds', async () => {
    const run = testRun({ jobId: 'job-42' });
    let calls = 0;
    const { ref, confirm, dialog, submit } = await setup({
      stepUpResults: [true],
      confirmImpl: async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('fresh second factor required', Code.PermissionDenied);
        }
        return run;
      },
    });
    await submit();
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(confirm).toHaveBeenCalledTimes(2);
    expect(confirm).toHaveBeenNthCalledWith(1, '');
    expect(confirm).toHaveBeenNthCalledWith(2, '');
    expect(ref.close).toHaveBeenCalledWith(run);
  });

  it('does not loop StepUp when the retried confirm call fails', async () => {
    let calls = 0;
    const { el, ref, confirm, dialog, submit } = await setup({
      stepUpResults: [true],
      confirmImpl: async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('fresh second factor required', Code.PermissionDenied);
        }
        throw new ConnectError('the plan has expired; plan again', Code.FailedPrecondition);
      },
    });
    await submit();
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(confirm).toHaveBeenCalledTimes(2);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="confirm-error"]').textContent).toContain('abgelaufen');
  });

  it('keeps the dialog open with a canceled message when StepUp is dismissed', async () => {
    const { el, ref, confirm, dialog, submit } = await setup({
      stepUpResults: [undefined],
      confirmError: new ConnectError('fresh second factor required', Code.PermissionDenied),
    });
    await submit();
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="confirm-error"]').textContent).toContain(
      'Ohne frischen Einmalcode wurde nichts geändert.',
    );
  });

  it('ignores duplicate submits while busy', async () => {
    let resolveConfirm!: (run: ReturnType<typeof testRun>) => void;
    const { fixture, el, confirm } = await setup({
      confirmImpl: () =>
        new Promise((resolve) => {
          resolveConfirm = resolve;
        }),
    });
    const btn = find<HTMLButtonElement>(el, '[data-testid="plan-confirm"]');
    btn.click();
    btn.click();
    await settle(fixture, 2);
    expect(confirm).toHaveBeenCalledTimes(1);
    resolveConfirm(testRun());
    await settle(fixture);
  });

  it('shows a panel error and stays open', async () => {
    const { el, ref, submit } = await setup({
      confirmError: new ConnectError('the plan has expired; plan again', Code.FailedPrecondition),
    });
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="confirm-error"]').textContent).toContain('abgelaufen');
  });

  it('documents current behavior when confirm itself throws session expired', async () => {
    // Note: submit() currently catches confirm errors with provisioningError()
    // without calling redirect.sessionExpired() (unlike verifyCode()).
    const { el, ref, redirect, submit } = await setup({
      confirmError: new ConnectError('session expired', Code.Unauthenticated),
    });
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="confirm-error"]').textContent).toContain('Sitzung');
  });
});
