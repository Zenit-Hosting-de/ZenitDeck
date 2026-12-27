import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import {
  KubernetesService,
  type SetK8sRoleBindingRequest,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { BindingDialog } from './binding-dialog';
import { DEFAULT_KUBERNETES_SETTINGS, KUBERNETES_SETTINGS } from './kubernetes-settings';
import { testBinding } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes.rbac.dialog;

interface Input {
  kind?: 'role' | 'user';
  role?: string;
  user?: string;
  namespace?: string;
  clusterRole?: string;
}

async function setup(reconcileError = '', failSave = false) {
  const requests: SetK8sRoleBindingRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(KubernetesService, {
      setRoleBinding: (req) => {
        requests.push(req);
        if (failSave) {
          throw new ConnectError('already exists', Code.AlreadyExists);
        }
        return { binding: testBinding(), reconcileError };
      },
    }),
  );
  const ref = { close: vi.fn() };
  const toast = { success: vi.fn(), error: vi.fn(), warning: vi.fn() };
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { clusterId: 'k1' } },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      { provide: KUBERNETES_SETTINGS, useValue: DEFAULT_KUBERNETES_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(BindingDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const fill = async (input: Input) => {
    if (input.kind) {
      el.querySelector<HTMLInputElement>(`input[type="radio"][value="${input.kind}"]`)!.click();
      await settle(fixture);
    }
    if (input.role !== undefined) {
      typeInto(el.querySelector<HTMLSelectElement>('#k8s-binding-role')!, input.role);
    }
    if (input.user !== undefined) {
      typeInto(el.querySelector<HTMLInputElement>('#k8s-binding-user')!, input.user);
    }
    if (input.namespace !== undefined) {
      typeInto(el.querySelector<HTMLInputElement>('#k8s-binding-namespace')!, input.namespace);
    }
    if (input.clusterRole !== undefined) {
      typeInto(el.querySelector<HTMLInputElement>('#k8s-binding-clusterrole')!, input.clusterRole);
    }
    await settle(fixture);
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { el, ref, toast, stepUp, requests, fill };
}

describe('BindingDialog', () => {
  it.each<[string, Input, string]>([
    ['missing cluster role', { clusterRole: '' }, T.clusterRoleFehlt],
    ['invalid cluster role', { clusterRole: 'Edit Role' }, T.clusterRoleFormat],
    ['invalid namespace', { namespace: 'Web_1', clusterRole: 'edit' }, T.namespaceFormat],
    ['missing user', { kind: 'user', user: '', clusterRole: 'edit' }, T.benutzerFehlt],
    ['invalid user', { kind: 'user', user: 'ada lovelace', clusterRole: 'edit' }, T.benutzerFormat],
  ])('rejects %s', async (_name, input, message) => {
    const { el, fill, requests } = await setup();
    await fill(input);
    expect(requests).toEqual([]);
    expect(el.textContent).toContain(message);
  });

  it.each<[string, Input, Partial<SetK8sRoleBindingRequest>]>([
    [
      'a role binding cluster wide',
      { role: 'readonly', clusterRole: 'view' },
      {
        clusterId: 'k1',
        namespace: '',
        subjectKind: 'role',
        subject: 'readonly',
        clusterRole: 'view',
      },
    ],
    [
      'a user binding in a namespace',
      { kind: 'user', user: ' ada ', namespace: 'web', clusterRole: 'system:aggregate-to-edit' },
      {
        namespace: 'web',
        subjectKind: 'user',
        subject: 'ada',
        clusterRole: 'system:aggregate-to-edit',
      },
    ],
  ])('creates %s', async (_name, input, want) => {
    const { fill, requests, ref, toast } = await setup();
    await fill(input);
    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject(want);
    expect(toast.success).toHaveBeenCalledWith(T.angelegt);
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it('warns when the reconcile failed', async () => {
    const { fill, toast, ref } = await setup('agent offline');
    await fill({ clusterRole: 'edit' });
    expect(toast.warning).toHaveBeenCalledWith(
      TEXTE.kubernetes.rbac.abgleichFehler('agent offline'),
    );
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it('saves through StepUp and suppresses the error when StepUp is canceled', async () => {
    const { el, fill, requests, stepUp, ref, toast } = await setup();
    stepUp.run.mockRejectedValueOnce(new StepUpCanceledError());
    await fill({ clusterRole: 'edit' });
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toEqual([]);
    expect(ref.close).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.textContent).not.toContain(T.fehler);
  });

  it('shows an error alert and keeps the dialog open when saving fails', async () => {
    const { el, fill, ref } = await setup('', true);
    await fill({ clusterRole: 'edit' });
    expect(el.textContent).toContain(T.fehler);
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.querySelector('#k8s-binding-clusterrole')).not.toBeNull();
  });

  it('closes with false when canceled', async () => {
    const { el, ref, requests } = await setup();
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith(false);
    expect(requests).toEqual([]);
  });
});
