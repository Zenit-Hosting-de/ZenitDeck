import { ChangeDetectionStrategy, Component, computed, inject, input } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ZAlert, ZButton, ZIcon, ZPageHeader } from 'zenit-ui';
import { K8sNodeDetail } from './k8s-node-detail';
import { K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Route page of one node (`/kubernetes/:id/nodes/:node`, inputs through
 * `withComponentInputBinding`), the deep link target of the monitoring
 * problems "node not ready". Shows {@link K8sNodeDetail} under a page header
 * with a link back to the cluster. The node name is checked against the
 * DNS-subdomain pattern of the settings before anything is requested.
 */
@Component({
  selector: 'app-k8s-node-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [K8sNodeDetail, RouterLink, ZAlert, ZButton, ZIcon, ZPageHeader],
  template: `
    <div class="z-stack">
      <z-page-header [title]="node()" [sub]="T.detail.untertitel(id())">
        <a zBtn="ghost" [routerLink]="['/kubernetes', id()]"
          ><z-icon name="arrow_back" />{{ T.zurueckCluster }}</a
        >
      </z-page-header>
      @if (valid()) {
        <app-k8s-node-detail [clusterId]="id()" [nodeName]="node()" [showBack]="false" />
      } @else {
        <z-alert status="danger" icon="error" [title]="T.detail.nichtGefunden" />
      }
    </div>
  `,
})
export class K8sNodePage {
  /** Cluster id from the route. */
  readonly id = input.required<string>();
  /** Node name from the route. */
  readonly node = input.required<string>();

  private readonly pattern = new RegExp(inject(K8S_NODES_SETTINGS).nodeNamePattern);
  protected readonly T = TEXTE.k8sNodes;
  protected readonly valid = computed(() => this.pattern.test(this.node()));
}
