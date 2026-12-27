import { DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { timestampDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { APITokenService } from '../../../gen/zenitdeck/api/v1/tokens_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testUser } from '../../testing/fixtures';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { API_TOKENS_SETTINGS, DEFAULT_API_TOKENS_SETTINGS } from './api-tokens-settings';
import { CreateTokenDialog } from './create-token-dialog';
import { testToken } from './testing';

const T = TEXTE.apiTokens;
const D = T.dialog;
const FRESH_MFA = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

interface CapturedCreate {
  name: string;
  role: Role;
  dangerous: boolean;
  expiresAt: Date | undefined;
}

interface DialogOptions {
  role?: Role;
  omitUser?: boolean;
  errors?: ConnectError[];
  omitTokenInResponse?: boolean;
  omitExpiryInResponse?: boolean;
  useRealStepUp?: boolean;
  stepUpResult?: boolean | undefined;
  stepUpRun?: (fn: () => Promise<unknown>) => Promise<unknown>;
}

async function setupDialog(options: DialogOptions = {}) {
  const requests: CapturedCreate[] = [];
  const errors = [...(options.errors ?? [])];
  const transport = createRouterTransport((router) =>
    router.service(APITokenService, {
      createToken: (req) => {
        requests.push({
          name: req.name,
          role: req.role,
          dangerous: req.dangerous,
          expiresAt: req.expiresAt ? timestampDate(req.expiresAt) : undefined,
        });
        const err = errors.shift();
        if (err) {
          throw err;
        }
        const token = options.omitTokenInResponse
          ? undefined
          : testToken({
              name: req.name,
              role: req.role,
              dangerous: req.dangerous,
              expiresAt: options.omitExpiryInResponse ? undefined : req.expiresAt,
            });
        return { token, secret: 'zdp_secret_once_123' };
      },
    }),
  );
  const ref = { close: vi.fn() };
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = { open: vi.fn(() => ({ closed: of(options.stepUpResult) })) };
  const stepUpMock = {
    run: vi.fn(options.stepUpRun ?? ((fn: () => Promise<unknown>) => fn())),
  };

  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      { provide: API_TOKENS_SETTINGS, useValue: DEFAULT_API_TOKENS_SETTINGS },
      ...(options.useRealStepUp ? [] : [{ provide: StepUp, useValue: stepUpMock }]),
    ],
  });

  if (!options.omitUser) {
    TestBed.inject(SessionStore).set(testUser(options.role ?? Role.ADMIN));
  }

  const fixture = TestBed.createComponent(CreateTokenDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture, 8);
  };
  return { fixture, el, ref, toast, dialog, stepUp: stepUpMock, requests, submit };
}

