import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';
import { Code, ConnectError } from '@connectrpc/connect';
import { REASON_EXPIRED } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { Login, loginErrorText } from './login';

interface SetupOptions {
  redirect?: string;
  grund?: string;
  login?: (username: string, password: string) => Promise<{ mfaRequired: boolean }>;
  check?: () => Promise<boolean>;
  verifyTotp?: (code: string) => Promise<void>;
}

async function setup(options: SetupOptions = {}) {
  const session = {
    login: vi.fn(options.login ?? (async () => ({ mfaRequired: true }))),
    check: vi.fn(options.check ?? (async () => true)),
    verifyTotp: vi.fn(options.verifyTotp ?? (async () => undefined)),
  };
  TestBed.configureTestingModule({
    providers: [provideRouter([]), { provide: Session, useValue: session }],
  });
  const router = TestBed.inject(Router);
  const navigateByUrl = vi.spyOn(router, 'navigateByUrl').mockResolvedValue(true);
  const fixture = TestBed.createComponent(Login);
  if (options.redirect !== undefined) {
    fixture.componentRef.setInput('redirect', options.redirect);
  }
  if (options.grund !== undefined) {
    fixture.componentRef.setInput('grund', options.grund);
  }
  await fixture.whenStable();
  const el = fixture.nativeElement as HTMLElement;
  const setInput = async (selector: string, value: string) => {
    const input = el.querySelector<HTMLInputElement>(selector)!;
    input.value = value;
    input.dispatchEvent(new Event('input'));
    await fixture.whenStable();
  };
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await fixture.whenStable();
    await Promise.resolve();
    await fixture.whenStable();
  };
  const goToTotp = async (username = ' ada ', password = 'secret') => {
    await setInput('#login-username', username);
    await setInput('#login-password', password);
    await submitForm();
  };
  return { fixture, el, session, navigateByUrl, setInput, submitForm, goToTotp };
}

describe('Login', () => {
  it('shows the expired-session banner when grund=abgelaufen', async () => {
    const { el } = await setup({ grund: REASON_EXPIRED });
    expect(el.textContent).toContain(TEXTE.app.sitzungAbgelaufen);
  });

  it('validates empty credentials without calling the panel', async () => {
    const { el, session, submitForm } = await setup();
    await submitForm();
    expect(session.login).not.toHaveBeenCalled();
    expect(el.textContent).toContain(TEXTE.login.benutzernameFehlt);
    expect(el.textContent).toContain(TEXTE.login.passwortFehlt);
  });

  it('trims the username and advances to the TOTP step', async () => {
    const { el, session, goToTotp } = await setup();
    await goToTotp('  ada  ', 'hunter2');
    expect(session.login).toHaveBeenCalledWith('ada', 'hunter2');
    expect(el.querySelector('#login-totp')).not.toBeNull();
    expect(el.textContent).toContain(TEXTE.login.totpTitel);
  });

  it('checks the session and redirects when no MFA step is required', async () => {
    const { session, navigateByUrl, goToTotp } = await setup({
      redirect: '/clusters/c1',
      login: async () => ({ mfaRequired: false }),
      check: async () => true,
    });
    await goToTotp('ada', 'hunter2');
    expect(session.check).toHaveBeenCalledTimes(1);
    expect(navigateByUrl).toHaveBeenCalledWith('/clusters/c1');
  });

  it('shows missing-MFA error when login skips MFA and no session exists', async () => {
    const { el, navigateByUrl, goToTotp } = await setup({
      login: async () => ({ mfaRequired: false }),
      check: async () => false,
    });
    await goToTotp('ada', 'hunter2');
    expect(navigateByUrl).not.toHaveBeenCalled();
    expect(el.textContent).toContain(TEXTE.login.keinZweiterFaktor);
  });

  it.each([
    { name: 'safe relative path', redirect: '/servers/s1?tab=logs', want: '/servers/s1?tab=logs' },
    { name: 'unsafe protocol-relative URL', redirect: '//evil.example/x', want: '/servers' },
    { name: 'login loop', redirect: '/login?redirect=/servers', want: '/servers' },
  ])('verifies TOTP and navigates to $name', async ({ redirect, want }) => {
    const { session, navigateByUrl, goToTotp, setInput, submitForm } = await setup({ redirect });
    await goToTotp();
    await setInput('#login-totp', '123456');
    await submitForm();
    expect(session.verifyTotp).toHaveBeenCalledWith('123456');
    expect(navigateByUrl).toHaveBeenCalledWith(want);
  });

  it('rejects malformed TOTP codes without calling verifyTotp', async () => {
    const { el, session, goToTotp, setInput, submitForm } = await setup();
    await goToTotp();
    await setInput('#login-totp', '12ab');
    await submitForm();
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(el.textContent).toContain(TEXTE.login.totpFormat);
  });

  it('shows wrong-code error and stays on the TOTP step for invalid credentials', async () => {
    const { el, goToTotp, setInput, submitForm } = await setup({
      verifyTotp: async () => {
        throw new ConnectError('invalid credentials', Code.Unauthenticated);
      },
    });
    await goToTotp();
    await setInput('#login-totp', '654321');
    await submitForm();
    expect(el.querySelector('#login-totp')).not.toBeNull();
    expect(el.textContent).toContain(TEXTE.login.falscherCode);
  });

  it('returns to credentials step when the pending MFA session expires', async () => {
    const { el, goToTotp, setInput, submitForm } = await setup({
      verifyTotp: async () => {
        throw new ConnectError('not authenticated', Code.Unauthenticated);
      },
    });
    await goToTotp('ada', 'secret');
    await setInput('#login-totp', '654321');
    await submitForm();
    expect(el.querySelector('#login-username')).not.toBeNull();
    expect(el.querySelector<HTMLInputElement>('#login-password')!.value).toBe('');
    expect(el.textContent).toContain(TEXTE.app.sitzungAbgelaufen);
  });

  it('clears password and TOTP when going back to credentials', async () => {
    const { fixture, el, goToTotp, setInput } = await setup();
    await goToTotp('ada', 'secret');
    await setInput('#login-totp', '123456');
    const backBtn = [...el.querySelectorAll('button')].find((b) =>
      b.textContent?.includes(TEXTE.login.zurueck),
    )!;
    backBtn.click();
    await fixture.whenStable();
    expect(el.querySelector('#login-username')).not.toBeNull();
    expect(el.querySelector<HTMLInputElement>('#login-password')!.value).toBe('');
  });
});

describe('loginErrorText', () => {
  it.each([
    {
      name: 'invalid credentials',
      err: new ConnectError('invalid credentials', Code.Unauthenticated),
      want: TEXTE.login.falscheDaten,
    },
    {
      name: 'invalid argument',
      err: new ConnectError('bad input', Code.InvalidArgument),
      want: TEXTE.login.falscheDaten,
    },
    {
      name: 'expired session',
      err: new ConnectError('not authenticated', Code.Unauthenticated),
      want: TEXTE.app.sitzungAbgelaufen,
    },
    {
      name: 'rate limited',
      err: new ConnectError('slow down', Code.ResourceExhausted),
      want: TEXTE.login.zuVieleVersuche,
    },
    {
      name: 'network error',
      err: new TypeError('Failed to fetch'),
      want: TEXTE.fehler.netzwerk,
    },
  ])('maps $name', ({ err, want }) => {
    expect(loginErrorText(err, TEXTE.login.falscheDaten)).toBe(want);
  });
});
