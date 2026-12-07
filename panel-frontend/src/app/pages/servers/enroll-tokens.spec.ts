import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { EnrollTokenSchema, ServerService, type EnrollToken } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { APP_SETTINGS, DEFAULT_APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { testUser } from '../../testing/fixtures';
import { EnrollTokens, toEnrollTokenRows } from './enroll-tokens';

const T = TEXTE.enrollTokens;
const MINUTE = 60_000;

const token = (overrides: Partial<Omit<EnrollToken, '$typeName'>> & { expiresInMs?: number } = {}) => {
  const { expiresInMs = 30 * MINUTE, ...rest } = overrides;
  return create(EnrollTokenSchema, {
    id: 'tok-1',
    name: 'db-02',
    labels: { env: 'prod', role: 'db' },
    createdBy: 'ada',
    createdAt: timestampFromDate(new Date(Date.now() - 5 * MINUTE)),
    expiresAt: timestampFromDate(new Date(Date.now() + expiresInMs)),
    ...rest,
  });
};

interface Setup {
  role?: Role;
  /** Answers of ListEnrollTokens in order (an Error rejects); the last one repeats. */
  lists: (EnrollToken[] | Error)[];
  /** Error of RevokeEnrollToken; the call succeeds without one. */
  revokeError?: Error;
  /** Answer of the confirmation dialog. */
  confirm?: boolean;
}

async function setup({ role = Role.ADMIN, lists, revokeError, confirm = true }: Setup) {
  const answers = [...lists];
  const revoked: string[] = [];
  let listCalls = 0;
  const transport = createRouterTransport((router) =>
    router.service(ServerService, {
      listEnrollTokens: () => {
        listCalls++;
        const answer = answers.length > 1 ? answers.shift()! : answers[0];
        if (answer instanceof Error) {
          throw answer;
        }
        return { tokens: answer };
      },
      revokeEnrollToken: (req) => {
        revoked.push(req.id);
        if (revokeError) {
          throw revokeError;
        }
        return {};
      },
      createEnrollToken: () => ({ token: 'tok', installCommand: 'curl … | sh' }),
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = { confirm: vi.fn(() => of(confirm)) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      // A long refresh interval keeps the timer out of the tests.
      { provide: APP_SETTINGS, useValue: { ...DEFAULT_APP_SETTINGS, enrollTokensRefreshMs: 3_600_000 } },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(role));
  const fixture = TestBed.createComponent(EnrollTokens);
  const el = fixture.nativeElement as HTMLElement;
  const settle = (check: () => void) =>
    vi.waitFor(async () => {
      await fixture.whenStable();
      check();
    });
  const rows = () => [...el.querySelectorAll<HTMLTableRowElement>('tbody tr')];
  const revokeButtons = () =>
    [...el.querySelectorAll<HTMLButtonElement>('button')].filter((b) => b.textContent?.includes(T.widerrufen));
  return { fixture, el, settle, rows, revokeButtons, revoked, toast, dialog, calls: () => listCalls };
}

describe('EnrollTokens', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('lists open tokens with labels, creator and relative times', async () => {
    const { el, settle, rows } = await setup({
      lists: [[token(), token({ id: 'tok-2', name: '', labels: {}, createdBy: '', expiresInMs: 5 * MINUTE })]],
    });
    await settle(() => expect(rows().length).toBe(2));
    expect(el.querySelector('h2')?.textContent).toContain(T.titel);
    // Soonest expiry first.
    const [first, second] = rows();
    expect(first.textContent).toContain(T.hostname);
    expect(first.textContent).toContain(T.unbekannterNutzer);
    expect(first.textContent).toContain(T.keineLabels);
    expect(second.textContent).toContain('db-02');
    expect(second.textContent).toContain('ada');
    expect([...second.querySelectorAll('z-badge')].map((b) => b.textContent?.trim())).toEqual([
      'env=prod',
      'role=db',
    ]);
    const times = second.querySelectorAll('time');
    expect(times.length).toBe(2);
    expect(times[0].textContent).toContain('vor 5 Minuten');
    expect(times[1].textContent).toContain('in 30 Minuten');
    expect(times[1].getAttribute('datetime')).toMatch(/^\d{4}-\d{2}-\d{2}T/);
    expect(times[1].getAttribute('title')).toMatch(/\d{2}\.\d{2}\.\d{4}, \d{2}:\d{2}/);
  });

  it('shows an empty state without open tokens', async () => {
    const { el, settle } = await setup({ lists: [[]] });
    await settle(() => expect(el.querySelector('z-empty-state')?.textContent).toContain(T.leerTitel));
    expect(el.querySelector('table')).toBeNull();
  });

  it('shows a load error with a retry that reloads', async () => {
    const { el, settle, rows, calls } = await setup({
      lists: [new ConnectError('db down', Code.Unavailable), [token()]],
    });
    await settle(() => expect(el.querySelector('[data-testid="enroll-tokens-error"]')).not.toBeNull());
    const alert = el.querySelector<HTMLElement>('[data-testid="enroll-tokens-error"]')!;
    expect(alert.textContent).toContain(T.ladeFehlerTitel);
    const retry = [...alert.querySelectorAll('button')].find((b) => b.textContent?.includes(T.erneutLaden))!;
    retry.click();
    await settle(() => expect(rows().length).toBe(1));
    expect(calls()).toBe(2);
    expect(el.querySelector('[data-testid="enroll-tokens-error"]')).toBeNull();
  });

  it.each([
    { name: 'admin', role: Role.ADMIN, buttons: 1 },
    { name: 'operator', role: Role.OPERATOR, buttons: 0 },
  ])('offers revocation to an $name: $buttons button(s)', async ({ role, buttons }) => {
    const { settle, rows, revokeButtons } = await setup({ role, lists: [[token()]] });
    await settle(() => expect(rows().length).toBe(1));
    expect(revokeButtons().length).toBe(buttons);
  });

  it('revokes after confirmation, confirms with a toast and reloads', async () => {
    const { settle, rows, revokeButtons, revoked, toast, dialog, calls } = await setup({
      lists: [[token()], []],
    });
    await settle(() => expect(rows().length).toBe(1));
    const button = revokeButtons()[0];
    expect(button.getAttribute('aria-label')).toBe(T.widerrufenLabel('db-02'));
    button.click();
    await settle(() => expect(toast.success).toHaveBeenCalledWith(T.widerrufenOk('db-02')));
    expect(dialog.confirm).toHaveBeenCalledWith(expect.objectContaining({ title: T.widerrufenTitel('db-02'), danger: true }));
    expect(revoked).toEqual(['tok-1']);
    await settle(() => expect(rows().length).toBe(0));
    expect(calls()).toBe(2);
  });

  it('keeps the token when the confirmation is cancelled', async () => {
    const { settle, rows, revokeButtons, revoked, toast } = await setup({ lists: [[token()]], confirm: false });
    await settle(() => expect(rows().length).toBe(1));
    revokeButtons()[0].click();
    await settle(() => expect(rows().length).toBe(1));
    expect(revoked).toEqual([]);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('reports a failed revocation and reloads the list', async () => {
    const { settle, rows, revokeButtons, toast, calls } = await setup({
      lists: [[token()], []],
      revokeError: new ConnectError('enrollment token not found', Code.NotFound),
    });
    await settle(() => expect(rows().length).toBe(1));
    revokeButtons()[0].click();
    await settle(() => expect(toast.error).toHaveBeenCalled());
    await settle(() => expect(calls()).toBe(2));
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('reloads when a token is created through the API', async () => {
    const { settle, rows, calls } = await setup({ lists: [[], [token()]] });
    await settle(() => expect(calls()).toBe(1));
    await TestBed.inject(ServerApi).createEnrollToken({ name: 'db-02', labels: {}, ttlSeconds: 0 });
    await settle(() => expect(rows().length).toBe(1));
  });
});

describe('toEnrollTokenRows', () => {
  const now = new Date();
  const locale = DEFAULT_APP_SETTINGS.locale;

  it.each([
    { name: 'no tokens', tokens: [], want: [] },
    { name: 'drops expired tokens', tokens: [token({ id: 'old', expiresInMs: -MINUTE }), token()], want: ['tok-1'] },
    {
      name: 'sorts by expiry',
      tokens: [token({ id: 'late', expiresInMs: 50 * MINUTE }), token({ id: 'soon', expiresInMs: MINUTE })],
      want: ['soon', 'late'],
    },
  ])('$name', ({ tokens, want }) => {
    expect(toEnrollTokenRows(tokens, now, locale).map((r) => r.id)).toEqual(want);
  });

  it.each([
    { name: 'named token', tokenName: 'db-02', want: 'db-02' },
    { name: 'hostname token', tokenName: '', want: T.hostname },
  ])('names a $name', ({ tokenName, want }) => {
    expect(toEnrollTokenRows([token({ name: tokenName })], now, locale)[0].displayName).toBe(want);
  });
});
