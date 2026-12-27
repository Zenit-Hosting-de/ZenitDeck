import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  HelmRepositorySchema,
  HelmService,
  type HelmRepository,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { HelmJobDialog } from './helm-job-dialog';
import { HelmRepositoriesPage } from './helm-repositories-page';
import { RepositoryDialog } from './repository-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.repositories;
const TH = TEXTE.helm;

const repoHttp = create(HelmRepositorySchema, {
  id: 'r1',
  name: 'zeta',
  url: 'https://charts.example.com',
  oci: false,
  chartCount: 10,
  versionCount: 42,
  hasCredentials: true,
  username: 'bot',
  indexError: 'timeout',
});
const repoOci = create(HelmRepositorySchema, {
  id: 'r2',
  name: 'alpha',
  url: 'oci://ghcr.io/org',
  oci: true,
  hasCredentials: false,
});

interface Options {
  role?: Role;
  repositories?: HelmRepository[];
  loadError?: ConnectError;
  refreshError?: ConnectError;
  deleteError?: ConnectError;
  dialogSaved?: HelmRepository | undefined;
  confirmDelete?: boolean;
}

async function setup(opts: Options = {}) {
  const calls: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      listRepositories: () => {
        calls.push('list');
        if (opts.loadError) throw opts.loadError;
        return {
          repositories: opts.repositories ?? [repoHttp, repoOci],
          ociEnabled: true,
          httpAllowed: false,
        };
      },
      refreshRepository: (req) => {
        calls.push(`refresh:${req.id}`);
        if (opts.refreshError) throw opts.refreshError;
        return { jobId: 'job-ref-1' };
      },
      deleteRepository: (req) => {
        calls.push(`delete:${req.id}:${req.confirmName}`);
        if (opts.deleteError) throw opts.deleteError;
        return {};
      },
    }),
  );
  const dialog = {
    open: vi.fn((component: unknown) => ({
      closed: of(component === RepositoryDialog ? opts.dialogSaved : undefined),
    })),
    confirm: vi.fn(() => of(opts.confirmDelete ?? true)),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.ADMIN }),
  );
  const fixture = TestBed.createComponent(HelmRepositoriesPage);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, dialog, toast, calls };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('HelmRepositoriesPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('lists repositories sorted by name for admins with index error and credentials', async () => {
    const { el } = await setup();
    const rows = el.querySelectorAll('[data-testid="helm-repo-row"]');
    expect(rows).toHaveLength(2);
    expect(text(rows[0])).toContain('alpha');
    expect(text(rows[0])).toContain(T.oci);
    expect(text(rows[0])).toContain(T.ohneZugang);
    expect(text(rows[1])).toContain('zeta');
    expect(text(rows[1])).toContain('timeout');
    expect(text(rows[1])).toContain(T.chartsWert(10, 42));
    expect(text(rows[1])).toContain(T.mitZugang('bot'));
    expect(text(el)).not.toContain(T.nurAdmin);
    expect(buttonByText(el, T.hinzufuegen)).toBeDefined();
  });

  it('hides admin actions and shows notice for operators and readers', async () => {
    for (const role of [Role.OPERATOR, Role.READONLY]) {
      const { el } = await setup({ role });
      expect(text(el)).toContain(T.nurAdmin);
      expect([...el.querySelectorAll('button')].some((b) => text(b).includes(T.hinzufuegen))).toBe(
        false,
      );
      expect(el.querySelector(`[aria-label="${T.weitereAktionen('zeta')}"]`)).toBeNull();
      TestBed.resetTestingModule();
    }
  });

  it('shows different empty-state copy for admins and non-admins', async () => {
    const admin = await setup({ role: Role.ADMIN, repositories: [] });
    expect(text(admin.el)).toContain(T.leerText);
    TestBed.resetTestingModule();

    const reader = await setup({ role: Role.READONLY, repositories: [] });
    expect(text(reader.el)).toContain(T.leerTextLeser);
  });

  it('opens RepositoryDialog on add/edit and reloads only when saved', async () => {
    const saved = await setup({ dialogSaved: repoHttp });
    await saved.fixture.componentInstance.add();
    await settle(saved.fixture);
    expect(saved.dialog.open).toHaveBeenCalledWith(RepositoryDialog, {
      data: { repository: undefined, ociEnabled: true, httpAllowed: false },
    });
    expect(saved.calls.filter((c) => c === 'list')).toHaveLength(2);

    await saved.fixture.componentInstance.edit(repoHttp);
    await settle(saved.fixture);
    expect(saved.dialog.open).toHaveBeenCalledWith(RepositoryDialog, {
      data: { repository: repoHttp, ociEnabled: true, httpAllowed: false },
    });
    expect(saved.calls.filter((c) => c === 'list')).toHaveLength(3);
    TestBed.resetTestingModule();

    const canceled = await setup({ dialogSaved: undefined });
    await canceled.fixture.componentInstance.add();
    await settle(canceled.fixture);
    expect(canceled.calls.filter((c) => c === 'list')).toHaveLength(1);
  });

  it('refreshes a repository, watches the job, reloads, and toasts errors', async () => {
    const ok = await setup();
    await ok.fixture.componentInstance.refresh(repoHttp);
    await settle(ok.fixture);
    expect(ok.calls).toContain('refresh:r1');
    expect(ok.toast.success).toHaveBeenCalledWith(T.aktualisierungGestartet('zeta'));
    expect(ok.dialog.open).toHaveBeenCalledWith(HelmJobDialog, {
      data: { title: TEXTE.updates.auftragArten['helm.index_refresh'], jobId: 'job-ref-1' },
    });
    expect(ok.calls.filter((c) => c === 'list')).toHaveLength(2);
    TestBed.resetTestingModule();

    const fail = await setup({ refreshError: new ConnectError('boom', Code.Unavailable) });
    await fail.fixture.componentInstance.refresh(repoHttp);
    await settle(fail.fixture);
    expect(fail.toast.error).toHaveBeenCalledWith(
      expect.stringContaining(TH.fehler.offline),
      { title: T.aktualisierenFehler },
    );
  });

  it('confirms deletion with requireText, handles cancel and delete errors', async () => {
    const canceled = await setup({ confirmDelete: false });
    await canceled.fixture.componentInstance.remove(repoHttp);
    expect(canceled.dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ danger: true, requireText: 'zeta' }),
    );
    expect(canceled.calls.some((c) => c.startsWith('delete:'))).toBe(false);
    TestBed.resetTestingModule();

    const ok = await setup({ confirmDelete: true });
    await ok.fixture.componentInstance.remove(repoHttp);
    await settle(ok.fixture);
    expect(ok.calls).toContain('delete:r1:zeta');
    expect(ok.toast.success).toHaveBeenCalledWith(T.geloescht('zeta'));
    expect(ok.calls.filter((c) => c === 'list')).toHaveLength(2);
    TestBed.resetTestingModule();

    const fail = await setup({
      confirmDelete: true,
      deleteError: new ConnectError('still in use', Code.FailedPrecondition),
    });
    await fail.fixture.componentInstance.remove(repoHttp);
    await settle(fail.fixture);
    expect(fail.toast.error).toHaveBeenCalledWith(
      expect.stringContaining(TH.fehler.vorbedingung),
      { title: T.loeschenFehler },
    );
  });

  it('shows load error alert and reloads on retry', async () => {
    const { el, fixture, calls } = await setup({
      loadError: new ConnectError('down', Code.Unavailable),
    });
    expect(text(el)).toContain(T.ladeFehler);
    expect(text(el)).toContain(TH.fehler.offline);
    buttonByText(el, TH.erneutLaden).click();
    await settle(fixture);
    expect(calls.filter((c) => c === 'list')).toHaveLength(2);
  });
});
