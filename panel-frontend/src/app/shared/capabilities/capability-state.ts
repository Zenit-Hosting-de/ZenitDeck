import type { Resource } from '@angular/core';
import type { Capabilities } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';

/** The boolean capabilities an agent announces (its local policy, SECURITY 4.3). */
export type CapabilityFlag = {
  [K in keyof Capabilities]-?: Capabilities[K] extends boolean ? K : never;
}[keyof Capabilities];

/**
 * What the panel knows about one capability of a server:
 * - `pending`: the server is still loading, nothing may be requested yet;
 * - `enabled`: the agent announced the capability;
 * - `disabled`: the agent announced its capabilities without this one, so
 *   every request would be rejected by the local agent policy;
 * - `unknown`: no capabilities known (agent never connected, or the server
 *   could not be loaded); the page behaves as if the capability were on and
 *   the agent decides.
 */
export type CapabilityState = 'pending' | 'enabled' | 'disabled' | 'unknown';

/** The state of `flag` for the server held by `server`. */
export function capabilityState(
  server: Resource<Server | undefined>,
  flag: CapabilityFlag,
): CapabilityState {
  if (server.hasValue()) {
    const caps = server.value()?.capabilities;
    if (!caps) {
      return 'unknown';
    }
    return caps[flag] ? 'enabled' : 'disabled';
  }
  return server.error() ? 'unknown' : 'pending';
}

/** True if requests for the capability may be sent (`enabled` or `unknown`). */
export function mayRequest(state: CapabilityState): boolean {
  return state === 'enabled' || state === 'unknown';
}
