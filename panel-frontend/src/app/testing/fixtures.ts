import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  CapabilitiesSchema,
  InventorySchema,
  NetworkInterfaceSchema,
} from '../../gen/zenitdeck/agent/v1/agent_pb';
import {
  DiskUsageSchema,
  MetricSampleSchema,
  NetCountersSchema,
  type MetricSample,
} from '../../gen/zenitdeck/agent/v1/metrics_pb';
import { Role, UserSchema, type User } from '../../gen/zenitdeck/api/v1/auth_pb';
import { ServerSchema, ServerStatus, type Server } from '../../gen/zenitdeck/api/v1/server_pb';

/** A user with the given role, for tests. */
export function testUser(role: Role = Role.ADMIN): User {
  return create(UserSchema, { id: 'u1', username: 'admin', displayName: 'Ada Admin', role });
}

/** A fully populated server, for tests; `overrides` replaces top-level fields. */
export function testServer(overrides: Partial<Omit<Server, '$typeName'>> = {}): Server {
  return create(ServerSchema, {
    id: 'srv-1',
    name: 'web-01',
    status: ServerStatus.ONLINE,
    labels: { env: 'prod', rolle: 'web' },
    agentVersion: '0.1.0',
    lastSeenAt: timestampFromDate(new Date('2026-12-07T11:59:00Z')),
    createdAt: timestampFromDate(new Date('2026-12-01T08:00:00Z')),
    inventory: create(InventorySchema, {
      hostname: 'web-01.example',
      machineId: 'abc123',
      osId: 'debian',
      osName: 'Debian GNU/Linux',
      osVersion: '13',
      kernel: '6.12.0-1-amd64',
      arch: 'amd64',
      cpuCount: 4,
      cpuModel: 'AMD EPYC',
      memoryTotalBytes: 8n * 1024n ** 3n,
      interfaces: [
        create(NetworkInterfaceSchema, { name: 'eth0', mac: '52:54:00:00:00:01', addresses: ['10.0.0.5/24'] }),
      ],
    }),
    capabilities: create(CapabilitiesSchema, { terminal: true, packageManager: 'apt', fileRoots: ['/etc'] }),
    ...overrides,
  });
}

/** A metric sample at `time`, for tests; `overrides` replaces top-level fields. */
export function testSample(
  time: Date = new Date('2026-12-07T11:59:30Z'),
  overrides: Partial<Omit<MetricSample, '$typeName'>> = {},
): MetricSample {
  return create(MetricSampleSchema, {
    time: timestampFromDate(time),
    cpuPercent: 42.5,
    load1: 0.52,
    load5: 0.4,
    load15: 0.31,
    memTotalBytes: 8n * 1024n ** 3n,
    memUsedBytes: 2n * 1024n ** 3n,
    swapTotalBytes: 0n,
    swapUsedBytes: 0n,
    disks: [
      create(DiskUsageSchema, { mountpoint: '/', device: '/dev/vda1', fstype: 'ext4', totalBytes: 100n, usedBytes: 50n }),
      create(DiskUsageSchema, { mountpoint: '/var', device: '/dev/vdb1', fstype: 'xfs', totalBytes: 100n, usedBytes: 90n }),
    ],
    net: [
      create(NetCountersSchema, { interface: 'eth0', rxBytesPerSec: 1024, txBytesPerSec: 512 }),
      create(NetCountersSchema, { interface: 'eth1', rxBytesPerSec: 1024, txBytesPerSec: 0 }),
    ],
    uptimeSeconds: 3n * 86400n + 4n * 3600n,
    processCount: 123,
    ...overrides,
  });
}
