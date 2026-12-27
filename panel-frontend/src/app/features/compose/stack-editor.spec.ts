import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  ComposeDeploymentSchema,
  ComposeService,
  ComposeStackSchema,
  type ComposeDeployment,
  type ComposeStack,
  type CreateComposeStackRequest,
  type DeleteComposeStackRequest,
  type StopComposeStackRequest,
  type UpdateComposeStackRequest,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { formatBytes } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testServer, testUser } from '../../testing/fixtures';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { COMPOSE_SETTINGS, DEFAULT_COMPOSE_SETTINGS, type ComposeSettings } from './compose-settings';
import { DeleteStackDialog } from './delete-stack-dialog';
import { DeployDialog } from './deploy-dialog';
import { StackEditor } from './stack-editor';

const E = TEXTE.compose.editor;
const TD = TEXTE.compose.deployments;

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeStack(overrides: Partial<Omit<ComposeStack, '$typeName'>> = {}): ComposeStack {
  return create(ComposeStackSchema, {
    id: 'st-1',
    name: 'web',
    description: 'Frontend stack',
    composeYaml: 'services:\n  web:\n    image: nginx\n',
    envKeys: ['Z_KEY', 'A_KEY'],
    targetServerIds: ['srv-2'],
    privileged: false,
    privilegedReasons: [],
    version: 3,
    ...overrides,
  });
}

function makeDeployment(overrides: Partial<Omit<ComposeDeployment, '$typeName'>> = {}): ComposeDeployment {
  return create(ComposeDeploymentSchema, {
    id: 'dep-1',
    stackId: 'st-1',
    stackName: 'web',
    serverId: 'srv-1',
    state: 'deployed',
    stackVersion: 3,
    ...overrides,
  });
}

function checkboxByLabel(root: HTMLElement, text: string): HTMLInputElement {
  const match = [...root.querySelectorAll('z-checkbox')].find((el) =>
    el.textContent?.replace(/\s+/g, ' ').trim().includes(text),
  );
  const input = match?.querySelector<HTMLInputElement>('input[type="checkbox"]');
  if (!input) {
    throw new Error(`no checkbox "${text}"`);
  }
  return input;
}

interface SetupOptions {
  id?: string;
  role?: Role;
  stackHandler?: () => { stack?: ComposeStack; deployments: ComposeDeployment[] } | Promise<{
    stack?: ComposeStack;
    deployments: ComposeDeployment[];
  }>;
  deploymentsHandler?: () => ComposeDeployment[];
  createHandler?: (req: CreateComposeStackRequest) => { stack?: ComposeStack };
  updateHandler?: (req: UpdateComposeStackRequest) => { stack?: ComposeStack };
  deleteHandler?: (req: DeleteComposeStackRequest) => Record<string, never>;
  stopHandler?: (req: StopComposeStackRequest) => { output: string };
  stepUpResult?: boolean | undefined;
  deleteConfirm?: string | undefined;
  dialogConfirm?: boolean;
  settings?: Partial<ComposeSettings>;
  wait?: boolean;
}

