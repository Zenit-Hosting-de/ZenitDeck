import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  CephOsdOp,
  ClusterPluginService,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { settle, typeInto } from '../clusters/spec-helpers';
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
