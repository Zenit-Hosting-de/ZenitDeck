import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import {
  CephOsdOp,
  ClusterPluginService,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { ClusterPluginsApi } from './cluster-plugins-api';
import { OsdActionDialog, type OsdActionData } from './osd-action-dialog';
import { PatroniSwitchoverDialog, type PatroniSwitchoverData } from './patroni-switchover-dialog';
import { RedisFailoverDialog, type RedisFailoverData } from './redis-failover-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.clusterPlugins;

interface Options {
  fail?: ConnectError;
}

async function setup(component: unknown, data: unknown, options: Options = {}) {
  const calls: Record<string, unknown>[] = [];
  const answer = (kind: string, req: object) => {
    calls.push({ kind, ...req });
    if (options.fail) {
      throw options.fail;
    }
    return { message: `${kind} ok`, auditId: 'audit-1' };
  };
  const transport = createRouterTransport((router) =>
    router.service(ClusterPluginService, {
      cephOsdAction: (req) =>
        answer('osd', { clusterId: req.clusterId, osdId: req.osdId, op: req.op, confirmName: req.confirmName }),
      patroniSwitchover: (req) =>
        answer('patroni', {
          clusterId: req.clusterId,
          candidate: req.candidate,
          failover: req.failover,
          confirmName: req.confirmName,
        }),
      redisFailover: (req) =>
        answer('redis', { clusterId: req.clusterId, masterName: req.masterName, confirmName: req.confirmName }),
    }),
  );
  const ref = { close: vi.fn() };
  const stepUp = { run: vi.fn(<R>(fn: () => Promise<R>) => fn()) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: StepUp, useValue: stepUp },
    ],
  });
  const fixture = TestBed.createComponent(component as never);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const input = <E extends HTMLElement = HTMLInputElement>(id: string) => el.querySelector<E>(`#${id}`)!;
  const fill = async (id: string, value: string) => {
    typeInto(input(id), value);
    await settle(fixture);
  };
  const submit = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture, 8);
  };
  return { fixture, el, ref, stepUp, calls, input, fill, submit };
}

describe('OsdActionDialog', () => {
  const data = (op: CephOsdOp, isOut = false): OsdActionData => ({
    clusterId: 'c1',
    osdId: 3,
    osdName: 'osd.3',
    op,
    isOut,
  });

  it.each([
    ['out', CephOsdOp.OUT],
    ['in', CephOsdOp.IN],
  ])('%s runs after a plain confirmation', async (_n, op) => {
    const { calls, ref, el, submit } = await setup(OsdActionDialog, data(op));
    expect(el.querySelector('#osd-purge-name')).toBeNull();
    await submit();
    expect(calls).toEqual([{ kind: 'osd', clusterId: 'c1', osdId: 3, op, confirmName: '' }]);
    expect(ref.close).toHaveBeenCalledWith({ message: 'osd ok', auditId: 'audit-1' });
  });

  it('purge is blocked while the OSD is in', async () => {
    const { calls, el, submit } = await setup(OsdActionDialog, data(CephOsdOp.PURGE, false));
    expect(el.querySelector('[data-testid="osd-not-out"]')).not.toBeNull();
    expect(el.querySelector<HTMLButtonElement>('[data-testid="osd-action-confirm"]')!.disabled).toBe(true);
    await submit();
    expect(calls).toHaveLength(0);
  });

  it.each([
    ['missing name', '', T.ceph.purgeDialog.nameFehlt],
    ['wrong name', 'osd.4', T.ceph.purgeDialog.nameFalsch],
  ])('purge rejects %s', async (_n, name, message) => {
    const { calls, el, fill, submit, stepUp } = await setup(OsdActionDialog, data(CephOsdOp.PURGE, true));
    await fill('osd-purge-name', name);
    await submit();
    expect(el.textContent).toContain(message);
    expect(stepUp.run).not.toHaveBeenCalled();
    expect(calls).toHaveLength(0);
  });

  it('purge sends the typed name through StepUp', async () => {
    const { calls, ref, fill, submit, stepUp } = await setup(OsdActionDialog, data(CephOsdOp.PURGE, true));
    await fill('osd-purge-name', ' osd.3 ');
    await submit();
    expect(stepUp.run).toHaveBeenCalled();
    expect(calls).toEqual([{ kind: 'osd', clusterId: 'c1', osdId: 3, op: CephOsdOp.PURGE, confirmName: 'osd.3' }]);
    expect(ref.close).toHaveBeenCalled();
  });

  it('purge stays open when the second factor is canceled', async () => {
    const { calls, ref, el, fill, submit, stepUp } = await setup(OsdActionDialog, data(CephOsdOp.PURGE, true));
    stepUp.run.mockImplementation(() => Promise.reject(new StepUpCanceledError()));
    await fill('osd-purge-name', 'osd.3');
    await submit();
    expect(calls).toHaveLength(0);
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="osd-action-error"]')).toBeNull();
  });

  it('shows a panel error and stays open', async () => {
    const { ref, el, submit } = await setup(OsdActionDialog, data(CephOsdOp.OUT), {
      fail: new ConnectError('osd.3 is not safe to destroy', Code.FailedPrecondition),
    });
    await submit();
    expect(el.querySelector('[data-testid="osd-action-error"]')?.textContent).toContain('not safe to destroy');
    expect(ref.close).not.toHaveBeenCalled();
  });
});

