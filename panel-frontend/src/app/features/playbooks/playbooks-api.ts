import { Injectable, inject } from '@angular/core';
import { create } from '@bufbuild/protobuf';
import { createClient } from '@connectrpc/connect';
import {
  RolloutTargetSchema,
  type RolloutStrategy,
  type RolloutTarget,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import {
  PlaybookService,
  type Playbook,
  type PlaybookPlan,
  type PlaybookRun,
} from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Playbook list with the JSON schema of a definition. */
export interface PlaybookList {
  readonly playbooks: Playbook[];
  readonly schemaJson: string;
}

/** Typed access to `zenitdeck.api.v1.PlaybookService`. */
@Injectable({ providedIn: 'root' })
export class PlaybooksApi {
  private readonly client = createClient(PlaybookService, inject(CONNECT_TRANSPORT));

  async listPlaybooks(signal?: AbortSignal): Promise<PlaybookList> {
    const res = await this.client.listPlaybooks({}, { signal });
    return { playbooks: res.playbooks, schemaJson: res.schemaJson };
  }

  async getPlaybook(id: string, signal?: AbortSignal): Promise<Playbook> {
    const res = await this.client.getPlaybook({ id }, { signal });
    return required(res.playbook);
  }

  async createPlaybook(definitionJson: string): Promise<Playbook> {
    const res = await this.client.createPlaybook({ definitionJson });
    return required(res.playbook);
  }

  async updatePlaybook(id: string, definitionJson: string): Promise<Playbook> {
    const res = await this.client.updatePlaybook({ id, definitionJson });
    return required(res.playbook);
  }

  async deletePlaybook(id: string): Promise<void> {
    await this.client.deletePlaybook({ id });
  }

  /** Renders a plan (stored by the panel for a limited time). */
  async planPlaybook(
    playbookId: string,
    paramsJson: string,
    target: RolloutTarget,
    includeMaintenance: boolean,
  ): Promise<PlaybookPlan> {
    const res = await this.client.planPlaybook({ playbookId, paramsJson, target, includeMaintenance });
    return required(res.plan);
  }

  /** Starts a plan as rollout. */
  async runPlaybook(
    planId: string,
    strategy: RolloutStrategy,
    confirmName: string,
  ): Promise<{ runId: string; rolloutId: string }> {
    const res = await this.client.runPlaybook({ planId, strategy, confirmName });
    return { runId: res.runId, rolloutId: res.rolloutId };
  }

  async listRuns(playbookId: string, limit: number, signal?: AbortSignal): Promise<PlaybookRun[]> {
    const res = await this.client.listRuns({ playbookId, limit }, { signal });
    return res.runs;
  }

  async getRun(id: string, signal?: AbortSignal): Promise<PlaybookRun> {
    const res = await this.client.getRun({ id }, { signal });
    return required(res.run);
  }
}

/** Target "these servers". */
export function serversTarget(serverIds: readonly string[]): RolloutTarget {
  return create(RolloutTargetSchema, {
    target: { case: 'servers', value: { serverIds: [...serverIds] } },
  });
}

/** Target "members of a logical cluster" (optionally by role). */
export function clusterTarget(clusterId: string, roles: readonly string[]): RolloutTarget {
  return create(RolloutTargetSchema, {
    target: { case: 'cluster', value: { clusterId, roles: [...roles] } },
  });
}

function required<T>(v: T | undefined): T {
  if (v === undefined) {
    throw new Error('empty response');
  }
  return v;
}