describe('CreateTokenDialog', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it.each([
    {
      name: 'READONLY',
      role: Role.READONLY,
      want: [TEXTE.rollen.lesen],
    },
    {
      name: 'OPERATOR',
      role: Role.OPERATOR,
      want: [TEXTE.rollen.lesen, TEXTE.rollen.operator],
    },
    {
      name: 'ADMIN',
      role: Role.ADMIN,
      want: [TEXTE.rollen.lesen, TEXTE.rollen.operator, TEXTE.rollen.admin],
    },
    {
      name: 'UNSPECIFIED',
      role: Role.UNSPECIFIED,
      want: [],
    },
  ])('restricts selectable role scopes for $name', async ({ role, want }) => {
    const { el } = await setupDialog({ role });
    const options = [...el.querySelectorAll<HTMLOptionElement>('#api-token-role option')];
    expect(options.map((o) => o.textContent?.trim())).toEqual(want);
  });

  it('offers no role scopes when no user is signed in', async () => {
    const { el } = await setupDialog({ omitUser: true });
    expect(el.querySelectorAll('#api-token-role option')).toHaveLength(0);
  });

  it('validates token name format, emptiness, and max length before sending a request', async () => {
    const { fixture, el, requests, submit } = await setupDialog();

    await submit();
    expect(el.textContent).toContain(T.validierung.nameFehlt);

    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, '   ');
    await settle(fixture);
    await submit();
    expect(el.textContent).toContain(T.validierung.nameFehlt);

    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'bad/slash');
    await settle(fixture);
    await submit();
    expect(el.textContent).toContain(
      T.validierung.nameFormat(DEFAULT_API_TOKENS_SETTINGS.nameMaxLength),
    );

    typeInto(
      el.querySelector<HTMLInputElement>('#api-token-name')!,
      'a'.repeat(DEFAULT_API_TOKENS_SETTINGS.nameMaxLength + 1),
    );
    await settle(fixture);
    await submit();
    expect(el.textContent).toContain(
      T.validierung.nameFormat(DEFAULT_API_TOKENS_SETTINGS.nameMaxLength),
    );

    expect(requests).toHaveLength(0);
  });

  it('lets an admin create a trimmed lower-role token with a chosen normal expiry', async () => {
    const { fixture, el, requests, submit } = await setupDialog({ role: Role.ADMIN });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, '  büro-cli:ada@home  ');
    typeInto(el.querySelector<HTMLSelectElement>('#api-token-role')!, String(Role.READONLY));
    typeInto(el.querySelector<HTMLSelectElement>('#api-token-ttl')!, '168');
    await settle(fixture);
    const before = Date.now();
    await submit();
    const after = Date.now();

    expect(requests).toHaveLength(1);
    expect(requests[0].name).toBe('büro-cli:ada@home');
    expect(requests[0].role).toBe(Role.READONLY);
    expect(requests[0].dangerous).toBe(false);
    const expiresMs = requests[0].expiresAt!.getTime();
    expect(expiresMs).toBeGreaterThanOrEqual(before + 168 * 3_600_000);
    expect(expiresMs).toBeLessThanOrEqual(after + 168 * 3_600_000);
  });

  it('toggles dangerous mode warning and preserves separate normal/dangerous TTL selections', async () => {
    const { fixture, el, requests, submit } = await setupDialog({ role: Role.OPERATOR });
    const dangerousInput = () =>
      el.querySelector<HTMLInputElement>('[data-testid="api-token-dangerous"] input')!;
    const ttlValues = () =>
      [...el.querySelectorAll<HTMLOptionElement>('#api-token-ttl option')].map((o) =>
        Number(o.value),
      );

    expect(ttlValues()).toEqual(DEFAULT_API_TOKENS_SETTINGS.ttlHours);
    expect(el.querySelector('z-alert[status="warning"]')).toBeNull();

    typeInto(el.querySelector<HTMLSelectElement>('#api-token-ttl')!, '24');
    await settle(fixture);

    // Turn dangerous on: warning appears and TTL switches to dangerous defaults.
    dangerousInput().click();
    await settle(fixture);
    expect(ttlValues()).toEqual(DEFAULT_API_TOKENS_SETTINGS.dangerousTtlHours);
    expect(el.querySelector('z-alert[status="warning"]')?.textContent).toContain(
      D.gefaehrlichHinweis(T.dauer(Math.max(...DEFAULT_API_TOKENS_SETTINGS.dangerousTtlHours))),
    );
    typeInto(el.querySelector<HTMLSelectElement>('#api-token-ttl')!, '1');
    await settle(fixture);

    // Turn dangerous off: previous normal TTL selection (24h) is still active.
    dangerousInput().click();
    await settle(fixture);
    expect(ttlValues()).toEqual(DEFAULT_API_TOKENS_SETTINGS.ttlHours);
    expect(el.querySelector<HTMLSelectElement>('#api-token-ttl')!.value).toBe('24');

    // Turn dangerous back on: previous dangerous TTL selection (1h) is preserved.
    dangerousInput().click();
    await settle(fixture);
    expect(el.querySelector<HTMLSelectElement>('#api-token-ttl')!.value).toBe('1');

    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'hotfix');
    const before = Date.now();
    await submit();
    expect(requests).toHaveLength(1);
    expect(requests[0].dangerous).toBe(true);
    const hours = (requests[0].expiresAt!.getTime() - before) / 3_600_000;
    expect(hours).toBeGreaterThan(0.9);
    expect(hours).toBeLessThan(1.1);
  });

  it('shows the secret once with expiry, handles copy success and failure, and closes with true', async () => {
    const writeText = vi.fn().mockResolvedValueOnce(undefined).mockRejectedValueOnce(new Error('denied'));
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    });

    const { fixture, el, ref, toast, submit } = await setupDialog({ role: Role.OPERATOR });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'ci-bot');
    await submit();

    expect(el.querySelector('form')).toBeNull();
    const secretBox = el.querySelector('[data-testid="token-secret"]')!;
    expect(secretBox.textContent).toContain(D.einmaligTitel);
    expect(secretBox.textContent).toContain(D.einmaligText);
    expect(secretBox.textContent).toContain(D.ablauf('').split(' ')[0]);
    expect(secretBox.querySelector<HTMLTextAreaElement>('textarea')?.value).toBe(
      'zdp_secret_once_123',
    );
    expect(el.textContent).toContain(D.ergebnisTitel('ci-bot'));

    buttonByText(el, D.kopieren).click();
    await settle(fixture);
    expect(writeText).toHaveBeenCalledWith('zdp_secret_once_123');
    expect(toast.success).toHaveBeenCalledWith(D.kopiert);

    buttonByText(el, D.kopieren).click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(D.kopierenFehler);

    buttonByText(el, D.fertig).click();
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it('handles responses without token or expiry metadata safely', async () => {
    const { el, ref, submit } = await setupDialog({ omitTokenInResponse: true });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'bare');
    await submit();

    expect(el.textContent).toContain(D.ergebnisTitel(''));
    expect(el.querySelector('[data-testid="token-secret"] p')).toBeNull();
    buttonByText(el, D.fertig).click();
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it('closes with false when canceled before creation', async () => {
    const { el, ref, requests } = await setupDialog();
    buttonByText(el, D.abbrechen).click();
    expect(requests).toHaveLength(0);
    expect(ref.close).toHaveBeenCalledWith(false);
  });

  it('displays an error alert on non-MFA API errors and clears it on retry', async () => {
    const { el, toast, ref, requests, submit } = await setupDialog({
      errors: [new ConnectError('token limit reached', Code.FailedPrecondition)],
    });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'deploy');
    await submit();

    const alert = el.querySelector('z-alert[status="danger"]');
    expect(alert?.textContent).toContain('token limit reached');
    expect(toast.error).not.toHaveBeenCalled();
    expect(ref.close).not.toHaveBeenCalled();

    // Retry succeeds and clears error alert while showing the secret.
    await submit();
    expect(requests).toHaveLength(2);
    expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    expect(el.querySelector('[data-testid="token-secret"]')).not.toBeNull();
  });

  it('retries via StepUpDialog on fresh MFA required and suppresses errors when canceled', async () => {
    const { el, dialog, toast, ref, requests, submit } = await setupDialog({
      role: Role.ADMIN,
      useRealStepUp: true,
      stepUpResult: true,
      errors: [FRESH_MFA],
    });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'admin-key');
    await submit();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toHaveLength(2);
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="token-secret"]')).not.toBeNull();
    expect(ref.close).not.toHaveBeenCalled();

    TestBed.resetTestingModule();

    const canceled = await setupDialog({
      role: Role.ADMIN,
      useRealStepUp: true,
      stepUpResult: undefined,
      errors: [FRESH_MFA],
    });
    typeInto(canceled.el.querySelector<HTMLInputElement>('#api-token-name')!, 'admin-key');
    await canceled.submit();
    expect(canceled.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(canceled.requests).toHaveLength(1);
    expect(canceled.toast.error).not.toHaveBeenCalled();
    expect(canceled.el.querySelector('z-alert[status="danger"]')).toBeNull();
    expect(canceled.el.querySelector('[data-testid="token-secret"]')).toBeNull();
    expect(canceled.el.querySelector('form')).not.toBeNull();
  });

  it('shows error alert if the retry after StepUp MFA fails with a non-MFA error', async () => {
    const { el, dialog, toast, requests, submit } = await setupDialog({
      role: Role.OPERATOR,
      useRealStepUp: true,
      stepUpResult: true,
      errors: [FRESH_MFA, new ConnectError('name already exists', Code.AlreadyExists)],
    });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'dup');
    await submit();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toHaveLength(2);
    expect(el.querySelector('z-alert[status="danger"]')?.textContent).toContain(
      'name already exists',
    );
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="token-secret"]')).toBeNull();
  });

  it('suppresses alert and toast on direct StepUpCanceledError', async () => {
    const { el, toast, ref, stepUp, requests, submit } = await setupDialog({
      stepUpRun: () => Promise.reject(new StepUpCanceledError()),
    });
    typeInto(el.querySelector<HTMLInputElement>('#api-token-name')!, 'deploy');
    await submit();

    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(0);
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('formats token expiry when present and omits it when missing', async () => {
    const withExpiry = await setupDialog({ omitExpiryInResponse: false });
    typeInto(withExpiry.el.querySelector<HTMLInputElement>('#api-token-name')!, 'exp');
    await withExpiry.submit();
    expect(withExpiry.el.querySelector('[data-testid="token-secret"] p')?.textContent).toBeTruthy();

    TestBed.resetTestingModule();

    const withoutExpiry = await setupDialog({ omitExpiryInResponse: true });
    typeInto(withoutExpiry.el.querySelector<HTMLInputElement>('#api-token-name')!, 'no-exp');
    await withoutExpiry.submit();
    expect(withoutExpiry.el.querySelector('[data-testid="token-secret"] p')).toBeNull();
  });
});
