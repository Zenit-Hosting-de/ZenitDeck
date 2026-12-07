import { create } from '@bufbuild/protobuf';
import {
  RolloutActionSchema,
  RolloutStatus,
  RolloutStepStatus,
  RolloutTargetSchema,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { InstallMode, RebootPolicy } from '../../../gen/zenitdeck/api/v1/updates_pb';
import {
  actionText,
  isFinalRollout,
  rebootsServers,
  rolloutClusterId,
  rolloutControls,
  rolloutKindText,
  rolloutName,
  rolloutProgress,
  rolloutStatusView,
  stepStatusView,
  strategyText,
  targetText,
  toStepRow,
} from './rollout-view';
import { testRollout, testStep } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

describe('rolloutStatusView', () => {
  it.each([
    [RolloutStatus.PENDING, 'neutral', T.status.wartet],
    [RolloutStatus.RUNNING, 'info', T.status.laeuft],
    [RolloutStatus.PAUSED, 'warning', T.status.pausiert],
    [RolloutStatus.PAUSED_ON_FAILURE, 'danger', T.status.angehalten],
    [RolloutStatus.SUCCEEDED, 'success', T.status.erfolgreich],
    [RolloutStatus.FAILED, 'danger', T.status.fehlgeschlagen],
    [RolloutStatus.ABORTED, 'neutral', T.status.abgebrochen],
    [RolloutStatus.UNSPECIFIED, 'neutral', T.status.unbekannt],
  ])('%s', (status, badge, text) => {
    expect(rolloutStatusView(status)).toEqual({ badge, text });
  });
});

describe('stepStatusView', () => {
  it.each([
    [RolloutStepStatus.PENDING, 'neutral'],
    [RolloutStepStatus.RUNNING, 'info'],
    [RolloutStepStatus.SUCCEEDED, 'success'],
    [RolloutStepStatus.FAILED, 'danger'],
    [RolloutStepStatus.SKIPPED, 'warning'],
    [RolloutStepStatus.ABORTED, 'neutral'],
  ])('%s', (status, badge) => {
    expect(stepStatusView(status).badge).toBe(badge);
  });
});

describe('rolloutControls', () => {
  it.each([
    { status: RolloutStatus.PENDING, want: { pause: true, resume: false, abort: true } },
    { status: RolloutStatus.RUNNING, want: { pause: true, resume: false, abort: true } },
    { status: RolloutStatus.PAUSED, want: { pause: false, resume: true, abort: true } },
    { status: RolloutStatus.PAUSED_ON_FAILURE, want: { pause: false, resume: true, abort: true } },
    { status: RolloutStatus.SUCCEEDED, want: { pause: false, resume: false, abort: false } },
    { status: RolloutStatus.ABORTED, want: { pause: false, resume: false, abort: false } },
    { status: RolloutStatus.UNSPECIFIED, want: { pause: false, resume: false, abort: false } },
  ])('$status', ({ status, want }) => {
    expect(rolloutControls(status)).toEqual(want);
  });

  it('knows the final states', () => {
    expect(isFinalRollout(RolloutStatus.FAILED)).toBe(true);
    expect(isFinalRollout(RolloutStatus.PAUSED_ON_FAILURE)).toBe(false);
  });
});

const action = (value: Parameters<typeof create<typeof RolloutActionSchema>>[1]) =>
  create(RolloutActionSchema, value);

describe('actionText and rebootsServers', () => {
  it.each([
    {
      name: 'all updates with reboot if required',
      action: action({
        action: {
          case: 'installUpdates',
          value: { mode: InstallMode.ALL, rebootPolicy: RebootPolicy.IF_REQUIRED },
        },
      }),
      text: `${T.aktion.updatesAlle}, ${T.aktion.mitNeustartWennNoetig}`,
      reboot: true,
    },
    {
      name: 'security updates without reboot',
      action: action({
        action: {
          case: 'installUpdates',
          value: { mode: InstallMode.SECURITY, rebootPolicy: RebootPolicy.NEVER },
        },
      }),
      text: T.aktion.updatesSicherheit,
      reboot: false,
    },
    {
      name: 'selected packages',
      action: action({
        action: {
          case: 'installUpdates',
          value: { mode: InstallMode.NAMES, names: ['a', 'b'], rebootPolicy: RebootPolicy.ALWAYS },
        },
      }),
      text: `${T.aktion.updatesAuswahl(2)}, ${T.aktion.mitNeustartImmer}`,
      reboot: true,
    },
    {
      name: 'restart unit',
      action: action({ action: { case: 'restartUnit', value: { unit: 'nginx.service' } } }),
      text: T.aktion.dienstNeustart('nginx.service'),
      reboot: false,
    },
    {
      name: 'reconcile',
      action: action({ action: { case: 'reconcile', value: { clusterId: 'c', itemIds: ['i'] } } }),
      text: T.aktion.angleichen(1),
      reboot: false,
    },
    {
      name: 'reboot',
      action: action({ action: { case: 'reboot', value: {} } }),
      text: T.aktion.neustart,
      reboot: true,
    },
    {
      name: 'playbook',
      action: action({ action: { case: 'playbook', value: { runId: 'run-1' } } }),
      text: T.aktion.playbook,
      reboot: false,
    },
    { name: 'none', action: undefined, text: T.aktion.unbekannt, reboot: false },
  ])('$name', ({ action: a, text, reboot }) => {
    expect(actionText(a)).toBe(text);
    expect(rebootsServers(a)).toBe(reboot);
  });
});

describe('targetText', () => {
  it.each([
    {
      target: create(RolloutTargetSchema, {
        target: { case: 'cluster', value: { clusterId: 'c', roles: ['web', 'db'] } },
      }),
      want: T.ziel.clusterRollen('web, db'),
    },
    {
      target: create(RolloutTargetSchema, {
        target: { case: 'servers', value: { serverIds: ['a', 'b', 'c'] } },
      }),
      want: T.ziel.server(3),
    },
    {
      target: create(RolloutTargetSchema, {
        target: { case: 'labels', value: { match: { env: 'prod' } } },
      }),
      want: T.ziel.labels('env=prod'),
    },
    { target: undefined, want: T.ziel.unbekannt },
  ])('$want', ({ target, want }) => {
    expect(targetText(target)).toBe(want);
  });
});

describe('rollout helpers', () => {
  it('names, kinds, cluster and strategy', () => {
    const r = testRollout();
    expect(rolloutName(r)).toBe('web angleichen');
    expect(rolloutName({ id: 'abcdef123456', name: ' ' })).toBe(T.ohneName('abcdef123456'));
    expect(rolloutKindText('cluster.reconcile')).toBe(T.art['angleichen']);
    expect(rolloutKindText('rollout')).toBe(T.art['rollout']);
    expect(rolloutClusterId(testRollout({ clusterId: '' }))).toBe('c1');
    expect(strategyText(r)).toBe(T.strategieText(T.batchGroesse(1), 0, T.sekunden(30)));
  });

  it('computes the progress', () => {
    const p = rolloutProgress(
      testRollout({ stepsTotal: 4, stepsSucceeded: 1, stepsFailed: 1, stepsSkipped: 1 }),
    );
    expect(p).toMatchObject({ done: 3, total: 4, failed: 1, percent: 75 });
    expect(rolloutProgress(testRollout({ stepsTotal: 0, stepsSucceeded: 0 })).percent).toBe(0);
  });

  it('prepares a step row', () => {
    const row = toStepRow(testStep(), new Date('2026-12-07T13:00:00Z'), 'de-DE');
    expect(row.status.text).toBe(T.schritt.erfolgreich);
    expect(row.healthy).toBe(true);
    expect(row.timeText).toContain('(1 min)');
    const failed = toStepRow(
      testStep({ status: RolloutStepStatus.FAILED, error: 'apt failed', health: undefined }),
      new Date(),
      'de-DE',
    );
    expect(failed).toMatchObject({ failed: true, message: 'apt failed', healthy: undefined });
  });
});
