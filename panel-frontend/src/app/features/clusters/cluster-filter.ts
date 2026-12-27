import { ChangeDetectionStrategy, Component, computed, effect, inject, model, output, resource, untracked } from '@angular/core';
import { ZField, ZSelect } from 'zenit-ui';
import { ClustersApi } from './clusters-api';
import { TEXTE } from '../../i18n/texte';

let nextFilterId = 0;

/** Keeps the servers whose id is in `members`; `null` keeps all. */
export function filterByMembers<T extends { readonly id: string }>(
  servers: readonly T[],
  members: ReadonlySet<string> | null,
): T[] {
  return members === null ? [...servers] : servers.filter((s) => members.has(s.id));
}

/**
 * Cluster filter for the server overview, to be mounted next to the label
 * filter: `<app-cluster-filter [(clusterId)]="cluster" (membersChange)="members.set($event)" />`
 * and then `filterByMembers(servers, members())`. A native select lists all
 * clusters; choosing one loads its members and emits their server ids,
 * "Alle Cluster" emits `null`.
 */
@Component({
  selector: 'app-cluster-filter',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZField, ZSelect],
  template: `
    <z-field
      [label]="T.label"
      [for]="id"
      [hint]="clusters.isLoading() ? T.laedt : T.hinweis"
      [error]="clusters.error() || members.error() ? T.fehler : ''"
    >
      <z-select>
        <select [id]="id" [value]="clusterId()" (change)="choose($event)">
          <option value="">{{ T.alle }}</option>
          @for (c of options(); track c.id) {
            <option [value]="c.id" [selected]="c.id === clusterId()">{{ c.name }}</option>
          }
        </select>
      </z-select>
    </z-field>
  `,
})
export class ClusterFilter {
  /** Chosen cluster; empty = all servers. */
  readonly clusterId = model('');
  /** Server ids of the chosen cluster's members, `null` for "all clusters". */
  readonly membersChange = output<ReadonlySet<string> | null>();

  private readonly api = inject(ClustersApi);
  protected readonly T = TEXTE.cluster.filter;
  protected readonly id = `cluster-filter-${nextFilterId++}`;

  protected readonly clusters = resource({
    loader: ({ abortSignal }) => this.api.listClusters('', abortSignal),
  });

  protected readonly options = computed(() =>
    this.clusters.hasValue()
      ? [...this.clusters.value().clusters].sort((a, b) => a.name.localeCompare(b.name))
      : [],
  );

  protected readonly members = resource({
    params: () => (this.clusterId() ? { id: this.clusterId() } : undefined),
    loader: ({ params, abortSignal }) => this.api.getCluster(params.id, abortSignal),
  });

  constructor() {
    effect(() => {
      const id = this.clusterId();
      if (!id) {
        untracked(() => this.membersChange.emit(null));
        return;
      }
      if (this.members.hasValue() && this.members.value().cluster?.id === id) {
        const ids = new Set(this.members.value().members.map((m) => m.serverId));
        untracked(() => this.membersChange.emit(ids));
      }
    });
  }

  protected choose(event: Event): void {
    this.clusterId.set((event.target as HTMLSelectElement).value);
  }
}
