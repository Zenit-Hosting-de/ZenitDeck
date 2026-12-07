import type { Page } from '@playwright/test';
import { ConnectFailure, type ConnectHandler } from './connect-mock';
import { SERVER as BASE_SERVER, USER } from './services-mock';

/** The test server; its agent announces the capability "containers". */
const SERVER = { ...BASE_SERVER, capabilities: { services: true, containers: true } };

/**
 * Mock data and handlers for the containers and Compose e2e tests
 * (ContainerService, ComposeService) on top of connect-mock.ts. Messages
 * are in the proto3 JSON form (64-bit integers as strings).
 */

const created = new Date(Date.now() - 3 * 3600_000).toISOString();

export function container(
  id: string,
  name: string,
  image: string,
  state: string,
  extra: Record<string, unknown> = {},
) {
  return {
    id,
    name,
    image,
    state,
    status: state === 'running' ? 'Up 3 hours' : 'Exited (0) 1 hour ago',
    createdAt: created,
    ports:
      state === 'running'
        ? [{ ip: '0.0.0.0', privatePort: 80, publicPort: 8080, protocol: 'tcp' }]
        : [],
    ...extra,
  };
}

/** Requests the handlers received, for assertions. */
export interface ContainersCalls {
  actions: { method: string; body: Record<string, unknown> }[];
}

export function newContainersCalls(): ContainersCalls {
  return { actions: [] };
}

const STACK = {
  id: 'st-1',
  name: 'shop',
  description: 'Webshop',
  composeYaml: 'services:\n  web:\n    image: nginx:1.27\n',
  envKeys: ['DB_PASSWORD'],
  targetServerIds: ['srv-1'],
  privileged: false,
  version: 3,
  createdBy: 'admin',
  updatedBy: 'admin',
  createdAt: '2026-12-01T08:00:00Z',
  updatedAt: '2026-12-06T08:00:00Z',
};

