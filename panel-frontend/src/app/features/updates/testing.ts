import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  JobEventKind,
  JobEventSchema,
  JobSchema,
  JobState,
  PackageUpdateSchema,
  ServerUpdatesSchema,
  type Job,
  type JobEvent,
  type PackageUpdate,
  type ServerUpdates,
} from '../../../gen/zenitdeck/api/v1/updates_pb';

type Fields<T> = Partial<Omit<T, '$typeName'>>;

/** A package update for tests; `overrides` replaces top-level fields. */
export function testUpdate(overrides: Fields<PackageUpdate> = {}): PackageUpdate {
  return create(PackageUpdateSchema, {
    name: 'openssl',
    arch: 'amd64',
    currentVersion: '3.0.11-1',
    newVersion: '3.0.13-1',
    origin: 'bookworm-security',
    security: true,
    severity: 'high',
    ...overrides,
  });
}

/** The update state of a server for tests. */
export function testServerUpdates(overrides: Fields<ServerUpdates> = {}): ServerUpdates {
  const updates = overrides.updates ?? [
    testUpdate(),
    testUpdate({
      name: 'curl',
      currentVersion: '7.88.1-10',
      newVersion: '7.88.1-11',
      origin: 'bookworm',
      security: false,
      severity: '',
    }),
    testUpdate({
      name: 'linux-image-amd64',
      currentVersion: '6.1.0-18',
      newVersion: '6.1.0-20',
      severity: 'critical',
    }),
  ];
  return create(ServerUpdatesSchema, {
    serverId: 'srv-1',
    serverName: 'web-01',
    connected: true,
    manager: 'apt',
    updates,
    securityCount: updates.filter((u) => u.security).length,
    totalCount: updates.length,
    rebootRequired: false,
    rebootReasons: [],
    refreshedAt: timestampFromDate(new Date('2026-12-07T11:55:00Z')),
    securityInfoAvailable: true,
    ...overrides,
  });
}

/** A job for tests. */
export function testJob(overrides: Fields<Job> = {}): Job {
  return create(JobSchema, {
    id: 'job-1',
    kind: 'updates.refresh',
    state: JobState.RUNNING,
    targetKind: 'server',
    targetId: 'srv-1',
    createdBy: 'admin',
    createdAt: timestampFromDate(new Date('2026-12-07T12:00:00Z')),
    attempts: 1,
    maxAttempts: 1,
    percent: -1,
    ...overrides,
  });
}

/** A job event with sequence number `seq`, `seq` seconds after 12:00 UTC. */
export function testEvent(seq: number, overrides: Fields<JobEvent> = {}): JobEvent {
  return create(JobEventSchema, {
    jobId: 'job-1',
    seq: BigInt(seq),
    time: timestampFromDate(new Date(Date.UTC(2026, 11, 7, 12, 0, seq))),
    kind: JobEventKind.LOG,
    state: JobState.RUNNING,
    message: `line ${seq}`,
    percent: -1,
    ...overrides,
  });
}