describe('PatroniSwitchoverDialog', () => {
  const data = (over: Partial<PatroniSwitchoverData> = {}): PatroniSwitchoverData => ({
    clusterId: 'c1',
    clusterName: 'pg-prod',
    candidates: ['pg1', 'pg3', 'bad name!'],
    hasLeader: true,
    ...over,
  });

  it('only offers valid candidates', async () => {
    const { input } = await setup(PatroniSwitchoverDialog, data());
    const options = [...input<HTMLSelectElement>('patroni-candidate').options].map((o) => o.value);
    expect(options).toEqual(['', 'pg1', 'pg3']);
  });

  it('needs the cluster name', async () => {
    const { calls, el, fill, submit } = await setup(PatroniSwitchoverDialog, data());
    await fill('patroni-confirm', 'pg-pro');
    await submit();
    expect(el.textContent).toContain(T.patroni.dialog.nameFalsch);
    expect(calls).toHaveLength(0);
  });

  it('runs a switchover with automatic candidate', async () => {
    const { calls, ref, fill, submit } = await setup(PatroniSwitchoverDialog, data());
    await fill('patroni-confirm', 'pg-prod');
    await submit();
    expect(calls).toEqual([{ kind: 'patroni', clusterId: 'c1', candidate: '', failover: false, confirmName: 'pg-prod' }]);
    expect(ref.close).toHaveBeenCalled();
  });

  it('a failover needs a candidate', async () => {
    const { calls, el, fill, submit } = await setup(PatroniSwitchoverDialog, data({ hasLeader: false }));
    const kinds = [...el.querySelectorAll<HTMLOptionElement>('#patroni-kind option')].map((o) => o.value);
    expect(kinds).toEqual(['failover']);
    await fill('patroni-confirm', 'pg-prod');
    await submit();
    expect(el.textContent).toContain(T.patroni.dialog.kandidatFehlt);
    expect(calls).toHaveLength(0);
    await fill('patroni-candidate', 'pg3');
    await submit();
    expect(calls).toEqual([{ kind: 'patroni', clusterId: 'c1', candidate: 'pg3', failover: true, confirmName: 'pg-prod' }]);
  });
});

async function setupWithRealStepUp(
  component: unknown,
  data: unknown,
  options: {
    failSequence: (ConnectError | Error | null)[];
    stepUpResult?: boolean | undefined;
  },
) {
  let attempt = 0;
  const answer = (kind: string, req: object) => {
    const idx = Math.min(attempt, options.failSequence.length - 1);
    const err = options.failSequence[idx];
    attempt++;
    if (err) {
      throw err;
    }
    return { message: `${kind} ok`, auditId: `audit-${attempt}`, ...req };
  };
  const transport = createRouterTransport((router) =>
    router.service(ClusterPluginService, {
      cephOsdAction: (req) => answer('osd', { clusterId: req.clusterId }),
      patroniSwitchover: (req) => answer('patroni', { clusterId: req.clusterId }),
      redisFailover: (req) => answer('redis', { clusterId: req.clusterId }),
    }),
  );
  const ref = { close: vi.fn() };
  const zDialog = { open: vi.fn(() => ({ closed: of(options.stepUpResult) })) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: ZDialog, useValue: zDialog },
    ],
  });
  const fixture = TestBed.createComponent(component as never);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const fill = async (id: string, value: string) => {
    typeInto(el.querySelector<HTMLInputElement | HTMLSelectElement>(`#${id}`)!, value);
    await settle(fixture);
  };
  const submit = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture, 10);
  };
  return { fixture, el, ref, zDialog, fill, submit, attempts: () => attempt };
}

