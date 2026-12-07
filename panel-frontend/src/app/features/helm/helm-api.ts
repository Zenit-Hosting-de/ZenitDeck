import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  HelmService,
  type AddHelmRepositoryResponse,
  type GetHelmChartResponse,
  type GetHelmReleaseResponse,
  type HelmPlan,
  type ListHelmReleasesResponse,
  type ListHelmRepositoriesResponse,
  type SearchHelmChartsResponse,
  type UpdateHelmRepositoryResponse,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Basic auth credentials of a repository. */
export interface Credentials {
  readonly username: string;
  readonly password: string;
}

/** A chart of a repository; empty version = latest stable. */
export interface ChartRef {
  readonly repositoryId: string;
  readonly chart: string;
  readonly version: string;
}

/** Inputs of an install plan. */
export interface InstallInput {
  readonly clusterId: string;
  readonly namespace: string;
  readonly releaseName: string;
  readonly chart: ChartRef;
  readonly valuesYaml: string;
  readonly createNamespace: boolean;
}

/** Inputs of an upgrade plan (complete values of the new revision). */
export interface UpgradeInput {
  readonly clusterId: string;
  readonly namespace: string;
  readonly releaseName: string;
  readonly chart: ChartRef;
  readonly valuesYaml: string;
}

/** HelmApplyOptions. */
export interface ApplyOptions {
  readonly wait: boolean;
  readonly atomic: boolean;
  /** 0: panel default. */
  readonly timeoutSeconds: number;
}

/** A release of a cluster. */
export interface ReleaseRef {
  readonly clusterId: string;
  readonly namespace: string;
  readonly name: string;
}

/** Typed access to `zenitdeck.api.v1.HelmService`. */
@Injectable({ providedIn: 'root' })
export class HelmApi {
  private readonly client = createClient(HelmService, inject(CONNECT_TRANSPORT));

  listRepositories(signal?: AbortSignal): Promise<ListHelmRepositoriesResponse> {
    return this.client.listRepositories({}, { signal });
  }

  addRepository(
    name: string,
    url: string,
    oci: boolean,
    credentials?: Credentials,
  ): Promise<AddHelmRepositoryResponse> {
    return this.client.addRepository({
      name,
      url,
      oci,
      credentials: credentials ? { ...credentials } : undefined,
    });
  }

  updateRepository(
    id: string,
    name: string,
    url: string,
    credentials: Credentials | undefined,
    clearCredentials: boolean,
  ): Promise<UpdateHelmRepositoryResponse> {
    return this.client.updateRepository({
      id,
      name,
      url,
      credentials: credentials ? { ...credentials } : undefined,
      clearCredentials,
    });
  }

  async deleteRepository(id: string, confirmName: string): Promise<void> {
    await this.client.deleteRepository({ id, confirmName });
  }

  async refreshRepository(id: string): Promise<string> {
    return (await this.client.refreshRepository({ id })).jobId;
  }

  searchCharts(
    query: string,
    repositoryId: string,
    includeDeprecated: boolean,
    limit: number,
    signal?: AbortSignal,
  ): Promise<SearchHelmChartsResponse> {
    return this.client.searchCharts({ query, repositoryId, includeDeprecated, limit }, { signal });
  }

  getChart(ref: ChartRef, signal?: AbortSignal): Promise<GetHelmChartResponse> {
    return this.client.getChart(
      { repositoryId: ref.repositoryId, chart: ref.chart, version: ref.version },
      { signal },
    );
  }

  listReleases(
    clusterId: string,
    namespace: string,
    allStates: boolean,
    signal?: AbortSignal,
  ): Promise<ListHelmReleasesResponse> {
    return this.client.listReleases({ clusterId, namespace, allStates }, { signal });
  }

  getRelease(
    ref: ReleaseRef,
    revision: number,
    includeValues: boolean,
    signal?: AbortSignal,
  ): Promise<GetHelmReleaseResponse> {
    return this.client.getRelease(
      {
        clusterId: ref.clusterId,
        namespace: ref.namespace,
        name: ref.name,
        revision,
        includeValues,
      },
      { signal },
    );
  }

  planInstall(input: InstallInput): Promise<HelmPlan> {
    return this.client.planInstall(installRequest(input));
  }

  planUpgrade(input: UpgradeInput): Promise<HelmPlan> {
    return this.client.planUpgrade(upgradeRequest(input));
  }

  async install(input: InstallInput, planDigest: string, options: ApplyOptions): Promise<string> {
    const res = await this.client.installRelease({
      plan: installRequest(input),
      planDigest,
      options: { ...options },
    });
    return res.jobId;
  }

  async upgrade(input: UpgradeInput, planDigest: string, options: ApplyOptions): Promise<string> {
    const res = await this.client.upgradeRelease({
      plan: upgradeRequest(input),
      planDigest,
      options: { ...options },
    });
    return res.jobId;
  }

  async rollback(ref: ReleaseRef, revision: number, options: ApplyOptions): Promise<string> {
    const res = await this.client.rollbackRelease({
      clusterId: ref.clusterId,
      namespace: ref.namespace,
      name: ref.name,
      revision,
      options: { ...options },
    });
    return res.jobId;
  }

  async uninstall(
    ref: ReleaseRef,
    confirmName: string,
    keepHistory: boolean,
    timeoutSeconds: number,
  ): Promise<string> {
    const res = await this.client.uninstallRelease({
      clusterId: ref.clusterId,
      namespace: ref.namespace,
      name: ref.name,
      confirmName,
      keepHistory,
      timeoutSeconds,
    });
    return res.jobId;
  }
}

function installRequest(input: InstallInput) {
  return {
    clusterId: input.clusterId,
    namespace: input.namespace,
    releaseName: input.releaseName,
    chart: { ...input.chart },
    valuesYaml: input.valuesYaml,
    createNamespace: input.createNamespace,
  };
}

function upgradeRequest(input: UpgradeInput) {
  return {
    clusterId: input.clusterId,
    namespace: input.namespace,
    releaseName: input.releaseName,
    chart: { ...input.chart },
    valuesYaml: input.valuesYaml,
  };
}
