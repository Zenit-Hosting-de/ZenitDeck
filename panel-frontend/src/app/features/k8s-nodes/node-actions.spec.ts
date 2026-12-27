import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { EMPTY, of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { K8sNodeService } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { DrainDialog } from './drain-dialog';
import { NodeActions } from './node-actions';
import { testNode } from './testing';

const T = TEXTE.k8sNodes;

function setup(opts: { cordonErr?: unknown; uncordonErr?: unknown; omitNode?: boolean } = {}) {
  const calls: string[] = [];
  const cordoned = testNode({ name: 'node-01', unschedulable: true });
  const uncordoned = testNode({ name: 'node-01', unschedulable: false });
  const transport = createRouterTransport((router) =>
    router.service(K8sNodeService, {
      cordonNode: (req) => {
        calls.push(`cordon:${req.clusterId}:${req.name}`);
        if (opts.cordonErr) {
          throw opts.cordonErr;
        }
        return opts.omitNode ? {} : { node: cordoned };
      },
      uncordonNode: (req) => {
        calls.push(`uncordon:${req.clusterId}:${req.name}`);
        if (opts.uncordonErr) {
          throw opts.uncordonErr;
        }
        return opts.omitNode ? {} : { node: uncordoned };
      },
    }),
  );
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of('job-7') })),
  };
  const toast = {
    success: vi.fn(),
    error: vi.fn(),
    info: vi.fn(),
    warning: vi.fn(),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  return { actions: TestBed.inject(NodeActions), calls, dialog, toast, cordoned, uncordoned };
}

describe('NodeActions', () => {
  describe('cordon', () => {
    it('confirms, cordons the node, shows a success toast and returns the node', async () => {
      const { actions, calls, dialog, toast, cordoned } = setup();

      const res = await actions.cordon('k1', 'node-01');

      expect(dialog.confirm).toHaveBeenCalledWith({
        title: T.cordonTitel('node-01'),
        body: T.cordonText,
        confirmLabel: T.cordonBestaetigen,
        cancelLabel: T.abbrechen,
      });
      expect(calls).toEqual(['cordon:k1:node-01']);
      expect(toast.success).toHaveBeenCalledWith(T.gesperrt('node-01'));
      expect(res).toEqual(cordoned);
    });

    it('returns undefined when cordon succeeds without a node payload', async () => {
      const { actions, toast } = setup({ omitNode: true });

      expect(await actions.cordon('k1', 'node-01')).toBeUndefined();
      expect(toast.success).toHaveBeenCalledWith(T.gesperrt('node-01'));
    });

    it('skips the API call when confirmation is declined or completes empty', async () => {
      const { actions, calls, dialog, toast } = setup();

      dialog.confirm.mockReturnValueOnce(of(false));
      expect(await actions.cordon('k1', 'node-01')).toBe(false);

      dialog.confirm.mockReturnValueOnce(EMPTY);
      expect(await actions.cordon('k1', 'node-01')).toBe(false);

      expect(calls).toEqual([]);
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast.error).not.toHaveBeenCalled();
    });

    it('shows an error toast and returns false when cordon fails', async () => {
      const { actions, toast } = setup({
        cordonErr: new ConnectError('cluster is readonly', Code.FailedPrecondition),
      });

      const res = await actions.cordon('k1', 'node-01');

      expect(res).toBe(false);
      expect(toast.error).toHaveBeenCalledWith(`${T.fehler.nurLesen} (cluster is readonly)`, {
        title: T.cordonFehler,
      });
      expect(toast.success).not.toHaveBeenCalled();
    });
  });

  describe('uncordon', () => {
    it('uncordons the node, shows a success toast and returns the node', async () => {
      const { actions, calls, toast, uncordoned } = setup();

      const res = await actions.uncordon('k1', 'node-01');

      expect(calls).toEqual(['uncordon:k1:node-01']);
      expect(toast.success).toHaveBeenCalledWith(T.freigegeben('node-01'));
      expect(res).toEqual(uncordoned);
    });

    it('returns undefined when uncordon succeeds without a node payload', async () => {
      const { actions, toast } = setup({ omitNode: true });

      expect(await actions.uncordon('k1', 'node-01')).toBeUndefined();
      expect(toast.success).toHaveBeenCalledWith(T.freigegeben('node-01'));
    });

    it('shows an error toast and returns false when uncordon fails', async () => {
      const { actions, toast } = setup({
        uncordonErr: new ConnectError('node missing', Code.NotFound),
      });

      const res = await actions.uncordon('k1', 'node-01');

      expect(res).toBe(false);
      expect(toast.error).toHaveBeenCalledWith(`${T.fehler.nichtGefunden} (node missing)`, {
        title: T.uncordonFehler,
      });
      expect(toast.success).not.toHaveBeenCalled();
    });
  });

  describe('drain', () => {
    it('opens DrainDialog with impact data and returns the job id', async () => {
      const { actions, dialog } = setup();
      const impact = { pods: 5, emptyDir: 1, unmanaged: 2 };

      const res = await actions.drain('k1', 'node-01', impact);

      expect(dialog.open).toHaveBeenCalledWith(DrainDialog, {
        data: { clusterId: 'k1', nodeName: 'node-01', impact },
      });
      expect(res).toBe('job-7');
    });

    it('returns undefined when the dialog is canceled or completes empty', async () => {
      const { actions, dialog } = setup();

      dialog.open.mockReturnValueOnce({ closed: of(undefined as unknown as string) });
      expect(await actions.drain('k1', 'node-01')).toBeUndefined();

      dialog.open.mockReturnValueOnce({ closed: EMPTY });
      expect(await actions.drain('k1', 'node-01')).toBeUndefined();
    });
  });
});
