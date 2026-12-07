import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  JournalEntrySchema,
  UnitSchema,
  type JournalEntry,
  type Unit,
} from '../../../gen/zenitdeck/agent/v1/services_pb';

/** A unit for tests; `overrides` replaces top-level fields. */
export function testUnit(overrides: Partial<Omit<Unit, '$typeName'>> = {}): Unit {
  return create(UnitSchema, {
    name: 'nginx.service',
    description: 'A high performance web server',
    loadState: 'loaded',
    activeState: 'active',
    subState: 'running',
    unitFileState: 'enabled',
    mainPid: 812,
    since: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
    ...overrides,
  });
}

/** A journal entry with cursor `c<n>` at `base + n` seconds, for tests. */
export function testEntry(
  n: number,
  overrides: Partial<Omit<JournalEntry, '$typeName'>> = {},
  base = new Date('2026-12-07T12:00:00Z'),
): JournalEntry {
  return create(JournalEntrySchema, {
    time: timestampFromDate(new Date(base.getTime() + n * 1000)),
    priority: 6,
    unit: 'nginx.service',
    identifier: 'nginx',
    message: `line ${n}`,
    pid: 812n,
    cursor: `c${n}`,
    ...overrides,
  });
}
