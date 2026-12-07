import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  ContainerImageSchema,
  ContainerPortSchema,
  ContainerSchema,
  type Container,
  type ContainerImage,
} from '../../../gen/zenitdeck/api/v1/containers_pb';

/** A container for tests; `overrides` replaces top-level fields. */
export function testContainer(overrides: Partial<Omit<Container, '$typeName'>> = {}): Container {
  return create(ContainerSchema, {
    id: 'a1b2c3d4e5f6a7b8c9d0',
    name: 'web',
    image: 'nginx:1.27',
    state: 'running',
    status: 'Up 2 hours',
    createdAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
    ports: [
      create(ContainerPortSchema, {
        ip: '0.0.0.0',
        privatePort: 80,
        publicPort: 8080,
        protocol: 'tcp',
      }),
    ],
    ...overrides,
  });
}

/** An image for tests. */
export function testImage(
  overrides: Partial<Omit<ContainerImage, '$typeName'>> = {},
): ContainerImage {
  return create(ContainerImageSchema, {
    id: 'sha256:' + 'ab'.repeat(32),
    repoTags: ['nginx:1.27'],
    sizeBytes: 190_000_000n,
    createdAt: timestampFromDate(new Date('2026-11-01T10:00:00Z')),
    containers: 1,
    ...overrides,
  });
}
