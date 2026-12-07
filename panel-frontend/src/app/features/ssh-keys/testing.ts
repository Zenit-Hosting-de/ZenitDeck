import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  SSHKeyAssignmentSchema,
  SSHKeySchema,
  type SSHKey,
  type SSHKeyAssignment,
} from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { toTargetMessage, type KeyTarget } from './ssh-keys-api';

type Fields<T> = Partial<Omit<T, '$typeName'>>;

/** An ed25519 public key (base64 part) whose key bytes are all 0x07. */
export const ED25519_B64 = 'AAAAC3NzaC1lZDI1NTE5AAAAIAcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcH';
/** OpenSSH SHA256 fingerprint of {@link ED25519_B64}. */
export const ED25519_FP = 'SHA256:gNSIRW+2Iyiuvsdp/bgjy38bvWHw6wQm3tuoXrl3WjQ';
/** An ecdsa-sha2-nistp256 public key (base64 part). */
export const ECDSA_B64 =
  'AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQ=';

/** SSH wire-format blob of length-prefixed strings, base64 encoded. */
export function sshBlob(...parts: (string | Uint8Array)[]): string {
  const chunks: number[] = [];
  for (const part of parts) {
    const bytes = typeof part === 'string' ? new TextEncoder().encode(part) : part;
    chunks.push(
      (bytes.length >>> 24) & 0xff,
      (bytes.length >>> 16) & 0xff,
      (bytes.length >>> 8) & 0xff,
      bytes.length & 0xff,
      ...bytes,
    );
  }
  return btoa(String.fromCharCode(...chunks));
}

/** An ssh-rsa public key with a modulus of `bits` bits. */
export function rsaKey(bits: number): string {
  const n = new Uint8Array(bits / 8 + 1).fill(0x11);
  n[0] = 0;
  n[1] = 0x91;
  return sshBlob('ssh-rsa', new Uint8Array([1, 0, 1]), n);
}

/** A library key for tests. */
export function testKey(overrides: Fields<SSHKey> = {}): SSHKey {
  return create(SSHKeySchema, {
    id: 'key-1',
    name: 'ada-laptop',
    ownerUserId: 'u1',
    ownerUsername: 'ada',
    type: 'ssh-ed25519',
    publicKey: `ssh-ed25519 ${ED25519_B64}`,
    fingerprint: ED25519_FP,
    comment: 'ada@laptop',
    bits: 256,
    assignmentCount: 1,
    createdBy: 'admin',
    createdAt: timestampFromDate(new Date('2026-12-01T10:00:00Z')),
    ...overrides,
  });
}

/** An assignment for tests. */
export function testAssignment(
  overrides: Fields<SSHKeyAssignment> = {},
  target: KeyTarget = { kind: 'server', id: 'srv-1' },
): SSHKeyAssignment {
  return create(SSHKeyAssignmentSchema, {
    keyId: 'key-1',
    keyName: 'ada-laptop',
    fingerprint: ED25519_FP,
    target: toTargetMessage(target),
    targetName: 'web-01',
    unixUser: 'deploy',
    createdBy: 'admin',
    createdAt: timestampFromDate(new Date('2026-12-02T10:00:00Z')),
    ...overrides,
  });
}
