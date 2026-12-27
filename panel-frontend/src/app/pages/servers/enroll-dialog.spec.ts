import { DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { ZToast } from 'zenit-ui';
import {
  CreateEnrollTokenResponseSchema,
  ServerStatus,
  type Server,
} from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { APP_SETTINGS, DEFAULT_APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { testServer } from '../../testing/fixtures';
import { EnrollDialog, findRegistered, verifiedInstall } from './enroll-dialog';

const T = TEXTE.enroll;
const POLL_MS = 20;
const existing = testServer({ id: 'srv-1', name: 'web-01' });
const fresh = (overrides: Partial<Omit<Server, '$typeName'>> = {}) =>
  testServer({ id: 'srv-new', name: 'db-02', status: ServerStatus.OFFLINE, ...overrides });

interface Setup {
  /** Answers of ListServers in order (an Error rejects); the last one repeats. */
  lists: (Server[] | Error)[];
  /** Lifetime of the token from now, in milliseconds. */
  validForMs?: number;
  /** Verified install path returned with the token; empty fields mean no release key. */
  release?: { releaseKeyFingerprint: string; verifiedInstallCommand: string };
}

const RELEASE = {
  releaseKeyFingerprint: 'sha256:ab12cd34',
  verifiedInstallCommand: 'curl -fsSL -o install.sh https://deck.example/install.sh\nbash install.sh --show-key',
};

async function setup({ lists, validForMs = 3_600_000, release = RELEASE }: Setup) {
  const answers = [...lists];
  const api = {
    listServers: vi.fn(async () => {
      const answer = answers.length > 1 ? answers.shift()! : answers[0];
      if (answer instanceof Error) {
        throw answer;
      }
      return answer;
    }),
    createEnrollToken: vi.fn(async () =>
      create(CreateEnrollTokenResponseSchema, {
        token: 'tok',
        installCommand: 'curl … | sh',
        expiresAt: timestampFromDate(new Date(Date.now() + validForMs)),
        ...release,
      }),
    ),
  };
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: ServerApi, useValue: api },
      { provide: DialogRef, useValue: ref },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
      { provide: APP_SETTINGS, useValue: { ...DEFAULT_APP_SETTINGS, enrollRegistrationPollMs: POLL_MS } },
    ],
  });
  const navigate = vi.spyOn(TestBed.inject(Router), 'navigateByUrl').mockResolvedValue(true);
  const fixture = TestBed.createComponent(EnrollDialog);
  await fixture.whenStable();
  const el = fixture.nativeElement as HTMLElement;
  el.querySelector('form')!.dispatchEvent(new Event('submit'));
  await vi.waitFor(async () => {
    await fixture.whenStable();
    expect(el.querySelector('[data-testid="enroll-registration"]')).not.toBeNull();
  });
  const region = () => el.querySelector<HTMLElement>('[data-testid="enroll-registration"]')!;
  const settle = (check: () => void) =>
    vi.waitFor(async () => {
      await fixture.whenStable();
      check();
    });
  return { fixture, el, api, ref, navigate, region, settle };
}

