import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import {
  HelmRepositorySchema,
  HelmService,
  type AddHelmRepositoryRequest,
  type HelmRepository,
  type UpdateHelmRepositoryRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import {
  RepositoryDialog,
  type RepositoryDialogData,
  type RepositoryDialogResult,
} from './repository-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.repositoryDialog;
const TH = TEXTE.helm;

interface Options {
  repository?: HelmRepository;
  ociEnabled?: boolean;
  httpAllowed?: boolean;
  credentialsDropped?: boolean;
  failWith?: ConnectError;
}

async function setup(opts: Options = {}) {
  const adds: AddHelmRepositoryRequest[] = [];
  const updates: UpdateHelmRepositoryRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      addRepository: (req) => {
        adds.push(req);
        if (opts.failWith) throw opts.failWith;
        return {
          repository: create(HelmRepositorySchema, {
            id: 'r-new',
            name: req.name,
            url: req.url,
            oci: req.oci,
            hasCredentials: req.credentials !== undefined,
            username: req.credentials?.username ?? '',
          }),
        };
      },
      updateRepository: (req) => {
        updates.push(req);
        if (opts.failWith) throw opts.failWith;
        return {
          repository: create(HelmRepositorySchema, {
            id: req.id,
            name: req.name,
            url: req.url,
            hasCredentials: !req.clearCredentials,
          }),
          credentialsDropped: opts.credentialsDropped ?? false,
        };
      },
    }),
  );
  const data: RepositoryDialogData = {
    repository: opts.repository,
    ociEnabled: opts.ociEnabled ?? true,
    httpAllowed: opts.httpAllowed ?? true,
  };
  const ref = { close: vi.fn<(r?: RepositoryDialogResult) => void>() };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: ZToast, useValue: toast },
      { provide: HELM_SETTINGS, useValue: DEFAULT_HELM_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(RepositoryDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, toast, adds, updates, submitForm };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('RepositoryDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  describe('adding a repository', () => {
    it.each([
      { name: '', url: 'https://charts.example.com', expected: T.nameUngueltig },
      { name: 'Upper', url: 'https://charts.example.com', expected: T.nameUngueltig },
      { name: '-bad', url: 'https://charts.example.com', expected: T.nameUngueltig },
      { name: 'stable', url: 'ftp://charts.example.com', expected: T.urlUngueltig },
      {
        name: 'stable',
        url: 'http://charts.local',
        httpAllowed: false,
        expected: T.httpAus,
      },
      { name: 'stable', url: 'oci://ghcr.io/org', expected: T.ociWaehlen },
    ])('validates name="$name" url="$url"', async ({ name, url, httpAllowed, expected }) => {
      const { el, fixture, adds, submitForm } = await setup({ httpAllowed: httpAllowed ?? true });
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-name')!, name);
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-url')!, url);
      await settle(fixture);
      await submitForm();
      expect(adds).toEqual([]);
      expect(text(el)).toContain(expected);
    });

    it('rejects incomplete credentials when adding', async () => {
      const { el, fixture, adds, submitForm } = await setup();
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-name')!, 'stable');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-url')!, 'https://charts.example.com');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-user')!, 'robot');
      await settle(fixture);
      await submitForm();
      expect(adds).toEqual([]);
      expect(text(el)).toContain(T.zugangUnvollstaendig);

      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-user')!, '');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-password')!, 'pw');
      await settle(fixture);
      await submitForm();
      expect(adds).toEqual([]);
      expect(text(el)).toContain(T.zugangUnvollstaendig);
    });

    it('adds an HTTP repository without credentials and trims values', async () => {
      const { el, fixture, adds, ref, toast, submitForm } = await setup();
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-name')!, '  stable  ');
      typeInto(
        el.querySelector<HTMLInputElement>('#helm-repo-url')!,
        '  https://charts.example.com  ',
      );
      await settle(fixture);
      await submitForm();

      expect(adds).toHaveLength(1);
      expect(adds[0]).toMatchObject({
        name: 'stable',
        url: 'https://charts.example.com',
        oci: false,
      });
      expect(adds[0].credentials).toBeUndefined();
      expect(toast.success).toHaveBeenCalledWith(T.hinzugefuegt('stable'));
      expect(ref.close).toHaveBeenCalledWith(
        expect.objectContaining({ id: 'r-new', name: 'stable' }),
      );
    });

    it('adds an OCI registry with credentials when OCI is enabled', async () => {
      const { el, fixture, adds, ref, submitForm } = await setup({ ociEnabled: true });
      el.querySelector<HTMLInputElement>('input[type="radio"][value="oci"]')!.click();
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-name')!, 'ghcr');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-url')!, 'oci://ghcr.io/zenit');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-user')!, '  robot  ');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-password')!, 's3cr3t');
      await settle(fixture);
      await submitForm();

      expect(adds).toHaveLength(1);
      expect(adds[0]).toMatchObject({
        name: 'ghcr',
        url: 'oci://ghcr.io/zenit',
        oci: true,
        credentials: { username: 'robot', password: 's3cr3t' },
      });
      expect(ref.close).toHaveBeenCalledTimes(1);
    });

    it('validates OCI URL scheme and disables OCI option when ociEnabled is false', async () => {
      const disabledSetup = await setup({ ociEnabled: false });
      const ociRadio = disabledSetup.el.querySelector<HTMLInputElement>(
        'input[type="radio"][value="oci"]',
      )!;
      expect(ociRadio.disabled).toBe(true);
      expect(text(disabledSetup.el)).toContain(T.ociAus);
      TestBed.resetTestingModule();

      const enabledSetup = await setup({ ociEnabled: true });
      enabledSetup.el.querySelector<HTMLInputElement>('input[type="radio"][value="oci"]')!.click();
      typeInto(enabledSetup.el.querySelector<HTMLInputElement>('#helm-repo-name')!, 'ghcr');
      typeInto(
        enabledSetup.el.querySelector<HTMLInputElement>('#helm-repo-url')!,
        'https://ghcr.io/zenit',
      );
      await settle(enabledSetup.fixture);
      await enabledSetup.submitForm();
      expect(enabledSetup.adds).toEqual([]);
      expect(text(enabledSetup.el)).toContain(T.ociSchema);
    });

    it('displays API errors without closing and closes cleanly on cancel', async () => {
      const { el, fixture, ref, toast, submitForm } = await setup({
        failWith: new ConnectError('name already exists', Code.AlreadyExists),
      });
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-name')!, 'stable');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-url')!, 'https://charts.example.com');
      await settle(fixture);
      await submitForm();

      expect(text(el)).toContain(T.fehler);
      expect(text(el)).toContain(TH.fehler.existiert);
      expect(text(el)).toContain('name already exists');
      expect(toast.success).not.toHaveBeenCalled();
      expect(ref.close).not.toHaveBeenCalled();

      buttonByText(el, TH.abbrechen).click();
      expect(ref.close).toHaveBeenCalledWith();
    });
  });

  describe('editing a repository', () => {
    const existing = create(HelmRepositorySchema, {
      id: 'r1',
      name: 'private',
      url: 'https://charts.example.com',
      oci: false,
      hasCredentials: true,
      username: 'alice',
    });

    it('hides kind picker, keeps stored credentials when password is blank', async () => {
      const { el, updates, toast, ref, submitForm } = await setup({ repository: existing });
      expect(el.querySelectorAll('input[type="radio"]')).toHaveLength(0);
      expect(text(el)).toContain(T.urlWechselHinweis);

      await submitForm();
      expect(updates).toHaveLength(1);
      expect(updates[0]).toMatchObject({
        id: 'r1',
        name: 'private',
        url: 'https://charts.example.com',
        clearCredentials: false,
      });
      expect(updates[0].credentials).toBeUndefined();
      expect(toast.success).toHaveBeenCalledWith(T.gespeichert('private'));
      expect(toast.info).not.toHaveBeenCalled();
      expect(ref.close).toHaveBeenCalledTimes(1);
    });

    it('rejects a new password when username is cleared', async () => {
      const { el, fixture, updates, submitForm } = await setup({ repository: existing });
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-user')!, '');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-password')!, 'new-pw');
      await settle(fixture);
      await submitForm();
      expect(updates).toEqual([]);
      expect(text(el)).toContain(T.zugangUnvollstaendig);
    });

    it('clears credentials, disables inputs and notifies when credentials are dropped', async () => {
      const { el, fixture, updates, toast, submitForm } = await setup({
        repository: existing,
        credentialsDropped: true,
      });
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-user')!, '');
      typeInto(el.querySelector<HTMLInputElement>('#helm-repo-password')!, 'ignored');
      el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
      await settle(fixture);

      expect(el.querySelector<HTMLInputElement>('#helm-repo-user')!.disabled).toBe(true);
      expect(el.querySelector<HTMLInputElement>('#helm-repo-password')!.disabled).toBe(true);

      await submitForm();
      expect(updates).toHaveLength(1);
      expect(updates[0]).toMatchObject({
        id: 'r1',
        clearCredentials: true,
      });
      expect(updates[0].credentials).toBeUndefined();
      expect(toast.info).toHaveBeenCalledWith(T.zugangVerworfen);
    });

    it('hides the remove-credentials checkbox when repository has no credentials', async () => {
      const { el } = await setup({
        repository: create(HelmRepositorySchema, {
          id: 'r2',
          name: 'public',
          url: 'https://charts.example.com',
          hasCredentials: false,
        }),
      });
      expect(el.querySelector('z-checkbox')).toBeNull();
    });

    it('shows error alert when updateRepository fails', async () => {
      const { el, ref, submitForm } = await setup({
        repository: existing,
        failWith: new ConnectError('admin only', Code.PermissionDenied),
      });
      await submitForm();
      expect(text(el)).toContain(TH.fehler.keineBerechtigung);
      expect(ref.close).not.toHaveBeenCalled();
    });
  });
});
