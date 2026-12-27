import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import {
  FirewallRulesetDiffSchema,
  FirewallService,
  type ApplyFirewallRequest,
  type PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { create } from '@bufbuild/protobuf';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { StepUp } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { ApplyDialog, type ApplyDialogData } from './apply-dialog';
import { FirewallApi, type FirewallSource } from './firewall-api';
import {
  DEFAULT_FIREWALL_SETTINGS,
  FIREWALL_SETTINGS,
  type FirewallSettings,
} from './firewall-settings';
import { buttonByText, find, settle, typeInto } from './spec-helpers';
import { testPlan, testRuleset, testWarning } from './testing';
import { TEXTE } from '../../i18n/texte';

const D = TEXTE.firewall.anwendenDialog;

interface Options {
  warnings?: boolean;
  plan?: PlanFirewallResponse;
  source?: FirewallSource;
  applyError?: unknown;
  applyHandler?: (req: ApplyFirewallRequest, call: number) => {
    applyId: string;
    jobId: string;
    warnings: [];
  };
  totpError?: unknown;
  settings?: FirewallSettings;
  useRealStepUp?: boolean;
  stepUpResult?: boolean | undefined;
}

async function setup(options: Options = {}) {
  const requests: ApplyFirewallRequest[] = [];
  const ref = { close: vi.fn() };
  const redirect = { sessionExpired: vi.fn() };
  const dialog = { open: vi.fn(() => ({ closed: of(options.stepUpResult) })) };
  const session = {
    verifyTotp: vi.fn(async () => {
      if (options.totpError) {
        throw options.totpError;
      }
    }),
  };
  const transport = createRouterTransport((router) =>
    router.service(FirewallService, {
      applyFirewall: (req) => {
        requests.push(req);
        if (options.applyHandler) {
          return options.applyHandler(req, requests.length);
        }
        if (options.applyError) {
          throw options.applyError;
        }
        return { applyId: 'apply-9', jobId: 'job-9', warnings: [] };
      },
    }),
  );
  const data: ApplyDialogData = {
    serverId: 'srv-1',
    serverName: 'web-01',
    source: options.source ?? { ruleset: testRuleset() },
    plan:
      options.plan ??
      testPlan(options.warnings ? { warnings: [testWarning()], requiresConfirmation: true } : {}),
    expectedCurrentHash: 'abc',
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: Session, useValue: session },
      { provide: AuthRedirect, useValue: redirect },
      { provide: ZDialog, useValue: dialog },
      { provide: FIREWALL_SETTINGS, useValue: options.settings ?? DEFAULT_FIREWALL_SETTINGS },
      ...(options.useRealStepUp
        ? [StepUp]
        : [{ provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } }]),
    ],
  });
  const fixture = TestBed.createComponent(ApplyDialog);
  if (options.applyError && !(options.applyError instanceof ConnectError)) {
    vi.spyOn(TestBed.inject(FirewallApi), 'apply').mockRejectedValue(options.applyError);
  }
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    find<HTMLFormElement>(el, 'form').dispatchEvent(new Event('submit'));
    await settle(fixture, 8);
  };
  return { fixture, el, ref, redirect, session, dialog, requests, submit };
}

