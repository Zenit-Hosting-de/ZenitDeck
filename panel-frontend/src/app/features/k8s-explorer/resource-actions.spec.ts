import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { K8sResourceService } from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { K8sExplorerApi } from './k8s-explorer-api';
import { DEFAULT_K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ResourceActions, type ActionTarget } from './resource-actions';
import { toResourceTypes } from './resource-types';
import { apiResource } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

function makeType(overrides: Parameters<typeof apiResource>[0] = {}) {
  return toResourceTypes([apiResource(overrides)], DEFAULT_K8S_EXPLORER_SETTINGS)[0];
}

const deployTarget = (): ActionTarget => ({
  clusterId: 'k1',
  type: makeType({
    group: 'apps',
    resource: 'deployments',
    kind: 'Deployment',
    subresources: ['scale', 'status'],
  }),
  namespace: 'prod',
  name: 'api',
});

const clusterRoleTarget = (): ActionTarget => ({
  clusterId: 'k1',
  type: makeType({
    group: 'rbac.authorization.k8s.io',
    resource: 'clusterroles',
    kind: 'ClusterRole',
    namespaced: false,
  }),
  namespace: '',
  name: 'admin-role',
});

const namespaceTarget = (): ActionTarget => ({
  clusterId: 'k1',
  type: makeType({
    group: '',
    resource: 'namespaces',
    kind: 'Namespace',
    namespaced: false,
  }),
  namespace: '',
  name: 'staging',
});

function setup(opts: {
  dialogOpenResult?: unknown;
  dialogConfirmResult?: boolean;
}) {
  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      scaleResource: (req) => ({ replicas: req.replicas }),
      restartWorkload: () => ({}),
      deleteResource: () => ({}),
    }),
  );
  const confirmCalls: Record<string, unknown>[] = [];
  const dialog = {
    open: vi.fn(() => ({ closed: of(opts.dialogOpenResult) })),
    confirm: vi.fn((cfg: Record<string, unknown>) => {
      confirmCalls.push(cfg);
      return of(opts.dialogConfirmResult ?? true);
    }),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  return {
    actions: TestBed.inject(ResourceActions),
    api: TestBed.inject(K8sExplorerApi),
    dialog,
    confirmCalls,
    toast,
  };
}