describe('EnrollDialog registration status', () => {
  it('waits with the remaining validity in a polite live region', async () => {
    const { region, api, settle } = await setup({ lists: [[existing]] });
    expect(region().getAttribute('aria-live')).toBe('polite');
    await settle(() => expect(api.listServers.mock.calls.length).toBeGreaterThanOrEqual(3));
    expect(region().querySelector('z-badge')?.textContent).toContain(T.wartet);
    expect(region().textContent).toContain('Das Token läuft in');
    expect(region().querySelector('a')).toBeNull();
  });

  it('shows the new server with its status and a link to it', async () => {
    const { region, ref, navigate, settle } = await setup({
      lists: [[existing], [existing], [existing, fresh()]],
    });
    await settle(() => expect(region().textContent).toContain(T.registriertTitel('db-02')));
    expect(region().querySelector('z-badge')?.textContent).toContain(TEXTE.status.offline);
    const link = region().querySelector<HTMLAnchorElement>('a')!;
    expect(link.textContent).toContain(T.zumServer);
    expect(link.getAttribute('href')).toBe('/servers/srv-new');
    link.click();
    expect(ref.close).toHaveBeenCalledWith(true);
    expect(navigate).toHaveBeenCalled();
  });

  it('follows the status of the registered server', async () => {
    const { region, settle } = await setup({
      lists: [[existing], [existing, fresh()], [existing, fresh({ status: ServerStatus.ONLINE })]],
    });
    await settle(() => expect(region().querySelector('z-badge')?.textContent).toContain(TEXTE.status.online));
  });

  it('reports an expired token and stops polling', async () => {
    const { region, api, settle } = await setup({ lists: [[existing]], validForMs: 3 * POLL_MS });
    await settle(() => expect(region().textContent).toContain(T.abgelaufenTitel));
    expect(region().textContent).toContain(T.abgelaufenText);
    const calls = api.listServers.mock.calls.length;
    await new Promise((resolve) => setTimeout(resolve, 5 * POLL_MS));
    expect(api.listServers.mock.calls.length).toBe(calls);
  });

  it('stops polling when the dialog is destroyed', async () => {
    const { fixture, api, settle } = await setup({ lists: [[existing]] });
    await settle(() => expect(api.listServers.mock.calls.length).toBeGreaterThanOrEqual(2));
    fixture.destroy();
    const calls = api.listServers.mock.calls.length;
    await new Promise((resolve) => setTimeout(resolve, 5 * POLL_MS));
    expect(api.listServers.mock.calls.length).toBe(calls);
  });

  it('uses the first poll as baseline when the snapshot failed', async () => {
    const { region, settle } = await setup({
      lists: [new Error('snapshot failed'), [existing], [existing], [existing, fresh()]],
    });
    await settle(() => expect(region().textContent).toContain(T.registriertTitel('db-02')));
  });

  it('does not start polling if destroyed while token creation is in flight', async () => {
    let resolveToken!: (value: ReturnType<typeof create<typeof CreateEnrollTokenResponseSchema>>) => void;
    const tokenPromise = new Promise<ReturnType<typeof create<typeof CreateEnrollTokenResponseSchema>>>(
      (resolve) => {
        resolveToken = resolve;
      },
    );
    const api = {
      listServers: vi.fn(async () => [existing]),
      createEnrollToken: vi.fn(() => tokenPromise),
    };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: ServerApi, useValue: api },
        { provide: DialogRef, useValue: { close: vi.fn() } },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
        { provide: APP_SETTINGS, useValue: { ...DEFAULT_APP_SETTINGS, enrollRegistrationPollMs: POLL_MS } },
      ],
    });
    const fixture = TestBed.createComponent(EnrollDialog);
    await fixture.whenStable();
    (fixture.nativeElement as HTMLElement).querySelector('form')!.dispatchEvent(new Event('submit'));
    await fixture.whenStable();
    const callsBeforeDestroy = api.listServers.mock.calls.length;

    fixture.destroy();
    resolveToken(
      create(CreateEnrollTokenResponseSchema, {
        token: 'tok-late',
        installCommand: 'curl … | sh',
        expiresAt: timestampFromDate(new Date(Date.now() + 3_600_000)),
        ...RELEASE,
      }),
    );
    await new Promise((resolve) => setTimeout(resolve, 5 * POLL_MS));
    expect(api.listServers.mock.calls.length).toBe(callsBeforeDestroy);
  });
});

