import { signal, type Resource } from '@angular/core';
import { create } from '@bufbuild/protobuf';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { ServerSchema, type Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { capabilityState, mayRequest, type CapabilityState } from './capability-state';

/** A minimal resource stand-in with the given value or error. */
function fakeResource(value: Server | undefined, error?: Error): Resource<Server | undefined> {
  const v = signal(value);
  return {
    value: v,
    hasValue: () => value !== undefined && !error,
    error: () => error,
    isLoading: () => value === undefined && !error,
    status: () => (error ? 'error' : value === undefined ? 'loading' : 'resolved'),
  } as unknown as Resource<Server | undefined>;
}

const withCaps = (services?: boolean) =>
  create(ServerSchema, {
    id: 'srv-1',
    capabilities:
      services === undefined ? undefined : create(CapabilitiesSchema, { services, packages: true }),
  });

describe('capabilityState', () => {
  const cases: {
    name: string;
    server: Server | undefined;
    error?: Error;
    want: CapabilityState;
    may: boolean;
  }[] = [
    { name: 'still loading', server: undefined, want: 'pending', may: false },
    { name: 'load failed', server: undefined, error: new Error('x'), want: 'unknown', may: true },
    { name: 'never connected', server: withCaps(undefined), want: 'unknown', may: true },
    { name: 'capability on', server: withCaps(true), want: 'enabled', may: true },
    { name: 'capability off', server: withCaps(false), want: 'disabled', may: false },
  ];
  for (const c of cases) {
    it(c.name, () => {
      const state = capabilityState(fakeResource(c.server, c.error), 'services');
      expect(state).toBe(c.want);
      expect(mayRequest(state)).toBe(c.may);
    });
  }
});
