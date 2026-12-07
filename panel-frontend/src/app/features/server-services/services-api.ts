import { Injectable, inject } from '@angular/core';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import type { JournalEntry, Unit, UnitOperation } from '../../../gen/zenitdeck/agent/v1/services_pb';
import {
  ServiceUnitService,
  type FollowJournalResponse,
} from '../../../gen/zenitdeck/api/v1/services_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Filter shared by journal queries and the live follow. */
export interface JournalFilter {
  readonly serverId: string;
  /** Unit to filter on; empty for all units. */
  readonly unit: string;
  /** Only entries with priority <= maxPriority (0 emerg .. 7 debug); `undefined` for all. */
  readonly maxPriority?: number;
  /** Case-insensitive plain substring filter on the message. */
  readonly grep: string;
}

/** Parameters of {@link ServicesApi.queryJournal}. */
export interface JournalQueryParams extends JournalFilter {
  readonly since?: Date;
  readonly until?: Date;
  /** Maximum number of entries; 0 lets the panel choose. */
  readonly limit: number;
  /** Continue after this cursor (forward in time). */
  readonly cursor?: string;
  readonly bootCurrent?: boolean;
}

/** Result of {@link ServicesApi.queryJournal}. */
export interface JournalPage {
  /** Entries oldest first. */
  readonly entries: JournalEntry[];
  readonly nextCursor: string;
  /** True if entries were cut off by the limit (without cursor: older entries exist). */
  readonly truncated: boolean;
}

/** Options of {@link ServicesApi.followJournal}. */
export interface FollowOptions {
  readonly signal?: AbortSignal;
  /** Called once the panel answered with response headers, i.e. the stream is open. */
  readonly onOpen?: () => void;
}

/** Typed access to `zenitdeck.api.v1.ServiceUnitService`. */
@Injectable({ providedIn: 'root' })
export class ServicesApi {
  private readonly client = createClient(ServiceUnitService, inject(CONNECT_TRANSPORT));

  /** Loaded units of a server; `patterns` and `states` narrow the list on the agent. */
  async listUnits(
    serverId: string,
    filter: { patterns?: readonly string[]; states?: readonly string[] } = {},
    signal?: AbortSignal,
  ): Promise<Unit[]> {
    const res = await this.client.listUnits(
      { serverId, patterns: [...(filter.patterns ?? [])], states: [...(filter.states ?? [])] },
      { signal },
    );
    return res.units;
  }

  /** Details of one unit (with memory, CPU time and restarts). */
  async getUnit(serverId: string, unit: string, signal?: AbortSignal): Promise<Unit | undefined> {
    const res = await this.client.getUnit({ serverId, unit }, { signal });
    return res.unit;
  }

  /** Runs a unit operation and returns the unit status afterwards. */
  async controlUnit(serverId: string, unit: string, op: UnitOperation): Promise<Unit | undefined> {
    const res = await this.client.controlUnit({ serverId, unit, op });
    return res.unit;
  }

  /** Reads a bounded range of journal entries. */
  async queryJournal(params: JournalQueryParams, signal?: AbortSignal): Promise<JournalPage> {
    const res = await this.client.queryJournal(
      {
        serverId: params.serverId,
        unit: params.unit,
        since: params.since ? timestampFromDate(params.since) : undefined,
        until: params.until ? timestampFromDate(params.until) : undefined,
        limit: params.limit,
        maxPriority: params.maxPriority,
        grep: params.grep,
        cursor: params.cursor ?? '',
        bootCurrent: params.bootCurrent ?? false,
      },
      { signal },
    );
    return { entries: res.entries, nextCursor: res.nextCursor, truncated: res.truncated };
  }

  /**
   * Streams new journal entries, starting with up to `backlog` past entries.
   * Ends when the panel closes the stream or `options.signal` aborts.
   */
  followJournal(
    filter: JournalFilter,
    backlog: number,
    options: FollowOptions = {},
  ): AsyncIterable<FollowJournalResponse> {
    return this.client.followJournal(
      {
        serverId: filter.serverId,
        unit: filter.unit,
        maxPriority: filter.maxPriority,
        grep: filter.grep,
        backlog,
      },
      { signal: options.signal, onHeader: () => options.onOpen?.() },
    );
  }
}