describe('EnrollDialog verified install', () => {
  it('offers the verified install with the release key fingerprint in a second tab', async () => {
    const { el, fixture } = await setup({ lists: [[existing]] });
    const tabs = [...el.querySelectorAll<HTMLButtonElement>('[role="tab"]')];
    expect(tabs.map((t) => t.textContent?.trim())).toEqual([T.schnellTab, T.geprueftTab]);
    const quick = el.querySelector<HTMLTextAreaElement>('textarea')!;
    expect(quick.value).toBe('curl … | sh');
    expect(el.querySelector('[data-testid="enroll-no-release-key"]')).toBeNull();

    tabs[1].click();
    await fixture.whenStable();
    const section = el.querySelector<HTMLElement>('[data-testid="enroll-verified"]')!;
    const fingerprint = section.querySelector<HTMLInputElement>('#enroll-release-key')!;
    expect(fingerprint.value).toBe(RELEASE.releaseKeyFingerprint);
    expect(fingerprint.readOnly).toBe(true);
    expect(section.querySelector(`label[for="enroll-release-key"]`)?.textContent).toContain(T.fingerprintLabel);
    expect(section.textContent).toContain(T.fingerprintHinweis);
    expect(section.querySelector<HTMLTextAreaElement>('textarea')!.value).toBe(RELEASE.verifiedInstallCommand);
    const copy = [...section.querySelectorAll('button')].find((b) => b.textContent?.includes(T.geprueftKopieren));
    expect(copy).toBeDefined();
  });

  it('hides the verified install and warns when no release key is configured', async () => {
    const { el } = await setup({
      lists: [[existing]],
      release: { releaseKeyFingerprint: '', verifiedInstallCommand: '' },
    });
    expect(el.querySelector('[role="tab"]')).toBeNull();
    expect(el.querySelector('[data-testid="enroll-verified"]')).toBeNull();
    expect(el.querySelector<HTMLTextAreaElement>('textarea')!.value).toBe('curl … | sh');
    const warning = el.querySelector<HTMLElement>('[data-testid="enroll-no-release-key"]')!;
    expect(warning.classList).toContain('z-alert--warning');
    expect(warning.textContent).toContain(T.keinReleaseKeyTitel);
  });
});

describe('verifiedInstall', () => {
  const token = (releaseKeyFingerprint: string, verifiedInstallCommand: string) =>
    create(CreateEnrollTokenResponseSchema, { releaseKeyFingerprint, verifiedInstallCommand });

  it.each([
    { name: 'both fields', fp: 'sha256:aa', cmd: 'bash install.sh', want: { fingerprint: 'sha256:aa', command: 'bash install.sh' } },
    { name: 'only the fingerprint', fp: 'sha256:aa', cmd: '', want: { fingerprint: 'sha256:aa', command: '' } },
    { name: 'only the command', fp: '', cmd: 'bash install.sh', want: { fingerprint: '', command: 'bash install.sh' } },
    { name: 'no release key', fp: '', cmd: '', want: undefined },
    { name: 'blank fields', fp: '  ', cmd: '\n', want: undefined },
  ])('handles $name', ({ fp, cmd, want }) => {
    expect(verifiedInstall(token(fp, cmd))).toEqual(want);
  });
});

describe('findRegistered', () => {
  const known = new Set(['srv-1']);
  const older = testServer({ id: 'a', name: 'alpha', createdAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')) });
  const newer = testServer({ id: 'b', name: 'beta', createdAt: timestampFromDate(new Date('2026-12-07T11:00:00Z')) });

  it.each([
    { name: 'nothing new', servers: [existing], requested: '', want: undefined },
    { name: 'one new server', servers: [existing, older], requested: '', want: 'a' },
    { name: 'the newest without a name', servers: [existing, older, newer], requested: '', want: 'b' },
    { name: 'the requested name', servers: [existing, older, newer], requested: 'alpha', want: 'a' },
    { name: 'the newest when the name was changed', servers: [existing, older, newer], requested: 'gamma', want: 'b' },
    { name: 'never a known server', servers: [existing], requested: 'web-01', want: undefined },
  ])('picks $name', ({ servers, requested, want }) => {
    expect(findRegistered(servers, known, requested)?.id).toBe(want);
  });
});