describe('ResourceActions', () => {
  afterEach(() => TestBed.resetTestingModule());

  describe('scale', () => {
    it('returns false without calling the API when the dialog is canceled', async () => {
      const { actions, api, toast } = setup({ dialogOpenResult: undefined });
      const spy = vi.spyOn(api, 'scale');
      await expect(actions.scale(deployTarget(), 2)).resolves.toBe(false);
      expect(spy).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('scales and toasts success when confirmed', async () => {
      const { actions, api, dialog, toast } = setup({ dialogOpenResult: 4 });
      const spy = vi.spyOn(api, 'scale').mockResolvedValue(4);
      const target = deployTarget();
      await expect(actions.scale(target, 2)).resolves.toBe(true);
      expect(dialog.open).toHaveBeenCalledWith(expect.anything(), {
        data: { name: 'api', current: 2 },
      });
      expect(spy).toHaveBeenCalledWith('k1', { gvr: target.type.gvr, namespace: 'prod', name: 'api' }, 4);
      expect(toast.success).toHaveBeenCalledWith(T.aktionen.skaliert('api', 4));
    });

    it('toasts error and returns false when scaling fails', async () => {
      const { actions, api, toast } = setup({ dialogOpenResult: 4 });
      vi.spyOn(api, 'scale').mockRejectedValue(new ConnectError('cluster is readonly', Code.FailedPrecondition));
      await expect(actions.scale(deployTarget(), 2)).resolves.toBe(false);
      expect(toast.error).toHaveBeenCalledWith(
        `${T.fehler.nurLesen} (cluster is readonly)`,
        { title: T.aktionen.skalierenFehler },
      );
    });
  });

  describe('restart', () => {
    it('skips API call when confirmation is declined', async () => {
      const { actions, api, toast } = setup({ dialogConfirmResult: false });
      const spy = vi.spyOn(api, 'restart');
      await expect(actions.restart(deployTarget())).resolves.toBe(false);
      expect(spy).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
    });

    it('restarts and toasts success when confirmed', async () => {
      const { actions, api, toast } = setup({ dialogConfirmResult: true });
      const spy = vi.spyOn(api, 'restart').mockResolvedValue();
      const target = deployTarget();
      await expect(actions.restart(target)).resolves.toBe(true);
      expect(spy).toHaveBeenCalledWith('k1', { gvr: target.type.gvr, namespace: 'prod', name: 'api' });
      expect(toast.success).toHaveBeenCalledWith(T.aktionen.neugestartet('api'));
    });

    it('toasts error and returns false on restart failure', async () => {
      const { actions, api, toast } = setup({ dialogConfirmResult: true });
      vi.spyOn(api, 'restart').mockRejectedValue(new ConnectError('forbidden', Code.PermissionDenied));
      await expect(actions.restart(deployTarget())).resolves.toBe(false);
      expect(toast.error).toHaveBeenCalledWith(
        `${T.fehler.keineBerechtigung} (forbidden)`,
        { title: T.aktionen.neustartFehler },
      );
    });
  });

  describe('delete', () => {
    it('skips StepUp and API call when confirmation is declined', async () => {
      const { actions, api, dialog } = setup({ dialogConfirmResult: false });
      const spy = vi.spyOn(api, 'delete');
      await expect(actions.delete(deployTarget())).resolves.toBe(false);
      expect(spy).not.toHaveBeenCalled();
      expect(dialog.open).not.toHaveBeenCalled();
    });

    it('deletes namespaced resources without requireText or confirmName', async () => {
      const { actions, api, confirmCalls, toast } = setup({ dialogConfirmResult: true });
      const spy = vi.spyOn(api, 'delete').mockResolvedValue();
      const target = deployTarget();
      await expect(actions.delete(target)).resolves.toBe(true);
      const cfg = confirmCalls[0];
      expect(cfg['body']).toBe(T.aktionen.loeschenText);
      expect(cfg['requireText']).toBeUndefined();
      expect(spy).toHaveBeenCalledWith('k1', { gvr: target.type.gvr, namespace: 'prod', name: 'api' }, '');
      expect(toast.success).toHaveBeenCalledWith(T.aktionen.geloescht('api'));
    });

    it('requires typed name for cluster-scoped non-namespace resources', async () => {
      const { actions, api, confirmCalls } = setup({ dialogConfirmResult: true });
      const spy = vi.spyOn(api, 'delete').mockResolvedValue();
      const target = clusterRoleTarget();
      await expect(actions.delete(target)).resolves.toBe(true);
      const cfg = confirmCalls[0];
      expect(cfg['body']).toBe(T.aktionen.loeschenTextClusterweit);
      expect(cfg['requireText']).toBe('admin-role');
      expect(spy).toHaveBeenCalledWith(
        'k1',
        { gvr: target.type.gvr, namespace: '', name: 'admin-role' },
        'admin-role',
      );
    });

    it('uses namespace warning copy and runs StepUp challenge + retry on fresh MFA error', async () => {
      const { actions, api, dialog, confirmCalls, toast } = setup({
        dialogConfirmResult: true,
        dialogOpenResult: true,
      });
      const spy = vi
        .spyOn(api, 'delete')
        .mockRejectedValueOnce(new ConnectError('fresh second factor required', Code.PermissionDenied))
        .mockResolvedValueOnce();
      const target = namespaceTarget();

      await expect(actions.delete(target)).resolves.toBe(true);
      const cfg = confirmCalls[0];
      expect(cfg['body']).toBe(T.aktionen.loeschenTextNamespace);
      expect(cfg['requireText']).toBe('staging');
      expect(dialog.open).toHaveBeenCalledTimes(1);
      expect(spy).toHaveBeenCalledTimes(2);
      expect(toast.success).toHaveBeenCalledWith(T.aktionen.geloescht('staging'));
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('suppresses error toast and does not retry when StepUp dialog is canceled', async () => {
      const { actions, api, dialog, toast } = setup({
        dialogConfirmResult: true,
        dialogOpenResult: undefined,
      });
      const spy = vi
        .spyOn(api, 'delete')
        .mockRejectedValueOnce(new ConnectError('fresh second factor required', Code.PermissionDenied));

      await expect(actions.delete(namespaceTarget())).resolves.toBe(false);
      expect(dialog.open).toHaveBeenCalledTimes(1);
      expect(spy).toHaveBeenCalledTimes(1);
      expect(toast.error).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
    });

    it('toasts error when the retried delete after StepUp still fails', async () => {
      const { actions, api, dialog, toast } = setup({
        dialogConfirmResult: true,
        dialogOpenResult: true,
      });
      const spy = vi
        .spyOn(api, 'delete')
        .mockRejectedValueOnce(new ConnectError('fresh second factor required', Code.PermissionDenied))
        .mockRejectedValueOnce(new ConnectError('not found', Code.NotFound));

      await expect(actions.delete(namespaceTarget())).resolves.toBe(false);
      expect(dialog.open).toHaveBeenCalledTimes(1);
      expect(spy).toHaveBeenCalledTimes(2);
      expect(toast.error).toHaveBeenCalledWith(
        `${T.fehler.nichtGefunden} (not found)`,
        { title: T.aktionen.loeschenFehler },
      );
    });

    it('toasts non-MFA errors without opening StepUp', async () => {
      const { actions, api, dialog, toast } = setup({ dialogConfirmResult: true });
      vi.spyOn(api, 'delete').mockRejectedValueOnce(
        new ConnectError('forbidden', Code.PermissionDenied),
      );

      await expect(actions.delete(deployTarget())).resolves.toBe(false);
      expect(dialog.open).not.toHaveBeenCalled();
      expect(toast.error).toHaveBeenCalledWith(
        `${T.fehler.keineBerechtigung} (forbidden)`,
        { title: T.aktionen.loeschenFehler },
      );
    });
  });
});