async function setup(options: SetupOptions = {}) {
  const creates: CreateComposeStackRequest[] = [];
  const updates: UpdateComposeStackRequest[] = [];
  const deletes: DeleteComposeStackRequest[] = [];
  const stops: StopComposeStackRequest[] = [];
  let deploymentCalls = 0;
  const dialog = {
    confirm: vi.fn(() => of(options.dialogConfirm ?? true)),
    open: vi.fn((component: unknown) => {
      if (component === StepUpDialog) {
        return { closed: of(options.stepUpResult) };
      }
      if (component === DeleteStackDialog) {
        return { closed: of(options.deleteConfirm) };
      }
      return { closed: of(true) };
    }),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  const transport = createRouterTransport((router) => {
    router.service(ComposeService, {
      getStack: () =>
        options.stackHandler
          ? options.stackHandler()
          : { stack: makeStack(), deployments: [makeDeployment()] },
      listDeployments: () => {
        deploymentCalls++;
        return {
          deployments: options.deploymentsHandler ? options.deploymentsHandler() : [makeDeployment()],
        };
      },
      createStack: (req) => {
        creates.push(req);
        if (options.createHandler) {
          return options.createHandler(req);
        }
        return { stack: makeStack({ id: 'new-1', name: req.name, version: 1 }) };
      },
      updateStack: (req) => {
        updates.push(req);
        if (options.updateHandler) {
          return options.updateHandler(req);
        }
        return { stack: makeStack({ version: 4, envKeys: ['A_KEY', 'NEW_KEY'] }) };
      },
      deleteStack: (req) => {
        deletes.push(req);
        return options.deleteHandler ? options.deleteHandler(req) : {};
      },
      stopStack: (req) => {
        stops.push(req);
        return options.stopHandler ? options.stopHandler(req) : { output: 'stopped' };
      },
    });
    router.service(ServerService, {
      listServers: () => ({
        servers: [
          testServer({ id: 'srv-2', name: 'beta' }),
          testServer({ id: 'srv-1', name: 'alpha' }),
        ],
      }),
    });
  });

  TestBed.configureTestingModule({
    providers: [
      provideRouter([
        { path: 'compose', component: StackEditor },
        { path: 'compose/:id', component: StackEditor },
      ]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: COMPOSE_SETTINGS,
        useValue: {
          ...DEFAULT_COMPOSE_SETTINGS,
          ...options.settings,
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(options.role ?? Role.ADMIN));
  const router = TestBed.inject(Router);
  const navigateSpy = vi.spyOn(router, 'navigate').mockResolvedValue(true);

  const fixture = TestBed.createComponent(StackEditor);
  fixture.componentRef.setInput('id', options.id ?? '');
  if (options.wait === false) {
    fixture.detectChanges();
  } else {
    await settle(fixture, 6);
  }
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    dialog,
    toast,
    navigateSpy,
    creates,
    updates,
    deletes,
    stops,
    deploymentCalls: () => deploymentCalls,
  };
}

describe('StackEditor', () => {
  afterEach(() => TestBed.resetTestingModule());

  describe('create mode', () => {
    it('validates name, description length, UTF-8 YAML size, and env vars', async () => {
      const { fixture, el } = await setup({
        id: '',
        settings: { maxDescriptionLength: 10, maxComposeBytes: 32 },
      });
      expect(el.textContent).toContain(E.neuTitel);
      expect(el.querySelector('[data-testid="stack-deploy"]')).toBeNull();
      expect(el.textContent).not.toContain(TD.tabelle);

      const submitBtn = () => buttonByText(el, E.anlegen);
      const nameInput = el.querySelector<HTMLInputElement>('#stack-name')!;
      const descInput = el.querySelector<HTMLInputElement>('#stack-description')!;
      const yamlArea = el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!;

      expect(nameInput.readOnly).toBe(false);
      expect(submitBtn().disabled).toBe(true);

      typeInto(nameInput, 'Bad Name');
      typeInto(yamlArea, 'services: {}');
      fixture.detectChanges();
      expect(el.textContent).toContain(E.nameUngueltig);
      expect(submitBtn().disabled).toBe(true);

      typeInto(nameInput, 'good-name');
      typeInto(yamlArea, '   ');
      fixture.detectChanges();
      expect(submitBtn().disabled).toBe(true);

      typeInto(descInput, '12345678901');
      typeInto(yamlArea, 'services: {}');
      fixture.detectChanges();
      expect(el.textContent).toContain(E.beschreibungZuLang(10));
      expect(submitBtn().disabled).toBe(true);

      // 17 × 2-byte UTF-8 chars = 34 bytes > 32 maxComposeBytes.
      typeInto(descInput, 'ok');
      typeInto(yamlArea, 'ä'.repeat(17));
      fixture.detectChanges();
      const locale = TestBed.inject(APP_SETTINGS).locale;
      expect(el.textContent).toContain(E.yamlZuGross(formatBytes(32, locale)));
      expect(submitBtn().disabled).toBe(true);

      // Valid YAML, invalid env var.
      typeInto(yamlArea, 'services: {}');
      buttonByText(el, E.variableHinzufuegen).click();
      fixture.detectChanges();
      const envKey = el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 1"]`)!;
      typeInto(envKey, '1INVALID');
      fixture.detectChanges();
      expect(submitBtn().disabled).toBe(true);

      typeInto(envKey, 'VALID_KEY');
      fixture.detectChanges();
      expect(submitBtn().disabled).toBe(false);
    });

    it('creates a stack with sorted targets and env via StepUp and navigates to it', async () => {
      let attempts = 0;
      const { fixture, el, dialog, toast, navigateSpy, creates } = await setup({
        id: '',
        stepUpResult: true,
        createHandler: (req) => {
          attempts++;
          if (attempts === 1) {
            throw new ConnectError('fresh second factor required: create', Code.PermissionDenied);
          }
          return { stack: makeStack({ id: 'created-42', name: req.name, version: 1 }) };
        },
      });

      typeInto(el.querySelector<HTMLInputElement>('#stack-name')!, 'api');
      typeInto(el.querySelector<HTMLInputElement>('#stack-description')!, 'desc');
      typeInto(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!, 'services: {}');
      buttonByText(el, E.variableHinzufuegen).click();
      fixture.detectChanges();
      typeInto(el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 1"]`)!, 'TOKEN');
      fixture.detectChanges();
      typeInto(el.querySelector<HTMLInputElement>(`input[aria-label="${E.wert} TOKEN"]`)!, 'xyz');
      checkboxByLabel(el, 'beta').click();
      checkboxByLabel(el, 'alpha').click();
      checkboxByLabel(el, E.privilegiert).click();
      fixture.detectChanges();

      buttonByText(el, E.anlegen).click();
      await settle(fixture, 6);

      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(creates).toHaveLength(2);
      expect(creates[1]).toMatchObject({
        name: 'api',
        description: 'desc',
        composeYaml: 'services: {}',
        env: { TOKEN: 'xyz' },
        targetServerIds: ['srv-1', 'srv-2'],
        allowPrivileged: true,
      });
      expect(toast.success).toHaveBeenCalledWith(E.angelegtToast('api'));
      expect(navigateSpy).toHaveBeenCalledWith(['/compose', 'created-42']);
    });

    it('suppresses error toast and shows canceled alert when StepUp is canceled on create', async () => {
      const { fixture, el, dialog, toast, navigateSpy } = await setup({
        id: '',
        stepUpResult: undefined,
        createHandler: () => {
          throw new ConnectError('fresh second factor required: create', Code.PermissionDenied);
        },
      });

      typeInto(el.querySelector<HTMLInputElement>('#stack-name')!, 'api');
      typeInto(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!, 'services: {}');
      fixture.detectChanges();

      buttonByText(el, E.anlegen).click();
      await settle(fixture, 6);

      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(el.textContent).toContain(E.abgebrochen);
      expect(toast.error).not.toHaveBeenCalled();
      expect(navigateSpy).not.toHaveBeenCalled();
    });
  });

  describe('edit mode', () => {
    it('shows skeleton while loading and error alert when getStack fails', async () => {
      const pending = deferred<{ stack?: ComposeStack; deployments: ComposeDeployment[] }>();
      const loading = await setup({ id: 'st-1', wait: false, stackHandler: () => pending.promise });
      expect(loading.el.querySelector('z-skeleton')).not.toBeNull();
      pending.resolve({ stack: makeStack({ privileged: true, privilegedReasons: ['host network'] }), deployments: [] });
      await settle(loading.fixture, 6);
      expect(loading.el.querySelector('z-skeleton')).toBeNull();
      expect(loading.el.textContent).toContain(E.privilegiertGruende);
      expect(loading.el.textContent).toContain('host network');
      TestBed.resetTestingModule();

      const failed = await setup({
        id: 'st-1',
        stackHandler: () => {
          throw new ConnectError('missing', Code.NotFound);
        },
      });
      expect(failed.el.textContent).toContain(E.ladeFehler);
      expect(failed.el.textContent).toContain(TEXTE.container.fehler.nichtGefunden);
    });

    it('populates form, updates with expectedVersion and env diff, and refreshes stored state', async () => {
      const { fixture, el, toast, updates } = await setup({ id: 'st-1' });
      const nameInput = el.querySelector<HTMLInputElement>('#stack-name')!;
      expect(nameInput.readOnly).toBe(true);
      expect(nameInput.value).toBe('web');
      expect(el.textContent).toContain(E.version(3));

      // Stored keys are sorted: A_KEY then Z_KEY.
      expect(el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 1"]`)?.value).toBe('A_KEY');
      expect(el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 2"]`)?.value).toBe('Z_KEY');

      // Rotate A_KEY, mark Z_KEY for removal, add NEW_KEY.
      typeInto(el.querySelector<HTMLInputElement>(`input[aria-label="${E.wert} A_KEY"]`)!, 'rot');
      el.querySelector<HTMLButtonElement>(`button[aria-label="${E.variableEntfernen('Z_KEY')}"]`)!.click();
      buttonByText(el, E.variableHinzufuegen).click();
      fixture.detectChanges();
      typeInto(el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 3"]`)!, 'NEW_KEY');
      fixture.detectChanges();
      typeInto(el.querySelector<HTMLInputElement>(`input[aria-label="${E.wert} NEW_KEY"]`)!, 'newval');
      checkboxByLabel(el, 'alpha').click();
      fixture.detectChanges();

      buttonByText(el, E.speichern).click();
      await settle(fixture, 6);

      expect(updates).toHaveLength(1);
      expect(updates[0]).toMatchObject({
        id: 'st-1',
        expectedVersion: 3,
        env: { A_KEY: 'rot', NEW_KEY: 'newval' },
        removeEnvKeys: ['Z_KEY'],
        targetServerIds: ['srv-1', 'srv-2'],
        allowPrivileged: false,
      });
      expect(toast.success).toHaveBeenCalledWith(E.gespeichertToast('web'));
      expect(el.textContent).toContain(E.version(4));
    });

    it('shows conflict alert on Aborted and clears it on next successful save', async () => {
      let conflict = true;
      const { fixture, el, toast } = await setup({
        id: 'st-1',
        updateHandler: () => {
          if (conflict) {
            throw new ConnectError('version mismatch', Code.Aborted);
          }
          return { stack: makeStack({ version: 4 }) };
        },
      });

      buttonByText(el, E.speichern).click();
      await settle(fixture, 6);
      expect(el.textContent).toContain(E.konflikt);
      expect(toast.error).toHaveBeenCalledWith(
        `${TEXTE.container.fehler.konflikt} (version mismatch)`,
        { title: E.speichernFehler },
      );

      conflict = false;
      buttonByText(el, E.speichern).click();
      await settle(fixture, 6);
      expect(el.textContent).not.toContain(E.konflikt);
    });

    it('opens DeployDialog with stack data and reloads deployments afterwards', async () => {
      const { fixture, el, dialog, deploymentCalls } = await setup({ id: 'st-1' });
      const before = deploymentCalls();

      el.querySelector<HTMLButtonElement>('[data-testid="stack-deploy"]')!.click();
      await settle(fixture, 6);

      expect(dialog.open).toHaveBeenCalledWith(DeployDialog, {
        data: {
          stackId: 'st-1',
          name: 'web',
          privileged: false,
          targetServerIds: ['srv-2'],
          servers: [
            { id: 'srv-1', name: 'alpha' },
            { id: 'srv-2', name: 'beta' },
          ],
        },
      });
      expect(deploymentCalls()).toBe(before + 1);
    });

    it('deletes stack only after confirmation through StepUp and handles cancel and errors', async () => {
      const canceledDialog = await setup({ id: 'st-1', deleteConfirm: undefined });
      buttonByText(canceledDialog.el, E.loeschen).click();
      await settle(canceledDialog.fixture, 4);
      expect(canceledDialog.dialog.open).toHaveBeenCalledWith(DeleteStackDialog, {
        data: { name: 'web' },
      });
      expect(canceledDialog.deletes).toEqual([]);
      TestBed.resetTestingModule();

      let attempts = 0;
      const ok = await setup({
        id: 'st-1',
        deleteConfirm: 'web',
        stepUpResult: true,
        deleteHandler: () => {
          attempts++;
          if (attempts === 1) {
            throw new ConnectError('fresh second factor required: delete', Code.PermissionDenied);
          }
          return {};
        },
      });
      buttonByText(ok.el, E.loeschen).click();
      await settle(ok.fixture, 6);
      expect(ok.deletes).toHaveLength(2);
      expect(ok.deletes[1]).toMatchObject({ id: 'st-1', confirmName: 'web' });
      expect(ok.toast.success).toHaveBeenCalledWith(TEXTE.compose.loeschen.geloescht('web'));
      expect(ok.navigateSpy).toHaveBeenCalledWith(['/compose']);
      TestBed.resetTestingModule();

      const stepUpCancel = await setup({
        id: 'st-1',
        deleteConfirm: 'web',
        stepUpResult: undefined,
        deleteHandler: () => {
          throw new ConnectError('fresh second factor required: delete', Code.PermissionDenied);
        },
      });
      buttonByText(stepUpCancel.el, E.loeschen).click();
      await settle(stepUpCancel.fixture, 6);
      expect(stepUpCancel.el.textContent).toContain(E.abgebrochen);
      expect(stepUpCancel.toast.error).not.toHaveBeenCalled();
      expect(stepUpCancel.navigateSpy).not.toHaveBeenCalled();
      TestBed.resetTestingModule();

      const fail = await setup({
        id: 'st-1',
        deleteConfirm: 'web',
        deleteHandler: () => {
          throw new ConnectError('still deployed', Code.FailedPrecondition);
        },
      });
      buttonByText(fail.el, E.loeschen).click();
      await settle(fail.fixture, 6);
      expect(fail.toast.error).toHaveBeenCalledWith(TEXTE.container.fehler.abgelehnt, {
        title: TEXTE.compose.loeschen.fehler('web'),
      });
    });

    it('stops a deployment after confirmation and reports stop errors', async () => {
      const canceled = await setup({ id: 'st-1', dialogConfirm: false });
      await canceled.fixture.componentInstance.stop(makeDeployment());
      expect(canceled.stops).toEqual([]);
      TestBed.resetTestingModule();

      const ok = await setup({ id: 'st-1' });
      await ok.fixture.componentInstance.stop(makeDeployment());
      await settle(ok.fixture, 4);
      expect(ok.stops).toHaveLength(1);
      expect(ok.stops[0]).toMatchObject({ id: 'st-1', serverId: 'srv-1' });
      expect(ok.toast.success).toHaveBeenCalledWith(TD.gestoppt('web', 'alpha'));
      TestBed.resetTestingModule();

      const fail = await setup({
        id: 'st-1',
        stopHandler: () => {
          throw new ConnectError('agent offline', Code.Unavailable);
        },
      });
      await fail.fixture.componentInstance.stop(makeDeployment());
      await settle(fail.fixture, 4);
      expect(fail.toast.error).toHaveBeenCalledWith(
        `${TEXTE.container.fehler.offline} (agent offline)`,
        { title: TD.stoppenFehler('web') },
      );
    });
  });

  describe('RBAC read-only view', () => {
    for (const [label, role] of [
      ['operator', Role.OPERATOR],
      ['readonly', Role.READONLY],
    ] as const) {
      it(`renders read-only view and blocks save for ${label}`, async () => {
        const { fixture, el, updates } = await setup({ id: 'st-1', role });
        expect(el.textContent).toContain(E.nurLesen);
        expect(el.querySelector('[data-testid="stack-deploy"]')).toBeNull();
        expect(el.querySelector('button[type="submit"]')).toBeNull();
        expect(el.querySelector(`button[aria-label="${TD.stoppen('web', 'alpha')}"]`)).toBeNull();
        expect(el.querySelector<HTMLInputElement>('#stack-name')?.readOnly).toBe(true);
        expect(el.querySelector<HTMLInputElement>('#stack-description')?.readOnly).toBe(true);
        expect(el.querySelector('[data-testid="code-view"]')).not.toBeNull();
        expect(el.querySelector('[data-testid="code-editor"]')).toBeNull();
        expect(checkboxByLabel(el, 'alpha').disabled).toBe(true);
        expect(checkboxByLabel(el, E.privilegiert).disabled).toBe(true);

        await fixture.componentInstance.save();
        expect(updates).toEqual([]);
      });
    }
  });
});
