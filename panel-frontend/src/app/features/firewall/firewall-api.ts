import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  FirewallService,
  type ApplyFirewallResponse,
  type FirewallApply,
  type FirewallRuleset,
  type FirewallTemplate,
  type GetFirewallResponse,
  type PlanFirewallResponse,
  type RollbackFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** What to plan or apply: a ruleset or the name of a template (exactly one). */
export type FirewallSource =
  | { readonly ruleset: FirewallRuleset; readonly templateName?: undefined }
  | { readonly templateName: string; readonly ruleset?: undefined };

/** Parameters of {@link FirewallApi.apply}. */
export interface ApplyParams {
  readonly serverId: string;
  readonly source: FirewallSource;
  /** Seconds until the agent rolls back without confirmation; 0 = panel default. */
  readonly rollbackAfterSeconds: number;
  /** Required (with `confirmName` and a fresh second factor) when the plan has warnings. */
  readonly force: boolean;
  readonly confirmName: string;
  /** `ruleset_hash` the plan was made against; empty skips the check. */
  readonly expectedCurrentHash: string;
}

/** Content of a template for create and update. */
export interface TemplateParams {
  readonly name: string;
  readonly description: string;
  readonly ruleset: FirewallRuleset;
}

/** Typed access to `zenitdeck.api.v1.FirewallService`. */
@Injectable({ providedIn: 'root' })
export class FirewallApi {
  private readonly client = createClient(FirewallService, inject(CONNECT_TRANSPORT));

  /** Current state of a server's firewall (asks the agent) and its latest apply. */
  getFirewall(serverId: string, signal?: AbortSignal): Promise<GetFirewallResponse> {
    return this.client.getFirewall({ serverId }, { signal });
  }

  /** Validates and normalizes a ruleset or template and returns diff and warnings. */
  plan(
    serverId: string,
    source: FirewallSource,
    signal?: AbortSignal,
  ): Promise<PlanFirewallResponse> {
    return this.client.planFirewall(
      { serverId, ruleset: source.ruleset, templateName: source.templateName ?? '' },
      { signal },
    );
  }

  /** Starts a protected apply (job "firewall.apply"). */
  apply(params: ApplyParams): Promise<ApplyFirewallResponse> {
    return this.client.applyFirewall({
      serverId: params.serverId,
      ruleset: params.source.ruleset,
      templateName: params.source.templateName ?? '',
      rollbackAfterSeconds: params.rollbackAfterSeconds,
      force: params.force,
      confirmName: params.confirmName,
      expectedCurrentHash: params.expectedCurrentHash,
    });
  }

  /** One apply. */
  async getApply(applyId: string, signal?: AbortSignal): Promise<FirewallApply> {
    const res = await this.client.getApplyStatus({ applyId }, { signal });
    if (!res.apply) {
      throw new Error(`GetApplyStatus returned no apply for ${applyId}`);
    }
    return res.apply;
  }

  /** Applies of a server, newest first. */
  async listApplies(
    serverId: string,
    limit: number,
    signal?: AbortSignal,
  ): Promise<FirewallApply[]> {
    return (await this.client.listApplies({ serverId, limit }, { signal })).applies;
  }

  /**
   * Rolls an apply back: a pending one immediately, the latest confirmed one
   * by applying its previous ruleset again (a new, protected apply).
   */
  rollback(
    serverId: string,
    applyId: string,
    force = false,
    confirmName = '',
  ): Promise<RollbackFirewallResponse> {
    return this.client.rollbackFirewall({ serverId, applyId, force, confirmName });
  }

  async listTemplates(signal?: AbortSignal): Promise<FirewallTemplate[]> {
    return (await this.client.listTemplates({}, { signal })).templates;
  }

  async createTemplate(params: TemplateParams): Promise<FirewallTemplate | undefined> {
    return (await this.client.createTemplate({ ...params })).template;
  }

  async updateTemplate(id: string, params: TemplateParams): Promise<FirewallTemplate | undefined> {
    return (await this.client.updateTemplate({ id, ...params })).template;
  }

  async deleteTemplate(id: string): Promise<void> {
    await this.client.deleteTemplate({ id });
  }
}
