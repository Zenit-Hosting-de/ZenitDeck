import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout } from 'zenit-ui';
import type { ProvPlan } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { roleText } from './members-model';
import { ProvisioningApi } from './provisioning-api';
import { provisioningError, type ProvisioningErrorView } from './provisioning-errors';
import { TEXTE } from '../../i18n/texte';

/** A node of a provisioned cluster (structurally a `K8sMembership` of kubernetes.proto). */
export interface ProvisionedNode {
  readonly serverId: string;
  readonly serverName: string;
  readonly nodeName: string;
  /** control-plane, worker or etcd. */
  readonly role: string;
}

/** Input of {@link RemoveNodesDialog}. */
export interface RemoveNodesData {
  readonly clusterId: string;
  readonly clusterName: string;
  /** Nodes in membership order; the first control-plane node is the init server. */
  readonly nodes: readonly ProvisionedNode[];
}

/** The id of the init server: the first control-plane node ('' if none). */
export function initServerId(nodes: readonly ProvisionedNode[]): string {
  return nodes.find((n) => n.role === 'control-plane')?.serverId ?? '';
}

/**
 * First half of "Knoten entfernen": pick nodes (the init server cannot be
 * removed), then plan the removal (PlanRemove). The plan is destructive and
 * closes the dialog; the caller confirms it with name and fresh TOTP in the
 * plan confirmation dialog. Removing does not drain the nodes.
 */
@Component({
  selector: 'app-k8s-remove-nodes-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout],
  template: `
    <z-dialog [title]="K.entfernenTitel(data.clusterName)">
      <div class="z-stack">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="e.message" data-testid="remove-error">{{
            e.detail
          }}</z-alert>
        }
        <z-alert status="warning" icon="warning" [title]="K.entfernenHinweis" />
        @if (data.nodes.length === 0) {
          <p class="body-sm">{{ K.keineMitglieder }}</p>
        }
        @for (n of data.nodes; track n.serverId) {
          <div>
            <z-checkbox
              [checked]="selected().has(n.serverId)"
              [disabled]="busy() || n.serverId === initId"
              (checkedChange)="toggle(n.serverId, $event)"
              data-testid="remove-node"
            >
              <span class="z-mono">{{ n.nodeName || n.serverName }}</span>
              ({{ role(n.role) }})
            </z-checkbox>
            @if (n.serverId === initId) {
              <div class="caption z-muted">{{ K.initNichtEntfernbar }}</div>
            }
          </div>
        }
        @if (submitted() && selected().size === 0) {
          <span class="z-field__error" role="alert">{{ K.auswahlFehlt }}</span>
        }
      </div>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ K.abbrechen }}</button>
        <button
          zBtn="danger"
          type="button"
          data-testid="remove-plan"
          [loading]="busy()"
          (click)="plan()"
        >
          {{ K.planen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class RemoveNodesDialog {
  protected readonly ref = inject<DialogRef<ProvPlan>>(DialogRef);
  protected readonly data = inject<RemoveNodesData>(DIALOG_DATA);
  private readonly api = inject(ProvisioningApi);

  protected readonly K = TEXTE.k8sProvisioning.knoten;
  protected readonly initId = initServerId(this.data.nodes);
  protected readonly selected = signal<ReadonlySet<string>>(new Set());
  protected readonly busy = signal(false);
  protected readonly submitted = signal(false);
  protected readonly error = signal<ProvisioningErrorView | undefined>(undefined);

  protected readonly ids = computed(() => [...this.selected()]);

  protected role(r: string): string {
    return roleText(r);
  }

  protected toggle(id: string, on: boolean): void {
    this.selected.update((s) => {
      const next = new Set(s);
      if (on) {
        next.add(id);
      } else {
        next.delete(id);
      }
      return next;
    });
  }

  protected async plan(): Promise<void> {
    this.submitted.set(true);
    if (this.busy() || this.selected().size === 0) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      this.ref.close(await this.api.planRemove(this.data.clusterId, this.ids()));
    } catch (err) {
      this.error.set(provisioningError(err));
    } finally {
      this.busy.set(false);
    }
  }
}
