import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  HelmRepositorySchema,
  HelmService,
  type HelmRepository,
  type SearchHelmChartsRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { settle, typeInto } from '../clusters/spec-helpers';
import { HelmChartsPage } from './helm-charts-page';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.katalog;
const TH = TEXTE.helm;

const httpRepo = create(HelmRepositorySchema, { id: 'r1', name: 'bitnami', oci: false });
const ociRepo = create(HelmRepositorySchema, { id: 'r2', name: 'ghcr', oci: true });

interface Options {
  repositories?: HelmRepository[];
  charts?: {
    repositoryId: string;
    repositoryName: string;
    name: string;
    version: string;
    appVersion?: string;
    description?: string;
    deprecated?: boolean;
  }[];
  truncated?: boolean;
  searchError?: ConnectError;
  q?: string;
  cluster?: string;
  debounceMs?: number;
}

async function setup(opts: Options = {}) {
  const searches: SearchHelmChartsRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      listRepositories: () => ({ repositories: opts.repositories ?? [httpRepo, ociRepo] }),
      searchCharts: (req) => {
        searches.push(req);
        if (opts.searchError) throw opts.searchError;
        return {
          charts:
            opts.charts ?? [
              {
                repositoryId: 'r1',
                repositoryName: 'bitnami',
                name: 'nginx',
                version: '15.0.0',
                appVersion: '1.25.0',
                description: 'Web server',
                deprecated: true,
              },
            ],
          truncated: opts.truncated ?? false,
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: HELM_SETTINGS,
        useValue: { ...DEFAULT_HELM_SETTINGS, searchDebounceMs: opts.debounceMs ?? 50 },
      },
    ],
  });
  const router = TestBed.inject(Router);
  const navigateSpy = vi.spyOn(router, 'navigate').mockResolvedValue(true);
  const fixture = TestBed.createComponent(HelmChartsPage);
  if (opts.q !== undefined) fixture.componentRef.setInput('q', opts.q);
  if (opts.cluster !== undefined) fixture.componentRef.setInput('cluster', opts.cluster);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, searches, navigateSpy };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('HelmChartsPage', () => {
  afterEach(() => {
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  it('renders charts with cluster link query param, deprecated badge, and subtitle', async () => {
    const { el, searches } = await setup({ q: '  ng ', cluster: 'k1', truncated: true });
    expect(searches.at(-1)).toMatchObject({
      query: 'ng',
      repositoryId: '',
      includeDeprecated: false,
      limit: DEFAULT_HELM_SETTINGS.searchLimit,
    });
    const rows = el.querySelectorAll('[data-testid="helm-chart-row"]');
    expect(rows).toHaveLength(1);
    expect(text(rows[0])).toContain(T.veraltet);
    expect(text(el)).toContain(T.untertitel(1, true));
    const link = rows[0].querySelector('a')!;
    expect(link.getAttribute('href')).toBe('/helm/charts/r1/nginx?cluster=k1');
  });

  it('shows info alert when no repositories exist and hides OCI panel', async () => {
    const { el } = await setup({ repositories: [], charts: [] });
    expect(text(el)).toContain(T.keineRepositories);
    expect(text(el)).toContain(T.leerTitel);
    expect(el.querySelector('#helm-oci-repo')).toBeNull();
  });

  it('debounces search input and cancels pending timer on destroy', async () => {
    const { el, fixture, searches } = await setup({ debounceMs: 200 });
    const initial = searches.length;

    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const searchInput = el.querySelector<HTMLInputElement>(`input[aria-label="${T.suche}"]`)!;
    typeInto(searchInput, 'redis');
    fixture.detectChanges();
    await Promise.resolve();
    expect(searches).toHaveLength(initial);

    vi.advanceTimersByTime(200);
    vi.useRealTimers();
    await settle(fixture, 6);
    expect(searches.at(-1)?.query).toBe('redis');

    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    typeInto(searchInput, 'pg');
    fixture.detectChanges();
    fixture.destroy();
    vi.advanceTimersByTime(500);
    vi.useRealTimers();
    expect(searches.at(-1)?.query).toBe('redis');
  });

  it('filters by HTTP repository and deprecated flag', async () => {
    const { el, fixture, searches } = await setup();
    const repoSelect = el.querySelector<HTMLSelectElement>(`select[aria-label="${T.repository}"]`)!;
    expect([...repoSelect.options].map((o) => o.textContent)).toEqual([T.alleRepositories, 'bitnami']);

    typeInto(repoSelect, 'r1');
    el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
    await settle(fixture, 6);

    expect(searches.at(-1)).toMatchObject({ repositoryId: 'r1', includeDeprecated: true });
  });

  it('validates OCI chart name and navigates with optional cluster query param', async () => {
    const { el, fixture, navigateSpy } = await setup({ cluster: 'k9' });
    const chartInput = el.querySelector<HTMLInputElement>('#helm-oci-chart')!;
    const form = el.querySelector('form')!;

    typeInto(chartInput, '../invalid');
    await settle(fixture);
    expect(text(el)).toContain(T.ociChartUngueltig);
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    expect(navigateSpy).not.toHaveBeenCalled();

    typeInto(chartInput, 'my-chart');
    await settle(fixture);
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    expect(navigateSpy).toHaveBeenCalledWith(['/helm/charts', 'r2', 'my-chart'], {
      queryParams: { cluster: 'k9' },
    });
  });

  it('shows load error alert on search failure', async () => {
    const { el } = await setup({ searchError: new ConnectError('offline', Code.Unavailable) });
    expect(text(el)).toContain(T.ladeFehler);
    expect(text(el)).toContain(TH.fehler.offline);
  });
});
