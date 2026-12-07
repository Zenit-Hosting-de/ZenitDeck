import {
  capEntries,
  lineDiff,
  logEntry,
  logPriority,
  objectIdentity,
  objectLabels,
  objectOwners,
  objectPhase,
  parseCommand,
  podContainers,
  specReplicas,
  splitLog,
  utf8Length,
} from './object-view';
import { podJson } from './testing';

describe('object helpers', () => {
  it('reads containers in the order main, init, ephemeral', () => {
    expect(podContainers(podJson())).toEqual([
      { name: 'app', kind: 'main' },
      { name: 'sidecar', kind: 'main' },
      { name: 'init', kind: 'init' },
    ]);
  });

  it.each([
    { json: '{"spec":{"replicas":3}}', expected: 3 },
    { json: '{"spec":{"replicas":"3"}}', expected: undefined },
    { json: '{}', expected: undefined },
    { json: 'not json', expected: undefined },
  ])('specReplicas($json) = $expected', ({ json, expected }) => {
    expect(specReplicas(json)).toBe(expected);
  });

  it('reads identity, labels, owners and phase', () => {
    const json = podJson();
    expect(objectIdentity(json)).toEqual({ uid: 'uid-web-1', kind: 'Pod' });
    expect(objectLabels(json)).toEqual(['app=web', 'tier=frontend']);
    expect(objectOwners(json)).toEqual(['ReplicaSet/web-6d4b']);
    expect(objectPhase(json)).toBe('Running');
    expect(objectPhase('[]')).toBe('');
  });
});

describe('lineDiff', () => {
  it('is empty for equal texts', () => {
    expect(lineDiff('a\nb\n', 'a\nb\n', 100)).toEqual({ text: '', truncated: false });
  });

  it('produces a unified diff with headers and hunks', () => {
    const before = ['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j'].join('\n');
    const after = ['a', 'b', 'c', 'D', 'e', 'f', 'g', 'h', 'i', 'j', 'k'].join('\n');
    const { text, truncated } = lineDiff(before, after, 100, { before: 'alt', after: 'neu' });
    expect(truncated).toBe(false);
    const lines = text.split('\n');
    expect(lines.slice(0, 2)).toEqual(['--- alt', '+++ neu']);
    expect(lines).toContain('-d');
    expect(lines).toContain('+D');
    expect(lines).toContain('+k');
    expect(lines.filter((l) => l.startsWith('@@'))).toHaveLength(2);
    expect(lines[2]).toBe('@@ -1,7 +1,7 @@');
  });

  it('falls back to a line-by-line comparison past maxLines', () => {
    const { text, truncated } = lineDiff('a\nb\nc', 'a\nx\nc', 2);
    expect(truncated).toBe(true);
    expect(text).toContain('-b');
    expect(text).toContain('+x');
  });
});

describe('logs', () => {
  it.each([
    { line: 'level=error msg="boom"', priority: 3 },
    { line: 'panic: runtime error', priority: 3 },
    { line: 'WARN disk almost full', priority: 4 },
    { line: 'GET /healthz 200', priority: 6 },
    { line: 'errors=0 handled', priority: 6 },
  ])('logPriority("$line") = $priority', ({ line, priority }) => {
    expect(logPriority(line)).toBe(priority);
  });

  it('splits chunks into lines and keeps the incomplete rest', () => {
    const first = splitLog('', '2026-12-07T10:00:00.5Z hello\nwor', 'app', 0);
    expect(first.entries).toHaveLength(1);
    expect(first.entries[0].message).toBe('hello');
    expect(first.entries[0].time?.toISOString()).toBe('2026-12-07T10:00:00.500Z');
    expect(first.entries[0].unit).toBe('app');
    expect(first.rest).toBe('wor');
    const second = splitLog(first.rest, 'ld\r\n', 'app', 1);
    expect(second.entries.map((e) => e.message)).toEqual(['world']);
    expect(second.entries[0].id).toBe('l1');
    expect(second.rest).toBe('');
  });

  it('keeps lines without timestamp as they are', () => {
    expect(logEntry('plain line', 'c', 7)).toEqual({
      id: 'l7',
      time: undefined,
      priority: 6,
      unit: 'c',
      message: 'plain line',
    });
  });

  it('caps entries at the newest', () => {
    const e = (i: number) => logEntry(String(i), 'c', i);
    expect(capEntries([e(1), e(2)], [e(3), e(4)], 3).map((x) => x.message)).toEqual([
      '2',
      '3',
      '4',
    ]);
  });
});

describe('parseCommand', () => {
  const pattern = /^[A-Za-z0-9_./=:,@+-]{1,256}$/;
  it.each([
    { text: '/bin/sh', expected: ['/bin/sh'] },
    { text: '  /bin/bash   -l ', expected: ['/bin/bash', '-l'] },
    { text: 'sh -c "rm -rf"', expected: undefined },
    { text: 'ls;id', expected: undefined },
    { text: '', expected: undefined },
    { text: 'a b c d', expected: undefined },
  ])('"$text" -> $expected', ({ text, expected }) => {
    expect(parseCommand(text, pattern, 3)).toEqual(expected);
  });

  it('counts UTF-8 bytes', () => {
    expect(utf8Length('äb')).toBe(3);
  });
});
