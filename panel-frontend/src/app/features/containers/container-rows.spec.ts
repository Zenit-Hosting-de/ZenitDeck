import { create } from '@bufbuild/protobuf';
import { describe, expect, it } from 'vitest';
import { ContainerPortSchema } from '../../../gen/zenitdeck/api/v1/containers_pb';
import {
  filterContainerRows,
  formatPorts,
  opsFor,
  parseCommand,
  shortId,
  sortContainerRows,
  stateView,
  toContainerRows,
  toImageRows,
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
