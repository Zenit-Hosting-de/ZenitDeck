import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { HelmReleaseStatus, HelmService } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { HelmReleasesTab } from './helm-releases-tab';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm;

interface Options {
  role?: Role;
  readonly?: boolean;
  releasesRefreshMs?: number;
  empty?: boolean;
  truncated?: boolean;
  listError?: ConnectError;
}

async function setup(opts: Options = {}) {
  const calls: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      listReleases: (req) => {
        calls.push(`list:${req.clusterId}:${req.allStates}`);
        if (opts.listError) throw opts.listError;
        if (opts.empty) return { releases: [], truncated: opts.truncated ?? false };
        return {
          truncated: opts.truncated ?? false,
          releases: [
            {
              name: 'web',
              namespace: 'default',
              revision: 2,
              status: HelmReleaseStatus.DEPLOYED,
              chart: 'nginx',
              chartVersion: '15.0.0',
            },
            {
              name: 'db',
              namespace: 'data',
              revision: 5,
              status: HelmReleaseStatus.FAILED,
              chart: 'postgresql',
              chartVersion: '13.2.1',
            },
          ],
        };
      },
      getRelease: (req) => {
        calls.push(`get:${req.namespace}/${req.name}:${req.includeValues}`);
        return {
          release: {
            name: req.name,
            namespace: req.namespace,
            revision: 2,
            chart: 'nginx',
            status: HelmReleaseStatus.DEPLOYED,
          },
          manifest: 'kind: Deployment',
          notes: 'Thanks for installing',
          valuesKeys: ['replicaCount'],
          history: [
            { revision: 2, status: HelmReleaseStatus.DEPLOYED },
            { revision: 1, status: HelmReleaseStatus.SUPERSEDED },
          ],
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: ZDialog,
        useValue: {
          confirm: vi.fn(() => of(true)),
          open: vi.fn(() => ({ closed: of(undefined) })),
        },
      },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn() } },
      {
        provide: HELM_SETTINGS,
        useValue: { ...DEFAULT_HELM_SETTINGS, releasesRefreshMs: opts.releasesRefreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(HelmReleasesTab);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('readonly', opts.readonly ?? false);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('HelmReleasesTab', () => {
  it('lists releases, failed first, with status', async () => {
    const { el, calls } = await setup();
    expect(calls).toEqual(['list:k1:false']);
    const rows = el.querySelectorAll('[data-testid="helm-release-row"]');
    expect(rows).toHaveLength(2);
    expect(text(rows[0])).toContain('db');
    expect(text(rows[0])).toContain(T.status.failed);
    expect(text(rows[1])).toContain('nginx-15.0.0');
  });

  it('filters the rows', async () => {
    const { el, fixture } = await setup();
    const input = el.querySelector<HTMLInputElement>(`input[aria-label="${T.releases.filter}"]`)!;
    input.value = 'postgres';
    input.dispatchEvent(new Event('input'));
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="helm-release-row"]')).toHaveLength(1);
  });

  it.each([
    { name: 'operator', role: Role.OPERATOR, readonly: false, install: true },
    { name: 'reader', role: Role.READONLY, readonly: false, install: false },
    { name: 'operator on a readonly cluster', role: Role.OPERATOR, readonly: true, install: false },
  ])('$name sees the install link: $install', async ({ role, readonly, install }) => {
    const { el } = await setup({ role, readonly });
    const link = el.querySelector('[data-testid="helm-install-chart"]');
    expect(link !== null).toBe(install);
    if (link) {
      expect(link.getAttribute('href')).toBe('/helm/charts?cluster=k1');
    }
  });

  it('opens the release detail without requesting the values', async () => {
    const { el, fixture, calls } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.releases.oeffnen('web')}"]`)!.click();
    await settle(fixture, 6);
    expect(calls).toContain('get:default/web:false');
    expect(el.querySelector('app-helm-release-detail')).not.toBeNull();
    expect(el.querySelector('[data-testid="helm-release-row"]')).toBeNull();
  });

  it('pauses polling while hidden, refreshes on visible, skips when detail is open, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { el, fixture, calls } = await setup({ releasesRefreshMs: 5000 });
      const listCount = () => calls.filter((c) => c.startsWith('list:')).length;
      expect(listCount()).toBe(1);

      vi.advanceTimersByTime(5000);
      await settle(fixture);
      expect(listCount()).toBe(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(listCount()).toBe(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(listCount()).toBe(3);

      // Opening a release detail suppresses background list refreshes.
      el.querySelector<HTMLButtonElement>(`[aria-label="${T.releases.oeffnen('web')}"]`)!.click();
      await settle(fixture, 6);
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(listCount()).toBe(3);

      fixture.destroy();
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      expect(listCount()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });

  it('shows readonly notice, truncated warning, empty state, and filter empty state', async () => {
    const empty = await setup({ readonly: true, empty: true, truncated: true });
    expect(text(empty.el)).toContain(T.releases.nurLesen);
    expect(text(empty.el)).toContain(T.releases.gekuerzt);
    expect(text(empty.el)).toContain(T.releases.leerTitel);
    TestBed.resetTestingModule();

    const filtered = await setup();
    const input = filtered.el.querySelector<HTMLInputElement>(
      `input[aria-label="${T.releases.filter}"]`,
    )!;
    input.value = 'no-match-xyz';
    input.dispatchEvent(new Event('input'));
    await settle(filtered.fixture);
    expect(text(filtered.el)).toContain(T.releases.keinTreffer);
  });

  it('toggles allStates, reloads on detail close, resets selection on cluster change, and retries on load error', async () => {
    const { el, fixture, calls } = await setup();
    el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
    await settle(fixture, 6);
    expect(calls).toContain('list:k1:true');

    el.querySelector<HTMLButtonElement>(`[aria-label="${T.releases.oeffnen('web')}"]`)!.click();
    await settle(fixture, 6);
    expect(el.querySelector('app-helm-release-detail')).not.toBeNull();

    buttonByText(el, T.release.zurueck).click();
    await settle(fixture, 6);
    expect(el.querySelector('app-helm-release-detail')).toBeNull();
    expect(calls.filter((c) => c === 'list:k1:true')).toHaveLength(2);

    el.querySelector<HTMLButtonElement>(`[aria-label="${T.releases.oeffnen('web')}"]`)!.click();
    await settle(fixture, 6);
    fixture.componentRef.setInput('clusterId', 'k2');
    await settle(fixture, 6);
    expect(el.querySelector('app-helm-release-detail')).toBeNull();
    expect(calls).toContain('list:k2:true');
    TestBed.resetTestingModule();

    const failed = await setup({ listError: new ConnectError('offline', Code.Unavailable) });
    expect(text(failed.el)).toContain(T.releases.ladeFehler);
    expect(text(failed.el)).toContain(T.fehler.offline);
    buttonByText(failed.el, T.erneutLaden).click();
    await settle(failed.fixture);
    expect(failed.calls.filter((c) => c.startsWith('list:'))).toHaveLength(2);
  });
});