describe('OsdActionDialog (extra coverage)', () => {
  const data = (op: CephOsdOp, isOut = false): OsdActionData => ({
    clusterId: 'c1',
    osdId: 3,
    osdName: 'osd.3',
    op,
    isOut,
  });

  it('closes without a result when clicking cancel', async () => {
    const { el, ref } = await setup(OsdActionDialog, data(CephOsdOp.OUT));
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });

  it('renders the danger button for OUT and primary button for IN', async () => {
    const out = await setup(OsdActionDialog, data(CephOsdOp.OUT));
    expect(out.el.querySelector('[data-testid="osd-action-confirm"]')?.className).toContain('danger');
    TestBed.resetTestingModule();
    const inn = await setup(OsdActionDialog, data(CephOsdOp.IN));
    expect(inn.el.querySelector('[data-testid="osd-action-confirm"]')?.className).toContain('primary');
  });

  it('shows a network error without detail line and clears it on a subsequent successful submit', async () => {
    const transport = createRouterTransport((router) =>
      router.service(ClusterPluginService, {
        cephOsdAction: () => ({ message: 'osd.3 out', auditId: 'a-ok' }),
      }),
    );
    const ref = { close: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: DIALOG_DATA, useValue: data(CephOsdOp.OUT) },
        { provide: DialogRef, useValue: ref },
      ],
    });
    const api = TestBed.inject(ClusterPluginsApi);
    vi.spyOn(api, 'cephOsd').mockRejectedValueOnce(new TypeError('Failed to fetch'));

    const fixture = TestBed.createComponent(OsdActionDialog);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture, 8);
    expect(el.querySelector('[data-testid="osd-action-error"]')?.textContent).toContain(TEXTE.fehler.netzwerk);
    expect(el.querySelector('[data-testid="osd-action-error"] .mono-sm')).toBeNull();

    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture, 8);
    expect(el.querySelector('[data-testid="osd-action-error"]')).toBeNull();
    expect(ref.close).toHaveBeenCalledWith({ message: 'osd.3 out', auditId: 'a-ok' });
  });

  it('runs real StepUp MFA challenge on purge and retries once after verification', async () => {
    const { zDialog, ref, fill, submit, attempts } = await setupWithRealStepUp(
      OsdActionDialog,
      data(CephOsdOp.PURGE, true),
      {
        failSequence: [new ConnectError('fresh second factor required', Code.PermissionDenied), null],
        stepUpResult: true,
      },
    );
    await fill('osd-purge-name', 'osd.3');
    await submit();
    expect(zDialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(attempts()).toBe(2);
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ message: 'osd ok', auditId: 'audit-2' }));
  });

  it('suppresses error and skips retry when real StepUp MFA prompt is canceled', async () => {
    const { zDialog, ref, el, fill, submit, attempts } = await setupWithRealStepUp(
      OsdActionDialog,
      data(CephOsdOp.PURGE, true),
      {
        failSequence: [new ConnectError('fresh second factor required', Code.PermissionDenied)],
        stepUpResult: undefined,
      },
    );
    await fill('osd-purge-name', 'osd.3');
    await submit();
    expect(zDialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(attempts()).toBe(1);
    expect(el.querySelector('[data-testid="osd-action-error"]')).toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('shows the error when the retry after real StepUp verification fails', async () => {
    const { zDialog, ref, el, fill, submit, attempts } = await setupWithRealStepUp(
      OsdActionDialog,
      data(CephOsdOp.PURGE, true),
      {
        failSequence: [
          new ConnectError('fresh second factor required', Code.PermissionDenied),
          new ConnectError('osd.3 is not safe to destroy', Code.FailedPrecondition),
        ],
        stepUpResult: true,
      },
    );
    await fill('osd-purge-name', 'osd.3');
    await submit();
    expect(zDialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(attempts()).toBe(2);
    expect(el.querySelector('[data-testid="osd-action-error"]')?.textContent).toContain('not safe to destroy');
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('ignores duplicate submits while an OSD action is in flight', async () => {
    const { fixture, el, ref } = await setup(OsdActionDialog, data(CephOsdOp.OUT));
    let resolveCall!: (res: { message: string; auditId: string }) => void;
    const spy = vi.spyOn(TestBed.inject(ClusterPluginsApi), 'cephOsd').mockImplementation(
      () => new Promise((resolve) => { resolveCall = resolve; }),
    );
    const formEl = el.querySelector('form')!;
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    expect(spy).toHaveBeenCalledTimes(1);
    resolveCall({ message: 'osd ok', auditId: 'audit-1' });
    await settle(fixture, 8);
    expect(ref.close).toHaveBeenCalledTimes(1);
  });
});

describe('PatroniSwitchoverDialog (extra coverage)', () => {
  const data = (over: Partial<PatroniSwitchoverData> = {}): PatroniSwitchoverData => ({
    clusterId: 'c1',
    clusterName: 'pg-prod',
    candidates: ['pg1', 'pg3', 'bad name!'],
    hasLeader: true,
    ...over,
  });

  it('rejects an empty cluster name and closes cleanly on cancel', async () => {
    const { calls, el, ref, submit } = await setup(PatroniSwitchoverDialog, data());
    await submit();
    expect(el.textContent).toContain(T.patroni.dialog.nameFehlt);
    expect(calls).toHaveLength(0);
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });

  it('switches copy and candidate requirements when toggling from switchover to failover', async () => {
    const { calls, el, fill, submit } = await setup(PatroniSwitchoverDialog, data());
    expect(el.textContent).toContain(T.patroni.dialog.titelSwitchover('pg-prod'));
    await fill('patroni-kind', 'failover');
    expect(el.textContent).toContain(T.patroni.dialog.titelFailover('pg-prod'));
    expect(el.textContent).toContain(T.patroni.dialog.textFailover);
    await fill('patroni-confirm', ' pg-prod ');
    await submit();
    expect(el.textContent).toContain(T.patroni.dialog.kandidatFehlt);
    expect(calls).toHaveLength(0);

    await fill('patroni-candidate', 'pg1');
    await submit();
    expect(calls).toEqual([
      { kind: 'patroni', clusterId: 'c1', candidate: 'pg1', failover: true, confirmName: 'pg-prod' },
    ]);
  });

  it('shows panel error details and suppresses error on StepUp cancel', async () => {
    const failed = await setup(PatroniSwitchoverDialog, data(), {
      fail: new ConnectError('switchover rejected', Code.FailedPrecondition),
    });
    await failed.fill('patroni-confirm', 'pg-prod');
    await failed.submit();
    expect(failed.el.querySelector('[data-testid="patroni-error"]')?.textContent).toContain('switchover rejected');
    expect(failed.ref.close).not.toHaveBeenCalled();

    TestBed.resetTestingModule();
    const mfa = await setupWithRealStepUp(PatroniSwitchoverDialog, data(), {
      failSequence: [new ConnectError('fresh second factor required', Code.PermissionDenied), null],
      stepUpResult: true,
    });
    await mfa.fill('patroni-confirm', 'pg-prod');
    await mfa.submit();
    expect(mfa.zDialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(mfa.attempts()).toBe(2);
    expect(mfa.ref.close).toHaveBeenCalled();

    TestBed.resetTestingModule();
    const canceled = await setupWithRealStepUp(PatroniSwitchoverDialog, data(), {
      failSequence: [new ConnectError('fresh second factor required', Code.PermissionDenied)],
      stepUpResult: false,
    });
    await canceled.fill('patroni-confirm', 'pg-prod');
    await canceled.submit();
    expect(canceled.attempts()).toBe(1);
    expect(canceled.el.querySelector('[data-testid="patroni-error"]')).toBeNull();
    expect(canceled.ref.close).not.toHaveBeenCalled();
  });

  it('ignores duplicate submits while a switchover is in flight', async () => {
    const { fixture, el, ref, fill } = await setup(PatroniSwitchoverDialog, data());
    let resolveCall!: (res: { message: string; auditId: string }) => void;
    const spy = vi.spyOn(TestBed.inject(ClusterPluginsApi), 'patroniSwitchover').mockImplementation(
      () => new Promise((resolve) => { resolveCall = resolve; }),
    );
    await fill('patroni-confirm', 'pg-prod');
    const formEl = el.querySelector('form')!;
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    expect(spy).toHaveBeenCalledTimes(1);
    resolveCall({ message: 'patroni ok', auditId: 'audit-1' });
    await settle(fixture, 8);
    expect(ref.close).toHaveBeenCalledTimes(1);
  });
});

describe('RedisFailoverDialog (extra coverage)', () => {
  const data: RedisFailoverData = { clusterId: 'c1', clusterName: 'cache', masterName: 'mymaster' };

  it('trims the confirmation name and closes on cancel', async () => {
    const { calls, el, ref, fill, submit } = await setup(RedisFailoverDialog, data);
    await fill('redis-confirm', '  cache  ');
    await submit();
    expect(calls).toEqual([{ kind: 'redis', clusterId: 'c1', masterName: 'mymaster', confirmName: 'cache' }]);
    expect(ref.close).toHaveBeenCalledWith({ message: 'redis ok', auditId: 'audit-1' });
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });

  it('runs real StepUp MFA retry and suppresses error on cancel', async () => {
    const retry = await setupWithRealStepUp(RedisFailoverDialog, data, {
      failSequence: [new ConnectError('fresh second factor required', Code.PermissionDenied), null],
      stepUpResult: true,
    });
    await retry.fill('redis-confirm', 'cache');
    await retry.submit();
    expect(retry.zDialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(retry.attempts()).toBe(2);
    expect(retry.ref.close).toHaveBeenCalled();

    TestBed.resetTestingModule();
    const canceled = await setupWithRealStepUp(RedisFailoverDialog, data, {
      failSequence: [new ConnectError('fresh second factor required', Code.PermissionDenied)],
      stepUpResult: undefined,
    });
    await canceled.fill('redis-confirm', 'cache');
    await canceled.submit();
    expect(canceled.attempts()).toBe(1);
    expect(canceled.el.querySelector('[data-testid="redis-error"]')).toBeNull();
    expect(canceled.ref.close).not.toHaveBeenCalled();
  });

  it('ignores duplicate submits while a Redis failover is in flight', async () => {
    const { fixture, el, ref, fill } = await setup(RedisFailoverDialog, data);
    let resolveCall!: (res: { message: string; auditId: string }) => void;
    const spy = vi.spyOn(TestBed.inject(ClusterPluginsApi), 'redisFailover').mockImplementation(
      () => new Promise((resolve) => { resolveCall = resolve; }),
    );
    await fill('redis-confirm', 'cache');
    const formEl = el.querySelector('form')!;
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    formEl.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    expect(spy).toHaveBeenCalledTimes(1);
    resolveCall({ message: 'redis ok', auditId: 'audit-1' });
    await settle(fixture, 8);
    expect(ref.close).toHaveBeenCalledTimes(1);
  });
});

describe('RedisFailoverDialog', () => {
  const data: RedisFailoverData = { clusterId: 'c1', clusterName: 'cache', masterName: 'mymaster' };

  it.each([
    ['empty', '', T.redis.dialog.nameFehlt],
    ['wrong', 'cach', T.redis.dialog.nameFalsch],
  ])('rejects an %s name', async (_n, name, message) => {
    const { calls, el, fill, submit } = await setup(RedisFailoverDialog, data);
    await fill('redis-confirm', name);
    await submit();
    expect(el.textContent).toContain(message);
    expect(calls).toHaveLength(0);
  });

  it('runs the failover', async () => {
    const { calls, ref, fill, submit } = await setup(RedisFailoverDialog, data);
    await fill('redis-confirm', 'cache');
    await submit();
    expect(calls).toEqual([{ kind: 'redis', clusterId: 'c1', masterName: 'mymaster', confirmName: 'cache' }]);
    expect(ref.close).toHaveBeenCalledWith({ message: 'redis ok', auditId: 'audit-1' });
  });

  it('shows a panel error', async () => {
    const { el, ref, fill, submit } = await setup(RedisFailoverDialog, data, {
      fail: new ConnectError('agent not connected', Code.Unavailable),
    });
    await fill('redis-confirm', 'cache');
    await submit();
    expect(el.querySelector('[data-testid="redis-error"]')?.textContent).toContain('agent not connected');
    expect(ref.close).not.toHaveBeenCalled();
  });
});
