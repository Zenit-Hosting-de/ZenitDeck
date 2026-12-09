import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';

/**
 * Agent versions as the panel and the agent compare them
 * (`panel/internal/updates/agentupdate.go`, `isAgentDowngrade`): a leading
 * "v" is ignored, everything else must be a strict semantic version
 * (MAJOR.MINOR.PATCH, optional pre-release and build metadata). Development
 * builds ("dev", commit hashes) have no order.
 */

/** A parsed semantic version. */
export interface SemVer {
  readonly major: number;
  readonly minor: number;
  readonly patch: number;
  /** Pre-release identifiers; empty for a release. */
  readonly pre: readonly string[];
}

const SEMVER =
  /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$/;

/** Version names the panel accepts as target (release directory names, `latest` excluded). */
export const AGENT_VERSION_PATTERN = /^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$/;

/** True if `value` is a valid explicit target version for UpdateAgents. */
export function isValidAgentVersion(value: string): boolean {
  return value !== 'latest' && AGENT_VERSION_PATTERN.test(value);
}

/** Parses a version; `undefined` for development builds and garbage. */
export function parseSemVer(version: string): SemVer | undefined {
  const m = SEMVER.exec(version.trim().replace(/^v/, ''));
  if (!m) {
    return undefined;
  }
  return {
    major: Number(m[1]),
    minor: Number(m[2]),
    patch: Number(m[3]),
    pre: m[4] ? m[4].split('.') : [],
  };
}

function comparePre(a: readonly string[], b: readonly string[]): number {
  if (a.length === 0 || b.length === 0) {
    // A release ranks above its pre-releases.
    return Math.sign(b.length - a.length);
  }
  for (let i = 0; i < Math.min(a.length, b.length); i++) {
    const x = a[i];
    const y = b[i];
    const xn = /^\d+$/.test(x);
    const yn = /^\d+$/.test(y);
    if (xn && yn) {
      const d = Number(x) - Number(y);
      if (d !== 0) {
        return Math.sign(d);
      }
    } else if (xn !== yn) {
      return xn ? -1 : 1;
    } else if (x !== y) {
      return x < y ? -1 : 1;
    }
  }
  return Math.sign(a.length - b.length);
}

/**
 * Compares two versions: negative if `a` is older, positive if newer, 0 if
 * equal in precedence; `undefined` if either has no semantic version.
 */
export function compareAgentVersions(a: string, b: string): number | undefined {
  const x = parseSemVer(a);
  const y = parseSemVer(b);
  if (!x || !y) {
    return undefined;
  }
  return (
    Math.sign(x.major - y.major) ||
    Math.sign(x.minor - y.minor) ||
    Math.sign(x.patch - y.patch) ||
    comparePre(x.pre, y.pre)
  );
}

/**
 * True if installing `target` over `current` is a downgrade, as the panel
 * decides it: nothing is a downgrade from a development build, but from a
 * release a target without a semantic version counts as one.
 */
export function isAgentDowngrade(current: string, target: string): boolean {
  if (!parseSemVer(current)) {
    return false;
  }
  if (!parseSemVer(target)) {
    return true;
  }
  return (compareAgentVersions(target, current) ?? 0) < 0;
}

/** The newest semantic version among `versions`; `undefined` if there is none. */
export function newestAgentVersion(versions: Iterable<string>): string | undefined {
  let newest: string | undefined;
  for (const v of versions) {
    if (!parseSemVer(v)) {
      continue;
    }
    if (newest === undefined || (compareAgentVersions(v, newest) ?? 0) > 0) {
      newest = v;
    }
  }
  return newest;
}

/**
 * Whether a newer agent than `version` is known:
 * - `newer`: another agent of the fleet already runs a newer release;
 * - `current`: no agent of the fleet runs a newer one;
 * - `unknown`: the version is empty or a development build, or the fleet is unknown.
 */
export type AgentFreshness = 'newer' | 'current' | 'unknown';

/** Freshness of `version` against the newest version of the fleet. */
export function agentFreshness(version: string, newest: string | undefined): AgentFreshness {
  if (!version || !newest) {
    return 'unknown';
  }
  const cmp = compareAgentVersions(version, newest);
  if (cmp === undefined) {
    return 'unknown';
  }
  return cmp < 0 ? 'newer' : 'current';
}

/** What the update UI shows about the agent of one server. */
export interface AgentInfo {
  readonly serverId: string;
  readonly name: string;
  /** Version from the agent's last Hello; empty if never connected. */
  readonly version: string;
  readonly online: boolean;
  /** False if the agent announced capabilities without `self_update`; true if unknown. */
  readonly selfUpdate: boolean;
  readonly freshness: AgentFreshness;
}

/** Agent information of a server against the newest version of the fleet. */
export function toAgentInfo(server: Server, newest: string | undefined): AgentInfo {
  return {
    serverId: server.id,
    name: server.name || server.id,
    version: server.agentVersion,
    online: server.status === ServerStatus.ONLINE,
    selfUpdate: server.capabilities ? server.capabilities.selfUpdate : true,
    freshness: agentFreshness(server.agentVersion, newest),
  };
}

/** Agent information per server id, compared with the newest agent among `servers`. */
export function agentInfoById(servers: readonly Server[]): ReadonlyMap<string, AgentInfo> {
  const newest = newestAgentVersion(servers.map((s) => s.agentVersion));
  return new Map(servers.map((s) => [s.id, toAgentInfo(s, newest)]));
}