/** Handlers for auth, servers, ContainerService and ComposeService. */
export function containersHandlers(
  calls: ContainersCalls,
  user = USER,
): Record<string, ConnectHandler> {
  let signedIn = false;
  const containers = [
    container('aaa111aaa111', 'web', 'nginx:1.27', 'running', {
      composeProject: 'shop',
      composeService: 'web',
    }),
    container('bbb222bbb222', 'db', 'postgres:17', 'exited'),
  ];
  let deployPolls = 0;
  const record = (method: string) => (body: unknown) => {
    calls.actions.push({ method, body: body as Record<string, unknown> });
  };
  return {
    'AuthService/Me': () =>
      signedIn ? { user } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      signedIn = true;
      return { user };
    },
    'ServerService/ListServers': () => ({
      servers: [SERVER, { ...SERVER, id: 'srv-2', name: 'web-02' }],
    }),
    'ServerService/GetServer': () => ({ server: SERVER }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'ContainerService/GetRuntime': () => ({
      connected: true,
      runtime: {
        kind: 'docker',
        version: '27.3.1',
        apiVersion: '1.47',
        composeAvailable: true,
        composeVersion: '2.30.3',
        os: 'linux',
        arch: 'amd64',
      },
    }),
    'ContainerService/ListContainers': () => ({ containers }),
    'ContainerService/InspectContainer': (body) => {
      const id = (body as { containerId: string }).containerId;
      const c = containers.find((x) => x.id === id);
      return c
        ? {
            details: {
              container: c,
              command: ['nginx', '-g', 'daemon off;'],
              envKeys: ['PATH', 'SECRET_TOKEN'],
              mounts: [
                { type: 'volume', source: 'web-data', destination: '/usr/share/nginx/html' },
              ],
              networks: ['shop_default'],
              restartPolicy: 'unless-stopped',
            },
          }
        : new ConnectFailure('not_found', 'no such container', 404);
    },
    'ContainerService/StopContainer': (body) => {
      record('StopContainer')(body);
      const c = containers.find((x) => x.id === (body as { containerId: string }).containerId);
      if (c) {
        c.state = 'exited';
        c.status = 'Exited (0) 1 second ago';
      }
      return { container: c };
    },
    'ContainerService/StartContainer': (body) => {
      record('StartContainer')(body);
      return {
        container: containers.find((x) => x.id === (body as { containerId: string }).containerId),
      };
    },
    'ContainerService/RemoveContainer': (body) => {
      record('RemoveContainer')(body);
      const i = containers.findIndex((x) => x.id === (body as { containerId: string }).containerId);
      if (i >= 0) {
        containers.splice(i, 1);
      }
      return {};
    },
    'ContainerService/CreateContainerStreamTicket': (body) => {
      record('CreateContainerStreamTicket')(body);
      const kind = (body as { kind: string }).kind;
      return {
        ticket: 'tkt',
        path: kind === 'CONTAINER_STREAM_KIND_EXEC' ? '/ws/containers/exec' : '/ws/containers/logs',
      };
    },
    'ContainerService/ListImages': () => ({
      images: [
        {
          id: 'sha256:' + 'ab'.repeat(32),
          repoTags: ['nginx:1.27'],
          sizeBytes: '190000000',
          createdAt: created,
          containers: 1,
        },
      ],
    }),
    'ContainerService/PullImage': (body) => {
      record('PullImage')(body);
      return { output: '1.27: Pulling from library/nginx\nStatus: Downloaded newer image' };
    },
    'ContainerService/ListVolumes': () => ({
      volumes: [
        {
          name: 'web-data',
          driver: 'local',
          mountpoint: '/var/lib/docker/volumes/web-data/_data',
          sizeBytes: '-1',
          refCount: 1,
        },
      ],
    }),
    'ContainerService/ListNetworks': () => ({
      networks: [
        {
          id: 'n1',
          name: 'bridge',
          driver: 'bridge',
          scope: 'local',
          subnets: ['172.17.0.0/16'],
          containers: 1,
        },
      ],
    }),
    'ComposeService/ListStacks': () => ({ stacks: [STACK] }),
    'ComposeService/GetStack': () => ({ stack: STACK, deployments: [] }),
    'ComposeService/CreateStack': (body) => {
      record('CreateStack')(body);
      return {
        stack: {
          ...STACK,
          id: 'st-2',
          name: (body as { name: string }).name,
          version: 1,
          envKeys: [],
        },
      };
    },
    'ComposeService/UpdateStack': (body) => {
      record('UpdateStack')(body);
      return { stack: { ...STACK, version: STACK.version + 1 } };
    },
    'ComposeService/DeployStack': (body) => {
      record('DeployStack')(body);
      deployPolls = 0;
      const ids = (body as { serverIds: string[] }).serverIds;
      return {
        jobIds: ids.map((id) => `job-${id}`),
        deployments: ids.map((id) => ({
          id: `d-${id}`,
          stackId: 'st-1',
          stackName: 'shop',
          serverId: id,
          state: 'pending',
          jobId: `job-${id}`,
          stackVersion: 3,
        })),
      };
    },
    'ComposeService/ListDeployments': () => {
      deployPolls++;
      const done = deployPolls > 1;
      return {
        deployments: calls.actions.some((a) => a.method === 'DeployStack')
          ? [
              {
                id: 'd-srv-1',
                stackId: 'st-1',
                stackName: 'shop',
                serverId: 'srv-1',
                state: done ? 'deployed' : 'deploying',
                jobId: 'job-srv-1',
                stackVersion: 3,
                lastDeployedAt: new Date().toISOString(),
                deployedBy: 'admin',
              },
            ]
          : [],
      };
    },
  };
}

/** Mocks `/ws/containers/logs`: sends two log lines with timestamps and stays open. */
export async function mockLogSocket(page: Page): Promise<string[]> {
  const urls: string[] = [];
  await page.routeWebSocket(/\/ws\/containers\/logs/, (ws) => {
    urls.push(ws.url());
    ws.send(
      Buffer.from(
        '2026-12-07T12:00:00Z GET / 200\n2026-12-07T12:00:01Z [error] upstream timed out\n',
      ),
    );
  });
  return urls;
}
