import { DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from './step-up-dialog';

async function setup(verify: (code: string) => Promise<void>) {
  const ref = { close: vi.fn() };
  const session = { verifyTotp: vi.fn(verify) };
  const redirect = { sessionExpired: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: Session, useValue: session },
      { provide: AuthRedirect, useValue: redirect },
    ],
  });
  const fixture = TestBed.createComponent(StepUpDialog);
  await fixture.whenStable();
  const el = fixture.nativeElement as HTMLElement;
  const input = () => el.querySelector<HTMLInputElement>('#step-up-code')!;
  const type = async (code: string) => {
    input().value = code;
    input().dispatchEvent(new Event('input'));
    await fixture.whenStable();
  };
  const submitCode = async (code: string) => {
    await type(code);
    el.querySelector('form')!.dispatchEvent(new Event('submit'));
    await fixture.whenStable();
  };
  return { el, ref, session, redirect, input, type, submitCode };
}

describe('StepUpDialog', () => {
  it('labels the code field', async () => {
    const { el, input } = await setup(async () => undefined);
    const label = el.querySelector(`label[for="${input().id}"]`);
    expect(label?.textContent).toContain(TEXTE.stepUp.feld);
  });

  it('verifies the code and closes with true', async () => {
    const { ref, session, redirect, submitCode } = await setup(async () => undefined);
    await submitCode('123456');
    expect(session.verifyTotp).toHaveBeenCalledWith('123456');
    expect(ref.close).toHaveBeenCalledWith(true);
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
  });

  it.each([
    { name: 'an empty code', code: '', want: TEXTE.stepUp.fehlt },
    { name: 'a malformed code', code: '12ab', want: TEXTE.stepUp.format },
  ])('does not send $name', async ({ code, want }) => {
    const { el, ref, session, submitCode } = await setup(async () => undefined);
    await submitCode(code);
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(want);
  });

  it.each([
    { name: 'invalid credentials', code: Code.Unauthenticated, message: 'invalid credentials' },
    { name: 'invalid code', code: Code.Unauthenticated, message: 'invalid code' },
    { name: 'invalid argument', code: Code.InvalidArgument, message: 'invalid code' },
  ])('shows a rejected code ($name) at the field and stays open', async ({ code, message }) => {
    const { el, ref, redirect, input, type, submitCode } = await setup(() =>
      Promise.reject(new ConnectError(message, code)),
    );
    await submitCode('654321');
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(el.querySelector('z-alert')).toBeNull();
    expect(el.textContent).toContain(TEXTE.stepUp.falsch);
    expect(input().getAttribute('aria-invalid')).toBe('true');
    await type('65432');
    expect(el.textContent).not.toContain(TEXTE.stepUp.falsch);
  });

  it.each([
    'not authenticated',
    'second factor required',
    'session expired',
    '',
  ])('closes and redirects to login when the session expired (%s)', async (message) => {
    const { el, ref, redirect, submitCode } = await setup(() =>
      Promise.reject(new ConnectError(message, Code.Unauthenticated)),
    );
    await submitCode('654321');
    expect(ref.close).toHaveBeenCalledWith(false);
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    expect(el.textContent).not.toContain(TEXTE.stepUp.falsch);
  });

  it('shows other failures as an alert', async () => {
    const { el, ref, redirect, submitCode } = await setup(() =>
      Promise.reject(new TypeError('Failed to fetch')),
    );
    await submitCode('123456');
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(el.querySelector('z-alert')?.textContent).toContain(TEXTE.fehler.netzwerk);
  });

  it('closes with false on cancel', async () => {
    const { el, ref, session } = await setup(async () => undefined);
    const cancel = [...el.querySelectorAll('button')].find((b) => b.textContent?.includes(TEXTE.stepUp.abbrechen));
    cancel!.click();
    expect(ref.close).toHaveBeenCalledWith(false);
    expect(session.verifyTotp).not.toHaveBeenCalled();
  });
});
