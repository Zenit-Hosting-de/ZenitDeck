import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { StepUp } from '../../shared/step-up/step-up';
import { PlanConfirmDialog, type PlanConfirmData } from './plan-confirm-dialog';
import { find, settle, typeInto } from './spec-helpers';
import { testPlan, testRun } from './testing';

interface Options {
  destructive?: boolean;
  confirmError?: ConnectError;
  totpError?: ConnectError;
}

async function setup(options: Options = {}) {
  const ref = { close: vi.fn() };
  const redirect = { sessionExpired: vi.fn() };
  const confirm = vi.fn(async () => {
    if (options.confirmError) {
      throw options.confirmError;
    }
    return testRun();
  });
  const session = {
    verifyTotp: vi.fn(async () => {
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
      { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
    ],
  });
  const fixture = TestBed.createComponent(PlanConfirmDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    find<HTMLButtonElement>(el, '[data-testid="plan-confirm"]').click();
    await settle(fixture);
  };
  return { fixture, el, ref, redirect, confirm, session, submit };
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

  it('requires the cluster name and a fresh TOTP code for destructive plans', async () => {
    const { el, fixture, ref, confirm, session, submit } = await setup({ destructive: true });
    expect(el.querySelector('[data-testid="plan-destructive"]')?.textContent).toContain(
      'Destruktiv',
    );
    await submit();
    expect(confirm).not.toHaveBeenCalled();
    expect(el.textContent).toContain('Gib den Clusternamen ein.');

    const [name, code] = [...el.querySelectorAll('input')];
    typeInto(name, 'prod');
    typeInto(code, '123456');
    await settle(fixture);
    await submit();
    expect(session.verifyTotp).toHaveBeenCalledWith('123456');
    expect(confirm).toHaveBeenCalledWith('prod');
    expect(ref.close).toHaveBeenCalled();
  });

  it('keeps the dialog open when the TOTP code is rejected', async () => {
    const { el, fixture, ref, redirect, confirm, submit } = await setup({
      destructive: true,
      totpError: new ConnectError('invalid code', Code.Unauthenticated),
    });
    const [name, code] = [...el.querySelectorAll('input')];
    typeInto(name, 'prod');
    typeInto(code, '111111');
    await settle(fixture);
    await submit();
    expect(confirm).not.toHaveBeenCalled();
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(el.textContent).toContain('Der Einmalcode ist falsch');
  });

  it.each([
    'not authenticated',
    'second factor required',
    'session expired',
    '',
  ])('closes and redirects to login when the session expired (%s)', async (message) => {
    const { el, fixture, ref, redirect, confirm, submit } = await setup({
      destructive: true,
      totpError: new ConnectError(message, Code.Unauthenticated),
    });
    const [name, code] = [...el.querySelectorAll('input')];
    typeInto(name, 'prod');
    typeInto(code, '111111');
    await settle(fixture);
    await submit();
    expect(confirm).not.toHaveBeenCalled();
    expect(ref.close).toHaveBeenCalledWith();
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    expect(el.textContent).not.toContain('Der Einmalcode ist falsch');
  });

  it('shows a panel error and stays open', async () => {
    const { el, ref, submit } = await setup({
      confirmError: new ConnectError('the plan has expired; plan again', Code.FailedPrecondition),
    });
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="confirm-error"]').textContent).toContain('abgelaufen');
  });
});
