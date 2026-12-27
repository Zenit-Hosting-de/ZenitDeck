import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  GetHelmChartResponseSchema,
  HelmService,
  type GetHelmChartRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { HelmChartPage, chartFacts } from './helm-chart-page';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.chart;
const TH = TEXTE.helm;

interface Options {
  role?: Role;
  type?: string;
  deprecated?: boolean;
  readmeTruncated?: boolean;
  valuesTruncated?: boolean;
  cluster?: string;
  version?: string;
  loadError?: ConnectError;
}

async function setup(opts: Options = {}) {
  const requests: GetHelmChartRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      getChart: (req) => {
        requests.push(req);
        if (opts.loadError) throw opts.loadError;
        return {
          chart: {
            repositoryId: req.repositoryId,
            repositoryName: 'bitnami',
            name: req.chart,
            description: 'NGINX web server',
            deprecated: opts.deprecated ?? false,
          },
          version: req.version || '15.2.0',
          appVersion: '1.25.3',
          type: opts.type ?? 'application',
          readme: '# nginx',
          readmeTruncated: opts.readmeTruncated ?? false,
          valuesYaml: 'replicaCount: 1\n',
          valuesTruncated: opts.valuesTruncated ?? false,
          versions: [
            { version: '15.2.0', appVersion: '1.25.3', kubeVersion: '>=1.24' },
            { version: '15.1.0', appVersion: '1.25.2', deprecated: true },
          ],
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(HelmChartPage);
  fixture.componentRef.setInput('repositoryId', 'r1');
  fixture.componentRef.setInput('chart', 'nginx');
  if (opts.version !== undefined) fixture.componentRef.setInput('version', opts.version);
  if (opts.cluster !== undefined) fixture.componentRef.setInput('cluster', opts.cluster);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, requests };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('chartFacts', () => {
  it('includes populated fields and skips empty optional ones', () => {
    const minimal = chartFacts(create(GetHelmChartResponseSchema, { version: '1.0.0' }));
    expect(minimal.map((i) => i.term)).toEqual([T.fakten.version]);

    const full = chartFacts(
      create(GetHelmChartResponseSchema, {
        chart: { repositoryName: 'bitnami' },
        version: '15.2.0',
        appVersion: '1.25.3',
        kubeVersion: '>=1.24',
        type: 'application',
        home: 'https://example.com',
        sources: ['https://git.example.com'],
        maintainers: [{ name: 'Ada' }],
        dependencies: ['common'],
        digest: 'sha256:abc',
      }),
    );
    expect(full.map((i) => i.term)).toEqual([
      T.fakten.repository,
      T.fakten.version,
      T.fakten.appVersion,
      T.fakten.kubeVersion,
      T.fakten.typ,
      T.fakten.homepage,
      T.fakten.quellen,
      T.fakten.betreuer,
      T.fakten.abhaengigkeiten,
      T.fakten.digest,
    ]);
  });
});

describe('HelmChartPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('shows install link for operators with query params and switches versions', async () => {
    const { el, fixture, requests } = await setup({ cluster: 'k1' });
    expect(requests).toHaveLength(1);
    const link = el.querySelector<HTMLAnchorElement>('[data-testid="helm-install-link"]')!;
    expect(link.getAttribute('href')).toBe(
      '/helm/install?repositoryId=r1&chart=nginx&version=15.2.0&cluster=k1',
    );
    expect(text(el)).toContain('bitnami · 15.2.0');

    typeInto(el.querySelector<HTMLSelectElement>('#helm-chart-version')!, '15.1.0');
    await settle(fixture, 6);
    expect(requests.at(-1)).toMatchObject({ repositoryId: 'r1', chart: 'nginx', version: '15.1.0' });
  });

  it('hides install link for readonly users and library charts, and shows warnings', async () => {
    const reader = await setup({ role: Role.READONLY, deprecated: true });
    expect(reader.el.querySelector('[data-testid="helm-install-link"]')).toBeNull();
    expect(text(reader.el)).toContain(T.veraltet);
    TestBed.resetTestingModule();

    const lib = await setup({
      role: Role.OPERATOR,
      type: 'library',
      readmeTruncated: true,
      valuesTruncated: true,
    });
    expect(lib.el.querySelector('[data-testid="helm-install-link"]')).toBeNull();
    expect(text(lib.el)).toContain(T.bibliothek);
    expect(text(lib.el)).toContain(T.gekuerzt);
  });

  it('shows load error alert and retries on reload click', async () => {
    const { el, fixture, requests } = await setup({
      loadError: new ConnectError('chart not found', Code.NotFound),
    });
    expect(text(el)).toContain(T.ladeFehler);
    expect(text(el)).toContain(TH.fehler.nichtGefunden);
    expect(text(el)).toContain('chart not found');
    buttonByText(el, TH.erneutLaden).click();
    await settle(fixture);
    expect(requests).toHaveLength(2);
  });
});
