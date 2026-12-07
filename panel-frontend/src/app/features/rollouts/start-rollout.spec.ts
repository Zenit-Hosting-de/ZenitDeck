import { toJson } from '@bufbuild/protobuf';
import { create } from '@bufbuild/protobuf';
import {
  RolloutBatchSchema,
  RolloutStepStatus,
  StartRolloutRequestSchema,
  type RolloutBatch,
  type RolloutStep,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { defaultStrategyModel } from './rollout-strategy';
import { DEFAULT_ROLLOUTS_SETTINGS } from './rollouts-settings';
import {
  modelRebootsServers,
  rebootDelayError,
  restartUnitError,
  toPlanView,
  toStartRolloutRequest,
  type StartRolloutModel,
} from './start-rollout';
import { testRollout, testStep } from './testing';
import { TEXTE } from '../../i18n/texte';

const S = TEXTE.rollouts.start;

const batch = (index: number, steps: RolloutStep[]): RolloutBatch =>
  create(RolloutBatchSchema, { index, steps });

function model(overrides: Partial<StartRolloutModel> = {}): StartRolloutModel {
  return {
    name: '',
    action: 'install',
    installMode: 'all',
    autoremove: false,
    rebootPolicy: 'never',
    unit: '',
    rebootDelaySeconds: '0',
    target: 'cluster',
    roles: [],
    serverIds: [],
    includeMaintenance: false,
    strategy: defaultStrategyModel(DEFAULT_ROLLOUTS_SETTINGS.strategy.defaults),
    ...overrides,
  };
}

const STRATEGY_JSON = {
  batchSize: 1,
  healthCheck: { requireOnline: true, waitSeconds: 60 },
};

describe('toStartRolloutRequest', () => {
  const cases: {
    name: string;
    model: StartRolloutModel;
    clusterId: string;
    dryRun: boolean;
    want: Record<string, unknown>;
  }[] = [
    {
      name: 'security updates with reboot if required on cluster roles, dry run',
      model: model({
        name: '  Patchday  ',
        installMode: 'security',
        autoremove: true,
        rebootPolicy: 'if_required',
        roles: ['web', 'db'],
        includeMaintenance: true,
      }),
      clusterId: 'c1',
      dryRun: true,
      want: {
        name: 'Patchday',
        target: { cluster: { clusterId: 'c1', roles: ['web', 'db'] } },
        action: {
          installUpdates: {
            mode: 'INSTALL_MODE_SECURITY',
            autoremove: true,
            rebootPolicy: 'REBOOT_POLICY_IF_REQUIRED',
          },
        },
        includeMaintenance: true,
        dryRun: true,
      },
    },
    {
      name: 'all updates without reboot on all members',
      model: model(),
      clusterId: 'c1',
      dryRun: false,
      want: {
        target: { cluster: { clusterId: 'c1' } },
        action: {
          installUpdates: { mode: 'INSTALL_MODE_ALL', rebootPolicy: 'REBOOT_POLICY_NEVER' },
        },
      },
    },
    {
      name: 'restart unit on selected servers',
      model: model({
        action: 'restart',
        unit: ' nginx.service ',
        target: 'servers',
        serverIds: ['srv-1', 'srv-2'],
      }),
      clusterId: 'c1',
      dryRun: false,
      want: {
        target: { servers: { serverIds: ['srv-1', 'srv-2'] } },
        action: { restartUnit: { unit: 'nginx.service' } },
      },
    },
    {
      name: 'reboot with delay; without cluster the target is always the servers',
      model: model({
        action: 'reboot',
        rebootDelaySeconds: '30',
        target: 'cluster',
        serverIds: ['srv-3'],
      }),
      clusterId: '',
      dryRun: false,
      want: {
        target: { servers: { serverIds: ['srv-3'] } },
        action: { reboot: { delaySeconds: 30 } },
      },
    },
  ];

  for (const c of cases) {
    it(c.name, () => {
      const json = toJson(
        StartRolloutRequestSchema,
        toStartRolloutRequest(c.model, { clusterId: c.clusterId }, c.dryRun),
      ) as Record<string, unknown>;
      expect(json).toEqual({ strategy: STRATEGY_JSON, ...c.want });
    });
  }

  it('sends the strategy of the form', () => {
    const req = toStartRolloutRequest(
      model({
        strategy: {
          ...model().strategy,
          batchSize: '3',
          maxFailures: '1',
          unitsActive: 'nginx.service',
          maxCpuPercent: '80',
        },
      }),
      { clusterId: 'c1' },
      false,
    );
    expect(req.strategy?.batchSize).toBe(3);
    expect(req.strategy?.maxFailures).toBe(1);
    expect(req.strategy?.healthCheck?.unitsActive).toEqual(['nginx.service']);
    expect(req.strategy?.healthCheck?.maxCpuPercent).toBe(80);
  });
});

describe('modelRebootsServers', () => {
  const cases: {
    name: string;
    m: Pick<StartRolloutModel, 'action' | 'rebootPolicy'>;
    want: boolean;
  }[] = [
    {
      name: 'install without reboot',
      m: { action: 'install', rebootPolicy: 'never' },
      want: false,
    },
    {
      name: 'install with reboot if required',
      m: { action: 'install', rebootPolicy: 'if_required' },
      want: true,
    },
    {
      name: 'install with reboot always',
      m: { action: 'install', rebootPolicy: 'always' },
      want: true,
    },
    {
      name: 'restart unit ignores the policy',
      m: { action: 'restart', rebootPolicy: 'always' },
      want: false,
    },
    { name: 'reboot', m: { action: 'reboot', rebootPolicy: 'never' }, want: true },
  ];
  for (const c of cases) {
    it(c.name, () => expect(modelRebootsServers(c.m)).toBe(c.want));
  }
});

describe('rebootDelayError', () => {
  const cases: { value: string; ok: boolean }[] = [
    { value: '0', ok: true },
    { value: '5', ok: true },
    { value: '3600', ok: true },
    { value: '4', ok: false },
    { value: '3601', ok: false },
    { value: '', ok: false },
    { value: 'x', ok: false },
  ];
  for (const c of cases) {
    it(`"${c.value}" is ${c.ok ? 'valid' : 'invalid'}`, () => {
      expect(rebootDelayError(c.value, 3600) === undefined).toBe(c.ok);
    });
  }
  it('names the allowed range', () => {
    expect(rebootDelayError('2', 3600)).toBe(S.verzoegerungBereich(3600));
  });
});

describe('restartUnitError', () => {
  const cases: { value: string; want: string | undefined }[] = [
    { value: 'nginx.service', want: undefined },
    { value: ' docker.socket ', want: undefined },
    { value: '', want: S.dienstFehlt },
    { value: 'nginx', want: TEXTE.rollouts.strategie.unitUngueltig('nginx') },
    { value: 'a;b.service', want: TEXTE.rollouts.strategie.unitUngueltig('a;b.service') },
  ];
  for (const c of cases) {
    it(`"${c.value}"`, () => expect(restartUnitError(c.value, 256)).toBe(c.want));
  }
});

describe('toPlanView', () => {
  it('lists batches in order and separates skipped servers', () => {
    const plan = testRollout({
      warnings: ['2 servers offline'],
      batches: [
        batch(1, [
          testStep({
            index: 2,
            batch: 1,
            serverId: 'srv-3',
            serverName: 'web-03',
            status: RolloutStepStatus.PENDING,
          }),
        ]),
        batch(0, [
          testStep({
            index: 1,
            batch: 0,
            serverId: 'srv-2',
            serverName: 'web-02',
            status: RolloutStepStatus.PENDING,
          }),
          testStep({
            index: 0,
            batch: 0,
            serverId: 'srv-1',
            serverName: 'web-01',
            status: RolloutStepStatus.PENDING,
          }),
          testStep({
            index: 3,
            batch: 0,
            serverId: 'srv-4',
            serverName: '',
            status: RolloutStepStatus.SKIPPED,
            message: 'in maintenance',
          }),
        ]),
      ],
    });
    expect(toPlanView(plan)).toEqual({
      batches: [
        { number: 1, servers: ['web-01', 'web-02'] },
        { number: 2, servers: ['web-03'] },
      ],
      skipped: [{ server: 'srv-4', reason: 'in maintenance' }],
      servers: 3,
      warnings: ['2 servers offline'],
    });
  });

  it('drops batches that only hold skipped servers', () => {
    const plan = testRollout({
      batches: [
        batch(0, [testStep({ status: RolloutStepStatus.SKIPPED, message: 'm' })]),
        batch(1, [testStep({ serverName: 'web-02', status: RolloutStepStatus.PENDING })]),
      ],
    });
    const view = toPlanView(plan);
    expect(view.batches).toEqual([{ number: 1, servers: ['web-02'] }]);
    expect(view.skipped).toHaveLength(1);
  });
});
