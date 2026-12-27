import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { KubernetesService } from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, label, settle } from '../clusters/spec-helpers';
import { BindingDialog } from './binding-dialog';
import { RbacPanel } from './rbac-panel';
import { defaultBindings, testBinding } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes.rbac;

interface SetupOptions {
  managed?: boolean;
  empty?: boolean;
  failList?: boolean;
  driftError?: string;
  reconcileError?: string;
}

async function setup(role: Role, managedOrOpts: boolean | SetupOptions = true) {
  const opts: SetupOptions =
    typeof managedOrOpts === 'boolean' ? { managed: managedOrOpts } : managedOrOpts;
  const managed = opts.managed ?? true;
  const deleted: string[] = [];
  const listCalls: string[] = [];
  let failList = opts.failList ?? false;
  const transport = createRouterTransport((router) =>
    router.service(KubernetesService, {
      listRoleBindings: (req) => {
        listCalls.push(req.clusterId);
        if (failList) {
          throw new ConnectError('down', Code.Unavailable);
        }
        return {
          bindings: opts.empty
            ? []
            : [
                ...defaultBindings(),
                testBinding({
                  id: 'b9',
                  subjectKind: 'user',
                  subject: 'bob',
                  clusterRole: 'edit',
                  namespace: 'web',
                  kubernetesSubject: 'zenitdeck:user:bob',
                }),
              ].filter((b) => !deleted.includes(b.id)),
          drift: opts.empty
            ? []
            : [
                {
                  kind: 'missing',
                  objectKind: 'RoleBinding',
                  namespace: 'web',
                  name: 'zenitdeck-bob-edit',
                },
              ],
          driftError: opts.driftError ?? '',
          managed,
        };
      },
      deleteRoleBinding: (req) => {
        deleted.push(req.id);
        return { reconcileError: opts.reconcileError ?? '' };
      },
    }),
  );
  const dialog = { confirm: vi.fn(() => of(true)), open: vi.fn(() => ({ closed: of(true) })) };
  const toast = { success: vi.fn(), error: vi.fn(), warning: vi.fn() };
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(RbacPanel);
  fixture.componentRef.setInput('clusterId', 'k1');
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  return {
    fixture,
    el,
    deleted,
    listCalls,
    dialog,
    toast,
    stepUp,
    recoverList: () => (failList = false),
  };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('RbacPanel', () => {
  it('groups the bindings per scope and shows the drift', async () => {
    const { el } = await setup(Role.READONLY);
    const groups = [...el.querySelectorAll('[data-testid="rbac-group"] caption')].map(text);
    expect(groups).toEqual([T.gruppeCluster, T.gruppeNamespace('web')]);
    const rows = [...el.querySelectorAll('[data-testid="binding-row"]')].map(text);
    expect(rows).toHaveLength(4);
    expect(rows[0]).toContain('Rolle Admin');
    expect(rows[0]).toContain('cluster-admin');
    expect(rows[0]).toContain(T.standard);
    expect(rows[3]).toContain('Benutzer bob');
    expect(rows[3]).toContain(T.eigene);
    expect(text(el.querySelector('[data-testid="rbac-drift"]'))).toContain(
      'RoleBinding web/zenitdeck-bob-edit',
    );
  });

  it('is read-only for non-admins', async () => {
    const { el } = await setup(Role.OPERATOR);
    const buttons = [...el.querySelectorAll('button')].map(label);
    expect(buttons).not.toContain(T.hinzufuegen);
    expect(buttons).not.toContain(T.entfernen);
    expect(el.textContent).toContain(T.nurAdmin);
  });

  it('lets admins add bindings', async () => {
    const { el, fixture, dialog } = await setup(Role.ADMIN);
    buttonByText(el, T.hinzufuegen).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(BindingDialog, { data: { clusterId: 'k1' } });
  });

  it('lets admins remove own bindings but not the defaults', async () => {
    const { el, fixture, deleted, toast } = await setup(Role.ADMIN);
    expect(el.querySelectorAll(`[aria-label^="Bindung "]`)).toHaveLength(1);
    el.querySelector<HTMLButtonElement>(
      `[aria-label="${T.entfernenLabel('Benutzer bob', 'edit')}"]`,
    )!.click();
    await settle(fixture, 6);
    expect(deleted).toEqual(['b9']);
    expect(toast.success).toHaveBeenCalledWith(T.entfernt);
    expect(el.querySelectorAll('[data-testid="binding-row"]')).toHaveLength(3);
  });

  it('explains readonly clusters and offers no changes', async () => {
    const { el } = await setup(Role.ADMIN, false);
    expect(el.querySelector('[data-testid="rbac-readonly"]')).not.toBeNull();
    expect([...el.querySelectorAll('button')].map(label)).not.toContain(T.hinzufuegen);
  });

  it('runs deleteRoleBinding through StepUp and suppresses toast on cancel', async () => {
    const { el, fixture, deleted, toast, stepUp } = await setup(Role.ADMIN);
    stepUp.run.mockRejectedValueOnce(new StepUpCanceledError());
    el.querySelector<HTMLButtonElement>(
      `[aria-label="${T.entfernenLabel('Benutzer bob', 'edit')}"]`,
    )!.click();
    await settle(fixture, 6);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(deleted).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelectorAll('[data-testid="binding-row"]')).toHaveLength(4);
  });

  it('shows an error toast when deleteRoleBinding fails', async () => {
    const { el, fixture, toast, stepUp } = await setup(Role.ADMIN);
    stepUp.run.mockRejectedValueOnce(new ConnectError('nope', Code.PermissionDenied));
    el.querySelector<HTMLButtonElement>(
      `[aria-label="${T.entfernenLabel('Benutzer bob', 'edit')}"]`,
    )!.click();
    await settle(fixture, 6);
    expect(toast.error).toHaveBeenCalledTimes(1);
  });

  it('shows a load error and retries loading bindings', async () => {
    const { el, fixture, listCalls, recoverList } = await setup(Role.ADMIN, { failList: true });
    expect(el.textContent).toContain(T.ladeFehler);
    recoverList();
    buttonByText(el, TEXTE.kubernetes.erneutLaden).click();
    await settle(fixture, 6);
    expect(listCalls).toEqual(['k1', 'k1']);
    expect(el.querySelectorAll('[data-testid="binding-row"]')).toHaveLength(4);
  });

  it('shows drift errors and the empty state', async () => {
    const { el } = await setup(Role.READONLY, { empty: true, driftError: 'unreachable' });
    expect(el.textContent).toContain(T.driftFehler('unreachable'));
    expect(el.textContent).toContain(T.leerTitel);
    expect(el.querySelector('[data-testid="rbac-drift"]')).toBeNull();
  });

  it('does not reload when add dialog is dismissed and skips delete when declined', async () => {
    const { el, fixture, dialog, listCalls, deleted, stepUp } = await setup(Role.ADMIN);
    const before = listCalls.length;
    dialog.open.mockReturnValue({ closed: of(false) });
    buttonByText(el, T.hinzufuegen).click();
    await settle(fixture, 4);
    expect(listCalls).toHaveLength(before);

    dialog.confirm.mockReturnValue(of(false));
    el.querySelector<HTMLButtonElement>(
      `[aria-label="${T.entfernenLabel('Benutzer bob', 'edit')}"]`,
    )!.click();
    await settle(fixture, 4);
    expect(stepUp.run).not.toHaveBeenCalled();
    expect(deleted).toEqual([]);
  });

  it('warns when deleteRoleBinding returns a reconcileError', async () => {
    const { el, fixture, toast } = await setup(Role.ADMIN, { reconcileError: 'agent offline' });
    el.querySelector<HTMLButtonElement>(
      `[aria-label="${T.entfernenLabel('Benutzer bob', 'edit')}"]`,
    )!.click();
    await settle(fixture, 6);
    expect(toast.warning).toHaveBeenCalledWith(T.abgleichFehler('agent offline'));
  });

  it('reloads bindings when clusterId changes', async () => {
    const { fixture, listCalls } = await setup(Role.READONLY);
    fixture.componentRef.setInput('clusterId', 'k2');
    await settle(fixture, 6);
    expect(listCalls).toEqual(['k1', 'k2']);
  });
});
