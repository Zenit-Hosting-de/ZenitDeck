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
  const el = fixture.nativeElement as HTMLElement;
  document.body.append(el);
  await fixture.whenStable();
  const input = () => el.querySelector<HTMLInputElement>('#step-up-code')!;
  const settle = async () => {
    await fixture.whenStable();
    await new Promise<void>((resolve) => queueMicrotask(resolve));
    await fixture.whenStable();
  };
  const type = async (code: string) => {
    input().value = code;
    input().dispatchEvent(new Event('input'));
    await settle();
  };
  const submitCode = async (code: string) => {
    await type(code);
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
  };
  return { fixture, el, ref, session, redirect, input, type, submitCode, settle };
}

describe('StepUpDialog', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    TestBed.resetTestingModule();
  });

  it('labels the code field and wires autocomplete, inputmode, and hint description', async () => {
    const { el, input } = await setup(async () => undefined);
    const field = input();
    const label = el.querySelector(`label[for="${field.id}"]`);
    expect(label?.textContent).toContain(TEXTE.stepUp.feld);
    expect(field.getAttribute('type')).toBe('text');
    expect(field.getAttribute('autocomplete')).toBe('one-time-code');
    expect(field.getAttribute('inputmode')).toBe('numeric');
    expect(field.getAttribute('autocapitalize')).toBe('none');
    expect(field.getAttribute('autocorrect')).toBe('off');
    expect(field.getAttribute('spellcheck')).toBe('false');
    expect(field.hasAttribute('aria-invalid')).toBe(false);
    const hintId = field.getAttribute('aria-describedby');
    expect(hintId).toBeTruthy();
    expect(el.querySelector(`#${hintId}`)?.textContent).toContain(TEXTE.stepUp.hinweis);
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
  ])('does not send $name, wires aria-describedby to the error, and focuses the input', async ({ code, want }) => {
    const { el, ref, session, input, submitCode } = await setup(async () => undefined);
    await submitCode(code);
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(want);
    expect(input().getAttribute('aria-invalid')).toBe('true');
    const errorId = input().getAttribute('aria-describedby');
    expect(errorId).toBeTruthy();
    expect(el.querySelector(`#${errorId}`)?.textContent).toContain(want);
    expect(document.activeElement).toBe(input());
  });

  it.each([
    { name: 'invalid credentials', code: Code.Unauthenticated, message: 'invalid credentials' },
    { name: 'invalid code', code: Code.Unauthenticated, message: 'invalid code' },
    { name: 'invalid argument', code: Code.InvalidArgument, message: 'invalid code' },
  ])('shows a rejected code ($name) at the field, focuses it, and stays open', async ({ code, message }) => {
    const { el, ref, redirect, input, type, submitCode } = await setup(() =>
      Promise.reject(new ConnectError(message, code)),
    );
    await submitCode('654321');
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(el.querySelector('z-alert')).toBeNull();
    expect(el.textContent).toContain(TEXTE.stepUp.falsch);
    expect(input().getAttribute('aria-invalid')).toBe('true');
    expect(document.activeElement).toBe(input());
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

  it.each([
    { name: 'network error', err: new TypeError('Failed to fetch'), want: TEXTE.fehler.netzwerk },
    {
      name: 'rate limit',
      err: new ConnectError('slow down', Code.ResourceExhausted),
      want: TEXTE.fehler.zuVieleAnfragen,
    },
  ])('shows $name as a live role="alert"', async ({ err, want }) => {
    const { el, ref, redirect, submitCode } = await setup(() => Promise.reject(err));
    await submitCode('123456');
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    const alert = el.querySelector('z-alert');
    expect(alert?.getAttribute('role')).toBe('alert');
    expect(alert?.textContent).toContain(want);
  });

  it('ignores duplicate submits while verification is in flight', async () => {
    let finish!: () => void;
    const { el, ref, session, type, settle } = await setup(
      () => new Promise<void>((resolve) => (finish = resolve)),
    );
    await type('123456');
    const formEl = el.querySelector('form')!;
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    expect(session.verifyTotp).toHaveBeenCalledTimes(1);
    expect(el.querySelector('button[type="submit"]')?.getAttribute('aria-busy')).toBe('true');
    finish();
    await settle();
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it('closes with false on cancel', async () => {
    const { el, ref, session } = await setup(async () => undefined);
    const cancel = [...el.querySelectorAll('button')].find((b) => b.textContent?.includes(TEXTE.stepUp.abbrechen));
    cancel!.click();
    expect(ref.close).toHaveBeenCalledWith(false);
    expect(session.verifyTotp).not.toHaveBeenCalled();
  });
});