describe('ApplyDialog', () => {
  it('explains the rollback and applies without warnings', async () => {
    const { el, ref, session, requests, submit } = await setup();
    expect(el.textContent).toContain(D.titel('web-01'));
    expect(el.querySelector('[data-testid="rollback-explanation"]')?.textContent).toContain(
      'stellt der Agent den vorherigen Regelsatz selbst wieder her',
    );
    expect(el.textContent).toContain(D.zusammenfassung('1 Regel kommt hinzu'));
    expect(el.querySelector('#fw-apply-name')).toBeNull();
    expect(el.querySelector('#fw-apply-totp')).toBeNull();
    expect(find<HTMLSelectElement>(el, '#fw-apply-rollback').value).toBe('60');
    typeInto(find(el, '#fw-apply-rollback'), '300');
    await submit();
    expect(session.verifyTotp).not.toHaveBeenCalled();
    expect(requests).toHaveLength(1);
    expect(requests[0]).toEqual(
      expect.objectContaining({
        serverId: 'srv-1',
        rollbackAfterSeconds: 300,
        force: false,
        confirmName: '',
        expectedCurrentHash: 'abc',
      }),
    );
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ applyId: 'apply-9' }));
  });

  it('uses template title and omits summary when plan diff is unchanged', async () => {
    const { el } = await setup({
      source: { templateName: 'webserver' },
      plan: testPlan({
        diff: create(FirewallRulesetDiffSchema, { added: [], removed: [], unchanged: true }),
      }),
    });
    expect(el.textContent).toContain(D.titelVorlage('webserver', 'web-01'));
    expect(el.textContent).not.toContain('Änderungen:');
  });

  it('falls back to the first rollback option or 0 when default is unavailable', async () => {
    const first = await setup({
      settings: {
        ...DEFAULT_FIREWALL_SETTINGS,
        rollbackOptionsSeconds: [45, 90],
        defaultRollbackSeconds: 60,
      },
    });
    expect(find<HTMLSelectElement>(first.el, '#fw-apply-rollback').value).toBe('45');

    TestBed.resetTestingModule();
    const empty = await setup({
      settings: {
        ...DEFAULT_FIREWALL_SETTINGS,
        rollbackOptionsSeconds: [],
        defaultRollbackSeconds: 60,
      },
    });
    await empty.submit();
    expect(empty.requests[0]?.rollbackAfterSeconds).toBe(0);
  });

  it('requires the server name and a fresh TOTP code when there are warnings', async () => {
    const { fixture, el, ref, session, requests, submit } = await setup({ warnings: true });
    expect(el.querySelector('[data-testid="apply-warnings"]')?.textContent).toContain(
      'SSH wird für alle Adressen blockiert.',
    );
    expect(find(el, '[data-testid="apply-confirm"]').textContent).toContain(D.trotzdemAnwenden);

    await submit();
    expect(requests).toHaveLength(0);
    expect(el.textContent).toContain(D.nameFehlt);
    expect(el.textContent).toContain(D.totpFehlt);

    typeInto(find(el, '#fw-apply-name'), '   ');
    typeInto(find(el, '#fw-apply-totp'), '12');
    await settle(fixture);
    await submit();
    expect(el.textContent).toContain(D.nameFehlt);
    expect(el.textContent).toContain(D.totpFormat);

    typeInto(find(el, '#fw-apply-name'), 'WEB-01');
    await settle(fixture);
    await submit();
    expect(el.textContent).toContain(D.nameFalsch);

    typeInto(find(el, '#fw-apply-name'), ' web-01 ');
    typeInto(find(el, '#fw-apply-totp'), ' 123456 ');
    await settle(fixture);
    await submit();
    expect(session.verifyTotp).toHaveBeenCalledWith('123456');
    expect(requests[0]).toEqual(expect.objectContaining({ force: true, confirmName: 'web-01' }));
    expect(ref.close).toHaveBeenCalled();
  });

  it('requires confirmation when requiresConfirmation is true even without warnings', async () => {
    const { el, requests, submit } = await setup({
      plan: testPlan({ warnings: [], requiresConfirmation: true }),
    });
    expect(el.querySelector('[data-testid="apply-warnings"]')).toBeNull();
    expect(el.querySelector('#fw-apply-name')).not.toBeNull();
    expect(el.querySelector('#fw-apply-totp')).not.toBeNull();
    await submit();
    expect(requests).toHaveLength(0);
    expect(el.textContent).toContain(D.nameFehlt);
  });

  it.each([
    new ConnectError('invalid credentials', Code.Unauthenticated),
    new ConnectError('malformed code', Code.InvalidArgument),
  ])('keeps the dialog open when the TOTP code is rejected (%s)', async (totpError) => {
    const { fixture, el, ref, redirect, requests, submit } = await setup({
      warnings: true,
      totpError,
    });
    typeInto(find(el, '#fw-apply-name'), 'web-01');
    typeInto(find(el, '#fw-apply-totp'), '000000');
    await settle(fixture);
    await submit();
    expect(requests).toHaveLength(0);
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.totpFalsch);

    // Changing the code clears the rejected-code field error.
    typeInto(find(el, '#fw-apply-totp'), '654321');
    await settle(fixture);
    expect(el.textContent).not.toContain(D.totpFalsch);
  });

  it.each([
    { label: 'Unavailable', err: new ConnectError('down', Code.Unavailable), want: TEXTE.fehler.nichtVerfuegbar },
    {
      label: 'PermissionDenied session expired',
      err: new ConnectError('session expired', Code.PermissionDenied),
      want: TEXTE.fehler.keineBerechtigung,
    },
    { label: 'network TypeError', err: new TypeError('Failed to fetch'), want: TEXTE.fehler.netzwerk },
  ])('shows an alert on non-auth verifyTotp failure ($label) without redirecting', async ({ err, want }) => {
    const { fixture, el, ref, redirect, requests, submit } = await setup({
      warnings: true,
      totpError: err,
    });
    typeInto(find(el, '#fw-apply-name'), 'web-01');
    typeInto(find(el, '#fw-apply-totp'), '123456');
    await settle(fixture);
    await submit();
    expect(requests).toHaveLength(0);
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="apply-error"]').textContent).toContain(want);
  });

  it.each([
    'not authenticated',
    'second factor required',
    'session expired',
    'Session Expired: token revoked',
    '',
  ])('closes and redirects to login when the session expired during verifyTotp (%s)', async (message) => {
    const { fixture, el, ref, redirect, requests, submit } = await setup({
      warnings: true,
      totpError: new ConnectError(message, Code.Unauthenticated),
    });
    typeInto(find(el, '#fw-apply-name'), 'web-01');
    typeInto(find(el, '#fw-apply-totp'), '000000');
    await settle(fixture);
    await submit();
    expect(requests).toHaveLength(0);
    expect(ref.close).toHaveBeenCalledWith();
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    expect(el.textContent).not.toContain(D.totpFalsch);
  });

  it('retries applyFirewall once after real StepUp MFA verification succeeds', async () => {
    const { ref, dialog, requests, submit } = await setup({
      useRealStepUp: true,
      stepUpResult: true,
      applyHandler: (_req, call) => {
        if (call === 1) {
          throw new ConnectError('fresh second factor required: apply', Code.PermissionDenied);
        }
        return { applyId: 'apply-retry', jobId: 'job-retry', warnings: [] };
      },
    });
    await submit();
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toHaveLength(2);
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ applyId: 'apply-retry' }));
  });

  it.each([false, undefined])(
    'does not retry and shows canceled message when StepUp prompt is canceled (%s)',
    async (stepUpResult) => {
      const { el, ref, dialog, requests, submit } = await setup({
        useRealStepUp: true,
        stepUpResult,
        applyError: new ConnectError('fresh second factor required: apply', Code.PermissionDenied),
      });
      await submit();
      expect(dialog.open).toHaveBeenCalledTimes(1);
      expect(requests).toHaveLength(1);
      expect(ref.close).not.toHaveBeenCalled();
      expect(find(el, '[data-testid="apply-error"]').textContent).toContain(
        TEXTE.firewall.fehler.abgebrochen,
      );
    },
  );

  it('retries StepUp only once when applyFirewall keeps requiring a fresh second factor', async () => {
    const { el, ref, dialog, requests, submit } = await setup({
      useRealStepUp: true,
      stepUpResult: true,
      applyError: new ConnectError('fresh second factor required: apply', Code.PermissionDenied),
    });
    await submit();
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(2);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="apply-error"]').textContent).toContain(
      TEXTE.firewall.fehler.zweiterFaktor,
    );
  });

  it.each([
    {
      label: 'in progress',
      err: new ConnectError('another firewall change of this server is in progress', Code.FailedPrecondition),
      want: TEXTE.firewall.fehler.laeuft,
    },
    {
      label: 'stale plan',
      err: new ConnectError('current ruleset differs from the planned state', Code.FailedPrecondition),
      want: TEXTE.firewall.fehler.veraltet,
    },
    {
      label: 'warnings required',
      err: new ConnectError(
        'force, confirm_name and a fresh second factor are required',
        Code.FailedPrecondition,
      ),
      want: TEXTE.firewall.fehler.warnungen,
    },
    {
      label: 'not connected',
      err: new ConnectError('agent is not connected', Code.FailedPrecondition),
      want: TEXTE.firewall.fehler.nichtVerbunden,
    },
    {
      label: 'forbidden',
      err: new ConnectError('insufficient role', Code.PermissionDenied),
      want: TEXTE.firewall.fehler.keineBerechtigung,
    },
    {
      label: 'offline',
      err: new ConnectError('panel unavailable', Code.Unavailable),
      want: TEXTE.firewall.fehler.offline,
    },
    {
      label: 'unauthenticated during apply (stays in dialog without redirect)',
      err: new ConnectError('session expired', Code.Unauthenticated),
      want: TEXTE.app.sitzungAbgelaufen,
    },
    {
      label: 'network error',
      err: new TypeError('Failed to fetch'),
      want: TEXTE.fehler.netzwerk,
    },
  ])('shows a refused apply in the dialog ($label)', async ({ err, want }) => {
    const { el, ref, redirect, submit } = await setup({ applyError: err });
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="apply-error"]').textContent).toContain(want);
  });

  it('closes without a result on cancel', async () => {
    const { el, ref } = await setup();
    buttonByText(el, D.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
