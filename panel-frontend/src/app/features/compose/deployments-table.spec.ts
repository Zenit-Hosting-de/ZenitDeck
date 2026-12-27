import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  ComposeDeploymentSchema,
  type ComposeDeployment,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { TEXTE } from '../../i18n/texte';
import { DeploymentsTable } from './deployments-table';

const T = TEXTE.compose.deployments;

function makeDeployment(overrides: Partial<Omit<ComposeDeployment, '$typeName'>> = {}): ComposeDeployment {
  return create(ComposeDeploymentSchema, {
    id: 'dep-1',
    stackId: 'stack-1',
    stackName: 'web',
    serverId: 'srv-1',
    state: 'deployed',
    stackVersion: 2,
    deployedBy: 'ada',
    error: '',
    lastDeployedAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
    ...overrides,
  });
}

function setup(options: {
  deployments?: ComposeDeployment[];
  serverNames?: Map<string, string>;
  stackVersions?: Map<string, number>;
  showStack?: boolean;
  canStop?: boolean;
  busy?: string;
} = {}) {
  TestBed.configureTestingModule({});
  const fixture = TestBed.createComponent(DeploymentsTable);
  fixture.componentRef.setInput('deployments', options.deployments ?? []);
  if (options.serverNames) {
    fixture.componentRef.setInput('serverNames', options.serverNames);
  }
  if (options.stackVersions) {
    fixture.componentRef.setInput('stackVersions', options.stackVersions);
  }
  if (options.showStack !== undefined) {
    fixture.componentRef.setInput('showStack', options.showStack);
  }
  if (options.canStop !== undefined) {
    fixture.componentRef.setInput('canStop', options.canStop);
  }
  if (options.busy !== undefined) {
    fixture.componentRef.setInput('busy', options.busy);
  }
  const stopped: ComposeDeployment[] = [];
  fixture.componentInstance.stop.subscribe((d) => stopped.push(d));
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, stopped };
}

describe('DeploymentsTable', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('renders empty state when there are no deployments', () => {
    const { el } = setup({ deployments: [] });
    expect(el.textContent).toContain(T.leer);
    expect(el.querySelector('table')).toBeNull();
  });

  it('sorts rows by stackName then serverId and renders fallbacks and formatting', () => {
    const { el } = setup({
      deployments: [
        makeDeployment({
          id: 'd-b',
          stackId: 's-b',
          stackName: 'proxy',
          serverId: 'srv-2',
          stackVersion: 0,
          deployedBy: '',
          lastDeployedAt: undefined,
          error: 'timeout',
          state: 'failed',
        }),
        makeDeployment({
          id: 'd-a2',
          stackId: 's-a',
          stackName: 'api',
          serverId: 'srv-2',
          lastDeployedAt: timestampFromDate(new Date(0)),
          state: 'pending',
        }),
        makeDeployment({
          id: 'd-a1',
          stackId: 's-a',
          stackName: 'api',
          serverId: 'srv-1',
          state: 'deployed',
        }),
        makeDeployment({
          id: 'd-noid',
          stackId: 'fallback-stack',
          stackName: '',
          serverId: 'srv-3',
          state: 'custom-state',
        }),
      ],
      serverNames: new Map([['srv-1', 'web-01']]),
    });

    const rows = [...el.querySelectorAll('tbody tr')];
    expect(rows.map((r) => r.querySelector('td')?.textContent?.trim())).toEqual([
      'fallback-stack',
      'api',
      'api',
      'proxy',
    ]);
    expect(rows[0].textContent).toContain('srv-3');
    expect(rows[0].textContent).toContain('custom-state');
    expect(rows[1].textContent).toContain('web-01');
    expect(rows[1].textContent).toContain(T.zustaende['deployed']);
    expect(rows[1].textContent).toContain('v2');
    expect(rows[1].textContent).toContain('ada');
    expect(rows[1].textContent).not.toContain('–');
    expect(rows[2].textContent).toContain('–');
    expect(rows[3].textContent).toContain('timeout');
    expect(rows[3].querySelectorAll('td')[3].textContent?.trim()).toBe('–');
    expect(rows[3].querySelectorAll('td')[5].textContent?.trim()).toBe('–');
  });

  it('flags only deployed rows with an older positive stackVersion as outdated', () => {
    const { el } = setup({
      deployments: [
        makeDeployment({ id: 'd1', stackName: 'a-old', serverId: 's1', stackVersion: 1, state: 'deployed' }),
        makeDeployment({ id: 'd2', stackName: 'b-cur', serverId: 's1', stackVersion: 3, state: 'deployed' }),
        makeDeployment({ id: 'd3', stackName: 'c-fail', serverId: 's1', stackVersion: 1, state: 'failed' }),
        makeDeployment({ id: 'd4', stackName: 'd-zero', serverId: 's1', stackVersion: 0, state: 'deployed' }),
      ],
      stackVersions: new Map([['stack-1', 3]]),
    });

    const rows = [...el.querySelectorAll('tbody tr')];
    expect(rows[0].textContent).toContain(T.veraltet);
    expect(rows[1].textContent).not.toContain(T.veraltet);
    expect(rows[2].textContent).not.toContain(T.veraltet);
    expect(rows[3].textContent).not.toContain(T.veraltet);
  });

  it('hides the stack column when showStack is false', () => {
    const { el } = setup({
      deployments: [makeDeployment()],
      showStack: false,
    });

    const headers = [...el.querySelectorAll('thead th')].map((th) => th.textContent?.trim());
    expect(headers).not.toContain(T.spalten.stack);
    expect(headers[0]).toBe(T.spalten.server);
  });

  it('hides actions column and stop buttons when canStop is false', () => {
    const { el } = setup({
      deployments: [makeDeployment({ state: 'deployed' })],
      canStop: false,
    });

    expect(el.querySelector('button')).toBeNull();
    expect(el.textContent).not.toContain(T.spalten.aktionen);
  });

  it('shows stop button only for deployed and failed rows when canStop is true', () => {
    const states = ['deployed', 'failed', 'pending', 'deploying', 'stopping', 'stopped'];
    const { el } = setup({
      deployments: states.map((state, idx) =>
        makeDeployment({ id: `d-${idx}`, stackName: `${idx}-${state}`, serverId: 'srv-1', state }),
      ),
      serverNames: new Map([['srv-1', 'web-01']]),
      canStop: true,
    });

    const buttons = [...el.querySelectorAll('tbody button')];
    expect(buttons).toHaveLength(2);
    expect(buttons.map((b) => b.getAttribute('aria-label'))).toEqual([
      T.stoppen('0-deployed', 'web-01'),
      T.stoppen('1-failed', 'web-01'),
    ]);
  });

  it('emits the clicked deployment and reflects busy loading state', () => {
    const d1 = makeDeployment({ id: 'd1', stackName: 'alpha', serverId: 'srv-1', state: 'deployed' });
    const d2 = makeDeployment({ id: 'd2', stackName: 'beta', serverId: 'srv-2', state: 'failed' });
    const { el, stopped } = setup({
      deployments: [d1, d2],
      canStop: true,
      busy: 'd2',
    });

    const buttons = [...el.querySelectorAll<HTMLButtonElement>('tbody button')];
    expect(buttons[0].getAttribute('aria-busy')).not.toBe('true');
    expect(buttons[1].disabled || buttons[1].getAttribute('aria-busy') === 'true').toBe(true);

    buttons[0].click();
    expect(stopped).toEqual([d1]);
  });
});
