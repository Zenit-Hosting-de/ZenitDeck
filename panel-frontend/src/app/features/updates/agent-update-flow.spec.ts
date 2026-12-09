import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { AgentUpdateDialog, type AgentUpdateChoice } from './agent-update-dialog';
import { AgentUpdateFlow } from './agent-update-flow';
import { TEXTE } from '../../i18n/texte';

const A = TEXTE.updates.agent;
const FRESH = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);
const SERVERS = [
  { id: 'a', name: 'web-01', version: '0.1.0' },
  { id: 'b', name: 'db-01', version: '0.2.0' },
];

interface Setup {
  choice?: AgentUpdateChoice;
  totp?: boolean;
  errors?: ConnectError[];
  skipAll?: boolean;
}

function setup(options: Setup = {}) {
  const calls: Record<string, unknown>[] = [];
  const errors = [...(options.errors ?? [])];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    open: vi.fn((component: unknown) => ({
      closed: of(component === StepUpDialog ? (options.totp ?? true) : options.choice),
    })),
  };
  const transport = createRouterTransport((router) =>
    router.service(UpdateService, {
      updateAgents: (req) => {
        calls.push({ ids: req.serverIds, version: req.version, downgrade: req.allowDowngrade });
        const err = errors.shift();
        if (err) {
          throw err;
        }
        return {
          version: req.version || '0.2.0',
          targets: [
            {
              serverId: 'a',
              serverName: 'web-01',
              currentVersion: '0.1.0',
              jobId: options.skipAll ? '' : 'job-a',
              skippedReason: options.skipAll ? 'not connected' : '',
            },
            {
              serverId: 'b',
              serverName: 'db-01',
              currentVersion: '0.2.0',
              skippedReason: 'already at version 0.2.0',
            },
          ],
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
    ],
  });
  return { flow: TestBed.inject(AgentUpdateFlow), calls, toast, dialog };
}

describe('AgentUpdateFlow', () => {
  it('does nothing when the dialog is dismissed', async () => {
    const { flow, calls, dialog } = setup();
    await expect(flow.run(SERVERS)).resolves.toBeUndefined();
    expect(dialog.open).toHaveBeenCalledWith(AgentUpdateDialog, { data: { servers: SERVERS } });
    expect(calls).toEqual([]);
  });

  it('does not open the dialog without servers', async () => {
    const { flow, dialog } = setup();
    await expect(flow.run([])).resolves.toBeUndefined();
    expect(dialog.open).not.toHaveBeenCalled();
  });

  it('starts the update and reports started and skipped servers', async () => {
    const { flow, calls, toast } = setup({ choice: { version: '', allowDowngrade: false } });
    const res = await flow.run(SERVERS);
    expect(res?.version).toBe('0.2.0');
    expect(calls).toEqual([{ ids: ['a', 'b'], version: '', downgrade: false }]);
    expect(toast.success).toHaveBeenCalledWith(A.gestartet(1, 1));
  });

  it('reports when every server was skipped', async () => {
    const { flow, toast } = setup({
      choice: { version: '', allowDowngrade: false },
      skipAll: true,
    });
    await flow.run(SERVERS);
    expect(toast.error).toHaveBeenCalledWith(A.uebersprungenGrund('not connected'), {
      title: A.nichtsGestartet,
    });
  });

  it('asks for a fresh second factor for a downgrade and repeats the call', async () => {
    const { flow, calls, dialog, toast } = setup({
      choice: { version: '0.1.0', allowDowngrade: true },
      errors: [FRESH],
    });
    const res = await flow.run(SERVERS);
    expect(res).toBeDefined();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(calls).toHaveLength(2);
    expect(calls[1]).toEqual({ ids: ['a', 'b'], version: '0.1.0', downgrade: true });
    expect(toast.success).toHaveBeenCalled();
  });

  it('gives up when the second factor is not confirmed', async () => {
    const { flow, calls, toast } = setup({
      choice: { version: '0.1.0', allowDowngrade: true },
      errors: [FRESH],
      totp: false,
    });
    await expect(flow.run(SERVERS)).resolves.toBeUndefined();
    expect(calls).toHaveLength(1);
    expect(toast.error).toHaveBeenCalledWith(TEXTE.updates.fehler.zweiterFaktor, {
      title: A.fehler,
    });
  });

  it('shows the panel detail of a failed precondition', async () => {
    const { flow, toast } = setup({
      choice: { version: '9.9.9', allowDowngrade: false },
      errors: [new ConnectError('unknown agent version 9.9.9', Code.FailedPrecondition)],
    });
    await expect(flow.run(SERVERS)).resolves.toBeUndefined();
    expect(toast.error).toHaveBeenCalledWith(
      `${TEXTE.updates.fehler.vorbedingung} unknown agent version 9.9.9`,
      { title: A.fehler },
    );
  });
});
