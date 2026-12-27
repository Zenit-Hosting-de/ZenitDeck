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
  const el = fixture.nativeElement as HTMLElement;
  document.body.append(el);
  await fixture.whenStable();
  const settle = async () => {
    await fixture.whenStable();
    await new Promise<void>((resolve) => queueMicrotask(resolve));
    await fixture.whenStable();
  };
  const setInput = async (selector: string, value: string) => {
    const input = el.querySelector<HTMLInputElement>(selector)!;
    input.value = value;
    input.dispatchEvent(new Event('input'));
    await settle();
  };
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
  };
  const goToTotp = async (username = ' ada ', password = 'secret') => {
    await setInput('#login-username', username);
    await setInput('#login-password', password);
    await submitForm();
  };
  return { fixture, el, session, navigateByUrl, setInput, submitForm, goToTotp, settle };
}

describe('Login', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    TestBed.resetTestingModule();
  });

  it('labels credentials inputs with proper autocomplete and leaves aria-invalid unset initially', async () => {
    const { el } = await setup();
    const username = el.querySelector<HTMLInputElement>('#login-username')!;
    const password = el.querySelector<HTMLInputElement>('#login-password')!;
    expect(el.querySelector(`label[for="${username.id}"]`)?.textContent).toContain(TEXTE.login.benutzername);
    expect(el.querySelector(`label[for="${password.id}"]`)?.textContent).toContain(TEXTE.login.passwort);
    expect(username.getAttribute('autocomplete')).toBe('username');
    expect(username.getAttribute('autocapitalize')).toBe('none');
    expect(username.getAttribute('autocorrect')).toBe('off');
    expect(username.getAttribute('spellcheck')).toBe('false');
    expect(username.hasAttribute('aria-invalid')).toBe(false);
    expect(password.getAttribute('type')).toBe('password');
    expect(password.getAttribute('autocomplete')).toBe('current-password');
    expect(password.hasAttribute('aria-invalid')).toBe(false);
  });

  it('shows the expired-session banner with role="status" only on the credentials step', async () => {
    const { el, goToTotp } = await setup({ grund: REASON_EXPIRED });
    const notice = el.querySelector('z-alert');
    expect(notice?.getAttribute('role')).toBe('status');
    expect(notice?.textContent).toContain(TEXTE.app.sitzungAbgelaufen);

    await goToTotp('ada', 'secret');
    expect(el.querySelector('#login-totp')).not.toBeNull();
    expect(el.querySelector('z-alert')).toBeNull();
  });

  it('validates empty credentials, wires aria-invalid/aria-describedby, and focuses username', async () => {
    const { el, session, submitForm } = await setup();
    await submitForm();
    expect(session.login).not.toHaveBeenCalled();
    const username = el.querySelector<HTMLInputElement>('#login-username')!;
    const password = el.querySelector<HTMLInputElement>('#login-password')!;
    expect(username.getAttribute('aria-invalid')).toBe('true');
    expect(password.getAttribute('aria-invalid')).toBe('true');
    expect(el.querySelector(`#${username.getAttribute('aria-describedby')}`)?.textContent).toContain(
      TEXTE.login.benutzernameFehlt,
    );
    expect(el.querySelector(`#${password.getAttribute('aria-describedby')}`)?.textContent).toContain(
      TEXTE.login.passwortFehlt,
    );
    expect(document.activeElement).toBe(username);
  });

  it('rejects a whitespace-only username and focuses the password when only password is empty', async () => {
    const { el, session, setInput, submitForm } = await setup();
    await setInput('#login-username', '   ');
    await setInput('#login-password', 'secret');
    await submitForm();
    expect(session.login).not.toHaveBeenCalled();
    expect(el.textContent).toContain(TEXTE.login.benutzernameFehlt);
    expect(document.activeElement).toBe(el.querySelector('#login-username'));

    await setInput('#login-username', 'ada');
    await setInput('#login-password', '');
    await submitForm();
    expect(session.login).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(el.querySelector('#login-password'));
  });

  it('trims the username, advances to TOTP with proper attributes, and focuses the code input', async () => {
    const { el, session, goToTotp } = await setup();
    await goToTotp('  ada  ', 'hunter2');
    expect(session.login).toHaveBeenCalledWith('ada', 'hunter2');
    const totp = el.querySelector<HTMLInputElement>('#login-totp')!;
    expect(el.querySelector(`label[for="${totp.id}"]`)?.textContent).toContain(TEXTE.login.totpCode);
    expect(totp.getAttribute('type')).toBe('text');
    expect(totp.getAttribute('inputmode')).toBe('numeric');
    expect(totp.getAttribute('autocomplete')).toBe('one-time-code');
    expect(totp.getAttribute('autocapitalize')).toBe('none');
    expect(totp.getAttribute('autocorrect')).toBe('off');
    expect(totp.getAttribute('spellcheck')).toBe('false');
    expect(totp.hasAttribute('aria-invalid')).toBe(false);
    expect(document.activeElement).toBe(totp);
    expect(el.textContent).toContain(TEXTE.login.totpTitel);
  });

  it('announces credential errors with role="alert" and ignores duplicate submits while busy', async () => {
    let rejectLogin!: (err: unknown) => void;
    const { el, session, setInput, settle } = await setup({
      login: () => new Promise((_, reject) => (rejectLogin = reject)),
    });
    await setInput('#login-username', 'ada');
    await setInput('#login-password', 'wrong');
    const formEl = el.querySelector('form')!;
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    expect(session.login).toHaveBeenCalledTimes(1);
    expect(el.querySelector('button[type="submit"]')?.getAttribute('aria-busy')).toBe('true');

    rejectLogin(new ConnectError('invalid credentials', Code.Unauthenticated));
    await settle();
    const alert = el.querySelector('z-alert');
    expect(alert?.getAttribute('role')).toBe('alert');
    expect(alert?.textContent).toContain(TEXTE.login.falscheDaten);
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

  it('rejects malformed TOTP codes without calling verifyTotp and focuses the code input', async () => {
    const { el, session, goToTotp, setInput, submitForm } = await setup();
    await goToTotp();
    await setInput('#login-totp', '12ab');
    await submitForm();
    expect(session.verifyTotp).not.toHaveBeenCalled();
    const totp = el.querySelector<HTMLInputElement>('#login-totp')!;
    expect(totp.getAttribute('aria-invalid')).toBe('true');
    expect(el.querySelector(`#${totp.getAttribute('aria-describedby')}`)?.textContent).toContain(
      TEXTE.login.totpFormat,
    );
    expect(document.activeElement).toBe(totp);
  });

  it('shows wrong-code error as role="alert" and stays on the TOTP step for invalid credentials', async () => {
    const { el, goToTotp, setInput, submitForm } = await setup({
      verifyTotp: async () => {
        throw new ConnectError('invalid credentials', Code.Unauthenticated);
      },
    });
    await goToTotp();
    await setInput('#login-totp', '654321');
    await submitForm();
    expect(el.querySelector('#login-totp')).not.toBeNull();
    const alert = el.querySelector('z-alert');
    expect(alert?.getAttribute('role')).toBe('alert');
    expect(alert?.textContent).toContain(TEXTE.login.falscherCode);
  });

  it('returns to credentials step, focuses username, and announces expiry when pending MFA expires', async () => {
    const { el, goToTotp, setInput, submitForm } = await setup({
      verifyTotp: async () => {
        throw new ConnectError('not authenticated', Code.Unauthenticated);
      },
    });
    await goToTotp('ada', 'secret');
    await setInput('#login-totp', '654321');
    await submitForm();
    const username = el.querySelector<HTMLInputElement>('#login-username')!;
    expect(el.querySelector<HTMLInputElement>('#login-password')!.value).toBe('');
    expect(document.activeElement).toBe(username);
    const alert = el.querySelector('z-alert');
    expect(alert?.getAttribute('role')).toBe('alert');
    expect(alert?.textContent).toContain(TEXTE.app.sitzungAbgelaufen);
  });

  it('clears password and TOTP and focuses username when going back to credentials', async () => {
    const { el, goToTotp, setInput, settle } = await setup();
    await goToTotp('ada', 'secret');
    await setInput('#login-totp', '123456');
    const backBtn = [...el.querySelectorAll('button')].find((b) =>
      b.textContent?.includes(TEXTE.login.zurueck),
    )!;
    backBtn.click();
    await settle();
    const username = el.querySelector<HTMLInputElement>('#login-username')!;
    expect(el.querySelector<HTMLInputElement>('#login-password')!.value).toBe('');
    expect(document.activeElement).toBe(username);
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
      name: 'unavailable service',
      err: new ConnectError('down', Code.Unavailable),
      want: TEXTE.fehler.nichtVerfuegbar,
    },
    {
      name: 'permission denied',
      err: new ConnectError('denied', Code.PermissionDenied),
      want: TEXTE.fehler.keineBerechtigung,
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
