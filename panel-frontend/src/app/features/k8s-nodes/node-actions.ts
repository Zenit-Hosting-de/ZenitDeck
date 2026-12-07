import { Injectable, inject } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import type { K8sNodeItem } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { DrainDialog, type DrainDialogData, type DrainDialogResult } from './drain-dialog';
import { K8sNodesApi } from './k8s-nodes-api';
import { nodeErrorText } from './node-errors';
import type { DrainImpact } from './node-view';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sNodes;

/**
 * The node actions shared by the node table and the node detail: cordon
 * (after a confirmation), uncordon and drain (dialog with progress). Every
 * result is reported as a toast; the caller reloads when the promise
 * resolves with `true`.
 */
@Injectable({ providedIn: 'root' })
export class NodeActions {
  private readonly api = inject(K8sNodesApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);

  /** Cordons the node after a confirmation. Resolves with the updated node or undefined. */
  async cordon(clusterId: string, name: string): Promise<K8sNodeItem | undefined | false> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: T.cordonTitel(name),
        body: T.cordonText,
        confirmLabel: T.cordonBestaetigen,
        cancelLabel: T.abbrechen,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return false;
    }
    try {
      const node = await this.api.cordon(clusterId, name);
      this.toast.success(T.gesperrt(name));
      return node;
    } catch (err) {
      this.toast.error(nodeErrorText(err), { title: T.cordonFehler });
      return false;
    }
  }

  /** Makes the node schedulable again. Resolves with false on failure. */
  async uncordon(clusterId: string, name: string): Promise<K8sNodeItem | undefined | false> {
    try {
      const node = await this.api.uncordon(clusterId, name);
      this.toast.success(T.freigegeben(name));
      return node;
    } catch (err) {
      this.toast.error(nodeErrorText(err), { title: T.uncordonFehler });
      return false;
    }
  }

  /** Opens the drain dialog. Resolves with the job id once the drain started. */
  async drain(
    clusterId: string,
    nodeName: string,
    impact?: DrainImpact,
  ): Promise<DrainDialogResult> {
    const ref = this.dialog.open<DrainDialogResult, DrainDialogData>(DrainDialog, {
      data: { clusterId, nodeName, impact },
    });
    return firstValueFrom(ref.closed, { defaultValue: undefined });
  }
}
