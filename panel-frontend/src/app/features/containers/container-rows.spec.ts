import { create } from '@bufbuild/protobuf';
import { describe, expect, it } from 'vitest';
import {
  ContainerNetworkSchema,
  ContainerPortSchema,
  ContainerVolumeSchema,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import {
  filterContainerRows,
  formatPorts,
  opsFor,
  parseCommand,
  replaceContainer,
  shortId,
  sortContainerRows,
  stateView,
  toContainerRows,
  toImageRows,
  toNetworkRows,
  toVolumeRows,
  validImageRef,
  type ContainerOp,
} from './container-rows';
import { DEFAULT_CONTAINERS_SETTINGS } from './containers-settings';
import { testContainer, testImage } from './testing';

const NOW = new Date('2026-12-07T12:00:00Z');
const port = (privatePort: number, publicPort = 0, ip = '', protocol = 'tcp') =>
  create(ContainerPortSchema, { privatePort, publicPort, ip, protocol });

describe('stateView', () => {
  const cases: [string, string, string][] = [
    ['running', 'Läuft', 'success'],
    ['exited', 'Beendet', 'neutral'],
    ['restarting', 'Startet neu', 'warning'],
    ['dead', 'Tot', 'danger'],
    ['RUNNING', 'Läuft', 'success'],
    ['weird', 'weird', 'neutral'],
    ['', 'Unbekannt', 'neutral'],
  ];
  for (const [state, text, badge] of cases) {
    it(`maps "${state}"`, () => expect(stateView(state)).toEqual({ text, badge }));
  }
});

describe('opsFor', () => {
  const cases: [string, ContainerOp[]][] = [
    ['running', ['restart', 'stop', 'remove']],
    ['restarting', ['restart', 'stop', 'remove']],
    ['paused', ['stop', 'remove']],
    ['exited', ['start', 'remove']],
    ['created', ['start', 'remove']],
    ['removing', []],
  ];
  for (const [state, ops] of cases) {
    it(state, () => expect(opsFor(state)).toEqual(ops));
  }
});

describe('formatPorts', () => {
  const cases: [string, ReturnType<typeof port>[], string][] = [
    ['empty', [], ''],
    ['published', [port(80, 8080, '0.0.0.0')], '0.0.0.0:8080→80/tcp'],
    [
      'ipv4 and ipv6 deduplicated',
      [port(80, 8080, '0.0.0.0'), port(80, 8080, '::')],
      '0.0.0.0:8080→80/tcp',
    ],
    ['exposed only', [port(443)], '443/tcp'],
    ['sorted and udp', [port(53, 0, '', 'udp'), port(22, 2222)], '2222→22/tcp, 53/udp'],
  ];
  for (const [name, ports, want] of cases) {
    it(name, () => expect(formatPorts(ports)).toBe(want));
  }
});

describe('container rows', () => {
  const rows = toContainerRows(
    [
      testContainer({ id: 'aaa111', name: 'web', image: 'nginx:1.27', state: 'running' }),
      testContainer({
        id: 'bbb222',
        name: 'db',
        image: 'postgres:17',
        state: 'exited',
        composeProject: 'shop',
        composeService: 'db',
      }),
      testContainer({ id: 'ccc333', name: 'cache', image: 'redis:7', state: 'dead' }),
    ],
    NOW,
    'de-DE',
  );

  it('converts', () => {
    expect(rows[1].compose).toBe('shop/db');
    expect(rows[0].ports).toBe('0.0.0.0:8080→80/tcp');
    expect(rows[0].ops).toContain('stop');
  });

  const filters: [string, string[]][] = [
    ['', ['web', 'db', 'cache']],
    ['NGINX', ['web']],
    ['shop', ['db']],
    ['nope', []],
  ];
  for (const [q, names] of filters) {
    it(`filters "${q}"`, () =>
      expect(filterContainerRows(rows, q).map((r) => r.name)).toEqual(names));
  }

  it('sorts by name, state and image', () => {
    expect(sortContainerRows(rows, null).map((r) => r.name)).toEqual(['cache', 'db', 'web']);
    expect(sortContainerRows(rows, { key: 'state', direction: 'asc' }).map((r) => r.name)).toEqual([
      'cache',
      'db',
      'web',
    ]);
    expect(sortContainerRows(rows, { key: 'image', direction: 'desc' }).map((r) => r.name)).toEqual(
      ['cache', 'db', 'web'],
    );
  });
});

describe('images', () => {
  it('labels dangling images and counts usage', () => {
    const rows = toImageRows(
      [
        testImage(),
        testImage({ id: 'sha256:' + 'cd'.repeat(32), repoTags: ['<none>:<none>'], containers: 0 }),
      ],
      NOW,
      'de-DE',
    );
    const dangling = rows.find((r) => r.shortId === 'cdcdcdcdcdcd');
    expect(dangling?.tags).toEqual(['<ohne Tag>']);
    expect(dangling?.unused).toBe(true);
    expect(dangling?.label).toBe('cdcdcdcdcdcd');
  });
  it('shortens ids', () => expect(shortId('sha256:0123456789abcdef')).toBe('0123456789ab'));
});

describe('parseCommand', () => {
  const pattern = new RegExp(DEFAULT_CONTAINERS_SETTINGS.exec.argumentPattern);
  const cases: [string, string[] | undefined][] = [
    ['/bin/sh', ['/bin/sh']],
    ['  /bin/bash   -l ', ['/bin/bash', '-l']],
    ['', undefined],
    ['sh -c "rm -rf /"', undefined],
    ['ls; rm', undefined],
    ['echo $(id)', undefined],
  ];
  for (const [text, want] of cases) {
    it(JSON.stringify(text), () => expect(parseCommand(text, pattern, 4)).toEqual(want));
  }
  it('limits the number of arguments', () =>
    expect(parseCommand('a b c d e', pattern, 4)).toBeUndefined());
});

describe('validImageRef', () => {
  const p = DEFAULT_CONTAINERS_SETTINGS.patterns;
  const re = new RegExp(p.imageRef);
  const cases: [string, boolean][] = [
    ['nginx', true],
    ['nginx:1.27', true],
    ['docker.io/library/nginx:1.27', true],
    ['registry.example.com:5000/team/app@sha256:' + 'a'.repeat(64), true],
    ['Nginx', false],
    ['nginx:1.27; rm -rf /', false],
    ['--help', false],
    ['', false],
  ];
  for (const [ref, ok] of cases) {
    it(JSON.stringify(ref), () => expect(validImageRef(ref, re, p.imageRefMaxLength)).toBe(ok));
  }
});

describe('volumes, networks, and container helpers', () => {
  it('converts and sorts volume rows with unknown size/refCount fallbacks', () => {
    const rows = toVolumeRows(
      [
        create(ContainerVolumeSchema, { name: 'zeta', driver: 'local', sizeBytes: 1024n, refCount: 2 }),
        create(ContainerVolumeSchema, { name: 'alpha', driver: 'local', sizeBytes: -1n, refCount: -1 }),
      ],
      NOW,
      'de-DE',
    );
    expect(rows.map((r) => r.name)).toEqual(['alpha', 'zeta']);
    expect(rows[0].size).toBe('–');
    expect(rows[0].refs).toBe('–');
    expect(rows[0].created).toBe('');
    expect(rows[1].refs).toBe('2');
  });

  it('converts and sorts network rows with empty subnet and negative container count fallbacks', () => {
    const rows = toNetworkRows([
      create(ContainerNetworkSchema, {
        id: 'n2',
        name: 'pub',
        driver: 'bridge',
        scope: 'local',
        subnets: ['10.0.0.0/24', 'fd00::/64'],
        containers: 4,
        internal: false,
      }),
      create(ContainerNetworkSchema, {
        id: 'n1',
        name: 'back',
        driver: 'bridge',
        scope: 'local',
        subnets: [],
        containers: -1,
        internal: true,
      }),
    ]);
    expect(rows.map((r) => r.name)).toEqual(['back', 'pub']);
    expect(rows[0].subnets).toBe('–');
    expect(rows[0].containers).toBe('–');
    expect(rows[0].internal).toBe(true);
    expect(rows[1].subnets).toBe('10.0.0.0/24, fd00::/64');
  });

  it('replaces a container in place while keeping list order', () => {
    const a = testContainer({ id: 'a', name: 'first', state: 'running' });
    const b = testContainer({ id: 'b', name: 'second', state: 'exited' });
    const updated = testContainer({ id: 'a', name: 'first', state: 'exited' });
    expect(replaceContainer([a, b], updated)).toEqual([updated, b]);
  });

  it('handles empty container name, empty ports, missing createdAt, and created sorting', () => {
    const rows = toContainerRows(
      [
        testContainer({ id: '0123456789abcdef', name: '', ports: [], createdAt: undefined }),
        testContainer({ id: 'fedcba9876543210', name: 'newer', ports: [port(80, 0, '', '')] }),
      ],
      NOW,
      'de-DE',
    );
    expect(rows[0].name).toBe('0123456789ab');
    expect(rows[0].ports).toBe('–');
    expect(rows[0].createdText).toBe('');
    expect(rows[1].ports).toBe('80/tcp');
    expect(sortContainerRows(rows, { key: 'created', direction: 'desc' }).map((r) => r.name)).toEqual([
      'newer',
      '0123456789ab',
    ]);
  });
});
